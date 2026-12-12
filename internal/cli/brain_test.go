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
	"time"

	"github.com/hepdevorg/hep-cli/internal/cli"
	"github.com/hepdevorg/hep-cli/internal/config"
	"github.com/hepdevorg/hep-cli/internal/credentials"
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

func TestBrainVaultListAndCat(t *testing.T) {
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

	out, _ = brainExecute(t, env, "", exit.OK, "cat", "/me/learnings/note.md")
	if out != raw {
		t.Fatalf("cat = %q", out)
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
	brainExecute(t, env, "", exit.Conflict, "edit", path)
	env.EditBrain = func(_ context.Context, _ string, path string) error {
		return errors.New(brainFixtureKey)
	}
	brainExecute(t, env, "", exit.Failure, "edit", path)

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
	brainExecute(t, env, "", exit.Failure, "edit", path)

	env.Terminal = nil
	brainExecute(t, env, changed, exit.OK, "write", path, "--idempotency-key", "fixture-retry")

	if puts.Load() != 2 {
		t.Fatal("edit or write missed PUT")
	}
}

func TestBrainVaultDeviceSignIn(t *testing.T) {
	issuer := newFakeIssuer(t)
	issuer.brain = true

	var requests atomic.Int32

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if issuer.serve(w, r) {
			return
		}

		bearer := r.Header.Get("Authorization")
		claims, ok := claimsOf(strings.TrimPrefix(bearer, "Bearer "))

		if r.URL.Path != "/v1/vault/me/learnings/note.md" || !ok || claims.ClientID != "brains-cli" ||
			!issuer.validAccess(bearer, "brains-api") {
			t.Error("the vault request did not carry Brain's audience from its standalone sign-in")
		}

		if requests.Add(1) == 1 {
			w.WriteHeader(http.StatusUnauthorized)

			return
		}

		w.Header().Set("Content-Type", "text/markdown")
		fmt.Fprint(w, "note")
	}))
	defer server.Close()

	issuer.base = server.URL
	home := t.TempDir()
	keys := map[string]string{}
	env := cli.Env{
		AccountHome: home,
		Keyring:     memRing{secrets: keys},
		Source:      config.Source{"HOME": home, "HEP_BRAIN_API_URL": server.URL, "HEP_ISSUER_URL": server.URL},
		Gateway:     &cli.GatewayHooks{Sleep: func(ctx context.Context, _ time.Duration) error { return ctx.Err() }},
	}

	const path = "/me/learnings/note.md"

	_, stderr := brainExecute(t, env, "", exit.Auth, "cat", path)
	if !strings.Contains(stderr, "hep brain login --env qa") {
		t.Fatal("missing Brain-specific sign-in advice")
	}

	_, stderr = brainExecute(t, env, "", exit.OK, "login")
	if strings.Contains(stderr, "rt-1") || !strings.Contains(stderr, userCode) {
		t.Fatal("sign-in did not safely present the device code")
	}

	form := issuer.deviceForm.Load()
	if form == nil || form.Get("client_id") != "brains-cli" || form.Get("resource") != "brains-api" {
		t.Fatal("device start did not ask for Brain's standalone client and audience")
	}

	out, _ := brainExecute(t, env, "", exit.OK, "cat", path)
	if out != "note" || requests.Load() != 2 ||
		!slices.Equal(listOf(&issuer.resources), []string{"brains-api", "brains-api"}) {
		t.Fatal("Brain did not recover a rejected access token with a refresh for the same audience")
	}

	for name := range keys {
		if !strings.HasPrefix(name, credentials.Service+"/session-brain-") {
			t.Fatal("Brain changed another product's credential")
		}
	}

	brainExecute(t, env, "", exit.OK, "logout")
	brainExecute(t, env, "", exit.Auth, "cat", path)

	if issuer.revokes.Load() != 1 || len(keys) != 0 {
		t.Fatal("Brain sign-out did not revoke and remove its sign-in")
	}
}

func TestBrainCategoryListStaysOnItsSignIn(t *testing.T) {
	issuer := newFakeIssuer(t)
	issuer.brain = true

	var relogin atomic.Bool

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if issuer.serve(w, r) {
			return
		}

		if r.URL.Query().Has("cursor") {
			t.Error("sent a cursor after the Brain sign-in changed")
			w.WriteHeader(http.StatusForbidden)

			return
		}

		relogin.Store(true)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"categories":["first workspace"],"next_cursor":"next"}`)
	}))
	defer server.Close()

	issuer.base = server.URL
	home := t.TempDir()
	env := cli.Env{
		AccountHome: home,
		Source:      config.Source{"HOME": home, "HEP_BRAIN_API_URL": server.URL, "HEP_ISSUER_URL": server.URL},
		Gateway:     &cli.GatewayHooks{Sleep: func(ctx context.Context, _ time.Duration) error { return ctx.Err() }},
	}
	env.Keyring = memRing{secrets: map[string]string{}, get: func(string) {
		if relogin.Swap(false) {
			brainExecute(t, env, "", exit.OK, "login")
		}
	}}
	brainExecute(t, env, "", exit.OK, "login")

	out, stderr := brainExecute(t, env, "", exit.Auth, "category", "list", "--json")
	if out != "" || !strings.Contains(stderr, "sign-in changed") {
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

	brainExecute(t, env, "", exit.Failure, "cat", "/me/learnings/note.md")
}

func TestBrainVaultApprovalFloor(t *testing.T) {
	env := brainFixture(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(http.StatusConflict)
		fmt.Fprint(w, `{"code":"approval_required","floor":"untrusted_origin","detail":"`+brainFixtureKey+`"}`)
	})

	out, stderr := brainExecute(t, env, "---\ntitle: note\n---\n", exit.Waiting, "write", "/company/learnings/note.md")
	if out != "" || !strings.Contains(stderr, "untrusted origin") {
		t.Fatal("the refused write did not report its approval floor")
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

	out, stderr := brainExecute(t, env, "", exit.Auth, "--json", "cat", path)
	if out != "" || !strings.Contains(stderr, `"code":"auth"`) {
		t.Fatalf("unexpected JSON error: %s %s", out, stderr)
	}

	env.Source["HEP_BRAIN_API_KEY"] = "wrong-credential"

	_, stderr = brainExecute(t, env, "", exit.Auth, "cat", path)
	if calls.Load() != 1 || strings.Contains(stderr, "wrong-credential") {
		t.Fatal("malformed key was sent or exposed")
	}
}
