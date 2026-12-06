package cli

import (
	"context"
	"net/http"
	"regexp"
	"strconv"
	"time"

	"github.com/bytedance/sonic"
	"github.com/spf13/cobra"

	"github.com/hepdevorg/hep-cli/internal/exit"
	"github.com/hepdevorg/hep-cli/internal/gateway"
)

// chatPullURL is the only pull request reference Chat accepts.
var chatPullURL = regexp.MustCompile(
	`^https://github\.com/[A-Za-z0-9_.-]{1,100}/[A-Za-z0-9_.-]{1,100}/pull/([1-9][0-9]{0,17})$`,
)

// chatPullCard is a pull request thread's status card. Title and author are
// a third party's text.
type chatPullCard struct {
	Number      int64  `json:"number"`
	Title       string `json:"title"`
	Author      string `json:"author,omitempty"`
	URL         string `json:"url"`
	State       string `json:"state"`
	HeadSHA     string `json:"head_sha"`
	Mergeable   string `json:"mergeable"`
	NeedsRebase bool   `json:"needs_rebase"`
	Checks      struct {
		State   string `json:"state"`
		Total   int32  `json:"total"`
		Failed  int32  `json:"failed"`
		Pending int32  `json:"pending"`
	} `json:"checks"`
	Review    string `json:"review"`
	Revision  int64  `json:"revision"`
	UpdatedAt string `json:"updated_at"`
}

func (c *chatPullCard) valid() bool {
	_, err := time.Parse(time.RFC3339, c.UpdatedAt)
	m := chatPullURL.FindStringSubmatch(c.URL)
	k := &c.Checks

	return err == nil && m != nil && m[1] == strconv.FormatInt(c.Number, 10) && c.Revision > 0 &&
		validChatFeedText(c.Title) && (c.Author == "" || validChatFeedText(c.Author)) &&
		(c.State == "open" || c.State == "draft" || c.State == "closed" || c.State == "merged") &&
		(k.State == "none" || k.State == "pending" || k.State == "passing" || k.State == "failing") &&
		k.Total >= 0 && k.Failed >= 0 && k.Pending >= 0 && k.Failed+k.Pending <= k.Total &&
		(c.Review == "none" || c.Review == "commented" || c.Review == "changes_requested" || c.Review == "approved")
}

// registerWorkPull attaches the pull request this agent opened to the held
// claim's thread. Chat verifies it in the thread's repository; registering it
// again returns the same card, so a retry needs no request ID.
func (c *chatCommands) registerWorkPull(device *string) *cobra.Command {
	var (
		thread chatWorkThread
		url    string
	)

	cmd := &cobra.Command{
		Use:   "register-pr",
		Short: "Attach the pull request this agent opened to the held claim's thread; the claim fence is JSON on stdin",
		Long: "Stdin is {\"attempt_id\":UUID,\"generation\":N,\"revision\":N}. Chat verifies the pull request exists in " +
			"the thread's repository and prints its card; the title and author are third-party text.",
		Args: noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			path, err := thread.path("/work-pull")
			if err != nil {
				return err
			}

			m := chatPullURL.FindStringSubmatch(url)

			var number int64
			if m != nil {
				number, err = strconv.ParseInt(m[1], 10, 64)
			}

			if m == nil || err != nil {
				return exit.New(exit.Usage, "provide --url as https://github.com/OWNER/REPO/pull/NUMBER")
			}

			var fence chatWorkFence
			if !readWorkInput(cmd, &fence) || !fence.valid() {
				return exit.New(exit.Usage, chatWorkFenceUsage)
			}

			body, err := sonic.ConfigStd.Marshal(struct {
				chatWorkFence

				URL string `json:"url"`
			}{fence, url})
			if err != nil {
				return err
			}

			var card chatPullCard

			err = c.withDeviceSeat(cmd, *device,
				func(ctx context.Context, r *chatRun, token string, _ gateway.ChatDeviceBinding) error {
					card = chatPullCard{}
					return r.request(ctx, token, http.MethodPost, path, body, http.StatusOK, &card)
				})
			if err != nil {
				return err
			}

			if !card.valid() || card.Number != number {
				return exit.New(exit.Failure, "Chat returned a different pull request card")
			}

			return printJSON(cmd, card)
		},
	}
	thread.flags(cmd)
	cmd.Flags().StringVar(&url, "url", "", "The pull request URL, https://github.com/OWNER/REPO/pull/NUMBER")

	return cmd
}
