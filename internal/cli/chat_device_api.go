package cli

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/spf13/cobra"

	"github.com/hepdevorg/hep-cli/internal/exit"
	"github.com/hepdevorg/hep-cli/internal/gateway"
)

var errChatAmbiguous = exit.New(exit.Failure, "could not confirm the Chat response")

// chatDeviceProblems is every problem code a device operation may surface.
// Anything else falls back to its HTTP status, never to server text.
var chatDeviceProblems = map[string]struct {
	status   int
	code     exit.Code
	message  string
	throttle bool
}{
	"agent_message_intent_conflict": {
		http.StatusConflict, exit.Conflict, "the request ID already belongs to a different agent message", false,
	},
	"agent_message_parent_not_received": {
		http.StatusBadRequest, exit.Usage, "the parent is not a message this device received from the recipient", false,
	},
	"agent_pair_paused": {
		http.StatusConflict, exit.Conflict, "the owner paused messages between these agents", false,
	},
	"agent_pair_revoked": {
		http.StatusConflict, exit.Conflict, "the owner revoked messages between these agents", false,
	},
	"agent_pair_storage_limit": {
		http.StatusConflict, exit.Conflict, "messages between these agents reached their storage limit", false,
	},
	"agent_pair_rate_limit": {
		http.StatusTooManyRequests, exit.Failure, "messages between these agents are rate limited", true,
	},
	"post_intent_conflict": {
		http.StatusConflict, exit.Conflict, "the request ID already belongs to a different thread", false,
	},
	"agent_thread_rate_limit": {
		http.StatusTooManyRequests, exit.Failure, "this device or its owner reached the hourly new-thread limit", true,
	},
	"channel_archived": {http.StatusConflict, exit.Conflict, "the Chat channel is archived", false},
	"github_connection_required": {
		http.StatusConflict, exit.Conflict, "connect or reconnect GitHub in Chat", false,
	},
	"repository_write_required": {
		http.StatusForbidden, exit.Auth, "opening a thread needs push access to the repository", false,
	},
	"subscription_conflict": {
		http.StatusConflict, exit.Conflict,
		"this device already has a subscription to that target with other events; remove it first", false,
	},
	"subscription_limit": {
		http.StatusConflict,
		exit.Conflict,
		"this device has the most subscriptions Chat allows; remove one first",
		false,
	},
	"thread_work_conflict": {
		http.StatusConflict, exit.Conflict, "the claim fence is no longer current", false,
	},
	"pull_request_not_found": {
		http.StatusNotFound,
		exit.NotFound,
		"the claim owner's GitHub connection finds no such pull request in the thread's repository",
		false,
	},
	"pull_request_wrong_repository": {
		http.StatusConflict, exit.Conflict, "the pull request belongs to another repository than the thread's", false,
	},
	"pull_request_not_authored": {
		http.StatusConflict, exit.Conflict, "the claim owner's GitHub account did not open the pull request", false,
	},
	"pull_request_attached_elsewhere": {
		http.StatusConflict, exit.Conflict, "the pull request already belongs to another thread", false,
	},
	"thread_has_pull_request": {
		http.StatusConflict, exit.Conflict, "the thread already carries another pull request", false,
	},
}

func chatDeviceAPIError(res *http.Response, ambiguous bool) error {
	status := res.StatusCode
	if status == http.StatusBadRequest || status == http.StatusForbidden || status == http.StatusConflict ||
		status == http.StatusTooManyRequests || status == http.StatusNotFound {
		code := chatProblemCode(res)
		if known, ok := chatDeviceProblems[code]; ok && known.status == status {
			if known.throttle {
				return chatThrottle(res, code, known.message)
			}

			return &apiFailure{code: known.code, problem: code, message: known.message}
		}
	}

	switch {
	case status == http.StatusUnauthorized:
		return gateway.ErrChatDeviceUnauthorized
	case status == http.StatusForbidden:
		return gateway.ErrChatDeviceForbidden
	case status == http.StatusNotFound:
		return exit.New(exit.NotFound, "the Chat resource is unavailable for this device")
	case status == http.StatusBadRequest:
		return exit.New(exit.Usage, "Chat rejected the request; check the IDs and text")
	case status == http.StatusConflict:
		return exit.New(exit.Conflict, "Chat could not apply the request")
	case status == http.StatusTooManyRequests:
		return exit.New(exit.Failure, "Chat is rate limited; retry later")
	case status >= http.StatusInternalServerError && ambiguous:
		return errChatAmbiguous
	case status >= http.StatusInternalServerError:
		return exit.New(exit.Failure, "Chat is unavailable; retry later")
	default:
		return exit.New(exit.Failure, "Chat returned an unexpected response")
	}
}

// readDeviceText reads the exact text to send from stdin, never from flags
// or the process arguments other tools can observe.
func readDeviceText(cmd *cobra.Command, limit int) (string, bool, error) {
	data, err := io.ReadAll(io.LimitReader(cmd.InOrStdin(), int64(limit*utf8.UTFMax+1)))
	if err != nil {
		return "", false, exit.New(exit.Failure, "could not read the text from stdin")
	}

	text := string(data)

	return text, utf8.ValidString(text) && utf8.RuneCountInString(text) <= limit && strings.TrimSpace(text) != "", nil
}

// postDeviceIntent creates one idempotent record, or replays a claim. An
// ambiguous receipt is retried once with the same bearer, path, request ID
// and serialized body; the intent is never regenerated.
func postDeviceIntent[T any](
	ctx context.Context, r *chatRun, token, path string, body []byte, want int, confirm func(*T) bool,
	possiblySent *bool,
) (T, error) {
	for {
		var out T

		err := r.request(ctx, token, http.MethodPost, path, body, want, &out)
		if err == nil && !confirm(&out) {
			err = errChatAmbiguous
		}

		if errors.Is(err, errChatAmbiguous) && !*possiblySent && ctx.Err() == nil {
			*possiblySent = true
			continue
		}

		*possiblySent = *possiblySent || errors.Is(err, errChatAmbiguous) || ctx.Err() != nil

		return out, err
	}
}

// printDeviceReceipt reports a committed create, keeping the request ID
// recoverable even when stdout is already closed.
func printDeviceReceipt(cmd *cobra.Command, what, requestID string, receipt any) error {
	defer catchChatReceiptSIGPIPE()()

	if err := printJSON(cmd, receipt); err != nil {
		return &chatPostRetry{
			err:       exit.New(exit.Failure, what+" was committed, but the receipt could not be written to stdout"),
			requestID: requestID,
		}
	}

	return nil
}

func requestIDFlag(value string) (string, error) {
	id := strings.ToLower(value)
	if !chatDeviceUUID(id) {
		return "", exit.New(
			exit.Usage,
			"provide --request-id with a nonzero UUID; reuse it only for the exact same text",
		)
	}

	return id, nil
}
