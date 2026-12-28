package cli_test

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/hepdevorg/hep-cli/internal/cli"
	"github.com/hepdevorg/hep-cli/internal/config"
	"github.com/hepdevorg/hep-cli/internal/exit"
)

// fileTakenFiles is a file_taken refusal's files: one owned, one planned by a
// pending change, one whose owner the caller can't read, and one name hep
// can't vouch for.
const fileTakenFiles = `[{"path":"docs/payments.md","entry":"/company/learnings/payments.md"},` +
	`{"path":"docs/refunds.md","entry":"/teams/payments/learnings/refunds.md","planned":true},` +
	`{"path":"docs/hidden.md"},` +
	`{"path":"docs/../evil\u001b[31m.md","entry":"/x/../y"}]`

// brains#75: one entry per file. A write that names a file another entry
// owns was refused with no word of which file or what to do.
func TestBrainFileTakenNamesTheFileAndWhatToDo(t *testing.T) {
	t.Parallel()

	promote := strings.TrimSuffix(brainPromote, "}") + `,"source_revision":4,"comparison":"empty","considered":[]}`
	capture := "{" + brainCapture + `,"comparison":"old","considered":[` + brainJudgment + `]}`

	vault := t.TempDir()
	writeBrainTransferFixture(t, vault, "note.md", "# Payments\n<!-- brain:file docs/payments.md -->\n")
	mapping := writeBrainTransferFixture(t, t.TempDir(), "map.yaml",
		"mappings:\n- directory: .\n  scope: /teams/payments\n  kind: learning\n")

	for _, tc := range []struct {
		name, input string
		args        []string
	}{
		{"write", "---\ntitle: Payments\n---\n<!-- brain:file docs/payments.md -->\n", []string{
			"write",
			"/me/learnings/payments.md",
		}},
		{"capture", capture, []string{"capture", "--stdin"}},
		{"promote", promote, []string{"capture", "--from", brainItemPath, "--to", "/company", "--stdin"}},
		{"import", "", []string{"import", "obsidian", vault, "--map", mapping}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var refusals atomic.Int64

			env := brainFixture(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet {
					w.Header().Set("Content-Type", "application/json")
					w.Header().Set("ETag", `"4"`)
					fmt.Fprintf(w, `{"id":%q,"path":%q,"scope":{"path":"/teams/payments"},"revision":4,`+
						`"document":"---\ntitle: Amounts\n---\nUse minor units.\n"}`, brainItemID, brainItemPath)

					return
				}

				refusals.Add(1)

				if _, err := io.ReadAll(r.Body); err != nil {
					t.Error(err)
				}

				w.Header().Set("Content-Type", "application/problem+json")
				w.WriteHeader(http.StatusConflict)
				fmt.Fprintf(w, `{"code":"file_taken","detail":"SERVER-DETAIL","files":%s}`, fileTakenFiles)
			})

			_, stderr := brainExecute(t, env, tc.input, exit.Conflict, tc.args...)
			if refusals.Load() != 1 {
				t.Errorf("%d refused requests, want exactly 1", refusals.Load())
			}

			for _, want := range []string{
				"docs/payments.md belongs to /company/learnings/payments.md",
				"docs/refunds.md is planned by a pending change to /teams/payments/learnings/refunds.md",
				"The file name docs/hidden.md is taken.", "1 more file name is taken.",
				"Nothing was saved", "Revise the entry that has the file, or give yours another name",
			} {
				if !strings.Contains(stderr, want) {
					t.Errorf("stderr lacks %q: %s", want, stderr)
				}
			}

			if strings.Contains(stderr, "SERVER-DETAIL") || strings.Contains(stderr, "evil") ||
				strings.Contains(stderr, "/x/../y") || strings.Contains(stderr, "can't read") {
				t.Errorf("printed server text, an unchecked name or a hidden owner: %s", stderr)
			}
		})
	}
}

