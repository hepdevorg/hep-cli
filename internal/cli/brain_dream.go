package cli

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"unicode/utf8"

	"github.com/bytedance/sonic"
	"github.com/spf13/cobra"

	brainclient "github.com/hepdevorg/hep-cli/pkg/brain"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

type brainDreamRead struct {
	Scope  string `json:"scope"`
	Before string `json:"before,omitempty"`
	Limit  *int   `json:"limit,omitempty"`
}

func (c *brainCommands) dream(name, short string) *cobra.Command {
	var (
		input brainDreamRead
		stdin bool
		limit int
	)

	cmd := &cobra.Command{
		Use: name, Short: short, Args: noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			flags := cmd.Flags()
			read := flags.Changed("scope") || flags.Changed("before") || flags.Changed("limit")

			if stdin == read {
				return exit.New(exit.Usage, "provide --stdin for JSON, or use --scope for a read")
			}

			if stdin {
				body, err := c.memoryInput(stdin)
				if err != nil {
					return err
				}

				return c.runDream(cmd, body)
			}

			query := input

			if flags.Changed("limit") {
				query.Limit = &limit
			}

			body, err := sonic.Marshal(query)
			if err != nil {
				return err
			}

			return c.runDream(cmd, body)
		},
	}
	flags := cmd.Flags()
	flags.BoolVar(&stdin, "stdin", false, "Read a single JSON request from stdin")

	if name == "dream-policy" || name == "dream-history" {
		flags.StringVar(&input.Scope, "scope", "", "Read a company or project scope, such as /projects/accounts")
	}

	switch name {
	case "dream-policy":
		cmd.Long = short + ". Read with --scope. To change policy, pipe JSON with scope and expected_version " +
			"(0 for a new policy) using --stdin. Use a live sign-in."
	case "dream-history":
		flags.StringVar(&input.Before, "before", "", "Continue from the previous page's next run UUID")
		flags.IntVar(&limit, "limit", 0, "Maximum runs to return (1–50)")
	case "dream-review":
		cmd.Long = short + ". As owner, pipe scope, run_id, zero-based suggestion, verdict, optional rehearsed " +
			"and an optional reason (at most 500 characters) as JSON using --stdin. " + dreamReasonReaders
	case "dream-review-reason":
		cmd.Long = short + ". As the owner who gave the verdict, pipe scope, run_id, zero-based suggestion " +
			"and reason (at most 500 characters; empty clears it) as JSON using --stdin. The verdict stays. " +
			dreamReasonReaders
	}

	return cmd
}

func validDreamScope(scope string) bool {
	return scope == "/company" || (strings.HasPrefix(scope, "/projects/") && brainclient.ValidScope(scope))
}

