package cli_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/hepdevorg/hep-cli/internal/cli"
	"github.com/hepdevorg/hep-cli/internal/exit"
)

// editBrainWriting is an editor that saves text over the draft.
func editBrainWriting(text string) func(context.Context, string, string) error {
	return func(_ context.Context, _ string, path string) error {
		return os.WriteFile(path, []byte(text), 0o600)
	}
}

// Regression (planning#476): after an expired comparison, capture dropped a
// judgment of a match that had gone and sent the capture again by itself.
func TestBrainCaptureNeverDropsAJudgmentToResubmit(t *testing.T) {
	t.Parallel()

	var calls atomic.Int32

	env := brainFixture(t, func(w http.ResponseWriter, r *http.Request) {
		switch calls.Add(1) {
		case 1:
			brainMemoryRequest(t, w, r, "capture")
			staleBrainCapture(w)
		case 2:
			// Only one of the two judged matches is still a match.
			brainMemoryRequest(t, w, r, "compare")
			fmt.Fprintf(w, `{"mode":"hybrid","comparison":"fresh","items":[%s]}`, brainCandidate)
		default:
			t.Error("capture was sent again without the dropped judgment")
			brainMemoryRequest(t, w, r, "capture")
			fmt.Fprint(w, brainRecorded)
		}
	})
	input := "{" + brainCapture + `,"comparison":"old","considered":[` + brainJudgment +
		`,{"id":"` + brainSessionID + `","revision":2,"relationship":"duplicate"}]}`

	_, stderr := brainExecute(t, env, input, exit.Conflict, "capture", "--stdin")
	if calls.Load() != 2 || !strings.Contains(stderr, "1 of your judgments") ||
		!strings.Contains(stderr, "nothing was saved") {
		t.Fatalf("calls=%d: %s", calls.Load(), stderr)
	}
}

const (
	revisionPath = "/me/learnings/refunds.md"
	revisionID   = "00000000-0000-7000-8000-000000000001"
	// newerHead is Brain's opaque head (planning#476); its ETag is it in quotes.
	newerHead = "aGVhZDoxOjM_v2-x"
	newerETag = `"` + newerHead + `"`
)

func revisionItem(head string) string {
	field := ""
	if head != "" {
		field = fmt.Sprintf(`,"head":%q`, head)
	}

	return fmt.Sprintf(`{"id":%q,"title":"Refunds","path":%q,"state":"accepted","revision":3%s,`+
		`"scope":{"path":"/people/me"},"rendered_body":"Check expiry.\n","document":"---\ntitle: Refunds\n---\n"}`,
		revisionID, revisionPath, field)
}

