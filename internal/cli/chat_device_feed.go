package cli

import (
	"context"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"time"
	"unicode/utf8"

	"github.com/bytedance/sonic"
	"github.com/spf13/cobra"

	"github.com/hepdevorg/hep-cli/internal/exit"
	"github.com/hepdevorg/hep-cli/internal/gateway"
)

const chatDeviceFeed = "/devices/current/feed"

// Kinds and actors are open enums: the transport keeps any well-formed name
// so the adapter can skip what it does not recognize.
var (
	chatFeedName     = regexp.MustCompile(`^[a-z][a-z0-9_]{0,62}$`)
	chatFeedRevision = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

type chatFeedSource struct {
	Actor           string `json:"actor"`
	DMID            string `json:"dm_id,omitempty"`
	MessageID       string `json:"message_id,omitempty"`
	ChannelID       string `json:"channel_id,omitempty"`
	RootID          string `json:"root_id,omitempty"`
	ReplyID         string `json:"reply_id,omitempty"`
	ConsentRevision string `json:"consent_revision,omitempty"`
	WorkGeneration  int64  `json:"work_generation,omitempty"`
	WorkAttemptID   string `json:"work_attempt_id,omitempty"`
	AgentPairID     string `json:"agent_pair_id,omitempty"`
	SenderDeviceID  string `json:"sender_device_id,omitempty"`
	ParentMessageID string `json:"parent_message_id,omitempty"`
	Hop             int32  `json:"hop,omitempty"`
	EventType       string `json:"event_type,omitempty"`
	PullNumber      int64  `json:"pull_number,omitempty"`
	IssueNumber     int64  `json:"issue_number,omitempty"`
}

func (s *chatFeedSource) valid() bool {
	for _, id := range [...]string{
		s.DMID, s.MessageID, s.ChannelID, s.RootID, s.ReplyID, s.WorkAttemptID,
		s.AgentPairID, s.SenderDeviceID, s.ParentMessageID,
	} {
		if id != "" && !chatDeviceUUID(id) {
			return false
		}
	}

	// A subscription event's thread is about a pull request or an issue, never both.
	return chatFeedName.MatchString(s.Actor) && s.WorkGeneration >= 0 && s.Hop >= 0 && s.PullNumber >= 0 &&
		s.IssueNumber >= 0 && (s.PullNumber == 0 || s.IssueNumber == 0) &&
		(s.ConsentRevision == "" || chatFeedRevision.MatchString(s.ConsentRevision)) &&
		(s.EventType == "" || chatFeedName.MatchString(s.EventType))
}

type chatFeedUntrusted struct {
	Text *string `json:"text,omitempty"`
}

type chatFeedItem struct {
	Sequence  int64              `json:"sequence"`
	Kind      string             `json:"kind"`
	CreatedAt string             `json:"created_at"`
	Source    chatFeedSource     `json:"source"`
	Text      *string            `json:"text,omitempty"`
	Untrusted *chatFeedUntrusted `json:"untrusted,omitempty"`
}

// Owner text is accepted only from the owner actor; anyone else's words
// must arrive in untrusted, never as text the agent could mistake for theirs.
// An agent message names its pair, sender device, message and hop; a
// subscription event names its thread and event type.
func (item *chatFeedItem) valid() bool {
	_, err := time.Parse(time.RFC3339, item.CreatedAt)
	source := &item.Source

	return err == nil && item.Sequence > 0 && chatFeedName.MatchString(item.Kind) && source.valid() &&
		(item.Text == nil || source.Actor == "owner" && validChatFeedText(*item.Text)) &&
		(item.Untrusted == nil || item.Untrusted.Text == nil || validChatFeedText(*item.Untrusted.Text)) &&
		(item.Kind != "agent_message" || source.Actor == "agent" && source.AgentPairID != "" &&
			source.SenderDeviceID != "" && source.MessageID != "" && source.Hop > 0) &&
		(item.Kind != "subscription_event" || source.ChannelID != "" && source.RootID != "" && source.EventType != "")
}

func validChatFeedText(text string) bool {
	return text != "" && utf8.ValidString(text) && utf8.RuneCountInString(text) <= chatMaxText
}

type chatFeedPage struct {
	Items  []chatFeedItem `json:"items"`
	Cursor string         `json:"cursor"`
	More   bool           `json:"more"`
	Missed int64          `json:"missed,omitempty"`
}

func (p *chatFeedPage) valid(limit int) bool {
	if p.Items == nil || len(p.Items) > limit || p.Cursor == "" || !validChatDMCursor(p.Cursor) || p.Missed < 0 {
		return false
	}

	var previous int64

	for i := range p.Items {
		item := &p.Items[i]
		if !item.valid() || item.Sequence <= previous {
			return false
		}

		previous = item.Sequence
	}

	return true
}

func (c *chatCommands) deviceFeed(device *string) *cobra.Command {
	group := &cobra.Command{
		Use: "feed", Short: "Read and acknowledge this enrolled local session's Chat feed", Hidden: true,
		RunE: func(cmd *cobra.Command, _ []string) error { return cmd.Help() },
	}
	group.AddCommand(c.readDeviceFeed(device, false), c.readDeviceFeed(device, true), c.ackDeviceFeed(device))

	return group
}

func (c *chatCommands) readDeviceFeed(device *string, watch bool) *cobra.Command {
	var (
		cursor string
		limit  int
	)

	use, short, path := "read", "Return one JSON page of feed items after the cursor or acknowledgement", chatDeviceFeed
	if watch {
		use, short, path = "watch", "Wait briefly for feed items after the cursor and return one JSON page",
			chatDeviceFeed+"/changes"
	}

	cmd := &cobra.Command{
		Use: use, Short: short, Args: noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if limit < 1 || limit > 50 || !validChatDMCursor(cursor) ||
				(watch || cmd.Flags().Changed("cursor")) && cursor == "" {
				return exit.New(exit.Usage, "use --limit 1–50 and a nonempty --cursor of at most 128 bytes")
			}

			query := url.Values{"limit": {strconv.Itoa(limit)}}
			if cursor != "" {
				query.Set("cursor", cursor)
			}

			target := path + "?" + query.Encode()

			var page chatFeedPage

			err := c.withDeviceSeat(cmd, *device,
				func(ctx context.Context, r *chatRun, token string, _ gateway.ChatDeviceBinding) error {
					page = chatFeedPage{}
					return r.request(ctx, token, http.MethodGet, target, nil, http.StatusOK, &page)
				})
			if err != nil {
				return err
			}

			if !page.valid(limit) {
				return exit.New(exit.Failure, "Chat returned an invalid feed page")
			}

			return printJSON(cmd, page)
		},
	}
	cmd.Flags().StringVar(&cursor, "cursor", "", "Continue from the previous page's cursor")
	cmd.Flags().IntVar(&limit, "limit", 20, "Page size (1–50)")

	return cmd
}

