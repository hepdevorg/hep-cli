package cli

import (
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/hepdevorg/hep-cli/internal/exit"
	"github.com/hepdevorg/hep-cli/internal/registry"
)

// apiFailure is a product API's refusal of a command:
// exit code, the API's stable problem code, the message, the command that
// comes next, the input fields refused and what else a retry needs, if any.
type apiFailure struct {
	code              exit.Code
	problem           string
	message           string
	next              string
	retryAfterSeconds int
	fields            []problemField
	facts             problemFacts
}

// problemFacts say why a product refused a command: its reason, the items it
// is about, when it ends, the current revision and the criteria without proof.
type problemFacts struct {
	Reason          string     `json:"reason,omitempty"`
	Items           []string   `json:"items,omitempty"`
	Until           *time.Time `json:"until,omitempty"`
	CurrentRev      int64      `json:"current_rev,omitempty"`
	MissingCriteria []string   `json:"missing_criteria,omitempty"`
}

func (f *apiFailure) Error() string { return f.message }

func (f *apiFailure) Unwrap() error { return &exit.Error{Code: f.code, Err: errors.New(f.message)} }

// problemField is one refused input field: its path and why.
type problemField struct {
	Path    string `json:"path"`
	Message string `json:"message"`
}

// jsonError is a --json error document's error object, its members always
// in this order; product problem, next command, retry delay, refused fields,
// a Registry version's state and reasons, and facts are optional.
type jsonError struct {
	Code              string            `json:"code"`
	Message           string            `json:"message"`
	Problem           string            `json:"problem,omitempty"`
	Next              string            `json:"next,omitempty"`
	RetryAfterSeconds int               `json:"retry_after_seconds,omitempty"`
	Fields            []problemField    `json:"fields,omitempty"`
	State             string            `json:"state,omitempty"`
	Reasons           []registry.Reason `json:"reasons,omitempty"`
	problemFacts
}

// problemExit is the exit code of an API answer status whose problem code
// hep has no message for.
func problemExit(status int) exit.Code {
	switch status {
	case http.StatusBadRequest, http.StatusRequestEntityTooLarge, http.StatusUnprocessableEntity:
		return exit.Usage
	case http.StatusUnauthorized, http.StatusForbidden:
		return exit.Auth
	case http.StatusNotFound:
		return exit.NotFound
	case http.StatusConflict:
		return exit.Conflict
	default:
		return exit.Failure
	}
}

// terminalText makes server text safe for a terminal: control and other
// non-graphic characters are escaped, quotes and spaces kept.
func terminalText(value string) string {
	var b strings.Builder

	for _, c := range value {
		if c == ' ' || unicode.IsGraphic(c) {
			b.WriteRune(c)

			continue
		}

		quoted := strconv.QuoteRune(c)
		b.WriteString(quoted[1 : len(quoted)-1])
	}

	return b.String()
}