// Regression (planning#476): Brain's newer head is opaque; reading or
// changing an entry refused any tag but a number, and hep must send back
// exactly the tag it read, never a number it built.
func TestBrainRevisionTagsAreOpaque(t *testing.T) {
	t.Parallel()

	var sent atomic.Pointer[string]

	env := brainFixture(t, func(w http.ResponseWriter, r *http.Request) {
		match := r.Method + " " + r.URL.Path + " " + r.Header.Get("If-Match")
		sent.Store(&match)

		w.Header().Set("Content-Type", "application/json")

		switch r.Method + " " + r.URL.Path {
		case "GET /v1/vault" + revisionPath, "GET /v1/items/" + revisionID:
			w.Header().Set("ETag", newerETag)
			fmt.Fprint(w, revisionItem(newerHead))
		case "DELETE /v1/vault" + revisionPath:
			fmt.Fprintf(w, `{"id":%q,"state":"retired","revision":4,"head":"later-4"}`, revisionID)
		case "POST /v1/items/" + revisionID + ":confirm":
			w.WriteHeader(http.StatusNoContent)
		case "PUT /v1/vault" + revisionPath:
			// Newer Brain: the head in the body replaces the ETag.
			fmt.Fprintf(w, `{"id":%q,"revision":4,"state":"accepted","head":"later-4"}`, revisionID)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	})

	out, _ := brainExecute(t, env, "", exit.OK, "show", revisionID)
	if !strings.Contains(out, "ETag: "+newerETag) {
		t.Fatalf("show = %q", out)
	}

	out, _ = brainExecute(t, env, "", exit.OK, "show", revisionID, "--json")
	if !strings.Contains(out, `"etag":"\"`+newerHead+`\""`) || !strings.Contains(out, `"head":"`+newerHead+`"`) {
		t.Fatalf("show --json = %s", out)
	}

	// A head as Brain's JSON gives it, and the ETag as its header gives it.
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"retire", revisionPath, "--if-match", newerHead}, "DELETE /v1/vault" + revisionPath + " " + newerETag},
		{[]string{"confirm", revisionID, "--if-match", newerETag}, "POST /v1/items/" + revisionID + ":confirm " +
			newerETag},
		{[]string{"confirm", revisionPath, "--if-match", newerETag}, "POST /v1/items/" + revisionID + ":confirm " +
			newerETag},
	} {
		brainExecute(t, env, "", exit.OK, tc.args...)

		if got := *sent.Load(); got != tc.want {
			t.Errorf("%v sent %q, want %q", tc.args, got, tc.want)
		}
	}

	out, _ = brainExecute(t, env, "changed", exit.OK, "write", revisionPath, "--if-match", newerHead, "--json")
	if got := *sent.Load(); got != "PUT /v1/vault"+revisionPath+" "+newerETag ||
		!strings.Contains(out, `"head":"later-4"`) {
		t.Fatalf("write sent %q and printed %s", got, out)
	}

	// Today's numeric form is opaque too, and sent back as given.
	brainExecute(t, env, "", exit.OK, "confirm", revisionID, "--if-match", `"3"`)

	if got := *sent.Load(); got != "POST /v1/items/"+revisionID+":confirm \"3\"" {
		t.Errorf("today's tag was rewritten: %q", got)
	}

	for _, wrong := range []string{`"a,b"`, `"a"b"`, "", `"`} {
		brainExecute(t, env, "", exit.Usage, "retire", revisionPath, "--if-match", wrong)
	}
}

// Regression (planning#476): retire, confirm and restore acted on whatever
// revision was current. A person is now shown it and asked; a script states it.
func TestBrainLifecycleStatesTheRevisionShown(t *testing.T) {
	t.Parallel()

	var deletes atomic.Int64

	var sentMatch atomic.Pointer[string]

	env := brainFixture(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		switch r.Method + " " + r.URL.Path {
		case "GET /v1/vault" + revisionPath:
			w.Header().Set("ETag", `"3"`)
			fmt.Fprint(w, revisionItem(""))
		case "DELETE /v1/vault" + revisionPath:
			deletes.Add(1)

			match := r.Header.Get("If-Match")
			sentMatch.Store(&match)
			fmt.Fprintf(w, `{"id":%q,"state":"retired","revision":4}`, revisionID)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	})

	// A script: no terminal, no --if-match, no request at all.
	_, stderr := brainExecute(t, env, "y\n", exit.Usage, "retire", revisionPath)
	if !strings.Contains(stderr, "--if-match") || deletes.Load() != 0 {
		t.Fatalf("unstated retire = %q, %d deletes", stderr, deletes.Load())
	}

	env.Terminal = func(any) bool { return true }

	_, stderr = brainExecute(t, env, "n\n", exit.OK, "retire", revisionPath)
	if deletes.Load() != 0 || !strings.Contains(stderr, "Refunds") || !strings.Contains(stderr, `ETag "3"`) ||
		!strings.Contains(stderr, "Retire this revision?") {
		t.Fatalf("declined retire = %q, %d deletes", stderr, deletes.Load())
	}

	brainExecute(t, env, "y\n", exit.OK, "retire", revisionPath)

	if deletes.Load() != 1 || *sentMatch.Load() != `"3"` {
		t.Fatalf("confirmed retire sent %d deletes, If-Match %q", deletes.Load(), *sentMatch.Load())
	}
}

