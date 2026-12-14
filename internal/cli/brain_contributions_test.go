package cli_test

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/bytedance/sonic"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

const brainGuide = "docs/testing/doubles.md"

func TestBrainSyncContributions(t *testing.T) {
	var retired atomic.Bool

	env := brainFixture(t, func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Budget int    `json:"budget_tokens"`
			Mode   string `json:"mode"`
		}
		if sonic.ConfigDefault.NewDecoder(r.Body).Decode(&req) != nil || req.Budget != 64000 {
			t.Error("did not send configured token budget")
		}

		w.Header().Set("Content-Type", "application/json")

		if req.Mode == "personal" {
			fmt.Fprint(w, `{"resolution_etag":"local","agents_md":"","files":[],"rules":[]}`)

			return
		}

		if retired.Load() {
			fmt.Fprint(
				w,
				`{"resolution_etag":"same","agents_md":"[New guide](docs/new.md)","files":[{"path":"docs/new.md","content":"new"}],"rules":[]}`,
			)

			return
		}

		fmt.Fprintf(
			w,
			`{"resolution_etag":"same","agents_md":%q,"files":[{"path":"LEARNINGS.md","content":"[Go](docs/testing/doubles.md)"},{"path":"docs/testing/doubles.md","content":"[Policy](../../AGENTS.md#tests)"},{"path":"docs/gone.md","content":"only managed"}],"rules":[{"name":"go.md","content":"---\npaths: [go]\n---\n[Read](docs/testing/doubles.md)"}]}`,
			"[Lessons](LEARNINGS.md) [Guide](<./docs/testing/doubles.md#go> \"Read\") [Web](https://example.org/a)\n"+
				"`[Example](docs/testing/doubles.md)`\n\n```md\n[Example](docs/testing/doubles.md)\n```",
		)
	})
	root := brainCheckout(t, &env)

	const agents = "instructions/nested/go.md"

	brainFile(
		t,
		root,
		".brain.yaml",
		brainSyncProject+"budget_tokens: 64000\noutputs: {agents_md: "+agents+", path_rules: rules}\n",
	)
	brainFile(t, root, brainGuide, "Manual\r\n\r\n")
	brainExecute(t, env, "", exit.OK, "sync", "--dry-run")
	brainMissing(t, root, agents)
	brainMissing(t, root, "LEARNINGS.md")
	brainExecute(t, env, "", exit.OK, "sync")
	brainMissing(t, root, "AGENTS.md")

	if got := brainRead(
		t,
		root,
		agents,
	); !strings.Contains(
		got,
		"[Lessons](../../LEARNINGS.md) [Guide](<../../docs/testing/doubles.md#go> \"Read\") [Web](https://example.org/a)",
	) ||
		strings.Count(got, "[Example](docs/testing/doubles.md)") != 2 {
		t.Fatalf("rebasing changed more than inline link targets: %q", got)
	}

	if got := brainRead(
		t,
		root,
		"rules/go.md",
	); !strings.HasPrefix(
		got,
		"---\npaths: [go]\n---\n[Read](../docs/testing/doubles.md)",
	) {
		t.Fatalf("incorrect rule path or front matter: %q", got)
	}

	if got := brainRead(t, root, "LEARNINGS.md"); !strings.Contains(got, "[Go](docs/testing/doubles.md)") {
		t.Fatalf("learning link = %q", got)
	}

	guide := brainRead(t, root, brainGuide)
	if !strings.HasPrefix(guide, "Manual\r\n\r\n") ||
		!strings.Contains(guide, "[Policy](../../instructions/nested/go.md#tests)") {
		t.Fatalf("guide = %q", guide)
	}

	guide += "My appendix"
	brainFile(t, root, brainGuide, guide)
	brainExecute(t, env, "", exit.OK, "sync", "--check")
	brainExecute(t, env, "", exit.OK, "sync")

	if brainRead(t, root, brainGuide) != guide {
		t.Fatal("a repeated sync changed bytes outside the block")
	}

	retired.Store(true)
	brainExecute(t, env, "", exit.Conflict, "sync", "--check")
	brainExecute(t, env, "", exit.OK, "sync", "--dry-run")
	brainMissing(t, root, "docs/new.md")

	if brainRead(t, root, brainGuide) != guide {
		t.Fatal("a read-only sync retired a block")
	}

	brainExecute(t, env, "", exit.OK, "sync")
	brainMissing(t, root, "docs/gone.md")
	brainMissing(t, root, "LEARNINGS.md")
	brainMissing(t, root, "rules/go.md")

	if got := brainRead(t, root, brainGuide); got != "Manual\r\n\r\nMy appendix" {
		t.Fatalf("retirement damaged manual text: %q", got)
	}

	if got := brainRead(t, root, "docs/new.md"); !strings.Contains(got, "\nnew\n") {
		t.Fatalf("incorrect replacement document: %q", got)
	}

	brainFile(t, root, "docs/example.md", guide)
	brainFile(t, root, brainGuide, guide)
	brainExecute(t, env, "", exit.Conflict, "sync", "--check")
	brainExecute(t, env, "", exit.OK, "sync")
	brainExecute(t, env, "", exit.OK, "sync", "--check")

	if brainRead(t, root, "docs/example.md") != guide {
		t.Fatal("a copied marker claimed another doc")
	}
}

