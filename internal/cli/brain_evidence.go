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

func (req *brainEvidence) validate(name string) error {
	if !req.valid() || !brainclient.ValidID(req.ItemID) || req.Revision < 1 {
		return exit.New(exit.Usage, "provide item_id and session_id UUIDs, a positive revision, harness and model")
	}

	if name == "attest" || name == "challenge" {
		if !brainclient.ValidID(req.ProjectID) || !brainclient.ValidID(req.TaskID) {
			return exit.New(exit.Usage, "provide project_id and task_id UUIDs for this use")
		}
	} else if req.ProjectID != "" || req.TaskID != "" {
		return exit.New(exit.Usage, "only attest and challenge take project_id and task_id")
	}

	if name == "attest" {
		switch req.Outcome {
		case "upheld", "disputed", "not_applicable", "inconclusive":
		default:
			return exit.New(exit.Usage, "set outcome to upheld, disputed, not_applicable or inconclusive")
		}
	} else if req.Outcome != "" {
		return exit.New(exit.Usage, "only attest takes an outcome")
	}

	if req.AttestationID != "" && (name != "challenge" || !brainclient.ValidID(req.AttestationID)) {
		return exit.New(exit.Usage, "only challenge takes an attestation_id UUID")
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
		return exit.New(exit.Usage, "only resolve-objection takes an objection_id and action")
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

func (c *brainCommands) submitEvidence(cmd *cobra.Command, body []byte) error {
	var request brainEvidence
	if brainStrictJSON.Unmarshal(body, &request) != nil {
		return exit.New(exit.Usage, "provide a Brain evidence request as one JSON object")
	}

	if err := request.validate(cmd.Name()); err != nil {
		return err
	}

	run, err := c.run(cmd)
	if err != nil {
		return err
	}

	if cmd.Name() == "findings" && run.key == "" {
		return exit.New(exit.Auth, "machine findings need an automation key with brain.write from `hep key store "+
			"brain` or "+brainKeyVariable+"; a person sign-in cannot submit them")
	}

	data, err := run.postMemory(cmd, cmd.Name(), body)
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