func validateDreamRequest(name string, body []byte) error {
	switch name {
	case "dream-policy":
		var request struct {
			Scope           string   `json:"scope"`
			ExpectedVersion *int64   `json:"expected_version"`
			Enabled         *bool    `json:"enabled"`
			Paused          *bool    `json:"paused"`
			Model           *string  `json:"model"`
			Roots           []string `json:"roots"`
			Actions         []string `json:"actions"`
			Schedule        *struct {
				Frequency string `json:"frequency"`
				Zone      string `json:"zone"`
				Time      string `json:"time"`
				Weekday   int    `json:"weekday"`
				Day       int    `json:"day"`
			} `json:"schedule"`
			Limits *struct {
				BudgetMicros int64 `json:"budget_micros"`
				Pages        int   `json:"pages"`
				Depth        int   `json:"depth"`
				Bytes        int   `json:"bytes"`
				Seconds      int   `json:"seconds"`
				Calls        int   `json:"calls"`
				Changes      int   `json:"changes"`
			} `json:"limits"`
		}
		if brainStrictJSON.Unmarshal(body, &request) != nil || !validDreamScope(request.Scope) {
			return exit.New(exit.Usage, "provide a dream policy for /company or a project scope")
		}

		write := request.Enabled != nil || request.Paused != nil || request.Model != nil || request.Roots != nil ||
			request.Actions != nil || request.Schedule != nil || request.Limits != nil
		if write != (request.ExpectedVersion != nil) ||
			(request.ExpectedVersion != nil && *request.ExpectedVersion < 0) {
			return exit.New(exit.Usage, "set expected_version only for a policy change; use 0 for a new policy")
		}

		for _, root := range request.Roots {
			link, err := url.Parse(root)
			if err != nil || link.Scheme != "https" || link.Hostname() == "" || link.User != nil {
				return exit.New(exit.Usage, "provide HTTPS documentation roots without credentials")
			}
		}
	case "dream-history":
		var query brainDreamRead
		if brainStrictJSON.Unmarshal(body, &query) != nil || !validDreamScope(query.Scope) ||
			(query.Before != "" && !brainclient.ValidID(query.Before)) ||
			(query.Limit != nil && (*query.Limit < 1 || *query.Limit > 50)) {
			return exit.New(exit.Usage, "provide a company or project scope, optional before UUID and limit of 1–50")
		}
	case "dream-run":
		var request struct {
			Scope       string `json:"scope"`
			OperationID string `json:"operation_id"`
		}
		if brainStrictJSON.Unmarshal(body, &request) != nil || !validDreamScope(request.Scope) ||
			!brainclient.ValidID(request.OperationID) {
			return exit.New(exit.Usage, "provide a company or project scope and an operation_id UUID")
		}
	case "dream-review-reason":
		var request struct {
			Scope      string  `json:"scope"`
			RunID      string  `json:"run_id"`
			Suggestion *int    `json:"suggestion"`
			Reason     *string `json:"reason"`
		}
		if brainStrictJSON.Unmarshal(body, &request) != nil || !validDreamScope(request.Scope) ||
			!brainclient.ValidID(request.RunID) || request.Suggestion == nil || *request.Suggestion < 0 ||
			request.Reason == nil {
			return exit.New(exit.Usage, "provide scope, run_id UUID, a zero-based suggestion number and the reason "+
				"(empty clears it); the verdict stays as given")
		}

		return validDreamReason(*request.Reason)
	case "dream-review":
		var request struct {
			Scope      string `json:"scope"`
			RunID      string `json:"run_id"`
			Suggestion *int   `json:"suggestion"`
			Verdict    string `json:"verdict"`
			Rehearsed  bool   `json:"rehearsed"`
			Reason     string `json:"reason"`
		}
		if brainStrictJSON.Unmarshal(body, &request) != nil || !validDreamScope(request.Scope) ||
			!brainclient.ValidID(request.RunID) || request.Suggestion == nil || *request.Suggestion < 0 {
			return exit.New(exit.Usage, "provide scope, run_id UUID and a zero-based suggestion number")
		}

		if err := validDreamReason(request.Reason); err != nil {
			return err
		}

		switch request.Verdict {
		case "appropriate", "inappropriate", "unsafe":
		default:
			return exit.New(exit.Usage, "set verdict to appropriate, inappropriate or unsafe")
		}
	}

	return nil
}

// dreamReasonReaders says who reads a reason for a verdict: Brain shows it
// to everybody who can read the suggestion, and refuses only credentials
// and embedded instructions in it.
const dreamReasonReaders = "Everybody who can read the suggestion sees the reason, which may be the whole " +
	"company: leave out people's names and other personal details."

// dreamReasonRunes is the most characters a reason for a verdict on a
// dream suggestion has, as Brain counts them: code points, once trimmed.
const dreamReasonRunes = 500

func validDreamReason(reason string) error {
	if utf8.RuneCountInString(strings.TrimSpace(reason)) > dreamReasonRunes {
		return exit.New(exit.Usage, "keep the reason to at most 500 characters, and nothing was saved")
	}

	return nil
}