// Regression (planning#476): write without --if-match replaced whatever was
// at the path; it now only creates, and says how to replace.
func TestBrainWriteWithoutIfMatchOnlyCreates(t *testing.T) {
	t.Parallel()

	var puts atomic.Int64

	env := brainFixture(t, func(w http.ResponseWriter, r *http.Request) {
		puts.Add(1)

		if _, err := io.ReadAll(r.Body); err != nil || r.Header.Get("If-None-Match") != "*" ||
			r.Header.Get("If-Match") != "" {
			t.Errorf("write without --if-match sent If-None-Match %q, If-Match %q",
				r.Header.Get("If-None-Match"), r.Header.Get("If-Match"))
		}

		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(http.StatusConflict)
		fmt.Fprint(w, `{"code":"exists","detail":"`+brainFixtureKey+`"}`)
	})

	// Brain says exists for a taken path and for a document whose id is
	// another entry's (`cat A | write B`): the message names both.
	_, stderr := brainExecute(t, env, "note", exit.Conflict, "write", revisionPath)
	if puts.Load() != 1 || !strings.Contains(stderr, "an entry is already there") ||
		!strings.Contains(stderr, "id belongs to another entry") || !strings.Contains(stderr, "nothing was saved") ||
		!strings.Contains(stderr, "hep brain show "+revisionPath) {
		t.Fatalf("existing path = %q after %d writes", stderr, puts.Load())
	}
}

// Review of hep-cli#202: promote without a stated revision read the source and
// captured it at the wider scope in one run, so text its author never read
// could go live. It now stops after the comparison with the revision it read.
func TestBrainPromoteWithoutARevisionStopsAfterComparing(t *testing.T) {
	t.Parallel()

	var calls atomic.Int32

	env := brainFixture(t, func(w http.ResponseWriter, r *http.Request) {
		switch calls.Add(1) {
		case 1:
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("ETag", `"4"`)
			fmt.Fprintf(w, `{"id":%q,"path":%q,"scope":{"path":"/teams/payments"},"revision":4,`+
				`"document":"---\ntitle: Amounts\n---\nUse minor units.\n"}`, brainItemID, brainItemPath)
		case 2:
			brainMemoryRequest(t, w, r, "compare")
			fmt.Fprint(w, `{"mode":"hybrid","comparison":"empty","items":[]}`)
		default:
			t.Error("promote captured a source revision nobody stated")
			brainMemoryRequest(t, w, r, "capture")
			fmt.Fprint(w, brainRecorded)
		}
	})

	out, stderr := brainExecute(t, env, brainPromote, exit.Conflict,
		"capture", "--from", brainItemPath, "--to", "/company", "--stdin", "--json")
	if calls.Load() != 2 || !strings.Contains(out, `"status":"needs_reconsideration"`) ||
		!strings.Contains(out, `"source_revision":4`) || !strings.Contains(stderr, "nothing was saved") {
		t.Fatalf("calls=%d out=%s stderr=%s", calls.Load(), out, stderr)
	}
}