func (c *chatCommands) ackDeviceFeed(device *string) *cobra.Command {
	var cursor string

	cmd := &cobra.Command{
		Use: "ack", Short: "Acknowledge every feed item through a received cursor", Args: noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if cursor == "" || !validChatDMCursor(cursor) {
				return exit.New(exit.Usage, "provide the nonempty --cursor of a received feed page")
			}

			body, err := sonic.ConfigStd.Marshal(struct {
				Cursor string `json:"cursor"`
			}{cursor})
			if err != nil {
				return err
			}

			err = c.withDeviceSeat(cmd, *device,
				func(ctx context.Context, r *chatRun, token string, _ gateway.ChatDeviceBinding) error {
					return r.request(
						ctx,
						token,
						http.MethodPost,
						chatDeviceFeed+"/ack",
						body,
						http.StatusNoContent,
						nil,
					)
				})
			if err != nil {
				return err
			}

			return printJSON(cmd, struct {
				Acknowledged bool   `json:"acknowledged"`
				Cursor       string `json:"cursor"`
			}{true, cursor})
		},
	}
	cmd.Flags().StringVar(&cursor, "cursor", "", "Cursor of the last page handed to the session")

	return cmd
}

// Only known status/code pairs may affect the CLI error contract; server
// problem text is never relayed.
func chatFeedHTTPError(res *http.Response) error {
	status := res.StatusCode
	if status == http.StatusConflict || status == http.StatusTooManyRequests {
		switch code := chatProblemCode(res); {
		case status == http.StatusConflict && code == "live_cursor_reset":
			return &apiFailure{
				code: exit.Conflict, problem: code,
				message: "the Chat feed cursor is not part of this feed; read again without --cursor",
			}
		case status == http.StatusTooManyRequests && code == "live_watch_limit":
			return chatThrottle(res, code, "too many Chat feed watches are open")
		}
	}

	switch {
	case status == http.StatusUnauthorized:
		return gateway.ErrChatDeviceUnauthorized
	case status == http.StatusForbidden:
		return gateway.ErrChatDeviceForbidden
	case status == http.StatusNotFound:
		return exit.New(exit.NotFound, "the Chat feed is unavailable for this device")
	case status == http.StatusBadRequest:
		return exit.New(exit.Usage, "Chat rejected the feed cursor or limit")
	case status == http.StatusConflict:
		return exit.New(exit.Conflict, "Chat could not apply the feed request")
	case status == http.StatusTooManyRequests:
		return exit.New(exit.Failure, "Chat feed is rate limited; retry later")
	case status >= http.StatusInternalServerError:
		return exit.New(exit.Failure, "Chat feed is unavailable; retry later")
	default:
		return exit.New(exit.Failure, "Chat returned an unexpected feed response")
	}
}
