package cli

import (
	"fmt"
	"net/url"
	"strings"

	"github.com/bytedance/sonic"
	"github.com/spf13/cobra"

	brainclient "github.com/hepdevorg/hep-cli/pkg/brain"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

type brainEvidence struct {
	brainSession
	ItemID        string `json:"item_id"`
	Revision      int64  `json:"revision"`
	ProjectID     string `json:"project_id"`
	TaskID        string `json:"task_id"`
	Outcome       string `json:"outcome"`
	AttestationID string `json:"attestation_id"`
	ObjectionID   string `json:"objection_id"`
	Action        string `json:"action"`
	Note          string `json:"note"`
	Evidence      []struct {
		Type   string `json:"type"`
		Repo   string `json:"repo"`
		Ref    string `json:"ref"`
		URL    string `json:"url"`
		Result string `json:"result"`
	} `json:"evidence"`
}

// brainReports are the Brain operations of the reports on one revision, by
// what --as says the report does. Evidence for an entry that waits
// (brainReportSupport) has a request of its own.
var brainReports = map[string]string{
	"used": "attest", "dispute": "challenge", "resolve": "resolve-objection",
}

const brainReportSupport = "support"

// brainReported is whether the Brain operation name is one of brainReports.
func brainReported(name string) bool {
	return name == "attest" || name == "challenge" || name == "resolve-objection"
}

func (c *brainCommands) report() *cobra.Command {
	var (
		stdin bool
		as    string
	)

	cmd := &cobra.Command{
		Use:   "report --as used|dispute|resolve|support --stdin",
		Short: "Report on a Brain revision: that you used it, a dispute, a resolved objection or evidence for it",
		Long: "Pipe item_id, revision, session_id, harness, model and evidence as JSON, and say with --as what the " +
			"report is:\n\n" +
			"  used     the verified outcome of using the revision. Also takes project_id, task_id and outcome " +
			"(upheld, disputed, not_applicable or inconclusive)\n" +
			"  dispute  an objection to the revision. Also takes project_id and task_id, and attestation_id to " +
			"dispute the evidence of one report instead\n" +
			"  resolve  the resolution of an objection. Also takes objection_id and action (retract, correct, rule, " +
			"void, verify or dismiss)\n" +
			"  support  evidence for a shared entry that waits: uses accept an entry only once somebody gave " +
			"evidence for it. It is no use and no vote\n\n" +
			"hep never decides: people decide in the Brain console. Use short references, not secrets or raw logs.\n\n" +
			"For used, dispute and resolve, each of one to eight pieces of evidence takes type (commit, pr, check_run, " +
			"command or person_statement), repo, ref, a one-line result and optionally an https url; an inconclusive " +
			"outcome may have none. An optional one-line note adds context.\n\n" +
			"For support, give one to eight pieces. " + brainEvidenceFields,
		Example: `  hep brain report --as used --stdin < used.json

  used.json:
  {"item_id": "0f9d3c2a-6b1e-4c8d-9a7f-2e5b1c4d8a90", "revision": 2,
   "project_id": "de08dfd0-235b-4d48-9ce3-37350b047a89", "task_id": "c72487b0-1f45-41d4-8245-00cd7ea1a6f9",
   "session_id": "5a1b2c3d-4e5f-4a6b-8c7d-9e0f1a2b3c4d", "harness": "omp", "model": "gpt-5.5",
   "outcome": "upheld",
   "evidence": [{"type": "command", "repo": "acme/checkout", "ref": "run-92",
                 "result": "passed: the queue retried three times"}]}

  hep brain report --as support --stdin < evidence.json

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
			operation := brainReports[as]
			if operation == "" && as != brainReportSupport {
				return exit.New(exit.Usage, "say what you report with --as used, dispute, resolve or support")
			}

			body, err := c.memoryInput(stdin)
			if err != nil {
				return err
			}

			if as == brainReportSupport {
				return c.giveEvidence(cmd, body)
			}

			return c.submitEvidence(cmd, operation, body)
		},
	}
	cmd.Flags().StringVar(&as, "as", "", "What the report is: used, dispute, resolve or support (required)")
	stdinFlag(cmd, &stdin)

	return cmd
}

func (c *brainCommands) findings() *cobra.Command {
	var stdin bool

	const short = "Report a machine finding with an automation key, without casting a vote"

	cmd := &cobra.Command{
		Use: "findings --stdin", Short: short, Args: noArgs,
		Long: short + ". Send item_id, revision, session_id, harness, model and evidence as JSON. " +
			"Use short evidence references, not secrets or raw logs.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			body, err := c.memoryInput(stdin)
			if err != nil {
				return err
			}

			return c.submitEvidence(cmd, "findings", body)
		},
	}
	stdinFlag(cmd, &stdin)

	return cmd
}

func (req *brainEvidence) validate(name string) error {
	if !req.valid() || !brainclient.ValidID(req.ItemID) || req.Revision < 1 {
		return exit.New(exit.Usage, "provide item_id and session_id UUIDs, a positive revision, harness and model")
	}

	if name == "attest" || name == "challenge" {
		if !brainclient.ValidID(req.ProjectID) || !brainclient.ValidID(req.TaskID) {
			return exit.New(exit.Usage, "provide project_id and task_id UUIDs for this use")
		}
	} else if req.ProjectID != "" || req.TaskID != "" {
		return exit.New(exit.Usage, "only hep brain report --as used and --as dispute take project_id and task_id")
	}

	if name == "attest" {
		switch req.Outcome {
		case "upheld", "disputed", "not_applicable", "inconclusive":
		default:
			return exit.New(exit.Usage, "set outcome to upheld, disputed, not_applicable or inconclusive")
		}
	} else if req.Outcome != "" {
		return exit.New(exit.Usage, "only hep brain report --as used takes an outcome")
	}

	if req.AttestationID != "" && (name != "challenge" || !brainclient.ValidID(req.AttestationID)) {
		return exit.New(exit.Usage, "only hep brain report --as dispute takes an attestation_id UUID")
	}

	if name == "resolve-objection" {
		if !brainclient.ValidID(req.ObjectionID) {
			return exit.New(exit.Usage, "provide an objection_id UUID")
		}

		switch req.Action {
		case "retract", "correct", "rule", "void", "verify", "dismiss":
		default:
			return exit.New(exit.Usage, "set action to retract, correct, rule, void, verify or dismiss")
		}
	} else if req.ObjectionID != "" || req.Action != "" {
		return exit.New(exit.Usage, "only hep brain report --as resolve takes an objection_id and action")
	}

	if len(req.Note) > 1024 || strings.ContainsAny(req.Note, "\r\n") {
		return exit.New(exit.Usage, "keep the note to one line of at most 1024 bytes")
	}

	if len(req.Evidence) > 8 || (len(req.Evidence) == 0 && req.Outcome != "inconclusive") {
		return exit.New(exit.Usage, "provide 1–8 evidence references unless the outcome is inconclusive")
	}

	for _, ref := range req.Evidence {
		switch ref.Type {
		case "commit", "pr", "check_run", "command", "person_statement":
		default:
			return exit.New(exit.Usage, "evidence type must be commit, pr, check_run, command or person_statement")
		}

		if strings.TrimSpace(ref.Repo) == "" || len(ref.Repo) > 128 || strings.TrimSpace(ref.Ref) == "" ||
			len(ref.Ref) > 256 || strings.TrimSpace(ref.Result) == "" || len(ref.Result) > 256 ||
			strings.ContainsAny(ref.Result, "\r\n") {
			return exit.New(exit.Usage, "give each reference a repo, ref and short, single-line result")
		}

		if ref.URL != "" {
			link, err := url.Parse(ref.URL)
			if err != nil || len(ref.URL) > 512 || link.Scheme != "https" || link.Hostname() == "" || link.User != nil {
				return exit.New(exit.Usage, "use an HTTPS evidence URL without credentials, at most 512 bytes")
			}
		}
	}

	return nil
}

// submitEvidence sends body to the Brain operation name.
func (c *brainCommands) submitEvidence(cmd *cobra.Command, name string, body []byte) error {
	var request brainEvidence
	if brainStrictJSON.Unmarshal(body, &request) != nil {
		return exit.New(exit.Usage, "provide a Brain evidence request as one JSON object")
	}

	if err := request.validate(name); err != nil {
		return err
	}

	run, err := c.run(cmd)
	if err != nil {
		return err
	}

	if name == "findings" && run.key == "" {
		return exit.New(exit.Auth, "machine findings need an automation key with brain.write from `hep key store "+
			"brain` or "+brainKeyVariable+"; a person sign-in cannot submit them")
	}

	data, err := run.postMemory(cmd, name, body)
	if err != nil {
		return err
	}

	var receipt struct {
		ID      string `json:"id"`
		Counted *bool  `json:"counted"`
		Reason  string `json:"reason"`
	}
	if sonic.Unmarshal(data, &receipt) != nil || !brainclient.ValidID(receipt.ID) || receipt.Counted == nil ||
		receipt.Reason == "" {
		return brainclient.ErrResponse
	}

	if jsonOutput(cmd) {
		return printJSON(cmd, receipt)
	}

	_, err = fmt.Fprintf(cmd.OutOrStdout(), "%s  counted=%t  %s\n", receipt.ID, *receipt.Counted,
		terminalText(receipt.Reason))

	return err
}
