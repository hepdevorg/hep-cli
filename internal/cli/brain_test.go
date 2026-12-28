package cli_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/hepdevorg/hep-cli/internal/cli"
	"github.com/hepdevorg/hep-cli/internal/config"
	"github.com/hepdevorg/hep-cli/internal/exit"
)

var brainFixtureKey = "hep_" + strings.Repeat("b", 88)

func brainFixture(t *testing.T, handler http.HandlerFunc) cli.Env {
	t.Helper()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+brainFixtureKey || len(r.Header.Values("Authorization")) != 1 ||
			r.Header.Get("X-API-Key") != "" ||
			r.Header.Get("Cookie") != "" ||
			r.URL.Query().Has("access_token") {
			t.Error("incorrect Brain credential headers")
		}

		handler(w, r)
	}))
	t.Cleanup(server.Close)
	home := t.TempDir()

	return cli.Env{
		AccountHome: home,
		Source:      config.Source{"HOME": home, "HEP_BRAIN_API_URL": server.URL, "HEP_BRAIN_API_KEY": brainFixtureKey},
		Keyring:     memRing{secrets: map[string]string{}},
	}
}

func brainExecute(t *testing.T, env cli.Env, input string, want exit.Code, args ...string) (string, string) {
	t.Helper()

	var out, stderr bytes.Buffer

	env.Stdin, env.Stdout, env.Stderr = strings.NewReader(input), &out, &stderr
	if code := cli.Execute(t.Context(), &env, append([]string{"brain", "--qa"}, args...)); code != int(want) {
		t.Fatalf("exit %d, want %d: %s", code, want, stderr.String())
	}

	if strings.Contains(out.String()+stderr.String(), brainFixtureKey) {
		t.Fatal("Brain leaked its bearer")
	}

	return out.String(), stderr.String()
}

func TestBrainVaultListAndRaw(t *testing.T) {
	const (
		raw    = "---\r\ntitle: café\r\n---\r\nno final newline"
		opaque = "a+/=&?"
	)

	env := brainFixture(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/vault/me/":
			w.Header().Set("Content-Type", "application/json")

			switch r.URL.Query().Get("cursor") {
			case "":
				fmt.Fprint(
					w,
					`{"entries":[{"name":"learnings","type":"directory","path":"/people/caller/learnings/"}],"next_cursor":"`+opaque+`"}`,
				)
			case opaque:
				fmt.Fprint(
					w,
					`{"entries":[{"name":"preferences","type":"directory","path":"/people/caller/preferences/"}]}`,
				)
			default:
				t.Error("cursor did not round-trip")
				w.WriteHeader(http.StatusBadRequest)
			}
		case "/v1/vault/me/learnings/note.md":
			if r.Header.Get("Accept") != "text/markdown" {
				t.Error("missing Markdown negotiation")
			}

			w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
			fmt.Fprint(w, raw)
		default:
			t.Error("incorrect vault route")
			w.WriteHeader(http.StatusNotFound)
		}
	})

	out, _ := brainExecute(t, env, "", exit.OK, "ls")
	if out != "learnings/\npreferences/\n" {
		t.Fatalf("list = %q", out)
	}

	out, _ = brainExecute(t, env, "", exit.OK, "show", "/me/learnings/note.md", "--raw")
	if out != raw {
		t.Fatalf("show --raw = %q", out)
	}
}

