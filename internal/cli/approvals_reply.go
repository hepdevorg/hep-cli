package cli

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/spf13/cobra"

	hepa "github.com/hepdevorg/hep-cli/pkg/approvals"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

var noteID = regexp.MustCompile(`^[0-9A-Za-z-]{26,36}:[1-9][0-9]?$`)

// replyReport is what reply prints with --json.
type replyReport struct {
	ProposalID string       `json:"proposal_id"`
	Revision   string       `json:"revision"`
	Replies    []hepa.Reply `json:"replies"`
	ConsoleURL string       `json:"console_url"`
}

func approvalsReplyCommand(env *Env, envName *string) *cobra.Command {
	var done, ask []string

	command := &cobra.Command{
		Use:   "reply ID --done NOTE=TEXT --ask NOTE=TEXT",
		Short: "Say on the page what you did about each note a person left there",
		Long: "A person can point at spots of a proposal's page and leave a note on each. Say what you did about " +
			"each one (--done), or ask about one you can't act on (--ask): the page shows it where the person " +
			"pointed. NOTE is what `hep approvals answers` shows: the answer's ID, a colon and the note's number.\n\n" +
			"Propose the new revision first, then reply: the replies go on the proposal's current revision. " +
			"A question alone needs no new revision. Replying again to a note replaces your reply.",
		Example: "  hep approvals reply checkout --done 019514be-1200-7000-8000-000000000001:1='It is blue now.' \\\n" +
			"    --ask 019514be-1200-7000-8000-000000000001:2='Between the rows, or a wider box?'",
		Args: proposalArg,
		RunE: func(cmd *cobra.Command, args []string) error {
			replies, err := parseReplies(done, ask)
			if err != nil {
				return err
			}

			run, err := newApprovalsRun(env, cmd, *envName)
			if err != nil {
				return err
			}

			proposal, err := run.client.Proposal(cmd.Context(), args[0])
			if err != nil {
				return apiError(err)
			}

			if err = run.client.Reply(cmd.Context(), args[0], proposal.CurrentRevision, replies); err != nil {
				return apiError(err)
			}

			url := run.consoleURL(args[0], proposal.CurrentRevision)

			if jsonOutput(cmd) {
				return printJSON(cmd, replyReport{args[0], proposal.CurrentRevision, replies, url})
			}

			_, err = fmt.Fprintf(run.out(), "Replied to %d note(s) on %s\nReview: %s\n", len(replies), args[0], url)

			return err
		},
	}

	command.Flags().StringArrayVar(&done, "done", nil, "What you did about a note, as NOTE=TEXT; repeat it per note")
	command.Flags().
		StringArrayVar(&ask, "ask", nil, "What you need to know about a note, as NOTE=TEXT; repeat it per note")

	return command
}

func parseReplies(done, ask []string) ([]hepa.Reply, error) {
	if n := len(done) + len(ask); n == 0 || n > hepa.MaxReplies {
		return nil, exit.New(exit.Usage, fmt.Sprintf("reply to 1 to %d notes with --done and --ask", hepa.MaxReplies))
	}

	replies := make([]hepa.Reply, 0, len(done)+len(ask))
	seen := make(map[string]bool, cap(replies))

	for i, value := range append(append([]string{}, done...), ask...) {
		kind := hepa.ReplyDone
		if i >= len(done) {
			kind = hepa.ReplyQuestion
		}

		note, text, _ := strings.Cut(value, "=")
		text = strings.TrimSpace(text)

		switch {
		case !noteID.MatchString(note):
			return nil, exit.New(exit.Usage, "name each note as `hep approvals answers` shows it: ID:NUMBER='text'")
		case text == "" || len(text) > hepa.MaxReplyText:
			return nil, exit.New(exit.Usage, fmt.Sprintf("a reply is 1 to %d bytes of text", hepa.MaxReplyText))
		case seen[note]:
			return nil, exit.New(exit.Usage, "reply once to each note")
		}

		seen[note] = true

		replies = append(replies, hepa.Reply{Note: note, Kind: kind, Text: text})
	}

	return replies, nil
}
