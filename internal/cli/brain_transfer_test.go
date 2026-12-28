package cli_test

import (
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/bytedance/sonic"

	"github.com/hepdevorg/hep-cli/internal/cli"
	"github.com/hepdevorg/hep-cli/internal/exit"
)

func TestBrainTransferObsidian(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "mapped"), 0o700); err != nil {
		t.Fatal(err)
	}

	writeBrainTransferFixture(t, root, "mapped/note.md", "# Shared")
	writeBrainTransferFixture(t, root, "private.md", "# Omitted")
	mapping := writeBrainTransferFixture(
		t,
		t.TempDir(),
		"map.yaml",
		"mappings:\n- directory: mapped\n  scope: /teams/payments\n  kind: learning\n",
	)
	env := brainFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/imports" {
			t.Errorf("unexpected import request: %s %s", r.Method, r.URL)
		}

		var payload struct {
			Kind     string `json:"kind"`
			Mappings []struct {
				Scope string `json:"scope"`
			} `json:"mappings"`
			Files []struct {
				Path     string `json:"path"`
				Markdown string `json:"markdown"`
			} `json:"files"`
		}
		if err := sonic.ConfigDefault.NewDecoder(r.Body).
			Decode(&payload); err != nil || payload.Kind != "obsidian" || len(payload.Mappings) != 1 ||
			payload.Mappings[0].Scope != "/teams/payments" || len(payload.Files) != 1 || payload.Files[0].Path != "mapped/note.md" ||
			payload.Files[0].Markdown != "# Shared" {
			t.Errorf("unexpected import body: %+v (%v)", payload, err)
		}

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		fmt.Fprint(w, `{"id":"00000000-0000-7000-8000-000000000001","created":1}`)
	})

	out, stderr := brainExecute(t, env, "", exit.OK, "import", root, "--map", mapping)
	if !strings.Contains(out, "1 created") || !strings.Contains(stderr, "--as obsidian") {
		t.Fatalf("bad receipt: %s%s", out, stderr)
	}

	// A vault kept in Git is imported as it is on disk when --as says so.
	if err := os.Mkdir(filepath.Join(root, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}

	brainExecute(t, env, "", exit.OK, "import", root, "--map", mapping, "--as", "obsidian")

	writeBrainTransferFixture(
		t,
		filepath.Dir(mapping),
		filepath.Base(mapping),
		"mappings:\n- directory: mapped\n  scope: /teams/payments\n  typo: learning\n",
	)
	blocked := brainFixture(t, func(http.ResponseWriter, *http.Request) { t.Error("unsafe import reached the API") })
	brainExecute(t, blocked, "", exit.Usage, "import", root, "--map", mapping)

	writeBrainTransferFixture(
		t,
		filepath.Dir(mapping),
		filepath.Base(mapping),
		"mappings:\n- directory: mapped\n  scope: /teams/payments\n",
	)

	if err := os.Symlink(filepath.Join(root, "private.md"), filepath.Join(root, "mapped", "link.md")); err != nil {
		t.Fatal(err)
	}

	brainExecute(t, blocked, "", exit.Usage, "import", root, "--map", mapping, "--as", "obsidian")
}

