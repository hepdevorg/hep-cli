package cli

import (
	"fmt"
	"io"
	"strings"
	"time"
)

// brainDecisionView is the part of an entry's decision that `hep brain show`
// prints: what keeps agents from getting it accepted, and the evidence
// given for it. Brain withholds the counts it has from agents; it sends
// what is needed.
type brainDecisionView struct {
	WaitsFor []struct {
		Code string `json:"code"`
		Have *int   `json:"have"`
		Need *int   `json:"need"`
	} `json:"waits_for"`
	Evidence []brainEvidenceView `json:"evidence"`
}

// brainEvidenceView is one piece of evidence on an entry, or only hidden
// when the reader can't open what it cites.
type brainEvidenceView struct {
	Type     string `json:"type"`
	Repo     string `json:"repo"`
	Ref      string `json:"ref"`
	URL      string `json:"url"`
	At       string `json:"at"`
	Supports string `json:"supports"`
	ItemID   string `json:"item_id"`
	Title    string `json:"title"`
	GivenAt  string `json:"given_at"`
	GivenBy  *struct {
		Harness string `json:"harness"`
		Model   string `json:"model"`
	} `json:"given_by"`
	EarlierText bool `json:"earlier_text"`
	Hidden      bool `json:"hidden"`
}

// brainUsesNeeded says what agents' uses still need, by code; need is
// Brain's number.
var brainUsesNeeded = map[string]func(need int) string{
	"uses": func(need int) string { return "at least " + plural(need, "use") + " by agents" },
	"hours": func(need int) string {
		return fmt.Sprintf("at least %d hours since its current text was written", need)
	},
	"people": func(need int) string {
		if need == 1 {
			return "uses for at least 1 person"
		}

		return fmt.Sprintf("uses for at least %d people", need)
	},
	"projects": func(need int) string { return "uses in at least " + plural(need, "project") },
}

// brainWaitsWords are the other reasons agents can't get it accepted.
var brainWaitsWords = map[string]string{
	"finding": "automation reported a problem with it that is still open",
	"flagged": "Brain's check of its text hasn't cleared it",
}

func printBrainDecision(out io.Writer, decision *brainDecisionView) {
	if decision == nil {
		return
	}

	var needs, waits []string

	for _, wait := range decision.WaitsFor {
		if needed, ok := brainUsesNeeded[wait.Code]; ok && wait.Need != nil && *wait.Need > 0 {
			line := needed(*wait.Need)
			if wait.Have != nil {
				line += fmt.Sprintf(" (has %d)", *wait.Have)
			}

			needs = append(needs, line)

			continue
		}

		why, ok := brainWaitingWhy[wait.Code]
		if !ok {
			if why, ok = brainWaitsWords[wait.Code]; !ok {
				why = "it waits for a person"
			}
		}

		waits = append(waits, why)
	}

	if len(needs) > 0 {
		fmt.Fprintln(out, "\nBefore agents' uses can get it accepted, it still needs:")

		for _, need := range needs {
			fmt.Fprintln(out, "  "+need)
		}
	}

	for i, why := range waits {
		if i == 0 && len(needs) == 0 {
			fmt.Fprintln(out)
		}

		fmt.Fprintln(out, "It waits because "+why+".")
	}

	if len(needs) > 0 || len(waits) > 0 {
		fmt.Fprintln(out, "People can decide it in the Brain console at any time; hep never decides.")
	}

	if len(decision.Evidence) == 0 {
		return
	}

	fmt.Fprintf(out, "\nEvidence (%d):\n", len(decision.Evidence))

	for i := range decision.Evidence {
		printBrainEvidence(out, &decision.Evidence[i])
	}
}

func printBrainEvidence(out io.Writer, piece *brainEvidenceView) {
	if piece.Hidden {
		fmt.Fprintln(out, "  - a piece that cites something you can't open")

		return
	}

	cited := []string{terminalText(piece.Type)}

	switch {
	case piece.Type == "entry" && piece.Title != "":
		cited = append(cited, terminalText(piece.Title)+" ("+terminalText(piece.Ref)+")")
	default:
		for _, part := range []string{piece.Repo, piece.Ref} {
			if part != "" {
				cited = append(cited, terminalText(part))
			}
		}
	}

	// Brain builds the address of a GitHub commit, pr, issue or file from
	// repo and ref, which already say it.
	kind := brainGivenEvidence{Type: piece.Type}
	if link, ok := brainConsoleLink(piece.URL); ok && piece.URL != piece.Ref && kind.addressGiven() {
		cited = append(cited, link)
	}

	fmt.Fprintf(out, "  - %s: %s\n", strings.Join(cited, " "), terminalText(piece.Supports))

	given := "given before Brain kept who gave it"
	if by := piece.GivenBy; by != nil {
		given = "given by an agent (" + terminalText(by.Harness) + ", " + terminalText(by.Model) + ")"
	}

	if at := brainLocalTime(piece.GivenAt); at != "" {
		given += " on " + at
	}

	if at := brainLocalTime(piece.At); at != "" {
		given += "; it says this happened on " + at
	}

	if piece.EarlierText {
		given += "; given for an earlier text, so it doesn't back this one"
	}

	fmt.Fprintln(out, "    "+given)
}

// brainLocalTime is the RFC3339 instant at in the reader's time zone, "" when
// it is none.
func brainLocalTime(at string) string {
	instant, err := time.Parse(time.RFC3339, at)
	if err != nil {
		return ""
	}

	return instant.Local().Format("2006-01-02 15:04")
}
