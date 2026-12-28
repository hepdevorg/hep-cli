package cli

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"

	"github.com/bytedance/sonic"
	"github.com/spf13/cobra"

	brainclient "github.com/hepdevorg/hep-cli/pkg/brain"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

// brainWaitingItem is one shared entry or proposed change that waits for a
// person: what it is, why it isn't accepted yet, and where to decide. Counts
// Brain gives only in a console session (approvals, uses) aren't needed.
type brainWaitingItem struct {
	Type             string `json:"type"`
	ID               string `json:"id"`
	Title            string `json:"title"`
	Path             string `json:"path"`
	Kind             string `json:"kind"`
	Action           string `json:"action"`
	State            string `json:"state"`
	Objections       int    `json:"objections"`
	Evidence         int    `json:"evidence"`
	RejectedBefore   bool   `json:"rejected_before"`
	Why              string `json:"why"`
	ConsoleURL       string `json:"console_url"`
	ChangesRequested int    `json:"changes_requested"`
}

// brainWaitingWhy says, in people's words, why an entry still waits.
var brainWaitingWhy = map[string]string{
	"uses":              "agents haven't used it enough yet",
	"objection":         "it has an open objection",
	"older_version":     "it hasn't been compared with the entry now in force",
	"replaces_decided":  "it would replace an entry a person decided",
	"displaces_decided": "it would displace an entry a person decided",
	"names_waiting":     "it replaces or overrides an entry that isn't in force but could still come back",
	"disputed_decision": "a person decided it, and somebody disputes it",
	"approvals":         "it waits for approvals",
	"changes_requested": "a reviewer requested changes",
	"decided":           "a person already decided it",
	"rejected":          "a person rejected it before, and it came back",
	"no_evidence": "its current text has no evidence: uses alone won't accept it until somebody gives evidence " +
		"for it",
}

// brainNeverDecides is said with every list: hep only shows what waits.
// Owners and admins have the last word on all of it; maintainers also decide
// proposed changes (ADR 0005).
const brainNeverDecides = "hep never decides. People decide in the Brain console: a workspace owner or admin " +
	"for any of these, and maintainers for proposed changes."

func (c *brainCommands) waiting() *cobra.Command {
	var (
		action, kind string
		all          bool
	)

	cmd := &cobra.Command{
		Use:   "waiting [id]",
		Short: "List what waits for a person to decide, why, and where to decide it, or show one proposed change",
		Long: "List the shared entries and proposed changes that wait for a person, why each isn't accepted yet, " +
			"and the console link to decide it. --all adds every proposed change you can see, also those people " +
			"decided. With the ID of a proposed change, print it as JSON with its evidence and review history. " +
			"hep never decides: people decide in the Brain console, a workspace owner or admin for any of these " +
			"and maintainers for proposed changes.",
		Args: brainArgs(0, 1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) == 1 {
				if all || action != "" || kind != "" {
					return exit.New(
						exit.Usage,
						"an ID shows one proposed change; use it without --all, --action and --kind",
					)
				}

				return c.showProposal(cmd, args[0])
			}

			query := url.Values{"pending": {"1"}}

			switch action {
			case "":
			case "create", "update", "delete", "confirm":
				query.Set("action", action)
			default:
				return exit.New(exit.Usage, "use --action create, update, delete or confirm")
			}

			switch kind {
			case "":
			case "decision", "learning":
				query.Set("kind", kind)
			default:
				return exit.New(exit.Usage, "use --kind decision or learning")
			}

			run, err := c.run(cmd)
			if err != nil {
				return err
			}

			entries, err := brainPages(cmd.Context(), run, "/v1/waiting?"+query.Encode(), "items")
			unlisted := exit.CodeOf(err) == exit.NotFound

			switch {
			case unlisted && all:
				fmt.Fprintln(cmd.ErrOrStderr(), "hep: this Brain doesn't list what waits yet; these are only the "+
					"proposed changes")
			case unlisted:
				return exit.New(exit.NotFound, "this Brain doesn't list what waits yet; use the Brain console, or "+
					"`hep brain waiting --all` for the proposed changes")
			case err != nil:
				return err
			}

			var proposals []json.RawMessage
			if all {
				if proposals, err = run.proposalList(cmd.Context(), action, kind); err != nil {
					return err
				}
			}

			if jsonOutput(cmd) {
				lists := map[string][]json.RawMessage{}
				if !unlisted {
					lists["items"] = entries
				}

				if all {
					lists["proposals"] = proposals
				}

				return printJSON(cmd, lists)
			}

			items := make([]brainWaitingItem, len(entries))
			for i, entry := range entries {
				if items[i], err = readBrainWaiting(entry); err != nil {
					return err
				}
			}

			if !unlisted {
				if err = printBrainWaiting(cmd, items, action != "" || kind != ""); err != nil || len(proposals) == 0 {
					return err
				}

				fmt.Fprintln(cmd.OutOrStdout(), "\nEvery proposed change, decided or not:")
			}

			for _, proposal := range proposals {
				if err = printBrainProposal(cmd, proposal); err != nil {
					return err
				}
			}

			return nil
		},
	}
	cmd.Flags().BoolVar(&all, "all", false, "Also list every proposed change you can see, decided or not")
	cmd.Flags().StringVar(&action, "action", "", "Only create, update, delete or confirm")
	cmd.Flags().StringVar(&kind, "kind", "", "Only decisions or learnings")

	return cmd
}