func TestBrainSyncReassignsDocumentPath(t *testing.T) {
	var moved atomic.Bool

	env := brainFixture(t, func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Mode string `json:"mode"`
		}

		if err := sonic.ConfigDefault.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
		}

		w.Header().Set("Content-Type", "application/json")

		if !moved.Load() || req.Mode == "personal" {
			fmt.Fprint(w, `{"resolution_etag":"old","agents_md":"former instruction","files":[],"rules":[]}`)

			return
		}

		fmt.Fprint(
			w,
			`{"resolution_etag":"new","agents_md":"[Examples](docs/testing/doubles.md)","files":[{"path":"docs/testing/doubles.md","content":"guide"}],"rules":[{"name":"go.md","content":"[Examples][ex]\n\n[ex]: docs/testing/doubles.md#go \"Details\""}]}`,
		)
	})
	root := brainCheckout(t, &env)
	brainFile(t, root, ".brain.yaml", brainSyncProject+"outputs: {agents_md: "+brainGuide+"}\n")
	brainFile(t, root, brainGuide, "Manual introduction\n\n")
	brainExecute(t, env, "", exit.OK, "sync")
	moved.Store(true)
	brainFile(t, root, ".brain.yaml", brainSyncProject)
	brainExecute(t, env, "", exit.OK, "sync")

	if got := brainRead(t, root, brainGuide); !strings.HasPrefix(got, "Manual introduction\n\n") ||
		strings.Contains(got, "former instruction") || !strings.Contains(got, "\nguide\n") {
		t.Fatalf("a moved AGENTS destination was retired rather than updated in place: %q", got)
	}

	if got := brainRead(
		t,
		root,
		brainRuleDir+"/go.md",
	); !strings.Contains(
		got,
		`[ex]: ../../../docs/testing/doubles.md#go "Details"`,
	) {
		t.Fatalf("rule reference destination = %q", got)
	}

	brainExecute(t, env, "", exit.OK, "sync", "--check")
}

func TestBrainSyncRejectsPrivateContributions(t *testing.T) {
	env := brainFixture(t, func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Mode string `json:"mode"`
		}

		if err := sonic.ConfigDefault.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
		}

		w.Header().Set("Content-Type", "application/json")

		if req.Mode == "personal" {
			fmt.Fprint(
				w,
				`{"resolution_etag":"local","agents_md":"","files":[{"path":"docs/private.md","content":"private text"}],"rules":[]}`,
			)

			return
		}

		fmt.Fprint(w, `{"resolution_etag":"shared","agents_md":"shared","files":[],"rules":[]}`)
	})
	root := brainCheckout(t, &env)

	out, stderr := brainExecute(t, env, "", exit.Failure, "sync")
	if strings.Contains(out+stderr, "private text") {
		t.Fatal("sync disclosed a private contribution")
	}

	brainMissing(t, root, "AGENTS.md")
	brainMissing(t, root, "docs/private.md")
}