// dreamReviewRefusal says why Brain refused a verdict or its reason where
// Brain's answer alone doesn't: a Brain that doesn't take reasons yet
// refuses a verdict with one as JSON it doesn't take, and has no route for
// a reason on its own. It is nil for any other refusal.
func dreamReviewRefusal(name string, problem *brainclient.Problem, sent []byte) error {
	if problem.Code == "pilot_stopped" && strings.HasPrefix(name, "dream-review") {
		return exit.New(exit.Blocked, "hepos Brain is stopped, and nothing was saved; try again once it runs again")
	}

	switch name {
	case "dream-review":
		var request struct {
			Reason *string `json:"reason"`
		}

		// hep checked the request before sending it.
		withReason := sonic.Unmarshal(sent, &request) == nil && request.Reason != nil

		switch {
		// hep checked every other field, so only the reason is new to it.
		case withReason && problem.Status == http.StatusBadRequest && problem.Code == "invalid_request":
			return exit.New(exit.Usage, "this Brain doesn't take a reason for a verdict yet, and nothing was saved, "+
				"not even the verdict; give the verdict without reason, and add the reason with `hep brain "+
				"dream-review-reason --stdin` once Brain takes it")
		case withReason && problem.Code == "dream_conflict":
			return exit.New(exit.Conflict, "Brain dream state changed, and nothing was saved; if the suggestion "+
				"already has your verdict, add the reason with `hep brain dream-review-reason --stdin`, or else "+
				"inspect the current policy and run history")
		}
	case "dream-review-reason":
		switch {
		case problem.Status == http.StatusNotFound || problem.Status == http.StatusMethodNotAllowed:
			// Brain answers an unknown route with not_found too, so a 404 can't
			// tell a scope you can't read from a Brain without the route.
			return exit.New(exit.NotFound, "Brain has no such scope you can read, or this Brain can't take a "+
				"reason for a verdict yet, and nothing was saved")
		case problem.Code == "not_your_review":
			return exit.New(exit.Auth, "only the owner who gave the verdict can change its reason, and nothing "+
				"was saved")
		case problem.Code == "dream_not_reviewed":
			return exit.New(exit.Conflict, "nobody has given a verdict on that suggestion, or it can't be read any "+
				"more, and nothing was saved; give the verdict with its reason using `hep brain dream-review "+
				"--stdin`")
		}
	}

	return nil
}

func (c *brainCommands) runDream(cmd *cobra.Command, body []byte) error {
	name := cmd.Name()
	if err := validateDreamRequest(name, body); err != nil {
		return err
	}

	run, err := c.run(cmd)
	if err != nil {
		return err
	}

	if name != "dream-history" && run.key != "" {
		return exit.New(exit.Auth, "dream management needs a live sign-in without a scoped key")
	}

	data, err := run.postMemory(cmd, name, body)
	if err != nil {
		return err
	}

	// History includes nullable charges and per-action review results. Keep
	// the authorized JSON intact, including a false queued or enabled flag.
	var result struct {
		Queued  *bool           `json:"queued"`
		Runs    json.RawMessage `json:"runs"`
		Review  json.RawMessage `json:"review"`
		Scope   string          `json:"scope"`
		Version *int64          `json:"version"`
	}
	if sonic.Unmarshal(data, &result) != nil {
		return brainclient.ErrResponse
	}

	switch name {
	case "dream-run":
		if result.Queued == nil {
			return brainclient.ErrResponse
		}
	case "dream-history":
		if len(result.Runs) == 0 || result.Runs[0] != '[' {
			return brainclient.ErrResponse
		}
	case "dream-review-reason":
		if len(result.Review) == 0 || result.Review[0] != '{' {
			return brainclient.ErrResponse
		}
	default:
		if !validDreamScope(result.Scope) || result.Version == nil || *result.Version < 0 {
			return brainclient.ErrResponse
		}
	}

	return printJSON(cmd, json.RawMessage(data))
}