func TestBrainTransferPinnedGit(t *testing.T) {
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("Git is not installed")
	}

	root := t.TempDir()
	runGit := func(cmd *exec.Cmd) string {
		t.Helper()

		cmd.Dir = root
		cmd.Env = []string{
			"GIT_CONFIG_NOSYSTEM=1",
			"GIT_CONFIG_GLOBAL=/dev/null",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_EMAIL=test@example.com",
			"GIT_AUTHOR_NAME=Test",
			"GIT_COMMITTER_NAME=Test",
		}

		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%s: %v: %s", cmd, err, out)
		}

		return strings.TrimSpace(string(out))
	}
	ctx := t.Context()
	runGit(exec.CommandContext(ctx, "git", "init", "--template=", "-q"))
	runGit(exec.CommandContext(ctx, "git", "remote", "add", "origin", "https://github.com/Acme/Refunds.git"))

	if err := os.Mkdir(filepath.Join(root, "docs"), 0o700); err != nil {
		t.Fatal(err)
	}

	writeBrainTransferFixture(t, root, "docs/0001-test.md", "# Committed")
	runGit(exec.CommandContext(ctx, "git", "add", "docs"))
	runGit(exec.CommandContext(ctx, "git", "commit", "-qm", "fixture"))
	head := runGit(exec.CommandContext(ctx, "git", "rev-parse", "HEAD"))

	writeBrainTransferFixture(t, root, "docs/0001-test.md", "# Uncommitted")

	var kind atomic.Value

	env := brainFixture(t, func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Kind     string `json:"kind"`
			Source   string `json:"source"`
			Revision string `json:"revision"`
			Mappings []struct {
				Scope string `json:"scope"`
			} `json:"mappings"`
			Files []struct {
				Markdown string `json:"markdown"`
			} `json:"files"`
		}
		if err := sonic.ConfigDefault.NewDecoder(r.Body).
			Decode(&request); err != nil || request.Source != "acme/refunds" || request.Revision != head || len(request.Files) != 1 ||
			request.Files[0].Markdown != "# Committed" || len(request.Mappings) != 1 ||
			request.Mappings[0].Scope != "/projects/accounts" {
			t.Errorf("expected pinned Git content: %+v (%v)", request, err)
		}

		kind.Store(request.Kind)

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		fmt.Fprint(w, `{"id":"00000000-0000-7000-8000-000000000001","created":1}`)
	})
	env.Source["PATH"] = filepath.Dir(git)
	brainExecute(t, env, "", exit.OK, "import", root, "--dir", "docs", "--scope", "/projects/accounts")

	if kind.Load() != "adr" {
		t.Errorf("--dir and --scope imported as %v", kind.Load())
	}

	importKinds(t, env, root, &kind)

	brainExecute(
		t,
		env,
		"",
		exit.Usage,
		"import",
		"https://github.com.attacker.invalid/acme/refunds",
		"--dir",
		"docs",
		"--scope",
		"/projects/accounts",
	)
}

// importKinds imports the checkout at root with --map. hep says the kind it can
// tell by looking, and asks for --as where two fit instead of picking one.
func importKinds(t *testing.T, env cli.Env, root string, kind *atomic.Value) {
	t.Helper()

	maps := t.TempDir()
	anyKind := writeBrainTransferFixture(t, maps, "any.yaml",
		"mappings:\n- directory: docs\n  scope: /projects/accounts\n")
	learnings := writeBrainTransferFixture(t, maps, "learnings.yaml",
		"mappings:\n- directory: docs\n  scope: /projects/accounts\n  kind: learning\n")

	refused := func(want string, args ...string) {
		t.Helper()
		kind.Store("")

		if _, stderr := brainExecute(t, env, "", exit.Usage, append([]string{"import"}, args...)...); !strings.Contains(
			stderr, want) || kind.Load() != "" {
			t.Errorf("import %q sent %q: %s", args, kind.Load(), stderr)
		}
	}
	taken := func(want string, args ...string) string {
		t.Helper()

		_, stderr := brainExecute(t, env, "", exit.OK, append([]string{"import"}, args...)...)
		if kind.Load() != want {
			t.Errorf("import %q sent %q, want %q", args, kind.Load(), want)
		}

		return stderr
	}

	refused("--as adr", root, "--map", anyKind)
	refused("--as adr", "https://github.com/acme/refunds", "--map", anyKind)
	refused("--as must be", root, "--map", anyKind, "--as", "vault")
	refused("provide --map", root, "--dir", "docs", "--scope", "/projects/accounts", "--as", "repo")
	refused("provide --map", root)

	// A directory below the checkout can hold files nobody committed: it is no
	// vault, also through a link from outside.
	below := filepath.Join(root, "docs", "notes")
	if err := os.Mkdir(below, 0o700); err != nil {
		t.Fatal(err)
	}

	linked := filepath.Join(maps, "linked")
	if err := os.Symlink(filepath.Join(root, "docs"), linked); err != nil {
		t.Fatal(err)
	}

	refused("give that root", filepath.Join(root, "docs"), "--map", learnings)
	refused("give that root", below, "--map", learnings)
	refused("give that root", filepath.Join(linked, "notes"), "--map", learnings)

	// Not being able to look is no answer either.
	if os.Geteuid() != 0 {
		closed := filepath.Join(maps, "closed")
		if err := os.Mkdir(closed, 0o600); err != nil {
			t.Fatal(err)
		}

		refused("cannot tell", closed, "--map", learnings)
	}

	if stderr := taken("repo", root, "--map", learnings); !strings.Contains(stderr, "--as repo") {
		t.Errorf("hep did not say what it took the source for: %q", stderr)
	}

	if stderr := taken("repo", root, "--map", anyKind, "--as", "repo"); strings.Contains(stderr, "hep: importing") {
		t.Errorf("hep repeated --as: %q", stderr)
	}

	taken("adr", root, "--map", anyKind, "--as", "adr")

	// A vault kept in Git is both, whatever the map says.
	if err := os.Mkdir(filepath.Join(root, ".obsidian"), 0o700); err != nil {
		t.Fatal(err)
	}

	refused("--as obsidian", root, "--map", learnings)
	taken("repo", root, "--map", learnings, "--as", "repo")
}

