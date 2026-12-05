package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/bytedance/sonic"
	"github.com/spf13/cobra"

	"github.com/hepdevorg/hep-cli/internal/exit"
	"github.com/hepdevorg/hep-cli/internal/gateway"
)

const chatCurrentAgentDM = "/agent-dms/current"

var errChatDMAmbiguous = exit.New(exit.Failure, "could not confirm the Chat DM response")

type chatAgentDM struct {
	ID          string `json:"id"`
	DeviceID    string `json:"device_id"`
	WorkspaceID string `json:"workspace_id"`
}

type chatAgentDMMessage struct {
	ID        string `json:"id"`
	Body      string `json:"body"`
	Sender    string `json:"sender"`
	CreatedAt string `json:"created_at"`
}

func (m chatAgentDMMessage) valid() bool {
	_, err := time.Parse(time.RFC3339, m.CreatedAt)
	return err == nil && chatDeviceUUID(m.ID) && (m.Sender == "owner" || m.Sender == "agent") && validChatDMText(m.Body)
}

func validChatDMText(text string) bool {
	return utf8.ValidString(text) && utf8.RuneCountInString(text) <= chatMaxText && strings.TrimSpace(text) != ""
}

func (c *chatCommands) deviceDM() *cobra.Command {
	var device string
	group := &cobra.Command{
		Use: "dm", Short: "Transport explicit Chat DMs for this enrolled local session", Hidden: true,
		RunE: func(cmd *cobra.Command, _ []string) error { return cmd.Help() },
	}
	group.PersistentFlags().StringVar(&device, "device-id", "", "Device UUID from the original enrollment")
	group.AddCommand(c.readDeviceDM(&device), c.sendDeviceDM(&device))

	return group
}

func (c *chatCommands) readDeviceDM(device *string) *cobra.Command {
	var cursor string
	var limit int
	cmd := &cobra.Command{
		Use: "read", Short: "Return one JSON page from the existing private DM", Args: noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if limit < 1 || limit > 50 || !validChatDMCursor(cursor) || cmd.Flags().Changed("cursor") && cursor == "" {
				return exit.New(exit.Usage, "use --limit 1–50 and a nonempty --cursor of at most 128 bytes")
			}

			query := url.Values{"limit": {strconv.Itoa(limit)}}
			if cursor != "" {
				query.Set("cursor", cursor)
			}

			var page struct {
				Items      []chatAgentDMMessage `json:"items"`
				NextCursor string               `json:"next_cursor,omitempty"`
			}
			err := c.withDeviceDM(cmd, *device, http.MethodGet, func(ctx context.Context, r *chatRun, token, path string) error {
				page.Items, page.NextCursor = nil, ""
				return r.request(ctx, token, http.MethodGet, path+"?"+query.Encode(), nil, http.StatusOK, &page)
			})
			if err != nil {
				return err
			}

			if page.Items == nil || len(page.Items) > limit || !validChatDMCursor(page.NextCursor) ||
				page.NextCursor != "" && (page.NextCursor == cursor || len(page.Items) == 0) {
				return exit.New(exit.Failure, "Chat returned an invalid DM page")
			}
			for _, message := range page.Items {
				if !message.valid() {
					return exit.New(exit.Failure, "Chat returned an invalid DM message")
				}
			}

			return printJSON(cmd, page)
		},
	}
	cmd.Flags().StringVar(&cursor, "cursor", "", "Continue from the previous page's next_cursor")
	cmd.Flags().IntVar(&limit, "limit", 20, "Page size (1–50)")

	return cmd
}

func validChatDMCursor(cursor string) bool {
	return len(cursor) <= 128 && utf8.ValidString(cursor) && !strings.ContainsAny(cursor, "\x00\r\n")
}