// Review of hep-cli#206: a file Brain names no entry for (a reserved export
// name, or a pending change the caller can't read) is only taken; hep must
// not point at an entry to revise. An entry names up to 32 files: none is
// dropped without a word.
func TestBrainFileTakenWithoutAnOwnerIsOnlyTaken(t *testing.T) {
	t.Parallel()

	files := []string{
		`{"path":"docs/brain/0190b2f4-6c1d-7a3e-9b2f-0a1b2c3d4e5f.md"}`,
		`{"path":"docs/x.md","planned":true}`,
	}
	for i := range 34 {
		files = append(files, fmt.Sprintf(`{"path":"docs/more-%d.md"}`, i))
	}

	env := brainFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if _, err := io.ReadAll(r.Body); err != nil {
			t.Error(err)
		}

		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(http.StatusConflict)
		fmt.Fprintf(w, `{"code":"file_taken","files":[%s]}`, strings.Join(files, ","))
	})

	_, stderr := brainExecute(t, env, "note", exit.Conflict, "write", "/me/learnings/payments.md")
	for _, want := range []string{
		"The file name docs/brain/0190b2f4-6c1d-7a3e-9b2f-0a1b2c3d4e5f.md is taken.",
		"The file name docs/x.md is taken.", "The file name docs/more-29.md is taken.", "4 more file names are taken.",
		"Nothing was saved. Give yours another name.",
	} {
		if !strings.Contains(stderr, want) {
			t.Errorf("stderr lacks %q: %s", want, stderr)
		}
	}

	if strings.Contains(stderr, "Revise") || strings.Contains(stderr, "belongs to") {
		t.Errorf("pointed at an entry Brain didn't name: %s", stderr)
	}
}

// Review of hep-cli#206: `hep brain api POST /v1/render` read a refused
// export as "check its frontmatter and path".
func TestBrainAPIRenderFileTakenIsBlocked(t *testing.T) {
	t.Parallel()

	env := brainFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if _, err := io.ReadAll(r.Body); err != nil {
			t.Error(err)
		}

		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(http.StatusUnprocessableEntity)
		fmt.Fprint(w, `{"code":"file_taken","files":[{"path":"docs/a.md","entry":"/company/learnings/a.md"},`+
			`{"path":"docs/a.md","entry":"/company/learnings/b.md"}]}`)
	})

	_, stderr := brainExecute(t, env, `{"project":"widgets"}`, exit.Blocked, "api", "POST", "/v1/render", "--stdin")
	if !strings.Contains(stderr, "docs/a.md belongs to both /company/learnings/a.md and /company/learnings/b.md") ||
		!strings.Contains(stderr, "Nothing was exported") || strings.Contains(stderr, "frontmatter") {
		t.Errorf("api render: %s", stderr)
	}
}

// brains#75: an export where two entries put the same file read "check the
// project and filters", which is not what is wrong. It is blocked (exit 6),
// not out of date (exit 4): running sync would fail the same way.
func TestBrainSyncFileTakenNamesBothEntries(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := io.ReadAll(r.Body); err != nil {
			t.Error(err)
		}

		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(http.StatusUnprocessableEntity)
		fmt.Fprint(w, `{"code":"file_taken","detail":"SERVER-DETAIL","files":[`+
			`{"path":"docs/payments.md","entry":"/company/learnings/a.md"},`+
			`{"path":"docs/payments.md","entry":"/projects/widgets/learnings/b.md"}]}`)
	}))
	t.Cleanup(server.Close)

	env := cli.Env{Source: config.Source{
		"HOME": t.TempDir(), "HEP_BRAIN_API_URL": server.URL, "HEP_BRAIN_API_KEY": "invalid workspace key",
		"HEP_BRAIN_RENDER_TOKEN": brainRenderKey, "GITHUB_REPOSITORY_ID": "4231",
	}}
	root := brainCheckout(t, &env)
	brainFile(t, root, ".brain.yaml", brainSyncConfig)

	_, stderr := brainExecute(t, env, "", exit.Blocked, "sync", "--check")
	for _, want := range []string{
		"docs/payments.md belongs to both /company/learnings/a.md and /projects/widgets/learnings/b.md",
		"Nothing was exported", "Revise one of the entries to use another name",
	} {
		if !strings.Contains(stderr, want) {
			t.Errorf("stderr lacks %q: %s", want, stderr)
		}
	}

	if strings.Contains(stderr, "SERVER-DETAIL") || strings.Contains(stderr, "filters") {
		t.Errorf("sync stderr: %s", stderr)
	}
}
