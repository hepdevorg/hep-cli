package cli

import (
	"context"
	"net/http"
	"strings"
	"time"
	"unicode"

	"github.com/bytedance/sonic"
	"github.com/spf13/cobra"

	"github.com/hepdevorg/hep-cli/internal/exit"
	"github.com/hepdevorg/hep-cli/internal/gateway"
)

const chatMaxThreadText = 4000

type chatAgentThread struct {
	ID          string `json:"id"`
	Body        string `json:"body"`
	AuthorLogin string `json:"author_login"`
	CreatedAt   string `json:"created_at"`
	Sender      string `json:"sender"`
	DeviceName  string `json:"device_name"`
}

// Chat accepts tabs and line feeds in a thread root, no other controls.
func validChatThreadText(text string) bool {
	return strings.IndexFunc(text, func(r rune) bool { return unicode.IsControl(r) && r != '\t' && r != '\n' }) < 0
}

func (c *chatCommands) deviceThread(device *string) *cobra.Command {
	var channel, requestID string

	open := &cobra.Command{
		Use: "open", Short: "Open a thread with the exact stdin text and return its JSON receipt", Args: noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			id, err := requestIDFlag(requestID)
			if err != nil {
				return err
			}

			channel = strings.ToLower(channel)
			if !chatDeviceUUID(channel) {
				return exit.New(exit.Usage, "provide --channel-id with a nonzero UUID from `device channels`")
			}

			text, ok, err := readDeviceText(cmd, chatMaxThreadText)
			if err != nil {
				return err
			}

			if !ok || !validChatThreadText(text) {
				return exit.New(
					exit.Usage,
					"a thread needs 1–4000 characters of valid UTF-8, cannot be blank, and allows only tab and line feed controls",
				)
			}

			body, err := sonic.ConfigStd.Marshal(struct {
				Body      string `json:"body"`
				RequestID string `json:"request_id"`
			}{text, id})
			if err != nil {
				return err
			}

			var (
				thread       chatAgentThread
				possiblySent bool
			)

			err = c.withDeviceSeat(cmd, *device,
				func(ctx context.Context, r *chatRun, token string, binding gateway.ChatDeviceBinding) error {
					sent, err := postDeviceIntent(ctx, r, token, chatDeviceChannels+"/"+channel+"/threads", body,
						http.StatusCreated,
						func(t *chatAgentThread) bool {
							_, err := time.Parse(time.RFC3339, t.CreatedAt)

							return err == nil && chatDeviceUUID(t.ID) && t.Body == text && t.AuthorLogin != "" &&
								t.Sender == "agent" && t.DeviceName == binding.Name
						}, &possiblySent)
					thread = sent

					return err
				})
			if err != nil {
				if possiblySent {
					return &chatPostRetry{err: err, requestID: id}
				}

				return err
			}

			return printDeviceReceipt(cmd, "Chat thread", id, struct {
				chatAgentThread
				ChannelID string `json:"channel_id"`
				RequestID string `json:"request_id"`
			}{thread, channel, id})
		},
	}
	open.Flags().StringVar(&channel, "channel-id", "", "Channel UUID from `device channels`")
	open.Flags().StringVar(&requestID, "request-id", "", "Reuse this UUID only for retries of the same text")

	group := &cobra.Command{
		Use: "thread", Short: "Open Chat threads as the owner's enrolled agent", Hidden: true,
		RunE: func(cmd *cobra.Command, _ []string) error { return cmd.Help() },
	}
	group.AddCommand(open)

	return group
}
