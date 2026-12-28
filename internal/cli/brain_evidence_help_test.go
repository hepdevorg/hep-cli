package cli_test

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

// Main's first use of evidence for a waiting entry on QA: `hep brain show` prints what an
// entry that waits still needs from agents' uses, as Brain says it, and the
// evidence given for it, marked as given by an agent.
func TestBrainShowSaysWhatItNeedsAndItsEvidence(t *testing.T) {
	t.Parallel()

	env := brainFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != brainItemRoute {
			t.Errorf("unexpected route %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)

			return
		}

		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("ETag", `"2"`)
		fmt.Fprintf(w, `{"id":%q,"path":%q,"title":"Amounts","state":"provisional","revision":2,`+
			`"rendered_body":"Use minor units.","decision":{"state":"waiting","waits_for":[`+
			`{"code":"uses","need":3},{"code":"hours","need":24},{"code":"people","need":2},`+
			`{"code":"projects","need":1},{"code":"objection"}],"evidence":[`+
			`{"type":"pr","repo":"acme/checkout","ref":"412","supports":"The fix landed\u001b[31m.",`+
			`"given_at":"2026-12-23T10:00:00Z","given_by":{"harness":"omp","model":"gpt-5.5"}},`+
			`{"hidden":true},`+
			`{"type":"commit","repo":"acme/checkout","ref":"3f2a9c1e5b7d4a6c8e0f2b4d6a8c0e2f4b6d8a0c",`+
			`"supports":"An older fix.","earlier_text":true}]}}`, brainItemID, brainItemPath)
	})

	out, _ := brainExecute(t, env, "", exit.OK, "show", brainItemID)
	for _, want := range []string{
		"Before agents' uses can get it accepted, it still needs:\n  at least 3 uses by agents\n" +
			"  at least 24 hours since its current text was written\n  uses for at least 2 people\n" +
			"  uses in at least 1 project\n",
		"It waits because it has an open objection.",
		"Evidence (3):\n  - pr acme/checkout 412: The fix landed\\x1b[31m.\n    given by an agent (omp, gpt-5.5) on ",
		"  - a piece that cites something you can't open\n",
		"given before Brain kept who gave it; given for an earlier text, so it doesn't back this one",
		"hep never decides",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("show lacks %q:\n%s", want, out)
		}
	}
}

// --help shows every evidence field and an example that works as it is, and
// an empty request names what it lacks, evidence included.
func TestBrainEvidenceHelpAndExamples(t *testing.T) {
	t.Parallel()

	var captured []string

	env := brainFixture(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/attest":
			brainMemoryRequest(t, w, r, "attest")
			fmt.Fprint(w, `{"id":"0f9d3c2a-6b1e-4c8d-9a7f-2e5b1c4d8a90","counted":true,"reason":"counted"}`)
		case "/v1/evidence":
			brainMemoryRequest(t, w, r, "evidence")
			fmt.Fprint(w, `{"item_id":"0f9d3c2a-6b1e-4c8d-9a7f-2e5b1c4d8a90","revision":2,"evidence":2}`)
		default:
			captured = append(captured, string(brainMemoryRequest(t, w, r, "capture")))
			fmt.Fprint(w, `{"status":"isolated","id":"0f9d3c2a-6b1e-4c8d-9a7f-2e5b1c4d8a90","revision":1,`+
				`"next_action":"Compare it."}`)
		}
	})

	help, _ := brainExecute(t, env, "", exit.OK, "report", "--help")
	for _, want := range []string{"type, ref and supports", "repo for commit, pr, issue, file, check_run and command", "optionally url and at", "id@revision"} {
		if !strings.Contains(help, want) {
			t.Errorf("report --help lacks %q", want)
		}
	}

	examples := helpJSON(help)
	if len(examples) != 2 {
		t.Fatalf("report --help has %d examples", len(examples))
	}

	brainExecute(t, env, examples[0], exit.OK, "report", "--as", "used", "--stdin")
	brainExecute(t, env, examples[1], exit.OK, "report", "--as", "support", "--stdin")

	help, _ = brainExecute(t, env, "", exit.OK, "capture", "--help")
	if !strings.Contains(help, "revision_of") || !strings.Contains(help, "expected_revision") ||
		!strings.Contains(help, "type, ref and supports") {
		t.Errorf("capture --help:\n%s", help)
	}

	// The sections of a decision, to start one from.
	for _, want := range []string{
		"<scope>/decisions/0000-decision-title.md", "\nkind: decision\nnumber: 0\n", "\nstatus: proposed\n---\n",
		"\n## Context and problem statement\n", "\n## Decision drivers\n", "\n## Considered options\n",
		"\n## Decision outcome\n", "\n### Consequences\n",
	} {
		if !strings.Contains(help, want) {
			t.Errorf("capture --help lacks %q", want)
		}
	}

	examples = helpJSON(help)
	if len(examples) != 2 {
		t.Fatalf("capture --help has %d examples", len(examples))
	}

	for _, example := range examples {
		brainExecute(t, env, example, exit.OK, "capture", "--stdin")
	}

	if len(captured) != 2 || !strings.Contains(captured[1], `"revision_of": "0f9d3c2a-6b1e-4c8d-9a7f-2e5b1c4d8a90"`) {
		t.Errorf("captures sent %q", captured)
	}

	_, stderr := brainExecute(t, env, `{}`, exit.Usage, "report", "--as", "support", "--stdin")
	if !strings.Contains(stderr, "evidence (one to eight pieces)") || !strings.Contains(stderr, "--help") {
		t.Errorf("report --as support {} = %s", stderr)
	}

	_, stderr = brainExecute(t, env, `{}`, exit.Usage, "capture", "--stdin")
	if !strings.Contains(stderr, "provide path") || !strings.Contains(stderr, "evidence") ||
		!strings.Contains(stderr, "revision_of") {
		t.Errorf("capture {} = %s", stderr)
	}
}

// helpJSON is each JSON object an example in --help shows, one per object
// that starts a line.
func helpJSON(help string) []string {
	var (
		objects []string
		current strings.Builder
	)

	for line := range strings.SplitSeq(help, "\n") {
		trimmed := strings.TrimSpace(line)

		switch {
		case current.Len() == 0 && strings.HasPrefix(trimmed, "{"):
			current.WriteString(trimmed)
		case current.Len() > 0:
			current.WriteString(" " + trimmed)
		default:
			continue
		}

		if strings.HasSuffix(trimmed, "}]}") {
			objects = append(objects, current.String())
			current.Reset()
		}
	}

	return objects
}
