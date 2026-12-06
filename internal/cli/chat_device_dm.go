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
	var (
		cursor string
		limit  int
	)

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

			err := c.withDeviceDM(
				cmd,
				*device,
				http.MethodGet,
				func(ctx context.Context, r *chatRun, token, path string) error {
					page.Items, page.NextCursor = nil, ""
					return r.request(ctx, token, http.MethodGet, path+"?"+query.Encode(), nil, http.StatusOK, &page)
				},
			)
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
				return exit.New(
					exit.Usage,
					"provide --request-id with a nonzero UUID; reuse it only for the exact same message",
				)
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

			var (
				message      chatAgentDMMessage
				possiblySent bool
			)

			err = c.withDeviceDM(
				cmd,
				*device,
				http.MethodPost,
				func(ctx context.Context, r *chatRun, token, path string) error {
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
				},
			)
			if err != nil {
				if possiblySent {
					return &chatPostRetry{err: err, requestID: id}
				}

				return err
			}

			defer catchChatReceiptSIGPIPE()()

			if err := printJSON(cmd, struct {
				chatAgentDMMessage
				RequestID string `json:"request_id"`
			}{message, id}); err != nil {
				return &chatPostRetry{
					err: exit.New(
						exit.Failure,
						"Chat DM was committed, but the receipt could not be written to stdout",
					),
					requestID: id,
				}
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
	var dmID string

	return c.withDeviceSeat(cmd, device,
		func(ctx context.Context, r *chatRun, token string, binding gateway.ChatDeviceBinding) error {
			var dm chatAgentDM

			err := r.request(ctx, token, currentMethod, chatCurrentAgentDM, nil, http.StatusOK, &dm)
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

// withDeviceSeat runs one operation with the dedicated device credential of
// the exact enrolled omp session, after Chat confirms that seat is current.
func (c *chatCommands) withDeviceSeat(
	cmd *cobra.Command, device string,
	operation func(context.Context, *chatRun, string, gateway.ChatDeviceBinding) error,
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

	return r.service.WithChatDevice(ctx, r.profile, r.workspace, c.ompSession, device, r.verifyChatDeviceIdentity,
		func(token string, binding gateway.ChatDeviceBinding) error {
			seatID, err := r.lookupDeviceSeat(ctx, token, binding.Name, binding.WorkspaceID)
			if err != nil {
				return err
			}

			if seatID != binding.ID {
				return exit.New(exit.Auth, "Chat returned a different device enrollment")
			}

			return operation(ctx, r, token, binding)
		})
}

func chatDMHTTPError(res *http.Response) error {
	status := res.StatusCode
	if status == http.StatusConflict || status == http.StatusTooManyRequests ||
		status == http.StatusServiceUnavailable {
		if failure := chatDMProblem(res); failure != nil {
			return failure
		}
	}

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
		return exit.New(exit.Conflict, "Chat could not apply the DM request")
	case status == http.StatusTooManyRequests:
		return exit.New(exit.Failure, "Chat DM is rate limited; retry later")
	case status >= 500:
		return errChatDMAmbiguous
	default:
		return exit.With(exit.Failure, fmt.Errorf("chat DM request returned HTTP %d", status))
	}
}

// Only known status/code pairs may affect the CLI error contract. Never relay
// any server text, including problem detail, title or unparsed Retry-After.
func chatDMProblem(res *http.Response) *apiFailure {
	code := chatProblemCode(res)

	switch {
	case res.StatusCode == http.StatusConflict && code == "dm_message_intent_conflict":
		return &apiFailure{
			code:    exit.Conflict,
			problem: code,
			message: "the request ID already belongs to a different Chat DM message",
		}
	case res.StatusCode == http.StatusConflict && code == "dm_storage_limit":
		return &apiFailure{code: exit.Conflict, problem: code, message: "the Chat DM storage limit was reached"}
	case res.StatusCode == http.StatusTooManyRequests && code == "dm_rate_limit":
		return chatThrottle(res, code, "Chat DM is rate limited")
	case res.StatusCode == http.StatusServiceUnavailable && code == "dm_append_busy":
		return chatThrottle(res, code, "Chat DM append is busy")
	default:
		return nil
	}
}

// chatProblemCode reads only the stable problem code of a bounded problem
// body, or "" when the body is missing, oversized or unreadable.
func chatProblemCode(res *http.Response) string {
	const limit = 8 << 10

	var problem struct {
		Code string `json:"code"`
	}

	data, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	if err != nil || len(data) > limit || sonic.ConfigStd.Unmarshal(data, &problem) != nil {
		return ""
	}

	return problem.Code
}

func chatThrottle(res *http.Response, problem, message string) *apiFailure {
	failure := &apiFailure{code: exit.Failure, problem: problem, message: message + "; retry later"}

	value := res.Header.Get("Retry-After")
	if value == "" || len(value) > 4 || strings.Trim(value, "0123456789") != "" {
		return failure
	}

	const maxRetryAfter = 3600

	seconds, err := strconv.Atoi(value)
	if err == nil && seconds > 0 && seconds <= maxRetryAfter {
		failure.retryAfterSeconds = seconds
		failure.message = fmt.Sprintf("%s; retry after %d seconds", message, seconds)
	}

	return failure
}
