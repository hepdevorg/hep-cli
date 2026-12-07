package cli

import (
	"errors"
	"net/http"
	"strconv"
	"strings"
	"unicode"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

// apiFailure is a product API's refusal of a command:
// exit code, the API's stable problem code, the message, the command that
// comes next and the input fields refused, if any.
type apiFailure struct {
	code              exit.Code
	problem           string
	message           string
	next              string
	retryAfterSeconds int
	fields            []problemField
}

func (f *apiFailure) Error() string { return f.message }

func (f *apiFailure) Unwrap() error { return &exit.Error{Code: f.code, Err: errors.New(f.message)} }

// problemField is one refused input field: its JSON pointer and why.
type problemField struct {
	Path    string `json:"path"`
	Message string `json:"message"`
}

// jsonError is a --json error document's error object, its members always
// in this order; product problem, next command, retry delay and refused
// fields are optional.
type jsonError struct {
	Code              string         `json:"code"`
	Message           string         `json:"message"`
	Problem           string         `json:"problem,omitempty"`
	Next              string         `json:"next,omitempty"`
	RetryAfterSeconds int            `json:"retry_after_seconds,omitempty"`
	Fields            []problemField `json:"fields,omitempty"`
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