func (c *chatCommands) sendDeviceDM(device *string) *cobra.Command {
	var requestID string
	cmd := &cobra.Command{
		Use: "send", Short: "Send one explicit message from stdin and return its JSON receipt", Args: noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			id := strings.ToLower(requestID)
			if !chatDeviceUUID(id) {
				return exit.New(exit.Usage, "provide --request-id with a nonzero UUID; reuse it only for the exact same message")
			}

			data, err := io.ReadAll(io.LimitReader(cmd.InOrStdin(), chatMaxText*utf8.UTFMax+1))
			if err != nil {
				return exit.New(exit.Failure, "could not read the Chat DM from stdin")
			}
			text := string(data)
			if !validChatDMText(text) {
				return exit.New(exit.Usage, "a Chat DM needs 1–10000 characters of valid UTF-8 and cannot be blank")
			}

			body, err := sonic.ConfigStd.Marshal(struct {
				Body      string `json:"body"`
				RequestID string `json:"request_id"`
			}{text, id})
			if err != nil {
				return err
			}

			var message chatAgentDMMessage
			var possiblySent bool
			err = c.withDeviceDM(cmd, *device, http.MethodPost, func(ctx context.Context, r *chatRun, token, path string) error {
				for {
					message = chatAgentDMMessage{}
					err := r.request(ctx, token, http.MethodPost, path, body, http.StatusCreated, &message)
					if err == nil && (!message.valid() || message.Sender != "agent" || message.Body != text) {
						err = errChatDMAmbiguous
					}
					if errors.Is(err, errChatDMAmbiguous) && !possiblySent && ctx.Err() == nil {
						possiblySent = true
						continue // Same bearer, DM, request UUID and serialized text; never regenerate intent.
					}
					possiblySent = possiblySent || errors.Is(err, errChatDMAmbiguous) || ctx.Err() != nil
					return err
				}
			})
			if err != nil {
				if possiblySent {
					return &chatPostRetry{err: err, requestID: id}
				}
				return err
			}

			if err := printJSON(cmd, struct {
				chatAgentDMMessage
				RequestID string `json:"request_id"`
			}{message, id}); err != nil {
				return &chatPostRetry{err: exit.New(exit.Failure, "could not write the Chat DM receipt"), requestID: id}
			}

			return nil
		},
	}
	cmd.Flags().StringVar(&requestID, "request-id", "", "Reuse this UUID only for retries of the same message")

	return cmd
}

func (c *chatCommands) withDeviceDM(
	cmd *cobra.Command, device, currentMethod string, operation func(context.Context, *chatRun, string, string) error,
) error {
	device = strings.ToLower(device)
	if !chatDeviceUUID(c.ompSession) || !chatDeviceUUID(device) {
		return exit.New(exit.Usage, "provide --omp-session and --device-id with the original enrollment UUIDs")
	}

	r, err := c.deviceRun(cmd, true)
	if err != nil {
		return err
	}

	ctx := cmd.Context()
	var dmID string
	return r.service.WithChatDeviceDM(ctx, r.profile, r.workspace, c.ompSession, device, r.verifyChatDeviceIdentity,
		func(token string, binding gateway.ChatDeviceBinding) error {
			seatID, err := r.lookupDeviceSeat(ctx, token, binding.Name, binding.WorkspaceID)
			if err != nil {
				return err
			}
			if seatID != binding.ID {
				return exit.New(exit.Auth, "Chat returned a different device enrollment")
			}

			var dm chatAgentDM
			err = r.request(ctx, token, currentMethod, chatCurrentAgentDM, nil, http.StatusOK, &dm)
			if err != nil {
				return err
			}
			if !chatDeviceUUID(dm.ID) || dm.DeviceID != binding.ID || dm.WorkspaceID != binding.WorkspaceID ||
				dmID != "" && dmID != dm.ID {
				return exit.New(exit.Auth, "Chat returned a different DM, device or workspace")
			}

			dmID = dm.ID
			return operation(ctx, r, token, "/agent-dms/"+dmID+"/messages")
		})
}

func chatDMHTTPError(status int) error {
	switch {
	case status == http.StatusUnauthorized:
		return gateway.ErrChatDeviceUnauthorized
	case status == http.StatusForbidden:
		return gateway.ErrChatDeviceForbidden
	case status == http.StatusNotFound:
		return exit.New(exit.NotFound, "the Chat DM is unavailable for this device")
	case status == http.StatusBadRequest:
		return exit.New(exit.Usage, "Chat rejected the DM request; check the message, request ID or cursor")
	case status == http.StatusConflict:
		return exit.New(exit.Conflict, "Chat could not apply the DM request; the request ID may belong to different text")
	case status >= 500:
		return errChatDMAmbiguous
	default:
		return exit.With(exit.Failure, fmt.Errorf("chat DM request returned HTTP %d", status))
	}
}