func TestBrainTransferRenderedExport(t *testing.T) {
	const (
		api = "/v1/vault/me/"
		id  = "00000000-0000-7000-8000-000000000001"
	)

	env := brainFixture(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		switch r.URL.Path {
		case api:
			fmt.Fprint(w, `{"entries":[{"name":"decisions","type":"directory","path":"/people/self/decisions/"}]}`)
		case api + "decisions/":
			fmt.Fprintf(w, `{"entries":[{"name":"0001-test.md","type":"item","id":%q}]}`, id)
		case api + "decisions/0001-test.md":
			fmt.Fprintf(
				w,
				`{"id":%q,"revision":2,"title":"Choose X","kind":"decision","state":"accepted","document":"[[/private-target]]","rendered_body":"Use [[restricted]].\n"}`,
				id,
			)
		default:
			t.Errorf("unexpected export route: %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	})

	out, _ := brainExecute(t, env, "", exit.OK, "export", "--scope", "/me", "--format", "jsonl")
	if strings.Contains(out, "private-target") || !strings.Contains(out, "[[restricted]]") ||
		!strings.Contains(out, "/me/decisions/0001-test.md") {
		t.Fatalf("not a rendered JSONL export: %s", out)
	}

	destination := filepath.Join(t.TempDir(), "export")
	brainExecute(t, env, "", exit.OK, "export", "--scope", "/me", "--format", "adr", "--output", destination)

	root, err := os.OpenRoot(destination)
	if err != nil {
		t.Fatal(err)
	}

	data, err := root.ReadFile("decisions/0001-test.md")
	if closeErr := root.Close(); closeErr != nil {
		t.Fatal(closeErr)
	}

	if err != nil ||
		string(data) != "# Choose X\n\nStatus: accepted\n\nUse [[restricted]].\n" {
		t.Fatalf("not a rendered ADR: %q (%v)", data, err)
	}

	brainExecute(t, env, "", exit.Usage, "export", "--scope", "/people/another-person")
	brainExecute(t, env, "", exit.Failure, "export", "--scope", "/me", "--format", "obsidian", "--output", destination)
}

func writeBrainTransferFixture(t *testing.T, root, name, data string) string {
	t.Helper()

	file := filepath.Join(root, filepath.FromSlash(name))
	if err := os.WriteFile(file, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}

	return file
}
