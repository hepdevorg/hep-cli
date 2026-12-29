package cli

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/hepdevorg/hep-cli/internal/exit"
	client "github.com/hepdevorg/hep-cli/pkg/todo"
)

// todoRefusal is hep's own text for a refusal: why, and what to do next.
type todoRefusal struct{ why, next string }

// todoRefusals are the refusals hep knows, by code or by code and reason.
var todoRefusals = map[string]todoRefusal{
	"authentication_required": {"there is no usable sign-in", "run `hep login` for this environment"},
	"access_denied":           {"you have no access here", "stop, and ask a workspace owner or admin"},
	"read_only":               {"you may only read here", "ask a workspace owner or admin for access"},
	"grant_required":          {"a grant is missing", "ask a workspace owner or admin for it"},
	"role_required":           {"only an owner or admin may do this", "ask a workspace owner or admin"},
	"product_inactive": {
		"hepos Todo is off for this workspace",
		"ask an owner or admin to turn it on, or work in another workspace",
	},
	"projection_pending":   {"the workspace is still being set up", "try again in a minute"},
	"accounts_unavailable": {"it is unavailable right now", "try again shortly"},
	"service_unavailable": {
		"it is unavailable right now",
		"try again shortly; before you repeat a `create` or an `ask`, `search` for it, as it may have been saved",
	},
	"internal_error":  {"hepos Todo failed", "try once more later, and report it if it repeats"},
	"request_invalid": {"hepos Todo does not take this request", "update hep and try again"},
	"not_found": {
		"nothing here has this ID, or not in this workspace",
		"check the ID and the workspace",
	},

	"invalid": {"the request breaks a rule", "fix it and run the command again"},
	"invalid_coverage": {
		"a task covers only criteria its parent plan has now, and one outside a plan covers none",
		"read them with `show PLAN`",
	},
	"covered_criteria": {
		"the change drops a criterion an open task covers",
		"move the task's coverage first with `update --covers`",
	},
	"plan_approved": {
		"a person approved this plan, or its approval is waiting",
		"change its body or acceptance with `update --regate FILE` to ask for a new approval",
	},
	"missing_evidence": {
		"the plan is done only with one proof for every current criterion, each exactly once",
		"complete it with `--evidence FILE`",
	},
	"missing_evidence/reference": {
		"the task has no reference and its board requires one to be done",
		"run the command again with `--pr URL`, its pull request, or `refs` in a new item's JSON",
	},
	"cycle":                  {"an item would wait on itself", "leave out or reverse one of the links"},
	"graph_too_large":        {"the change touches items linked to too many others", "make a smaller change"},
	"too_large":              {"the request is too large", "send fewer items or shorter text"},
	"unsupported_media_type": {"hepos Todo does not take this kind of file", "send a type it documents"},

	"not_ready": {
		"the item cannot be claimed now",
		"see why with `show ID --full`, and take other work with `claim --next`",
	},
	"not_ready/closed":  {"the item is closed", "take other work with `claim --next`"},
	"not_ready/claimed": {"another claim holds the item", "take other work with `claim --next`"},
	"not_ready/held_by_plan": {
		"no person has approved the plan that holds it", "take other work with `claim --next` until one does",
	},
	"not_ready/blocked":       {"the item is blocked", "take other work with `claim --next`"},
	"not_ready/open_children": {"the item has open work under it", "finish or cancel that first"},
	"not_ready/deferred":      {"the item is deferred", "take other work with `claim --next`"},
	"lease_lost": {
		"you do not hold the item's lease",
		"stop writing to it, and read it with `show ID --full`",
	},
	"lease_lost/expired": {
		"your lease expired", "read the item, and `claim ID` again only if it is ready",
	},
	"lease_lost/taken":    {"another claim took the item", "stop, and do not write to it"},
	"lease_lost/not_held": {"this lease was never yours, or you gave it back", "check `--lease`, or `claim ID` first"},
	"revision_conflict": {
		"the item changed since you read it",
		"read it again and pass its revision with `--if-rev`, or as `approves.revision` in an `ask`",
	},

	"stale_decision": {"the question changed", "read the decision again with `show ID --full`"},
	"stale_answer":   {"the answer changed", "read the decision again with `show ID --full`"},
	"waiting":        {"the decision waits on something else", "wait for that first with `wait`"},
	"answered":       {"the decision is already answered", "read the answer with `show ID --full` and follow it"},
	"not_answerer":   {"you may not answer this decision", "ask one of the people `show ID --full` names"},
	"not_asker":      {"only who asked may change this question", "ask one of your own with `ask FILE`"},
	"console_only":   {"only a person in the console may do this", "ask a person to do it there"},

	"person_oauth_required": {"a key cannot do this", "sign in as a person with `hep login`"},
	"person_required":       {"a key cannot do this", "ask a person to do it"},
	"product_only":          {"the item belongs to another product", "change it there"},
	"foreign_product":       {"the item belongs to another product", "change it there"},
	"product_not_allowed":   {"this credential is not for this command", "sign in with `hep login`"},
	"suite_token_refused":   {"this credential is not for this command", "sign in with `hep login`"},
	"rate_limited":          {"too many requests at once", "wait a little and try again"},
}

