package cli_test

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bytedance/sonic"

	"github.com/hepdevorg/hep-cli/internal/cli"
	"github.com/hepdevorg/hep-cli/internal/exit"
)

// personalBrain serves shared guidance, and personal guidance while *personal
// is not empty.
func personalBrain(t *testing.T, personal *string) (env cli.Env, root string) {
	t.Helper()

	env = brainFixture(t, func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Mode string `json:"mode"`
		}
		if sonic.ConfigDefault.NewDecoder(r.Body).Decode(&req) != nil {
			t.Error("unreadable render request")
		}

		w.Header().Set("Content-Type", "application/json")

		if req.Mode == "personal" {
			fmt.Fprintf(
				w,
				`{"resolution_etag":"local","agents_md":"","files":[],"rules":[],"personal_md":%q}`,
				*personal,
			)

			return
		}

		fmt.Fprint(w, `{"resolution_etag":"committed","agents_md":"shared","files":[],"rules":[]}`)
	})
	root = brainCheckout(t, &env)
	brainFile(t, root, ".brain.yaml", brainSyncProject)
	brainFile(t, root, ".gitignore", "/.brain.local.yaml\n/CLAUDE.local.md\n")

	return env, root
}

const importedBlock = "<!-- hep-brain:begin etag=local -->\n@AGENTS.md\n\nonly me\n<!-- hep-brain:end -->\n"

// TestBrainSyncImportsHiddenAgents: Claude Code ignores AGENTS.md next to
// CLAUDE.local.md, so the personal block imports it exactly while nothing else
// Claude Code loads does.
func TestBrainSyncImportsHiddenAgents(t *testing.T) {
	const plainBlock = "<!-- hep-brain:begin etag=local -->\nonly me\n<!-- hep-brain:end -->\n"

	hops := func(n int) map[string]string {
		files := map[string]string{"CLAUDE.md": "@docs/1.md\n"}
		for i := 1; i < n; i++ {
			files[fmt.Sprintf("docs/%d.md", i)] = fmt.Sprintf("@%d.md\n", i+1)
		}

		files[fmt.Sprintf("docs/%d.md", n)] = "@../AGENTS.md\n"

		return files
	}

	for name, tt := range map[string]struct {
		files map[string]string
		want  string
	}{
		"no CLAUDE.md":        {nil, importedBlock},
		"CLAUDE.md imports":   {map[string]string{"CLAUDE.md": "See @AGENTS.md.\n"}, plainBlock},
		"in .claude":          {map[string]string{".claude/CLAUDE.md": "- @../AGENTS.md\n"}, plainBlock},
		"CLAUDE.md without":   {map[string]string{"CLAUDE.md": "Read AGENTS.md\n"}, importedBlock},
		"only in code":        {map[string]string{"CLAUDE.md": "`@AGENTS.md`\n```\n@AGENTS.md\n```\n\n    @AGENTS.md\n"}, importedBlock},
		"only in a comment":   {map[string]string{"CLAUDE.md": "<!--\n@AGENTS.md\n-->\n"}, importedBlock},
		"four hops away":      {hops(3), plainBlock},
		"beyond four hops":    {hops(4), importedBlock},
		"imports in a circle": {map[string]string{"CLAUDE.md": "@b.md\n", "b.md": "@CLAUDE.md\n"}, importedBlock},
		"person's own import": {
			map[string]string{"CLAUDE.local.md": "@AGENTS.md\nmine\n"}, "@AGENTS.md\nmine\n\n" + plainBlock,
		},
		"person's own text": {
			map[string]string{"CLAUDE.local.md": "mine, no newline"}, "mine, no newline\n\n" + importedBlock,
		},
	} {
		t.Run(name, func(t *testing.T) {
			personal := "only me"
			env, root := personalBrain(t, &personal)

			for file, body := range tt.files {
				brainFile(t, root, file, body)
			}

			brainExecute(t, env, "", exit.OK, "sync")

			if got := brainRead(t, root, "CLAUDE.local.md"); got != tt.want {
				t.Fatalf("CLAUDE.local.md = %q, want %q", got, tt.want)
			}

			for file, body := range tt.files {
				if file != "CLAUDE.local.md" && brainRead(t, root, file) != body {
					t.Errorf("sync changed %s", file)
				}
			}

			if out, _ := brainExecute(t, env, "", exit.OK, "sync", "--dry-run"); !strings.Contains(out, "up to date") {
				t.Errorf("a second sync would change something: %s", out)
			}
		})
	}
}

// TestBrainSyncImportFollowsCheckout: the import comes and goes with the files
// that make it necessary, --dry-run says so without writing, and --check, which
// covers only shared files, never minds it.
func TestBrainSyncImportFollowsCheckout(t *testing.T) {
	personal := "only me"
	env, root := personalBrain(t, &personal)

	brainExecute(t, env, "", exit.OK, "sync")

	if got := brainRead(t, root, "CLAUDE.local.md"); got != importedBlock {
		t.Fatalf("CLAUDE.local.md = %q", got)
	}

	brainExecute(t, env, "", exit.OK, "sync", "--check")

	if err := os.Symlink("AGENTS.md", filepath.Join(root, "CLAUDE.md")); err != nil {
		t.Fatal(err)
	}

	if out, _ := brainExecute(t, env, "", exit.OK, "sync", "--dry-run"); !strings.Contains(out, "would change") {
		t.Errorf("--dry-run missed the import that is no longer needed: %s", out)
	}

	if got := brainRead(t, root, "CLAUDE.local.md"); got != importedBlock {
		t.Fatalf("--dry-run wrote %q", got)
	}

	brainExecute(t, env, "", exit.OK, "sync")

	if got := brainRead(t, root, "CLAUDE.local.md"); strings.Contains(got, "@AGENTS.md") {
		t.Fatalf("a CLAUDE.md linked to AGENTS.md left the import: %q", got)
	}

	if err := os.Remove(filepath.Join(root, "CLAUDE.md")); err != nil {
		t.Fatal(err)
	}

	brainExecute(t, env, "", exit.OK, "sync")

	if got := brainRead(t, root, "CLAUDE.local.md"); got != importedBlock {
		t.Fatalf("CLAUDE.local.md = %q", got)
	}

	// Without personal guidance nothing hides AGENTS.md.
	personal = ""

	brainExecute(t, env, "", exit.OK, "sync")
	brainMissing(t, root, "CLAUDE.local.md")
}
