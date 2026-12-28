package cli_test

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/bytedance/sonic"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

func TestBrainMarkdownJSON(t *testing.T) {
	const document = "---\r\ntitle: café\r\n---\r\n\"quoted\" without final newline"

	env := brainFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/vault"+brainItemPath || r.Header.Get("Accept") != "text/markdown" {
			t.Error("show --raw did not request canonical Markdown")
		}

		w.Header().Set("Content-Type", "text/markdown")
		fmt.Fprint(w, document)
	})

	var result struct {
		Markdown string `json:"markdown"`
	}

	out, _ := brainExecute(t, env, "", exit.OK, "show", brainItemPath, "--raw", "--json")
	if err := sonic.Unmarshal([]byte(out), &result); err != nil || result.Markdown != document {
		t.Fatalf("show --raw did not round-trip Markdown through JSON: %q", out)
	}

	plain, _ := brainExecute(t, env, "", exit.OK, "capture", "--template", "--scope", "/teams/payments")
	out, _ = brainExecute(t, env, "", exit.OK, "--json", "capture", "--template", "--scope", "/teams/payments")

	if err := sonic.Unmarshal([]byte(out), &result); err != nil || result.Markdown != plain ||
		!strings.Contains(result.Markdown, "/teams/payments/decisions/") {
		t.Fatalf("decision JSON lost the scoped template: %q", out)
	}

	// Raw is the current text at a path: anything else asked with it is refused,
	// not left out.
	for _, args := range [][]string{
		{brainItemID},
		{brainItemPath, "--revision", "2"},
		{brainItemPath, "--revisions"},
		{brainItemPath, "--backlinks"},
	} {
		brainExecute(t, env, "", exit.Usage, append([]string{"show", "--raw"}, args...)...)
	}
}

func TestBrainAPINoContentJSON(t *testing.T) {
	env := brainFixture(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})

	const path = "/v1/scopes/teams/payments/members/" + brainItemID

	out, _ := brainExecute(t, env, "", exit.OK, "api", "DELETE", path)
	if out != "" {
		t.Fatalf("no-content API call printed %q", out)
	}

	out, _ = brainExecute(t, env, "", exit.OK, "api", "DELETE", path, "--json")

	var result struct {
		Status int `json:"status"`
	}
	if err := sonic.Unmarshal([]byte(out), &result); err != nil || result.Status != http.StatusNoContent {
		t.Fatalf("no-content API call did not report success in JSON: %q", out)
	}
}

func TestBrainProposalReplay(t *testing.T) {
	for _, tc := range []struct {
		state string
		code  exit.Code
	}{
		{"pending", exit.Waiting},
		{"accepted", exit.OK},
		{"rejected", exit.Rejected},
		{"withdrawn", exit.Rejected},
	} {
		t.Run(tc.state, func(t *testing.T) {
			env := brainFixture(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Idempotency-Key") != "repeat" {
					t.Error("lost the original write key")
				}

				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("Idempotent-Replayed", "true")
				w.WriteHeader(http.StatusAccepted)
				fmt.Fprintf(
					w,
					`{"id":%q,"state":%q,"reason":"HIDDEN","expected_revision":4}`,
					brainProposalID,
					tc.state,
				)
			})

			out, stderr := brainExecute(
				t, env, "draft", tc.code, "write", brainItemPath, "--idempotency-key", "repeat", "--json",
			)

			var receipt map[string]any
			if err := sonic.Unmarshal([]byte(out), &receipt); err != nil || receipt["proposal_id"] != brainProposalID ||
				receipt["state"] != tc.state || receipt["replayed"] != true || receipt["revision"] != nil ||
				strings.Contains(out+stderr, "HIDDEN") {
				t.Fatalf("unsafe or misleading replay receipt: %q %q", out, stderr)
			}
		})
	}
}

func TestBrainProposalKeyClash(t *testing.T) {
	env := brainFixture(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(http.StatusUnprocessableEntity)
		fmt.Fprint(w, `{"code":"idempotency_key_reused","detail":"HIDDEN"}`)
	})

	out, stderr := brainExecute(
		t, env, "changed", exit.Conflict, "write", brainItemPath, "--idempotency-key", "repeat", "--json",
	)
	if out != "" || !strings.Contains(stderr, `"code":"conflict"`) || strings.Contains(stderr, "HIDDEN") {
		t.Fatalf("key clash should report only a sanitized conflict: %q %q", out, stderr)
	}
}
