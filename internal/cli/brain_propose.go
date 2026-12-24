package cli

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/bytedance/sonic"
	"github.com/spf13/cobra"

	brainclient "github.com/hepdevorg/hep-cli/pkg/brain"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

// errBrainOutcomeUnknown is a proposal Brain may or may not have recorded: it
// answered with a server error.
var errBrainOutcomeUnknown = exit.New(exit.Failure, "Brain answered with a server error")

// errBrainNoProposals is a Brain from before proposals with evidence.
var errBrainNoProposals = exit.New(exit.Blocked, "this Brain can't take proposals with evidence yet, and nothing "+
	"was saved; propose a change to an accepted learning with `hep brain edit` or `hep brain write --if-match ETAG`")

// brainProposal is a proposed change to mandatory guidance and the evidence
// for it: change or withdraw a rule, restore one, or make a learning mandatory.
type brainProposal struct {
	brainSession
	ItemID         string               `json:"item_id"`
	Revision       int64                `json:"revision"`
	Action         string               `json:"action"`
	Document       string               `json:"document,omitempty"`
	Evidence       []brainGivenEvidence `json:"evidence"`
	IdempotencyKey string               `json:"idempotency_key,omitempty"`
}

func (p *brainProposal) validate() error {
	if !p.valid() || !brainclient.ValidID(p.ItemID) || p.Revision < 1 {
		return exit.New(exit.Usage, "provide item_id and session_id UUIDs, the revision you read, harness and model")
	}

	switch {
	case p.Action != "update" && p.Action != "delete" && p.Action != "restore":
		return exit.New(exit.Usage, "set action to update, delete or restore")
	case p.Action == "update" && strings.TrimSpace(p.Document) == "":
		return exit.New(exit.Usage, "an update needs the complete document, with its frontmatter")
	case p.Action != "update" && p.Document != "":
		return exit.New(exit.Usage, "only an update takes a document")
	case p.IdempotencyKey != "" && !validBrainKey(p.IdempotencyKey):
		return exit.New(exit.Usage, "idempotency_key must have 1 to 255 printable ASCII characters and no spaces")
	case p.Evidence == nil:
		return exit.New(exit.Usage, "a proposal needs evidence: "+brainEvidenceHelp)
	}

	return validateGivenEvidence("evidence", p.Evidence, maxGivenEvidence)
}

func (c *brainCommands) propose() *cobra.Command {
	var stdin bool

	cmd := &cobra.Command{
		Use:   "propose --stdin",
		Short: "Propose a change to mandatory guidance, with the evidence for it",
		Long: "Pipe item_id, the revision you read, action (update, delete or restore), the complete document for " +
			"an update, session_id, harness, model and evidence as JSON. Add idempotency_key to retry safely. The " +
			"proposal waits for people to decide in the Brain console; hep never decides.",
		Args: noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			body, err := c.memoryInput(stdin)
			if err != nil {
				return err
			}

			var proposal brainProposal
			if brainStrictJSON.Unmarshal(body, &proposal) != nil {
				return exit.New(exit.Usage, "provide the proposal as one JSON object with only the fields it takes; "+
					"an evidence piece takes type, repo, ref, url, at and supports")
			}

			if err := proposal.validate(); err != nil {
				return err
			}

			// Without a key from the caller, one for this request alone.
			if proposal.IdempotencyKey == "" {
				var random [16]byte
				rand.Read(random[:]) // crypto/rand.Read fills the array or terminates the process.
				proposal.IdempotencyKey = hex.EncodeToString(random[:])
			}

			if body, err = sonic.Marshal(&proposal); err != nil {
				return err
			}

			run, err := c.run(cmd)
			if err != nil {
				return err
			}

			// Without a readable answer, Brain may have recorded the proposal:
			// only the same key tells, safely.
			data, err := run.postMemory(cmd, "proposals", body)
			if err == nil {
				err = printBrainProposed(cmd, data)
			}

			if errors.Is(err, errBrainOutcomeUnknown) || errors.Is(err, brainclient.ErrTransport) ||
				errors.Is(err, brainclient.ErrResponse) {
				return exit.New(exit.Failure, "hep couldn't tell whether Brain recorded the proposal. Send it again "+
					"with \"idempotency_key\": \""+proposal.IdempotencyKey+"\" to find out without proposing twice")
			}

			return err
		},
	}
	cmd.Flags().BoolVar(&stdin, "stdin", false, "Read one JSON proposal from a pipe or file (1 MiB maximum)")

	return cmd
}

// printBrainProposed reports the proposal that now waits for people.
func printBrainProposed(cmd *cobra.Command, data []byte) error {
	var proposal struct {
		ID         string `json:"id"`
		State      string `json:"state"`
		ConsoleURL string `json:"console_url"`
	}
	if sonic.Unmarshal(data, &proposal) != nil || !brainclient.ValidID(proposal.ID) || proposal.State == "" {
		return brainclient.ErrResponse
	}

	if jsonOutput(cmd) {
		if err := printJSON(cmd, json.RawMessage(data)); err != nil {
			return err
		}
	} else {
		var where string
		if link, ok := brainConsoleLink(proposal.ConsoleURL); ok {
			where = "Decide in the console: " + link + "\n"
		}

		if _, err := fmt.Fprintf(
			cmd.OutOrStdout(),
			"Brain proposal %s (%s). People decide it in the Brain "+
				"console; hep never decides. Follow it with `%s`.\n%s",
			proposal.ID,
			terminalText(
				proposal.State,
			),
			commandHint(cmd, "hep brain proposals show "+proposal.ID),
			where,
		); err != nil {
			return err
		}
	}

	switch proposal.State {
	case "pending":
		return exit.New(exit.Waiting, "the proposal waits for people to decide")
	case "accepted":
		return nil
	case "rejected", "withdrawn":
		return exit.New(exit.Rejected, "the Brain proposal was "+proposal.State)
	default:
		return brainclient.ErrResponse
	}
}
