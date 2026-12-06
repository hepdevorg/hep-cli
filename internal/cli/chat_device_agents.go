package cli

import (
	"context"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/bytedance/sonic"
	"github.com/spf13/cobra"

	"github.com/hepdevorg/hep-cli/internal/exit"
	"github.com/hepdevorg/hep-cli/internal/gateway"
)

const (
	chatDeviceSiblings      = "/devices/current/siblings"
	chatDeviceAgentMessages = "/devices/current/agent-messages"
	chatDeviceChannels      = "/devices/channels"
)

var chatRepositoryName = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,100}/[A-Za-z0-9_.-]{1,100}$`)

type chatDevicePage[T any] struct {
	Items      []T    `json:"items"`
	NextCursor string `json:"next_cursor,omitempty"`
}

// listDevicePage prints one page of a device listing after checking every
// item against the enrollment it was read with.
func listDevicePage[T any](
	c *chatCommands, path string, valid func(*T, gateway.ChatDeviceBinding) bool,
) func(*string) *cobra.Command {
	return func(device *string) *cobra.Command {
		var (
			cursor string
			limit  int
		)

		cmd := &cobra.Command{
			Args: noArgs,
			RunE: func(cmd *cobra.Command, _ []string) error {
				if limit < 1 || limit > 50 || !validChatDMCursor(cursor) ||
					cmd.Flags().Changed("cursor") && cursor == "" {
					return exit.New(exit.Usage, "use --limit 1–50 and a nonempty --cursor of at most 128 bytes")
				}

				query := url.Values{"limit": {strconv.Itoa(limit)}}
				if cursor != "" {
					query.Set("cursor", cursor)
				}

				var page chatDevicePage[T]

				err := c.withDeviceSeat(cmd, *device,
					func(ctx context.Context, r *chatRun, token string, binding gateway.ChatDeviceBinding) error {
						page = chatDevicePage[T]{}

						err := r.request(ctx, token, http.MethodGet, path+"?"+query.Encode(), nil, http.StatusOK, &page)
						if err != nil {
							return err
						}

						for i := range page.Items {
							if !valid(&page.Items[i], binding) {
								return exit.New(exit.Failure, "Chat returned an invalid listing")
							}
						}

						return nil
					})
				if err != nil {
					return err
				}

				if page.Items == nil || len(page.Items) > limit || !validChatDMCursor(page.NextCursor) ||
					page.NextCursor != "" && (page.NextCursor == cursor || len(page.Items) == 0) {
					return exit.New(exit.Failure, "Chat returned an invalid listing")
				}

				return printJSON(cmd, page)
			},
		}
		cmd.Flags().StringVar(&cursor, "cursor", "", "Continue from the previous page's next_cursor")
		cmd.Flags().IntVar(&limit, "limit", 20, "Page size (1–50)")

		return cmd
	}
}

func (c *chatCommands) deviceSiblings(device *string) *cobra.Command {
	cmd := listDevicePage(c, chatDeviceSiblings, func(d *chatDeviceSeat, binding gateway.ChatDeviceBinding) bool {
		return chatDeviceUUID(d.ID) && d.ID != binding.ID && d.WorkspaceID == binding.WorkspaceID &&
			chatDeviceName.MatchString(d.Name)
	})(device)
	cmd.Use, cmd.Hidden, cmd.Short = "siblings", true, "List the owner's other enrolled devices that can receive agent messages"

	return cmd
}

type chatDeviceChannel struct {
	ID         string `json:"id"`
	Product    string `json:"product,omitempty"`
	Repository *struct {
		FullName string `json:"full_name"`
		CanWrite bool   `json:"can_write"`
		Archived bool   `json:"archived"`
	} `json:"repository,omitempty"`
}

// chatProductChannelName returns a product channel's display name, or "" for an unknown product.
func chatProductChannelName(product string) string {
	switch product {
	case "approvals", "flows":
		return "#" + product
	case "code_review":
		return "#code-review"
	default:
		return ""
	}
}

func (c *chatCommands) deviceChannels(device *string) *cobra.Command {
	cmd := listDevicePage(c, chatDeviceChannels, func(ch *chatDeviceChannel, _ gateway.ChatDeviceBinding) bool {
		if !chatDeviceUUID(ch.ID) {
			return false
		}

		if ch.Repository == nil {
			return chatProductChannelName(ch.Product) != ""
		}

		return ch.Product == "" && chatRepositoryName.MatchString(ch.Repository.FullName)
	})(device)
	cmd.Use, cmd.Hidden, cmd.Short = "channels", true, "List the repository and product channels the owner can see"

	return cmd
}

type chatAgentPairMessage struct {
	ID                string `json:"id"`
	PairID            string `json:"pair_id"`
	SenderDeviceID    string `json:"sender_device_id"`
	RecipientDeviceID string `json:"recipient_device_id"`
	ParentID          string `json:"parent_id,omitempty"`
	Hop               int32  `json:"hop"`
	Body              string `json:"body"`
	CreatedAt         string `json:"created_at"`
}

func (c *chatCommands) deviceAgentMessage(device *string) *cobra.Command {
	var recipient, parent, requestID string

	send := &cobra.Command{
		Use: "send", Short: "Send the exact stdin text to one sibling device and return its JSON receipt", Args: noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			id, err := requestIDFlag(requestID)
			if err != nil {
				return err
			}

			recipient, parent = strings.ToLower(recipient), strings.ToLower(parent)
			if !chatDeviceUUID(recipient) || parent != "" && !chatDeviceUUID(parent) {
				return exit.New(exit.Usage, "provide --recipient-device-id, and any --parent-id, as nonzero UUIDs")
			}

			text, ok, err := readDeviceText(cmd, chatMaxText)
			if err != nil {
				return err
			}

			if !ok {
				return exit.New(
					exit.Usage,
					"an agent message needs 1–10000 characters of valid UTF-8 and cannot be blank",
				)
			}

			body, err := sonic.ConfigStd.Marshal(struct {
				RecipientDeviceID string `json:"recipient_device_id"`
				Body              string `json:"body"`
				ParentID          string `json:"parent_id,omitempty"`
				RequestID         string `json:"request_id"`
			}{recipient, text, parent, id})
			if err != nil {
				return err
			}

			var (
				message      chatAgentPairMessage
				possiblySent bool
			)

			err = c.withDeviceSeat(cmd, *device,
				func(ctx context.Context, r *chatRun, token string, binding gateway.ChatDeviceBinding) error {
					if recipient == binding.ID {
						return exit.New(exit.Usage, "an agent message needs another device as its recipient")
					}

					sent, err := postDeviceIntent(ctx, r, token, chatDeviceAgentMessages, body, http.StatusCreated,
						func(m *chatAgentPairMessage) bool {
							_, err := time.Parse(time.RFC3339, m.CreatedAt)

							return err == nil && chatDeviceUUID(m.ID) && chatDeviceUUID(m.PairID) &&
								m.SenderDeviceID == binding.ID && m.RecipientDeviceID == recipient &&
								m.ParentID == parent && m.Body == text && (parent == "" && m.Hop == 1 || parent != "" && m.Hop > 1)
						}, &possiblySent)
					message = sent

					return err
				})
			if err != nil {
				if possiblySent {
					return &chatPostRetry{err: err, requestID: id}
				}

				return err
			}

			return printDeviceReceipt(cmd, "Agent message", id, struct {
				chatAgentPairMessage
				RequestID string `json:"request_id"`
			}{message, id})
		},
	}
	send.Flags().StringVar(&recipient, "recipient-device-id", "", "Sibling device UUID from `device siblings`")
	send.Flags().StringVar(&parent, "parent-id", "", "A message this device received from the recipient")
	send.Flags().StringVar(&requestID, "request-id", "", "Reuse this UUID only for retries of the same message")

	group := &cobra.Command{
		Use: "agent-message", Short: "Message the owner's other enrolled agents", Hidden: true,
		RunE: func(cmd *cobra.Command, _ []string) error { return cmd.Help() },
	}
	group.AddCommand(send)

	return group
}
