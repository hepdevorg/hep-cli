package cli_test

import (
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/bytedance/sonic"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

// todoDocumentedCodes are hept's stable refusal codes (its api/openapi.yaml, Problem) with a status each answers.
var todoDocumentedCodes = map[string]int{
	"authentication_required": http.StatusUnauthorized, "access_denied": http.StatusForbidden,
	"grant_required": http.StatusForbidden, "role_required": http.StatusForbidden,
	"product_inactive": http.StatusForbidden, "accounts_unavailable": http.StatusServiceUnavailable,
	"service_unavailable": http.StatusServiceUnavailable, "internal_error": http.StatusInternalServerError,
	"request_invalid": http.StatusBadRequest, "not_found": http.StatusNotFound,
	"invalid": http.StatusUnprocessableEntity, "invalid_coverage": http.StatusUnprocessableEntity,
	"covered_criteria": http.StatusUnprocessableEntity, "plan_approved": http.StatusConflict,
	"missing_evidence": http.StatusUnprocessableEntity, "cycle": http.StatusUnprocessableEntity,
	"graph_too_large": http.StatusUnprocessableEntity, "lease_lost": http.StatusConflict,
	"not_ready": http.StatusConflict, "revision_conflict": http.StatusConflict,
	"stale_decision": http.StatusConflict, "stale_answer": http.StatusConflict, "waiting": http.StatusConflict,
	"answered": http.StatusConflict, "not_answerer": http.StatusForbidden, "not_asker": http.StatusForbidden,
	"console_only": http.StatusForbidden, "person_oauth_required": http.StatusForbidden,
	"person_required": http.StatusForbidden, "product_only": http.StatusForbidden,
	"product_not_allowed": http.StatusForbidden, "suite_token_refused": http.StatusForbidden,
	"foreign_product": http.StatusForbidden, "rate_limited": http.StatusTooManyRequests,
	"too_large": http.StatusRequestEntityTooLarge, "unsupported_media_type": http.StatusUnsupportedMediaType,
}

type todoErrorDocument struct {
	Error struct {
		Code    string `json:"code"`
		Message string `json:"message"`
		Problem string `json:"problem"`
		Reason  string `json:"reason"`
		Next    string `json:"next"`
		Fields  []struct {
			Path    string `json:"path"`
			Message string `json:"message"`
		} `json:"fields"`
		Items           []string `json:"items"`
		Until           string   `json:"until"`
		CurrentRev      int64    `json:"current_rev"`
		MissingCriteria []string `json:"missing_criteria"`
	} `json:"error"`
}

// refuseTodo runs `hep todo claim` against a refusal and answers its text and its --json error.
func refuseTodo(t *testing.T, status int, problem string) (string, todoErrorDocument, int) {
	t.Helper()

	answer := func(_ *http.Request) (*http.Response, error) { return todoTestResponse(status, problem), nil }

	stdout, text, code := runTodo(t, "", answer, "todo", "claim")
	jsonOut, raw, jsonCode := runTodo(t, "", answer, "todo", "claim", "--json")

	var document todoErrorDocument
	if err := sonic.UnmarshalString(raw, &document); err != nil || stdout != "" || jsonOut != "" || code != jsonCode {
		t.Fatalf("%v: stdout=%q %q, stderr=%q, exit=%d and %d", err, stdout, jsonOut, raw, code, jsonCode)
	}

	return text, document, code
}

func TestTodoEveryKnownRefusalSaysWhatToDoNext(t *testing.T) {
	t.Parallel()

	for problem, status := range todoDocumentedCodes {
		t.Run(problem, func(t *testing.T) {
			t.Parallel()

			text, document, _ := refuseTodo(t, status, `{"code":"`+problem+`","detail":"private-marker",`+
				`"next_step":"private-marker"}`)
			if document.Error.Problem != problem || document.Error.Next == "" ||
				!strings.Contains(text, problem) || !strings.Contains(text, document.Error.Next) ||
				strings.Contains(text, "HTTP ") || strings.Contains(text+document.Error.Message, "private-marker") {
				t.Fatalf("text=%q, json=%+v", text, document.Error)
			}
		})
	}
}

func TestTodoRefusalShowsWhy(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name, problem string
		status        int
		want          []string
		check         func(d todoErrorDocument) bool
	}{
		{
			"blocked", `{"code":"not_ready","reason":"blocked","items":["TODO-2","TODO-3"]}`, http.StatusConflict,
			[]string{"not_ready", "TODO-2, TODO-3", "claim --next"},
			func(d todoErrorDocument) bool {
				return d.Error.Reason == "blocked" && slices.Equal(d.Error.Items, []string{"TODO-2", "TODO-3"})
			},
		},
		{
			"claimed", `{"code":"not_ready","reason":"claimed","until":"2026-12-22T15:00:00Z"}`, http.StatusConflict,
			[]string{"2026-12-22T15:00:00Z"},
			func(d todoErrorDocument) bool { return d.Error.Until == "2026-12-22T15:00:00Z" },
		},
		{
			"taken", `{"code":"lease_lost","reason":"taken"}`, http.StatusConflict,
			[]string{"another claim", "stop"},
			func(d todoErrorDocument) bool { return d.Error.Reason == "taken" },
		},
		{
			"field", `{"code":"invalid","violations":[{"path":"decisions[0].options[1].tradeoff",` +
				`"message":"every option has a tradeoff of 1 to 5000 bytes"}]}`, http.StatusUnprocessableEntity,
			[]string{"decisions[0].options[1].tradeoff: every option has a tradeoff of 1 to 5000 bytes"},
			func(d todoErrorDocument) bool {
				return len(d.Error.Fields) == 1 && d.Error.Fields[0].Path == "decisions[0].options[1].tradeoff"
			},
		},
		{
			"revision", `{"code":"revision_conflict","current_rev":8}`, http.StatusConflict,
			[]string{"revision 8", "--if-rev"},
			func(d todoErrorDocument) bool { return d.Error.CurrentRev == 8 },
		},
		{
			"evidence", `{"code":"missing_evidence","missing_criteria":["AC-2"]}`, http.StatusUnprocessableEntity,
			[]string{"AC-2", "--evidence FILE"},
			func(d todoErrorDocument) bool { return slices.Equal(d.Error.MissingCriteria, []string{"AC-2"}) },
		},
		{
			"perhaps saved", `{"code":"service_unavailable"}`, http.StatusServiceUnavailable,
			[]string{"`hep todo list WORDS --env qa`", "may have been saved"},
			func(d todoErrorDocument) bool { return strings.Contains(d.Error.Next, "hep todo list WORDS") },
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			text, document, _ := refuseTodo(t, test.status, test.problem)
			for _, want := range test.want {
				if !strings.Contains(text, want) {
					t.Errorf("%q lacks %q", text, want)
				}
			}

			if !test.check(document) {
				t.Errorf("json=%+v", document.Error)
			}
		})
	}
}