func TestBrainSyncRejectsUnsafeContributions(t *testing.T) {
	const file = `{"path":"docs/testing/doubles.md","content":"guide"}`

	for _, tc := range []struct {
		name, files, config, local string
		want                       exit.Code
	}{
		{"traversal", `{"path":"docs/../../outside.md","content":"x"}`, "", "", exit.Failure},
		{"asset traversal", `{"path":"docs/../outside.py","content":"x"}`, "", "", exit.Failure},
		{"invalid image", `{"path":"docs/bad.png","content":"bm90IHBuZw=="}`, "", "", exit.Failure},
		{"invalid script", `{"path":"docs/bad.sh","content":"bad\u0000script"}`, "", "", exit.Failure},
		{"ledger as rule directory", file, "outputs: {path_rules: Docs/.brain-assets.json}\n", "", exit.Usage},
		{"ledger as parent", file, "", "outputs: {local: docs/.brain-assets.json/local.md}\n", exit.Usage},
		{"root", `{"path":"AGENTS.md","content":"x"}`, "", "", exit.Failure},
		{"nested instructions", `{"path":"docs/agents.md","content":"x"}`, "", "", exit.Failure},
		{"duplicate", file + "," + file, "", "", exit.Failure},
		{"embedded marker", `{"path":"docs/ok.md","content":"<!-- hep-brain:rule docs/ok.md -->"}`, "", "", exit.Failure},
		{"agents alias", file, "outputs: {agents_md: Docs/testing/doubles.md}\n", "", exit.Usage},
		{"rules alias", file, "outputs: {path_rules: docs/testing}\n", "", exit.Usage},
		{"personal alias", file, "", "outputs: {local: docs/testing/doubles.md}\n", exit.Usage},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := brainFixture(t, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprintf(w, `{"resolution_etag":"t","agents_md":"update","files":[%s],"rules":[]}`, tc.files)
			})
			root := brainCheckout(t, &env)
			brainFile(t, root, ".brain.yaml", brainSyncProject+tc.config)
			brainFile(t, root, ".brain.local.yaml", tc.local)
			brainExecute(t, env, "", tc.want, "sync")
			brainMissing(t, root, "AGENTS.md")
			brainMissing(t, root, brainGuide)
		})
	}
}

func TestBrainSyncRejectsAmbiguousDestinations(t *testing.T) {
	for _, tc := range []struct {
		name, link, text string
		want             exit.Code
	}{
		{"ancestor symlink", "docs", "", exit.Usage},
		{"leaf symlink", brainGuide, "", exit.Usage},
		{"wrong owner", "", "<!-- hep-brain:begin etag=a -->\n<!-- hep-brain:file docs/other.md -->\nmanual\n<!-- hep-brain:end -->\n", exit.Conflict},
		{"anonymous block", "", "<!-- hep-brain:begin etag=a -->\nprivate\n<!-- hep-brain:end -->\n", exit.Conflict},
		{"missing end", "", "<!-- hep-brain:begin etag=a -->\nmanual\n", exit.Conflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := brainFixture(t, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprint(
					w,
					`{"resolution_etag":"t","agents_md":"update","files":[{"path":"LEARNINGS.md","content":"first"},{"path":"docs/testing/doubles.md","content":"guide"}],"rules":[]}`,
				)
			})
			root, outside := brainCheckout(t, &env), t.TempDir()
			brainFile(t, outside, brainGuide, "outside")

			if tc.link != "" {
				if err := os.MkdirAll(filepath.Dir(filepath.Join(root, tc.link)), 0o700); err != nil {
					t.Fatal(err)
				}

				if err := os.Symlink(filepath.Join(outside, tc.link), filepath.Join(root, tc.link)); err != nil {
					t.Fatal(err)
				}
			} else {
				brainFile(t, root, brainGuide, tc.text)
			}

			brainExecute(t, env, "", tc.want, "sync")
			brainMissing(t, root, "LEARNINGS.md")
			brainMissing(t, root, "AGENTS.md")

			if brainRead(t, outside, brainGuide) != "outside" ||
				tc.link == "" && brainRead(t, root, brainGuide) != tc.text {
				t.Fatal("an unsafe or ambiguous output was overwritten")
			}
		})
	}
}

func TestBrainSyncDoesNotLoseConcurrentEdits(t *testing.T) {
	var root atomic.Pointer[string]

	env := brainFixture(t, func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Mode string `json:"mode"`
		}
		if err := sonic.ConfigDefault.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
		}

		if req.Mode == "personal" {
			if err := os.WriteFile(
				filepath.Join(*root.Load(), brainGuide),
				[]byte("Edited while rendering"),
				0o600,
			); err != nil {
				t.Error(err)
			}
		}

		w.Header().Set("Content-Type", "application/json")

		if req.Mode == "personal" {
			fmt.Fprint(w, `{"resolution_etag":"local","agents_md":"","files":[],"rules":[]}`)

			return
		}

		fmt.Fprint(
			w,
			`{"resolution_etag":"t","agents_md":"update","files":[{"path":"docs/testing/doubles.md","content":"guide"}],"rules":[]}`,
		)
	})
	dir := brainCheckout(t, &env)
	root.Store(&dir)
	brainFile(t, dir, brainGuide, "Initial notes")
	brainExecute(t, env, "", exit.Conflict, "sync")
	brainMissing(t, dir, "AGENTS.md")

	if brainRead(t, dir, brainGuide) != "Edited while rendering" {
		t.Fatal("sync lost a concurrent edit")
	}
}
