package cli_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"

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

	_, stderr := brainExecute(t, env, "note", exit.Conflict, "write", revisionPath)
	if puts.Load() != 1 || !strings.Contains(stderr, "already at "+revisionPath) ||
		!strings.Contains(stderr, "nothing was saved") || !strings.Contains(stderr, "hep brain show "+revisionPath) {
		t.Fatalf("existing path = %q after %d writes", stderr, puts.Load())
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

	_, kept, found := strings.Cut(stderr, "Your edited draft is in ")
	kept = strings.TrimSuffix(strings.TrimSpace(kept), ".")

	data, err := os.ReadFile(kept) //nolint:gosec // the path hep printed.
	if !found || err != nil || !strings.Contains(string(data), "my careful edit") {
		t.Fatalf("draft not kept: %q (%v)", stderr, err)
	}

	if err := os.Remove(kept); err != nil {
		t.Error(err)
	}
}