func TestTodoRefusalPrintsNothingItDoesNotKnow(t *testing.T) {
	t.Parallel()

	for name, problem := range map[string]string{
		"an unknown code":   `{"code":"private-marker","detail":"private-marker"}`,
		"an unknown reason": `{"code":"not_ready","reason":"private-marker"}`,
		"a malformed item":  `{"code":"not_ready","reason":"blocked","items":["TODO-2 private-marker"]}`,
		"a malformed path":  `{"code":"invalid","violations":[{"path":"title private-marker","message":"x"}]}`,
		"a criterion":       `{"code":"missing_evidence","missing_criteria":["private-marker"]}`,
		"a long rule": `{"code":"invalid","violations":[{"path":"title","message":"private-marker` +
			strings.Repeat("a", 200) + `"}]}`,
		"a table key":       `{"code":"not_ready/closed","detail":"private-marker"}`,
		"a terminal escape": `{"code":"invalid","violations":[{"path":"title","message":"a\u001b[2J"}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			text, document, code := refuseTodo(t, http.StatusConflict, problem)
			if strings.Contains(text, "private-marker") || strings.Contains(text, "\x1b") ||
				strings.Contains(document.Error.Message+document.Error.Reason, "private-marker") ||
				len(document.Error.Items)+len(document.Error.MissingCriteria) != 0 || code != int(exit.Conflict) {
				t.Fatalf("exit=%d, text=%q, json=%+v", code, text, document.Error)
			}
		})
	}
}