// Review of hep-cli#202: an edit kept its draft only when Brain answered 409;
// any other failure, a dropped connection included, lost the work.
func TestBrainEditKeepsTheDraftOnEveryFailure(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		status int
		code   string
	}{
		{"bad tag", http.StatusBadRequest, "invalid_request"},
		{"refused document", http.StatusUnprocessableEntity, "invalid_document"},
		{"unavailable", http.StatusServiceUnavailable, "unavailable"},
		{"connection dropped", 0, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			env := brainFixture(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet {
					w.Header().Set("Content-Type", "text/markdown")
					w.Header().Set("ETag", `"3"`)
					fmt.Fprint(w, "---\ntitle: Refunds\n---\nold\n")

					return
				}

				if tc.status == 0 {
					conn, _, err := http.NewResponseController(w).Hijack()
					if err == nil {
						err = conn.Close()
					}

					if err != nil {
						t.Error(err)
					}

					return
				}

				w.Header().Set("Content-Type", "application/problem+json")
				w.WriteHeader(tc.status)
				fmt.Fprintf(w, `{"code":%q}`, tc.code)
			})
			env.Source["EDITOR"] = "fixture-editor"
			env.Terminal = func(any) bool { return true }
			env.EditBrain = editBrainWriting("---\ntitle: Refunds\n---\nmy careful edit\n")

			var out, stderr bytes.Buffer

			env.Stdin, env.Stdout, env.Stderr = strings.NewReader(""), &out, &stderr
			if code := cli.Execute(t.Context(), &env, []string{"brain", "--qa", "edit", revisionPath}); code == 0 {
				t.Fatalf("a failed edit exited 0: %s", stderr.String())
			}

			requireKeptDraft(t, stderr.String())
		})
	}
}

// removeKeptDraft finds the draft hep says it kept, removes its private
// directory and returns the draft's path.
func removeKeptDraft(t *testing.T, stderr string) string {
	t.Helper()

	_, kept, found := strings.Cut(stderr, "your draft is in ")
	if kept = strings.TrimSpace(kept); !found || filepath.Base(kept) != "draft.md" {
		t.Fatalf("draft not kept: %q", stderr)
	}

	if err := os.RemoveAll(filepath.Dir(kept)); err != nil {
		t.Error(err)
	}

	return kept
}

// requireKeptDraft checks the draft hep says it kept, then removes it.
func requireKeptDraft(t *testing.T, stderr string) {
	t.Helper()

	_, kept, _ := strings.Cut(stderr, "your draft is in ")

	data, err := os.ReadFile(strings.TrimSpace(kept))
	if err != nil || !strings.Contains(string(data), "my careful edit") {
		t.Fatalf("draft not kept: %q (%v)", stderr, err)
	}

	removeKeptDraft(t, stderr)
}

// Review of hep-cli#202: a draft was lost before the save started, when the
// editor failed after saving or the draft was over Brain's limit.
func TestBrainEditKeepsTheDraftBeforeSaving(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		editor func(context.Context, string, string) error
	}{
		{"editor fails after saving", func(ctx context.Context, editor, path string) error {
			if err := editBrainWriting("---\ntitle: Refunds\n---\nmy careful edit\n")(ctx, editor, path); err != nil {
				return err
			}

			return errors.New("editor exited 1")
		}},
		{"draft over the limit", editBrainWriting("---\ntitle: Refunds\n---\nmy careful edit\n" +
			strings.Repeat("x", 1<<20))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			env := brainFixture(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet {
					t.Error("a draft that never left the editor was sent")
				}

				w.Header().Set("Content-Type", "text/markdown")
				w.Header().Set("ETag", `"3"`)
				fmt.Fprint(w, "---\ntitle: Refunds\n---\nold\n")
			})
			env.Source["EDITOR"] = "fixture-editor"
			env.Terminal = func(any) bool { return true }
			env.EditBrain = tc.editor

			var out, stderr bytes.Buffer

			env.Stdin, env.Stdout, env.Stderr = strings.NewReader(""), &out, &stderr
			if code := cli.Execute(t.Context(), &env, []string{"brain", "--qa", "edit", revisionPath}); code == 0 {
				t.Fatalf("a failed edit exited 0: %s", stderr.String())
			}

			requireKeptDraft(t, stderr.String())
		})
	}
}

