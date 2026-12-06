package cli

import (
	"context"
	"io"
	"net/http"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/bytedance/sonic"
	"github.com/spf13/cobra"

	"github.com/hepdevorg/hep-cli/internal/exit"
	"github.com/hepdevorg/hep-cli/internal/gateway"
)

const chatMaxThreadText = 4000

// chatStrictJSON decodes local structured input exactly: no unknown fields.
var chatStrictJSON = sonic.Config{DisallowUnknownFields: true, ValidateString: true}.Froze()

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

type chatWorkFence struct {
	AttemptID  string `json:"attempt_id"`
	Generation int64  `json:"generation"`
	Revision   int64  `json:"revision"`
}

type chatWorkPost struct {
	ID             string `json:"id"`
	Body           string `json:"body"`
	AuthorLogin    string `json:"author_login"`
	CreatedAt      string `json:"created_at"`
	Sender         string `json:"sender,omitempty"`
	DeviceName     string `json:"device_name,omitempty"`
	WorkKind       string `json:"work_kind,omitempty"`
	WorkGeneration int64  `json:"work_generation,omitempty"`
}

func (p *chatWorkPost) valid() bool {
	_, err := time.Parse(time.RFC3339, p.CreatedAt)

	return err == nil && chatDeviceUUID(p.ID) && p.AuthorLogin != "" && validChatFeedText(p.Body) &&
		(p.DeviceName == "" || chatDeviceName.MatchString(p.DeviceName)) && p.WorkGeneration >= 0
}

type chatWorkBacklog struct {
	Root                  chatWorkPost   `json:"root"`
	OwnerReplies          []chatWorkPost `json:"owner_replies"`
	OwnerRepliesTruncated bool           `json:"owner_replies_truncated"`
	OutstandingQuestion   *struct {
		Question  chatWorkPost `json:"question"`
		AnswerIDs []string     `json:"answer_ids"`
	} `json:"outstanding_question,omitempty"`
	ApprovedContext []struct {
		ReplyID         string `json:"reply_id"`
		ConsentRevision string `json:"consent_revision"`
		ApprovedAt      string `json:"approved_at"`
	} `json:"approved_context"`
	ApprovedContextTruncated bool `json:"approved_context_truncated"`
}

// The root and owner replies are the owner's; only an earlier generation's
// question is written by a work device. Coworker context stays a reference.
func (b *chatWorkBacklog) valid() bool {
	if !b.Root.valid() || b.Root.Sender != "" && b.Root.Sender != "agent" || b.Root.WorkKind != "" ||
		b.OwnerReplies == nil || b.ApprovedContext == nil {
		return false
	}

	replies := make(map[string]bool, len(b.OwnerReplies))
	for i := range b.OwnerReplies {
		reply := &b.OwnerReplies[i]
		if !reply.valid() || reply.Sender != "" || reply.WorkKind != "" {
			return false
		}

		replies[reply.ID] = true
	}

	if q := b.OutstandingQuestion; q != nil {
		if !q.Question.valid() || q.Question.Sender != "work_device" || q.Question.WorkKind != "question" ||
			q.AnswerIDs == nil {
			return false
		}

		for _, id := range q.AnswerIDs {
			if !replies[id] {
				return false
			}
		}
	}

	for _, ref := range b.ApprovedContext {
		_, err := time.Parse(time.RFC3339, ref.ApprovedAt)
		if err != nil || !chatDeviceUUID(ref.ReplyID) || !chatFeedRevision.MatchString(ref.ConsentRevision) {
			return false
		}
	}

	return true
}

func (c *chatCommands) deviceWork(device *string) *cobra.Command {
	var channel, root string

	backlog := &cobra.Command{
		Use: "backlog", Short: "Read a held claim's backlog; the claim fence is JSON on stdin", Args: noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			channel, root = strings.ToLower(channel), strings.ToLower(root)
			if !chatDeviceUUID(channel) || !chatDeviceUUID(root) {
				return exit.New(exit.Usage, "provide --channel-id and --root-id as nonzero UUIDs")
			}

			const limit = 1 << 10

			data, err := io.ReadAll(io.LimitReader(cmd.InOrStdin(), limit+1))
			if err != nil {
				return exit.New(exit.Failure, "could not read the claim fence from stdin")
			}

			var fence chatWorkFence

			if len(data) > limit || !utf8.Valid(data) || chatStrictJSON.Unmarshal(data, &fence) != nil ||
				!chatDeviceUUID(fence.AttemptID) || fence.Generation < 1 || fence.Revision < 1 {
				return exit.New(exit.Usage,
					`provide the claim fence on stdin as {"attempt_id":UUID,"generation":N,"revision":N}`)
			}

			body, err := sonic.ConfigStd.Marshal(fence)
			if err != nil {
				return err
			}

			var out chatWorkBacklog

			path := chatDeviceChannels + "/" + channel + "/threads/" + root + "/work-backlog"

			err = c.withDeviceSeat(cmd, *device,
				func(ctx context.Context, r *chatRun, token string, _ gateway.ChatDeviceBinding) error {
					out = chatWorkBacklog{}
					return r.request(ctx, token, http.MethodPost, path, body, http.StatusOK, &out)
				})
			if err != nil {
				return err
			}

			if !out.valid() {
				return exit.New(exit.Failure, "Chat returned an invalid claim backlog")
			}

			return printJSON(cmd, out)
		},
	}
	backlog.Flags().StringVar(&channel, "channel-id", "", "Channel UUID of the claimed thread")
	backlog.Flags().StringVar(&root, "root-id", "", "Root post UUID of the claimed thread")

	group := &cobra.Command{
		Use: "work", Short: "Read work this enrolled agent holds", Hidden: true,
		RunE: func(cmd *cobra.Command, _ []string) error { return cmd.Help() },
	}
	group.AddCommand(backlog)

	return group
}