func readBrainWaiting(data json.RawMessage) (brainWaitingItem, error) {
	var item brainWaitingItem
	if sonic.Unmarshal(data, &item) != nil || !brainclient.ValidID(item.ID) || !brainclient.ValidPath(item.Path) ||
		item.Objections < 0 || item.Evidence < 0 {
		return item, brainclient.ErrResponse
	}

	return item, nil
}

// brainConsoleLink is where a person decides, when Brain gave a plain https
// address; never anything a terminal could take as a command.
func brainConsoleLink(raw string) (string, bool) {
	link, err := url.Parse(raw)
	if err != nil || link.Scheme != "https" || link.Host == "" || link.User != nil || len(raw) > 2048 ||
		strings.ContainsFunc(raw, func(r rune) bool { return r <= ' ' || r > '~' }) {
		return "", false
	}

	return raw, true
}

func printBrainWaiting(cmd *cobra.Command, items []brainWaitingItem, filtered bool) error {
	out := bufio.NewWriter(cmd.OutOrStdout())

	switch {
	case len(items) == 0 && filtered:
		fmt.Fprintln(out, "Nothing that matches these filters waits for a person to decide.")

		return out.Flush()
	case len(items) == 0:
		fmt.Fprintln(out, "Nothing waits for a person to decide.")

		return out.Flush()
	}

	for i := range items {
		item := &items[i]

		// A type or action newer than hep is still listed, in general words.
		what := map[string]string{"entry": "entry", "proposal": "proposed change"}[item.Type]
		if what == "" {
			what = "item"
		}

		action := item.Action
		switch action {
		case "create", "update", "delete", "confirm":
		default:
			action = "change"
		}

		// Entries in different projects can share a title: the path, which
		// starts with the scope, tells them apart.
		name := item.Path
		if title := strings.TrimSpace(item.Title); title != "" {
			name = terminalText(title) + " · " + item.Path
		}

		fmt.Fprintf(out, "%s  %s %s %s  %s (%s)\n", item.ID, action, terminalText(item.Kind), what, name,
			terminalText(item.State))

		why, known := brainWaitingWhy[item.Why]
		if !known {
			why = "it waits for a person"
		}

		details := []string{"Waiting because " + why}
		if item.Objections > 0 {
			details = append(details, plural(item.Objections, "open objection"))
		}

		if item.ChangesRequested > 0 && item.Why != "changes_requested" {
			details = append(details, plural(item.ChangesRequested, "change request"))
		}

		if item.Evidence > 0 {
			details = append(details, plural(item.Evidence, "piece")+" of evidence given by agents")
		}

		if item.RejectedBefore {
			details = append(details, "a person rejected it before")
		}

		fmt.Fprintf(out, "  %s.\n", strings.Join(details, "; "))

		// Brain keeps the counts from agents but says what is needed:
		// uses, hours, people and projects.
		if item.Why == "uses" && item.Type == "entry" {
			fmt.Fprintf(out, "  `%s` says what agents' uses still need.\n", commandHint(cmd, "hep brain show "+item.ID))
		}

		if link, ok := brainConsoleLink(item.ConsoleURL); ok {
			fmt.Fprintf(out, "  Decide in the console: %s\n", link)
		} else {
			fmt.Fprintln(out, "  Decide in the Brain console (Brain gave no link).")
		}
	}

	fmt.Fprintln(out, brainNeverDecides)

	return out.Flush()
}