// Review of hep-cli#202: a tag hep compares itself, such as today's "3" after
// heads ship, was called a change to the entry.
func TestBrainLocalTagMismatchNamesBothReasons(t *testing.T) {
	t.Parallel()

	var changes atomic.Int64

	env := brainFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			changes.Add(1)
		}

		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("ETag", newerETag)

		if strings.HasPrefix(r.URL.Path, "/v1/vault/teams/") {
			fmt.Fprintf(w, `{"id":%q,"path":%q,"scope":{"path":"/teams/payments"},"revision":4,"head":%q,`+
				`"document":"---\ntitle: Amounts\n---\nUse minor units.\n"}`, brainItemID, brainItemPath, newerHead)

			return
		}

		fmt.Fprint(w, revisionItem(newerHead))
	})

	for _, args := range [][]string{
		{"confirm", revisionPath, "--if-match", `"3"`},
		{"capture", "--from", brainItemPath, "--to", "/company", "--stdin", "--if-match", `"4"`},
	} {
		_, stderr := brainExecute(t, env, brainPromote, exit.Conflict, args...)
		if !strings.Contains(stderr, "doesn't match the current one") ||
			!strings.Contains(stderr, "from before a Brain update") || strings.Contains(stderr, "withdrawn") {
			t.Errorf("%v: %s", args, stderr)
		}
	}

	if changes.Load() != 0 {
		t.Errorf("%d changes sent", changes.Load())
	}
}

// Review of hep-cli#202: Brain refuses a key with a space, and hep blamed the
// revision tag.
func TestBrainWriteRefusesAKeyWithASpace(t *testing.T) {
	t.Parallel()

	env := brainFixture(t, func(http.ResponseWriter, *http.Request) { t.Error("a refused key reached Brain") })

	brainExecute(t, env, "note", exit.Usage, "write", revisionPath, "--idempotency-key", "my key",
		"--if-match", `"3"`)
}

// Review of hep-cli#202: refusals that hep explained untruly.
func TestBrainRefusalsAreTrue(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name, code string
		status     int
		args, want []string
	}{
		{
			"tagged write whose id is another entry's", "id_mismatch", http.StatusConflict,
			[]string{"write", revisionPath, "--if-match", `"3"`},
			[]string{"id belongs to another entry", "nothing was saved"},
		},
		{
			"tagged write over a withdrawn entry keeping its id", "exists", http.StatusConflict,
			[]string{"write", revisionPath, "--if-match", `"3"`},
			[]string{"Remove the id", "same --if-match", "nothing was saved"},
		},
		{
			"restore of an entry that isn't retired", "stale_revision", http.StatusConflict,
			[]string{"restore", revisionID, "--if-match", `"3"`},
			[]string{"couldn't be restored", "isn't retired", "Nothing was saved"},
		},
		{
			"write over a withdrawn entry", "stale_revision", http.StatusConflict,
			[]string{"write", revisionPath, "--if-match", `"3"`},
			[]string{"withdrawn", "Nothing was saved"},
		},
		{
			"old tag sent to the newer Brain", "invalid_request", http.StatusBadRequest,
			[]string{"retire", revisionPath, "--if-match", `"3"`},
			[]string{"isn't one this Brain gave", "hep brain show " + revisionPath, "Nothing was saved"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			env := brainFixture(t, func(w http.ResponseWriter, r *http.Request) {
				if _, err := io.ReadAll(r.Body); err != nil {
					t.Error(err)
				}

				w.Header().Set("Content-Type", "application/problem+json")
				w.WriteHeader(tc.status)
				fmt.Fprintf(w, `{"code":%q}`, tc.code)
			})

			_, stderr := brainExecute(t, env, "note", exit.Conflict, tc.args...)
			for _, want := range tc.want {
				if !strings.Contains(stderr, want) {
					t.Errorf("stderr lacks %q: %s", want, stderr)
				}
			}

			if strings.Contains(stderr, "already there") && slices.Contains(tc.args, "--if-match") {
				t.Errorf("a tagged write was told it lacked --if-match: %s", stderr)
			}
		})
	}

	t.Run("conflicts of commands without --if-match don't mention an ETag", func(t *testing.T) {
		t.Parallel()

		env := brainFixture(t, func(w http.ResponseWriter, r *http.Request) {
			brainMemoryRequest(t, w, r, "capture")
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(http.StatusConflict)
			fmt.Fprint(w, `{"code":"stale_revision"}`)
		})

		input := "{" + brainCapture + `,"comparison":"old","considered":[` + brainJudgment + `]}`
		if _, stderr := brainExecute(t, env, input, exit.Conflict, "capture", "--stdin"); strings.Contains(stderr,
			"ETag") || strings.Contains(stderr, "--if-match") {
			t.Errorf("capture conflict points at a tag it can't take: %s", stderr)
		}
	})
}