func TestBrainVaultEditAndWrite(t *testing.T) {
	const (
		raw     = "---\r\ntitle: original\r\n---\r\nwithout newline"
		changed = "---\r\ntitle: changed\r\n---\r\nwithout newline"
	)

	var puts atomic.Int32

	env := brainFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/vault/me/learnings/note.md" {
			t.Error("incorrect vault path")
		}

		switch r.Method {
		case http.MethodGet:
			w.Header().Set("Content-Type", "text/markdown")
			w.Header().Set("ETag", `"14"`)
			fmt.Fprint(w, raw)
		case http.MethodPut:
			call := puts.Add(1)

			body, err := io.ReadAll(r.Body)
			if err != nil || string(body) != changed || r.Header.Get("Content-Type") != "text/markdown" ||
				r.Header.Get("Idempotency-Key") == "" {
				t.Error("write lost its bytes or headers")
			}

			if call == 1 {
				if r.Header.Get("If-Match") != `"14"` {
					t.Error("edit lost its revision")
				}

				w.Header().Set("Content-Type", "application/problem+json")
				w.WriteHeader(http.StatusConflict)
				fmt.Fprint(w, `{"code":"stale_revision","detail":"`+brainFixtureKey+`"}`)

				return
			}

			if r.Header.Get("If-Match") != "" || r.Header.Get("Idempotency-Key") != "fixture-retry" {
				t.Error("write lost explicit retry key or guessed a revision")
			}

			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			fmt.Fprint(w, `{"id":"289ec354-dd09-4a10-8d14-f5451dd09b23","revision":1,"state":"accepted"}`)
		default:
			t.Error("unexpected vault method")
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	})

	var editorPath string

	env.Source["EDITOR"] = "fixture-editor"
	env.EditBrain = func(_ context.Context, _ string, path string) error {
		editorPath = path
		for target, want := range map[string]os.FileMode{path: 0o600, filepath.Dir(path): 0o700} {
			info, err := os.Stat(target)
			if err != nil {
				t.Fatal(err)
			}

			if info.Mode().Perm() != want {
				t.Errorf("mode = %o, want %o", info.Mode().Perm(), want)
			}
		}

		body, err := os.ReadFile(filepath.Clean(path))
		if err != nil || string(body) != raw {
			t.Fatalf("editor received %q: %v", body, err)
		}

		return nil
	}
	path := "/me/learnings/note.md"
	brainExecute(t, env, "", exit.Blocked, "edit", path)
	env.Terminal = func(any) bool { return true }
	brainExecute(t, env, "", exit.OK, "edit", path)

	if puts.Load() != 0 {
		t.Fatal("unchanged edit wrote to Brain")
	}

	if _, err := os.Stat(editorPath); !os.IsNotExist(err) {
		t.Fatalf("editor temp was not removed: %v", err)
	}

	env.EditBrain = func(_ context.Context, _ string, path string) error {
		return os.WriteFile(path, []byte(changed), 0o600)
	}

	// A refused edit keeps the draft where hep says.
	_, stderr := brainExecute(t, env, "", exit.Conflict, "edit", path)
	removeKeptDraft(t, stderr)

	env.EditBrain = func(_ context.Context, _ string, path string) error {
		editorPath = path

		return errors.New(brainFixtureKey)
	}

	// A failed editor may have saved first: its draft is kept too.
	_, stderr = brainExecute(t, env, "", exit.Failure, "edit", path)
	if kept := removeKeptDraft(t, stderr); kept != editorPath {
		t.Errorf("kept %q, the editor had %q", kept, editorPath)
	}

	target := filepath.Join(t.TempDir(), "outside.md")
	if err := os.WriteFile(target, []byte(changed), 0o600); err != nil {
		t.Fatal(err)
	}

	env.EditBrain = func(_ context.Context, _ string, path string) error {
		if err := os.Remove(path); err != nil {
			return err
		}

		return os.Symlink(target, path)
	}
	_, stderr = brainExecute(t, env, "", exit.Failure, "edit", path)
	removeKeptDraft(t, stderr)

	env.Terminal = nil
	brainExecute(t, env, changed, exit.OK, "write", path, "--idempotency-key", "fixture-retry")

	if puts.Load() != 2 {
		t.Fatal("edit or write missed PUT")
	}
}

// TestBrainEditKeepsAnInterruptedDraft: a closed terminal ends the editor and
// hep; what the person wrote stays where hep says.
func TestBrainEditKeepsAnInterruptedDraft(t *testing.T) {
	env := brainFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("an interrupted edit sent %s", r.Method)
		}

		w.Header().Set("Content-Type", "text/markdown")
		w.Header().Set("ETag", `"14"`)
		fmt.Fprint(w, "original")
	})

	ctx, interrupt := context.WithCancel(t.Context())

	var draft string

	env.Source["EDITOR"] = "fixture-editor"
	env.Terminal = func(any) bool { return true }
	env.EditBrain = func(_ context.Context, _ string, path string) error {
		draft = path

		if err := os.WriteFile(path, []byte("written so far"), 0o600); err != nil {
			t.Error(err)
		}

		interrupt()

		return errors.New("signal: hangup")
	}

	var out, stderr bytes.Buffer

	env.Stdin, env.Stdout, env.Stderr = strings.NewReader(""), &out, &stderr

	code := cli.Execute(ctx, &env, []string{"brain", "--qa", "edit", "/me/learnings/note.md"})
	if code != int(exit.Interrupted) || !strings.Contains(stderr.String(), "your draft is in "+filepath.Dir(draft)) {
		t.Errorf("an interrupted edit = %d, %s", code, stderr.String())
	}

	if body, err := os.ReadFile(filepath.Clean(draft)); err != nil || string(body) != "written so far" {
		t.Errorf("the draft = %q, %v", body, err)
	}

	if err := os.RemoveAll(filepath.Dir(draft)); err != nil {
		t.Error(err)
	}
}

