package cli

import (
	"bytes"
	"io"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/spf13/cobra"

	brainclient "github.com/hepdevorg/hep-cli/pkg/brain"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

type brainSearch struct {
	ItemID       string   `json:"item_id,omitempty"`
	Draft        string   `json:"draft,omitempty"`
	Scopes       []string `json:"scopes,omitempty"`
	States       []string `json:"states,omitempty"`
	Enforcement  string   `json:"enforcement,omitempty"`
	Origin       string   `json:"origin,omitempty"`
	Author       string   `json:"author,omitempty"`
	Session      string   `json:"session,omitempty"`
	ChangedSince string   `json:"changed_since,omitempty"`
	History      bool     `json:"history,omitempty"`
	Limit        int      `json:"limit,omitempty"`
	Cursor       string   `json:"cursor,omitempty"`
}

func (s *brainSearch) flags(cmd *cobra.Command) {
	flags := cmd.Flags()
	flags.StringArrayVar(&s.Scopes, "scope", nil, "Limit to a vault scope root, such as /company (repeatable)")
	flags.StringSliceVar(&s.States, "state", nil,
		"Filter by accepted, provisional, contested, suspended, proposed, rejected, deprecated, "+
			"superseded, retired or overridden (repeatable)")
	flags.StringVar(&s.Enforcement, "enforcement", "", "Filter by mandatory, default or advisory")
	flags.StringVar(&s.Origin, "origin", "", "Filter by human, agent or import")
	flags.StringVar(&s.Author, "author", "", "Filter by author UUID")
	flags.StringVar(&s.Session, "session", "", "Filter by session")
	flags.StringVar(&s.ChangedSince, "changed-since", "", "Show changes since an RFC3339 instant")
	flags.BoolVar(&s.History, "history", false, "Include earlier revisions")
	flags.IntVar(&s.Limit, "limit", 12, "Maximum items per page (1–50)")
	flags.StringVar(&s.Cursor, "cursor", "", "Continue the same search from this cursor")
}

func (s *brainSearch) validate(cmd *cobra.Command) error {
	flags := cmd.Flags()

	if s.Limit < 1 || s.Limit > 50 {
		return exit.New(exit.Usage, "--limit must be between 1 and 50")
	}

	for _, scope := range s.Scopes {
		if !brainclient.ValidScope(scope) {
			return exit.New(exit.Usage, "--scope must name a Brain scope root, such as /company")
		}
	}

	if flags.Changed("state") && len(s.States) == 0 {
		return exit.New(exit.Usage, "provide a Brain state")
	}

	for _, state := range s.States {
		switch state {
		case "accepted", "provisional", "contested", "suspended", "proposed", "rejected", "deprecated",
			"superseded", "retired", "overridden":
		default:
			return exit.New(exit.Usage, "invalid Brain state; see --help for allowed states")
		}
	}

	if flags.Changed("origin") && s.Origin != "human" && s.Origin != "agent" && s.Origin != "import" {
		return exit.New(exit.Usage, "--origin must be human, agent or import")
	}

	if flags.Changed("enforcement") && s.Enforcement != "mandatory" && s.Enforcement != "default" &&
		s.Enforcement != "advisory" {
		return exit.New(exit.Usage, "--enforcement must be mandatory, default or advisory")
	}

	if flags.Changed("author") && !brainclient.ValidID(s.Author) {
		return exit.New(exit.Usage, "--author must be a user UUID")
	}

	if flags.Changed("session") && strings.TrimSpace(s.Session) == "" {
		return exit.New(exit.Usage, "provide a nonempty --session")
	}

	if flags.Changed("changed-since") {
		if _, err := time.Parse(time.RFC3339, s.ChangedSince); err != nil {
			return exit.New(exit.Usage, "--changed-since must be an RFC3339 instant")
		}
	}

	return nil
}

func (c *brainCommands) relatedSeed(s *brainSearch, args []string, stdin bool) error {
	if !stdin {
		if len(args) != 1 || !brainclient.ValidID(args[0]) {
			return exit.New(exit.Usage, "provide a Brain item UUID or pipe a draft using --stdin")
		}

		s.ItemID = args[0]

		return nil
	}

	if len(args) != 0 || (c.env.Terminal != nil && c.env.Terminal(c.env.Stdin)) {
		return exit.New(exit.Usage, "use --stdin with a pipe or file and no item UUID")
	}

	const maxDraft = 4096

	data, err := io.ReadAll(io.LimitReader(c.env.input(), maxDraft+1))
	if err != nil || len(data) > maxDraft || !utf8.Valid(data) || bytes.IndexByte(data, 0) >= 0 ||
		len(bytes.TrimSpace(data)) == 0 {
		return exit.New(exit.Usage, "provide a nonempty plain-text draft of at most 4096 UTF-8 bytes")
	}

	s.Draft = string(data)

	return nil
}