// brains#83: creating a personal entry where one was withdrawn is refused
// with the withdrawn entry; hep says how to create there anyway, never
// resends, and never prints Brain's detail text.
func TestBrainWriteOverAWithdrawnEntry(t *testing.T) {
	t.Parallel()

	entry := func(state string) string {
		return fmt.Sprintf(`[{"item_id":%q,"path":%q,"revision":5,"state":%q}]`, revisionID, revisionPath, state)
	}

	// hep brain restore works only on a retired entry (or a suspended rule):
	// it is suggested only for a retired one.
	for _, tc := range []struct {
		name, changes  string
		want, unwanted []string
	}{
		{
			"retired", entry("retired"),
			[]string{
				"withdrawn, replaced or has expired", "ID " + revisionID, "revision 5",
				"hep brain show " + revisionID, "hep brain restore " + revisionID,
				"hep brain write " + revisionPath + " --if-match", "no id",
			},
			nil,
		},
		{
			"expired, still accepted", entry("accepted"),
			[]string{"hep brain show " + revisionID, "hep brain write " + revisionPath + " --if-match"},
			[]string{"hep brain restore"},
		},
		{
			"superseded", entry("superseded"),
			[]string{"hep brain show " + revisionID},
			[]string{"hep brain restore"},
		},
		{
			"without a usable entry",
			`[{"item_id":"not an id","path":"/etc/../x","revision":0,"state":"retired"}]`,
			[]string{"withdrawn, replaced or has expired", "hep brain write " + revisionPath + " --if-match", "no id"},
			[]string{"hep brain restore"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var puts atomic.Int64

			env := brainFixture(t, func(w http.ResponseWriter, r *http.Request) {
				puts.Add(1)

				if _, err := io.ReadAll(r.Body); err != nil {
					t.Error(err)
				}

				w.Header().Set("Content-Type", "application/problem+json")
				w.WriteHeader(http.StatusConflict)
				fmt.Fprintf(w, `{"code":"withdrawn","detail":"SERVER-DETAIL","changes":%s}`, tc.changes)
			})

			_, stderr := brainExecute(t, env, "note", exit.Conflict, "write", revisionPath)
			if puts.Load() != 1 || strings.Contains(stderr, "SERVER-DETAIL") || strings.Contains(stderr, "not an id") {
				t.Errorf("%d writes, stderr %s", puts.Load(), stderr)
			}

			for _, want := range append(tc.want, "Nothing was saved") {
				if !strings.Contains(stderr, want) {
					t.Errorf("stderr lacks %q: %s", want, stderr)
				}
			}

			for _, unwanted := range tc.unwanted {
				if strings.Contains(stderr, unwanted) {
					t.Errorf("stderr suggests %q: %s", unwanted, stderr)
				}
			}
		})
	}
}

// Review of hep-cli#202: removing the id from a tagged write still replaces
// the entry at the path; the advice said it saved a new entry.
func TestBrainIDMismatchSaysTheEntryIsReplaced(t *testing.T) {
	t.Parallel()

	env := brainFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if _, err := io.ReadAll(r.Body); err != nil {
			t.Error(err)
		}

		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(http.StatusConflict)
		fmt.Fprint(w, `{"code":"id_mismatch"}`)
	})

	_, stderr := brainExecute(t, env, "note", exit.Conflict, "write", revisionPath, "--if-match", `"3"`)
	if !strings.Contains(stderr, "either way this replaces the entry at "+revisionPath) ||
		strings.Contains(stderr, "save a new entry") {
		t.Errorf("id_mismatch: %s", stderr)
	}
}