var (
	todoItemID    = regexp.MustCompile(`^[A-Z][A-Z0-9]{1,9}-[0-9]{1,18}$`)
	todoCriterion = regexp.MustCompile(`^AC-[0-9]{1,3}$`)
	todoFieldPath = regexp.MustCompile(`^[a-z_]{1,40}(\[[0-9]{0,6}\])?(\.[a-z_]{1,40}(\[[0-9]{0,6}\])?){0,6}$`)
)

// todoFactsLimit and todoRuleLimit bound what one refusal prints of the server's.
const (
	todoFactsLimit = 20
	todoRuleLimit  = 200
)

// todoError maps a Todo answer to an exit code, hep's own text and the facts a
// retry needs. It never echoes the server's detail, next step or an unknown
// code: they could hold a credential or item text. Of the server's text only a
// violation's rule is printed, which hept keeps free of what the caller sent.
// A key's refusals name what to do in Accounts (accounts ADR 0015).
func todoError(err error, auth todoAuth) error {
	var problem *client.Error

	if !errors.As(err, &problem) {
		if errors.Is(err, context.Canceled) {
			return context.Canceled
		}

		if failure, own := errors.AsType[*apiFailure](err); own {
			return failure
		}

		return exit.New(exit.Failure, "Todo request failed")
	}

	failure := &apiFailure{code: problemExit(problem.Status), problem: problem.Code}
	if problem.Status == http.StatusPreconditionFailed {
		failure.code = exit.Conflict
	}

	refusedKey := auth.key && problem.Status == http.StatusUnauthorized

	known, ok := todoRefusals[problem.Code]
	if refusedKey {
		known, ok = todoRefusal{"the key is unknown, expired or revoked", "create one in " + auth.keys}, true
		problem.Code = "authentication_required"
		failure.problem = problem.Code
	}

	if !ok || strings.Contains(problem.Code, "/") {
		if problem.Status == http.StatusServiceUnavailable {
			return exit.New(exit.Failure, "Todo is unavailable right now (HTTP 503); try again shortly")
		}

		return exit.New(failure.code, fmt.Sprintf("Todo request failed (HTTP %d)", problem.Status))
	}

	switch problem.Code {
	case "product_inactive", "projection_pending":
		failure.code = exit.Blocked
	case "grant_required":
		grant := auth.transport.requiredGrant()

		switch {
		case auth.key && grant == "":
			known = todoRefusal{"the key lacks a grant this command needs", "check its grants in " + auth.keys}
		case auth.key:
			known = todoRefusal{"the key lacks the " + grant + " grant", "create a key with it in " + auth.keys}
		case grant != "":
			known.why = "the " + grant + " grant is missing"
		}
	case "missing_evidence":
		// Only the server's sentence tells a task's reference from a plan's proofs.
		if strings.Contains(problem.Detail, "is done only with a reference") {
			known = todoRefusals["missing_evidence/reference"]
		}
	}

	if why, reasoned := todoRefusals[problem.Code+"/"+problem.Reason]; reasoned {
		known, failure.facts.Reason = why, problem.Reason
	}

	failure.message = "Todo: " + problem.Code + ": " + known.why + todoFacts(problem, failure) + "; " + known.next
	failure.next = known.next

	return failure
}

// todoFacts adds to failure the problem's facts hep knows the shape of, and
// answers them as text.
func todoFacts(problem *client.Error, failure *apiFailure) string {
	var text strings.Builder

	if items := onlyShaped(problem.Items, todoItemID); len(items) != 0 {
		failure.facts.Items = items
		text.WriteString(" (" + strings.Join(items, ", ") + ")")
	}

	if problem.Until != nil {
		failure.facts.Until = problem.Until
		text.WriteString(" until " + problem.Until.Format(time.RFC3339))
	}

	for i, violation := range problem.Violations {
		if i == todoFactsLimit || !todoFieldPath.MatchString(violation.Path) || len(violation.Message) > todoRuleLimit {
			break
		}

		field := problemField{Path: violation.Path, Message: terminalText(violation.Message)}
		failure.fields = append(failure.fields, field)
		text.WriteString(": " + field.Path + ": " + field.Message)
	}

	if problem.CurrentRev > 0 {
		failure.facts.CurrentRev = problem.CurrentRev
		fmt.Fprintf(&text, " and is at revision %d", problem.CurrentRev)
	}

	if missing := onlyShaped(problem.MissingCriteria, todoCriterion); len(missing) != 0 {
		failure.facts.MissingCriteria = missing
		text.WriteString("; without proof: " + strings.Join(missing, ", "))
	}

	return text.String()
}

// onlyShaped answers values, or nothing when one has another shape or they are
// too many to print.
func onlyShaped(values []string, shape *regexp.Regexp) []string {
	if len(values) > todoFactsLimit {
		return nil
	}

	for _, value := range values {
		if !shape.MatchString(value) {
			return nil
		}
	}

	return values
}
