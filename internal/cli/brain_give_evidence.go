package cli

import (
	"errors"
	"fmt"
	"net/http"

	"github.com/bytedance/sonic"
	"github.com/spf13/cobra"

	brainclient "github.com/hepdevorg/hep-cli/pkg/brain"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

// errBrainNoGiveEvidence is a Brain from before evidence for waiting entries.
var errBrainNoGiveEvidence = exit.New(exit.Blocked, "this Brain can't take evidence for a waiting entry yet, and "+
	"nothing was saved")

// brainEvidenceFor is evidence for an entry that waits: it backs the entry
// and is no use and no vote.
type brainEvidenceFor struct {
	brainSession
	ItemID   string               `json:"item_id"`
	Revision int64                `json:"revision"`
	Evidence []brainGivenEvidence `json:"evidence"`
}

func (e *brainEvidenceFor) validate() error {
	if !e.valid() || !brainclient.ValidID(e.ItemID) || e.Revision < 1 {
		return exit.New(exit.Usage, "provide item_id and session_id UUIDs, the revision you read, harness, model "+
			"and evidence (one to eight pieces); `hep brain give-evidence --help` lists the fields and has an example")
	}

	if e.Evidence == nil {
		return exit.New(exit.Usage, "give evidence: "+brainEvidenceHelp+" `hep brain give-evidence --help` lists "+
			"the fields and has an example")
	}

	return validateGivenEvidence("evidence", e.Evidence, maxGivenEvidence)
}

// giveEvidence is `hep brain give-evidence`: POST /v1/evidence.
func (c *brainCommands) giveEvidence() *cobra.Command {
	var stdin bool

	cmd := &cobra.Command{
		Use:   "give-evidence --stdin",
		Short: "Give evidence for a shared entry that waits",
		Long: "Pipe item_id, the revision you read (from hep brain show), session_id, harness, model and one to " +
			"eight pieces of evidence as JSON. The evidence backs an entry that waits: uses accept an entry only " +
			"once somebody gave evidence for it. It is no use and no vote, and hep never decides: people decide " +
			"in the Brain console. Use short references, not secrets or raw logs.\n\n" + brainEvidenceFields,
		Example: `  hep brain give-evidence --stdin < evidence.json

  evidence.json:
  {"item_id": "0f9d3c2a-6b1e-4c8d-9a7f-2e5b1c4d8a90", "revision": 2,
   "session_id": "5a1b2c3d-4e5f-4a6b-8c7d-9e0f1a2b3c4d", "harness": "omp", "model": "gpt-5.5",
   "evidence": [
     {"type": "pr", "repo": "acme/checkout", "ref": "412",
      "supports": "This pull request moved payment retries to the queue, as the entry says."},
     {"type": "file", "repo": "acme/checkout",
      "ref": "internal/retry/queue.go@3f2a9c1e5b7d4a6c8e0f2b4d6a8c0e2f4b6d8a0c",
      "at": "2026-12-23T10:00:00Z", "supports": "The queue retries each payment at most three times."}]}`,
		Args: noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			body, err := c.memoryInput(stdin)
			if err != nil {
				return err
			}

			var given brainEvidenceFor
			if brainStrictJSON.Unmarshal(body, &given) != nil {
				return exit.New(exit.Usage, "provide the evidence as one JSON object with only the fields it takes; "+
					"an evidence piece takes type, repo, ref, url, at and supports")
			}

			if err := given.validate(); err != nil {
				return err
			}

			if body, err = sonic.Marshal(&given); err != nil {
				return err
			}

			run, err := c.run(cmd)
			if err != nil {
				return err
			}

			res, err := run.jsonExchange(cmd.Context(), http.MethodPost, "/v1/evidence", body)
			if err != nil {
				return giveEvidenceRefusal(err, run.profile.Name, body)
			}

			var answer struct {
				ItemID   string `json:"item_id"`
				Revision int64  `json:"revision"`
				Evidence int64  `json:"evidence"`
			}
			if sonic.Unmarshal(res.Body, &answer) != nil || !brainclient.ValidID(answer.ItemID) ||
				answer.Revision < 1 || answer.Evidence < 1 {
				return errBrainEvidenceUnknown
			}

			if jsonOutput(cmd) {
				return printJSON(cmd, res.Body)
			}

			pieces := grouped(answer.Evidence) + " pieces"
			if answer.Evidence == 1 {
				pieces = "1 piece"
			}

			// brains#103: the count covers the entry's current text only.
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "Brain recorded your evidence for %s (revision %d); its current "+
				"text now has %s. People decide in the Brain console; hep never decides.\n", answer.ItemID,
				answer.Revision, pieces)

			return err
		},
	}
	cmd.Flags().BoolVar(&stdin, "stdin", false, "Read one JSON request from a pipe or file (1 MiB maximum)")

	return cmd
}

// errBrainEvidenceUnknown is an answer hep can't read: giving the same
// evidence again is safe, since Brain refuses pieces the entry already has.
var errBrainEvidenceUnknown = exit.New(exit.Failure, "hep couldn't tell whether Brain recorded the evidence. "+
	"Give it again: Brain refuses pieces the entry already has, so nothing is recorded twice")

func giveEvidenceRefusal(err error, env string, sent []byte) error {
	problem, ok := errors.AsType[*brainclient.Problem](err)

	switch {
	case !ok && (errors.Is(err, brainclient.ErrTransport) || errors.Is(err, brainclient.ErrResponse)):
		return errBrainEvidenceUnknown
	case !ok:
		return err
	case problem.Status == http.StatusNotFound:
		// Brain answers an unknown route with not_found too, so a 404 can't
		// tell a missing entry from a Brain without the route.
		return exit.New(exit.NotFound, "Brain has no shared entry with that item_id that you can read, or this "+
			"Brain can't take evidence for a waiting entry yet, and nothing was saved. Check the entry with `hep "+
			"brain show <item_id>`: personal entries take no evidence")
	case problem.Status == http.StatusMethodNotAllowed:
		return errBrainNoGiveEvidence
	case problem.Code == "pilot_stopped":
		return exit.New(exit.Blocked, "hepos Brain is stopped, and nothing was saved; give the evidence once it "+
			"runs again")
	case problem.Code == "quarantined":
		return brainRefusalWhy(exit.New(exit.Usage, "Brain found something unsafe in the evidence, harness or "+
			"model, and nothing was saved; remove it and give the evidence again"), problem, sent)
	case problem.Code == "invalid_transition":
		// brains#103: for one text of an entry, one person gives at most 16
		// pieces, and all together at most 32.
		return exit.New(exit.Conflict, "the entry doesn't wait any more, or these pieces would pass what Brain "+
			"takes (16 from one person and 32 in all, for one text of an entry), and nothing was saved")
	case problem.Code == "invalid_evidence":
		refused := errBrainEvidence(problem)

		return brainRefusalWhy(exit.New(exit.CodeOf(refused), refused.Error()+" If you're giving it again after a "+
			"lost answer, the entry may already have that piece."), problem, sent)
	case problem.Code == "evidence_required":
		return errBrainEvidence(problem)
	case problem.Status == http.StatusBadRequest:
		return exit.New(exit.Usage, "Brain refused the request; check item_id, revision, harness and model")
	case problem.Status >= http.StatusInternalServerError:
		return errBrainEvidenceUnknown
	default:
		return brainError(err, env)
	}
}