func TestBrainVaultUsesSharedSignIn(t *testing.T) {
	const path = "/me/learnings/note.md"

	f := newFixture(t)

	var reads, withdrawals atomic.Int32

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bearer := r.Header.Get("Authorization")
		claims, ok := claimsOf(strings.TrimPrefix(bearer, "Bearer "))

		if !ok || claims.ClientID != "hep" || !f.issuer.validAccess(bearer, brainAudience) {
			t.Error("Brain did not receive a hep token for brains-api")
		}

		switch r.Method + " " + r.URL.Path {
		case "GET /v1/vault" + path:
			if reads.Add(1) == 1 {
				w.WriteHeader(http.StatusUnauthorized)

				return
			}

			w.Header().Set("Content-Type", "text/markdown")
			fmt.Fprint(w, "note")
		case "GET /v1/scopes":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"scopes":[{"id":"me","path":"/me"}]}`)
		case "POST " + brainProposalRoute + ":withdraw":
			if withdrawals.Add(1) == 1 {
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprintf(
					w,
					`{"id":%q,"action":"update","state":"withdrawn"}`,
					brainProposalID,
				)

				return
			}

			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprint(w, `{"code":"access_denied","detail":"private detail"}`)
		default:
			t.Error("unexpected request to Brain")
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	f.env = config.Source{"HEP_BRAIN_API_URL": server.URL}

	_, stderr, code := f.run("", "--qa", "brain", "show", path, "--raw")
	if code != int(exit.Auth) || !strings.Contains(stderr, "hep login --env qa") {
		t.Fatalf("missing shared sign-in advice: %d, %s", code, stderr)
	}

	f.mustRun("", "--qa", "login")

	form := f.issuer.deviceForm.Load()
	if form == nil || form.Get("client_id") != "hep" || form.Get("resource") != accountsAudience {
		t.Fatal("device authorization did not use the shared grant")
	}

	if out := f.mustRun("", "--qa", "brain", "show", path, "--raw"); out != "note" || reads.Load() != 2 {
		t.Fatal("Brain did not recover a rejected access token")
	}

	if out := f.mustRun("", "--qa", "brain", "scopes"); !strings.Contains(out, "/me") {
		t.Fatal("could not read Brain scopes on the shared sign-in")
	}

	out := f.mustRun("", "--qa", "brain", "proposals", "withdraw", brainProposalID)
	if !strings.Contains(out, "withdrawn") || withdrawals.Load() != 1 {
		t.Fatalf("withdrawal did not use the shared sign-in: %s", out)
	}

	out, stderr, code = f.run("", "--qa", "brain", "proposals", "withdraw", brainProposalID)
	if code != int(exit.Auth) || out != "" || !strings.Contains(stderr, "refused access") ||
		strings.Contains(stderr, "hep login") || strings.Contains(stderr, "private detail") || withdrawals.Load() != 2 {
		t.Fatalf("permission denial sent the author back to login: %d, %s", code, stderr)
	}

	if got := listOf(
		&f.issuer.resources,
	); !slices.Equal(
		got,
		[]string{accountsAudience, brainAudience, brainAudience},
	) {
		t.Fatalf("unexpected tokens requested: %v", got)
	}

	f.mustRun("", "--qa", "logout")

	if _, _, code = f.run("", "--qa", "brain", "show", path, "--raw"); code != int(exit.Auth) ||
		f.issuer.revokes.Load() != 1 || len(f.ring.secrets) != 0 || reads.Load() != 2 {
		t.Fatal("shared logout did not revoke and remove access to Brain")
	}
}

func TestBrainGrantIsolation(t *testing.T) {
	f := newFixture(t)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !f.issuer.validAccess(r.Header.Get("Authorization"), brainAudience) {
			t.Error("Brain received a token for a different audience")
		}

		w.Header().Set("Content-Type", "text/markdown")
		fmt.Fprint(w, "granted")
	}))
	defer server.Close()

	f.env = config.Source{"HEP_BRAIN_API_URL": server.URL}
	f.issuer.refuse(brainAudience)
	f.login()

	for range 2 {
		out, stderr, code := f.run("", "brain", "show", brainItemPath, "--raw")
		if code != int(exit.Auth) || out != "" || !strings.Contains(stderr, "hep workspaces use") {
			t.Fatalf("no Brain grant: %d, %s", code, stderr)
		}
	}

	if f.issuer.refreshes.Load() != 2 || f.issuer.ended.Load() {
		t.Fatal("a refused Brain grant was remembered or ended the shared sign-in")
	}

	f.issuer.refuse(hepAudiences[:len(hepAudiences)-1]...)

	if out := f.mustRun("", "brain", "show", brainItemPath, "--raw"); out != "granted" ||
		f.issuer.redemptions.Load() != 1 || f.issuer.refreshes.Load() != 3 || f.issuer.revokes.Load() != 0 {
		t.Fatal("a newly enabled hepos Brain required another approval")
	}
}

func TestBrainKeyAndSessionBelongToTheirOrigins(t *testing.T) {
	f := newFixture(t)

	var reads atomic.Int32

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+brainFixtureKey {
			t.Error("a stored Brain key did not take precedence")
		}

		reads.Add(1)
		w.Header().Set("Content-Type", "text/markdown")
		fmt.Fprint(w, "note")
	}))
	defer server.Close()

	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("a changed override received a request using another origin's credentials")
		w.WriteHeader(http.StatusForbidden)
	}))
	defer other.Close()

	f.env = config.Source{"HEP_BRAIN_API_URL": server.URL}
	f.login()
	f.mustRun(brainFixtureKey, "key", "store", "brain", "--key-stdin")
	f.mustRun("", "brain", "show", brainItemPath, "--raw")

	f.env["HEP_BRAIN_API_URL"] = other.URL

	if _, _, code := f.run("", "brain", "show", brainItemPath, "--raw"); code != int(exit.Auth) {
		t.Fatal("Brain accepted a sign-in or key for the wrong API origin")
	}

	f.env["HEP_BRAIN_API_URL"] = server.URL
	f.env["HEP_ISSUER_URL"] = other.URL

	if _, _, code := f.run("", "brain", "show", brainItemPath, "--raw"); code != int(exit.Auth) {
		t.Fatal("Brain accepted a sign-in or key for the wrong issuer")
	}

	delete(f.env, "HEP_ISSUER_URL")
	f.mustRun("", "logout")
	f.mustRun("", "brain", "show", brainItemPath, "--raw")
	f.mustRun("", "key", "remove", "brain")

	if _, _, code := f.run("", "brain", "show", brainItemPath, "--raw"); code != int(exit.Auth) ||
		f.issuer.refreshes.Load() != 0 || reads.Load() != 2 {
		t.Fatal("shared logout or key removal affected the wrong credential")
	}
}

func TestBrainHasNoSeparateSessionCommands(t *testing.T) {
	f := newFixture(t)

	for _, name := range []string{"login", "logout", "status"} {
		out, stderr, code := f.run("", "--qa", "brain", name)
		if code != int(exit.Usage) || out != "" || !strings.Contains(stderr, "hep login") {
			t.Fatalf("unexpected Brain subcommand %s: exit %d, %s", name, code, stderr)
		}
	}

	if f.issuer.deviceForm.Load() != nil {
		t.Fatal("Brain started a separate device authorization")
	}
}

func TestBrainCategoryListStaysOnItsSignIn(t *testing.T) {
	f := newFixture(t)

	var relogin atomic.Bool

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Has("cursor") {
			t.Error("sent a cursor after the shared sign-in changed")
			w.WriteHeader(http.StatusForbidden)

			return
		}

		relogin.Store(true)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"categories":["first workspace"],"next_cursor":"next"}`)
	}))
	defer server.Close()

	f.env = config.Source{"HEP_BRAIN_API_URL": server.URL}
	f.onRingGet = func(string) {
		if relogin.Swap(false) {
			f.login("--replace")
		}
	}
	f.login()

	out, stderr, code := f.run("", "brain", "category", "list", "--json")
	if code != int(exit.Auth) || out != "" || !strings.Contains(stderr, "sign-in changed") {
		t.Fatalf("category read across a new sign-in = %q, %q", out, stderr)
	}
}

