package cli

import (
	"net/url"
	"strconv"
	"strings"

	client "github.com/hepdevorg/hep-cli/pkg/todo"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

// todoPriorityNames are the names of priorities 0 to 4; 0 is first in the queue.
var todoPriorityNames = [...]string{"Urgent", "High", "Medium", "Low", "Backlog"}

// parseTodoPriority reads a priority as 0 to 4 or a name, case-insensitively.
// The error never echoes the input.
func parseTodoPriority(value string) (int, error) {
	if number, err := strconv.Atoi(value); err == nil && number >= 0 && number < len(todoPriorityNames) {
		return number, nil
	}

	for number, name := range todoPriorityNames {
		if strings.EqualFold(value, name) {
			return number, nil
		}
	}

	return 0, exit.New(exit.Usage, "--priority must be 0 to 4 or Urgent, High, Medium, Low or Backlog")
}

func todoPriorityName(priority int) string {
	if priority < 0 || priority >= len(todoPriorityNames) {
		return strconv.Itoa(priority)
	}

	return todoPriorityNames[priority]
}

// todoPullRequests turns --pr values into references with no title. The server
// checks the limits again; this refuses an obviously wrong URL before any
// request, without echoing it.
func todoPullRequests(flag string, urls []string) ([]client.NewRef, error) {
	refs := make([]client.NewRef, 0, len(urls))

	for _, raw := range urls {
		if err := todoCheckHTTPS(flag, raw); err != nil {
			return nil, err
		}

		refs = append(refs, client.NewRef{URL: raw})
	}

	return refs, nil
}

func todoCheckHTTPS(flag, raw string) error {
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Scheme != "https" || parsed.Host == "" || len(raw) > 2048 {
		return exit.New(exit.Usage, flag+" must be an https URL of at most 2,048 bytes")
	}

	return nil
}