// Review of hep-cli#202: an import that reused withdrawn entries' paths
// listed them only in --json.
func TestBrainImportNamesWithdrawnEntriesItReplaced(t *testing.T) {
	t.Parallel()

	const other = "00000000-0000-7000-8000-000000000002"

	vault := t.TempDir()
	writeBrainTransferFixture(t, vault, "note.md", "# Payments\n")
	mapping := writeBrainTransferFixture(t, t.TempDir(), "map.yaml",
		"mappings:\n- directory: .\n  scope: /teams/payments\n  kind: learning\n")

	env := brainFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if _, err := io.ReadAll(r.Body); err != nil {
			t.Error(err)
		}

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		fmt.Fprintf(w, `{"id":%q,"created":2,"updated":0,"proposed":0,"duplicate":0,"skipped":0,"unresolved":0,`+
			`"created_at":"2026-12-23T19:00:00Z","withdrawn":[%q,%q,"not an id"]}`, revisionID, revisionID, other)
	})

	out, _ := brainExecute(t, env, "", exit.OK, "import", "obsidian", vault, "--map", mapping)
	for _, want := range []string{"2 created", "hep brain show " + revisionID, "hep brain show " + other} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q: %s", want, out)
		}
	}

	if strings.Contains(out, "not an id") {
		t.Errorf("printed an unchecked ID: %s", out)
	}
}

// Review of hep-cli#202: in a terminal, restore asked about an entry Brain
// can't restore; the prompt showed no text or revision number.
func TestBrainLifecyclePromptShowsTheText(t *testing.T) {
	t.Parallel()

	var posts atomic.Int64

	state := atomic.Pointer[string]{}
	accepted, retired := "accepted", "retired"
	state.Store(&accepted)

	env := brainFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			posts.Add(1)
			w.WriteHeader(http.StatusNoContent)

			return
		}

		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("ETag", `"3"`)
		fmt.Fprint(w, strings.Replace(revisionItem(""), `"accepted"`, `"`+*state.Load()+`"`, 1))
	})
	env.Terminal = func(any) bool { return true }

	_, stderr := brainExecute(t, env, "y\n", exit.Conflict, "restore", revisionID)
	if posts.Load() != 0 || strings.Contains(stderr, "Restore this revision?") || !strings.Contains(stderr,
		"is accepted") {
		t.Fatalf("restore of an accepted entry asked or sent: %s", stderr)
	}

	_, stderr = brainExecute(t, env, "n\n", exit.OK, "confirm", revisionID)
	if !strings.Contains(stderr, "Check expiry.") || !strings.Contains(stderr, "revision 3") ||
		!strings.Contains(stderr, "hep brain show "+revisionID) {
		t.Fatalf("confirm prompt lacks the text, revision or show command: %s", stderr)
	}

	state.Store(&retired)
	brainExecute(t, env, "n\n", exit.OK, "restore", revisionID)

	suspended := "suspended"
	state.Store(&suspended)

	_, stderr = brainExecute(t, env, "n\n", exit.OK, "restore", revisionID)
	if !strings.Contains(stderr, "suspended rule back in force") || strings.Contains(stderr, "retired item") {
		t.Errorf("suspended restore prompt: %s", stderr)
	}
}