func TestBrainVaultDoesNotFollowRedirects(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("Brain followed a redirect to another origin")
		w.WriteHeader(http.StatusNoContent)
	}))
	defer target.Close()

	env := brainFixture(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
	})

	brainExecute(t, env, "", exit.Failure, "show", "/me/learnings/note.md", "--raw")
}

func TestBrainSharedWriteRequiresCapture(t *testing.T) {
	env := brainFixture(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(http.StatusConflict)
		fmt.Fprint(w, `{"code":"capture_required","detail":"`+brainFixtureKey+`"}`)
	})

	out, stderr := brainExecute(t, env, "---\ntitle: note\n---\n", exit.Conflict, "write", "/company/learnings/note.md")
	if out != "" || !strings.Contains(stderr, "brain capture") {
		t.Fatal("the refused shared write did not explain how to capture")
	}
}

func TestBrainVaultCredentialErrors(t *testing.T) {
	var calls atomic.Int32

	env := brainFixture(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprint(w, `{"code":"access_denied","detail":"`+brainFixtureKey+`"}`)
	})
	path := "/me/learnings/note.md"

	out, stderr := brainExecute(t, env, "", exit.Auth, "--json", "show", path, "--raw")
	if out != "" || !strings.Contains(stderr, `"code":"auth"`) {
		t.Fatalf("unexpected JSON error: %s %s", out, stderr)
	}

	env.Source["HEP_BRAIN_API_KEY"] = "wrong-credential"

	_, stderr = brainExecute(t, env, "", exit.Auth, "show", path, "--raw")
	if calls.Load() != 1 || strings.Contains(stderr, "wrong-credential") {
		t.Fatal("malformed key was sent or exposed")
	}
}