// Review of hep-cli#202: confirm --json lost the revision today's Brain
// gives, and write --json against a newer Brain gave a head but no etag.
func TestBrainJSONReceiptsKeepTheirFields(t *testing.T) {
	t.Parallel()

	env := brainFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			w.WriteHeader(http.StatusNoContent)

			return
		}

		if _, err := io.ReadAll(r.Body); err != nil {
			t.Error(err)
		}

		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"id":%q,"revision":4,"state":"accepted","head":%q}`, revisionID, newerHead)
	})

	out, _ := brainExecute(t, env, "", exit.OK, "confirm", revisionID, "--if-match", `"3"`, "--json")
	if !strings.Contains(out, `"revision":3`) {
		t.Errorf("confirm --json with today's tag = %s", out)
	}

	out, _ = brainExecute(t, env, "", exit.OK, "confirm", revisionID, "--if-match", newerHead, "--json")
	if strings.Contains(out, `"revision"`) || !strings.Contains(out, newerHead) {
		t.Errorf("confirm --json with a head = %s", out)
	}

	out, _ = brainExecute(t, env, "note", exit.OK, "write", revisionPath, "--json")
	if !strings.Contains(out, `"etag":"\"`+newerHead+`\""`) {
		t.Errorf("write --json lacks etag from head: %s", out)
	}
}

// Regression (planning#476): a 428 read "Brain could not complete the
// request", and a 409 gave no way forward. Neither is ever retried.
func TestBrainChangeRefusalsSayWhatToDo(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		status    int
		code      string
		args      []string
		want      []string
		requests  int64
		wantDraft bool
	}{
		{
			http.StatusPreconditionRequired, "revision_required",
			[]string{"retire", revisionPath, "--if-match", `"3"`},
			[]string{
				"which revision of " + revisionPath + " you read", "nothing was saved",
				"hep brain show " + revisionPath,
			},
			1, false,
		},
		{
			http.StatusConflict, "stale_revision",
			[]string{"retire", revisionPath, "--if-match", `"3"`},
			[]string{
				revisionPath + " changed since you read it", "Nothing was saved",
				"hep brain show " + revisionPath + " --revisions",
			},
			1, false,
		},
		{
			http.StatusConflict, "stale_revision",
			[]string{"write", revisionPath, "--if-match", newerHead},
			[]string{revisionPath + " changed since you read it", "Nothing was saved"},
			1, false,
		},
	} {
		t.Run(tc.code+" "+tc.args[0], func(t *testing.T) {
			t.Parallel()

			var requests atomic.Int64

			env := brainFixture(t, func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)

				if _, err := io.ReadAll(r.Body); err != nil {
					t.Error(err)
				}

				w.Header().Set("Content-Type", "application/problem+json")
				w.WriteHeader(tc.status)
				fmt.Fprintf(w, `{"code":%q,"detail":"`+brainFixtureKey+`"}`, tc.code)
			})

			_, stderr := brainExecute(t, env, "changed", exit.Conflict, tc.args...)
			if requests.Load() != tc.requests {
				t.Errorf("%d requests, want %d (never a retry)", requests.Load(), tc.requests)
			}

			for _, want := range tc.want {
				if !strings.Contains(stderr, want) {
					t.Errorf("stderr lacks %q: %s", want, stderr)
				}
			}
		})
	}
}

// Regression (planning#476): an edit Brain refused because the entry moved
// lost the person's draft.
func TestBrainEditKeepsARefusedDraft(t *testing.T) {
	t.Parallel()

	env := brainFixture(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			w.Header().Set("Content-Type", "text/markdown")
			w.Header().Set("ETag", newerETag)
			fmt.Fprint(w, "---\ntitle: Refunds\n---\nold\n")
		case http.MethodPut:
			if r.Header.Get("If-Match") != newerETag {
				t.Errorf("edit sent If-Match %q, not the tag it read", r.Header.Get("If-Match"))
			}

			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(http.StatusConflict)
			fmt.Fprint(w, `{"code":"stale_revision"}`)
		}
	})
	env.Source["EDITOR"] = "fixture-editor"
	env.Terminal = func(any) bool { return true }
	env.EditBrain = editBrainWriting("---\ntitle: Refunds\n---\nmy careful edit\n")

	_, stderr := brainExecute(t, env, "", exit.Conflict, "edit", revisionPath)
	requireKeptDraft(t, stderr)
}
