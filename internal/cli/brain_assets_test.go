package cli_test

import (
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/bytedance/sonic"

	"github.com/hepdevorg/hep-cli/internal/cli"
	"github.com/hepdevorg/hep-cli/internal/exit"
)

const (
	brainLedger     = "docs/.brain-assets.json"
	brainScript     = "docs/tools/example.py"
	brainImage      = "docs/icon.png"
	brainSource     = `  note = "[Policy](../../AGENTS.md)"`
	brainPNG        = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII="
	brainScriptFile = `{"path":"docs/tools/example.py","content":"  note = \"[Policy](../../AGENTS.md)\""}`
	brainImageFile  = `{"path":"docs/icon.png","content":"` + brainPNG + `"}`
)

type brainAssetRevision struct {
	files      string
	onPersonal func() error
}

func brainAssetCheckout(t *testing.T, files string) (cli.Env, string, *atomic.Pointer[brainAssetRevision]) {
	t.Helper()

	var current atomic.Pointer[brainAssetRevision]
	current.Store(&brainAssetRevision{files: files})

	env := brainFixture(t, func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Mode string `json:"mode"`
		}
		if err := sonic.ConfigStd.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
		}

		w.Header().Set("Content-Type", "application/json")

		rev := current.Load()
		if request.Mode == "personal" {
			if rev.onPersonal != nil {
				if err := rev.onPersonal(); err != nil {
					t.Error(err)
				}
			}

			fmt.Fprint(w, `{"resolution_etag":"local","agents_md":"","files":[],"rules":[]}`)

			return
		}

		// Keep the block stable so --check can only detect changes to the files themselves.
		fmt.Fprintf(
			w,
			`{"resolution_etag":"same","agents_md":"[Example](docs/tools/example.py) ![Icon](docs/icon.png)","files":[%s],"rules":[]}`,
			rev.files,
		)
	})

	root := brainCheckout(t, &env)

	return env, root, &current
}

func TestBrainSyncAssets(t *testing.T) {
	const (
		agents = "instructions/AGENTS.md"
		guide  = `{"path":"docs/testing/doubles.md","content":"[Policy](../../AGENTS.md)"}`
	)

	env, root, render := brainAssetCheckout(t, brainScriptFile+","+guide+","+brainImageFile)
	brainFile(t, root, ".brain.yaml", brainSyncProject+"outputs: {agents_md: "+agents+"}\n")
	brainFile(t, root, brainGuide, "Manual notes\r\n\r\n")
	brainFile(t, root, "docs/other.sh", "handwritten")
	brainExecute(t, env, "", exit.Conflict, "sync", "--check")
	brainExecute(t, env, "", exit.OK, "sync", "--dry-run")
	brainMissing(t, root, brainScript)
	brainMissing(t, root, brainImage)
	brainMissing(t, root, brainLedger)
	brainExecute(t, env, "", exit.OK, "sync")

	image, err := base64.StdEncoding.DecodeString(brainPNG)
	if err != nil {
		t.Fatal(err)
	}

	script := brainSource + "\n"
	ledger := fmt.Sprintf("{\"docs/icon.png\":\"%x\",\"docs/tools/example.py\":\"%x\"}\n",
		sha256.Sum256(image), sha256.Sum256([]byte(script)))

	for path, want := range map[string]string{brainScript: script, brainImage: string(image), brainLedger: ledger} {
		info, err := os.Lstat(filepath.Join(root, path))
		if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0o644 || brainRead(t, root, path) != want {
			t.Fatalf("expected exact non-executable bytes in %s: %v", path, err)
		}
	}

	if !strings.Contains(brainRead(t, root, agents), "[Example](../docs/tools/example.py) ![Icon](../docs/icon.png)") ||
		!strings.HasPrefix(brainRead(t, root, brainGuide), "Manual notes\r\n\r\n<!-- hep-brain:begin") ||
		!strings.Contains(brainRead(t, root, brainGuide), "[Policy](../../instructions/AGENTS.md)") {
		t.Fatal("sync failed to preserve Markdown and adjust only the Markdown destinations")
	}

	brainExecute(t, env, "", exit.OK, "sync", "--check")

	out, _ := brainExecute(t, env, "", exit.OK, "sync")
	if !strings.Contains(out, "up to date") {
		t.Fatal("an unchanged sync reported changes")
	}

	render.Store(&brainAssetRevision{files: brainScriptFile + "," + guide})
	brainExecute(t, env, "", exit.Conflict, "sync", "--check")
	brainExecute(t, env, "", exit.OK, "sync", "--dry-run")

	if brainRead(t, root, brainImage) != string(image) || brainRead(t, root, brainLedger) != ledger {
		t.Fatal("a read-only sync retired an image")
	}

	render.Store(&brainAssetRevision{files: `{"path":"docs/tools/example.py","content":"updated\n"},` + guide})
	brainExecute(t, env, "", exit.OK, "sync")
	brainMissing(t, root, brainImage)

	if brainRead(t, root, brainScript) != "updated\n" ||
		brainRead(
			t,
			root,
			brainLedger,
		) != fmt.Sprintf(
			"{\"docs/tools/example.py\":\"%x\"}\n",
			sha256.Sum256([]byte("updated\n")),
		) {
		t.Fatal("sync did not replace the script and its hash")
	}

	brainExecute(t, env, "", exit.OK, "sync", "--check")
	render.Store(&brainAssetRevision{files: brainScriptFile + "," + guide})
	brainExecute(t, env, "", exit.Conflict, "sync", "--check")
	render.Store(&brainAssetRevision{files: guide})
	brainExecute(t, env, "", exit.OK, "sync")
	brainMissing(t, root, brainScript)
	brainMissing(t, root, brainLedger)
	brainExecute(t, env, "", exit.OK, "sync", "--check")

	if brainRead(t, root, "docs/other.sh") != "handwritten" {
		t.Fatal("sync changed an unrelated file")
	}
}

func TestBrainSyncAssetModeAndPreflight(t *testing.T) {
	env, root, render := brainAssetCheckout(t, brainScriptFile)
	brainExecute(t, env, "", exit.OK, "sync")
	ledger := brainRead(t, root, brainLedger)
	path := filepath.Join(root, brainScript)

	mode := os.FileMode(0o700)
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}

	brainExecute(t, env, "", exit.Conflict, "sync", "--check")

	if info, err := os.Lstat(path); err != nil || info.Mode().Perm() != mode {
		t.Fatal("check changed the script mode")
	}

	brainExecute(t, env, "", exit.OK, "sync")

	if info, err := os.Lstat(
		path,
	); err != nil || info.Mode().Perm() != 0o644 ||
		brainRead(t, root, brainLedger) != ledger {
		t.Fatal("sync did not repair executable mode without changing ownership")
	}

	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}

	brainExecute(t, env, "", exit.Conflict, "sync", "--check")
	brainExecute(t, env, "", exit.OK, "sync")

	if brainRead(t, root, brainScript) != brainSource+"\n" {
		t.Fatal("sync did not restore a missing script")
	}

	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}

	render.Store(&brainAssetRevision{files: brainScriptFile, onPersonal: func() error {
		return os.Remove(filepath.Join(root, brainLedger))
	}})
	brainExecute(t, env, "", exit.Conflict, "sync")
	brainMissing(t, root, brainScript)
	brainMissing(t, root, brainLedger)
}

func TestBrainSyncAssetCollisions(t *testing.T) {
	for _, tc := range []struct {
		name, local, next string
		owned             bool
	}{
		{"unowned", "manual", brainScriptFile, false},
		{"identical but unowned", brainSource + "\n", brainScriptFile, false},
		{"modified", "local edit", brainScriptFile, true},
		{"modified to match incoming", "local edit\n", `{"path":"docs/tools/example.py","content":"local edit"}`, true},
		{"modified before retirement", "local edit", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env, root, render := brainAssetCheckout(t, brainScriptFile)

			var ledger string

			if tc.owned {
				brainExecute(t, env, "", exit.OK, "sync")
				ledger = brainRead(t, root, brainLedger)
			}

			brainFile(t, root, brainScript, tc.local)
			brainFile(t, root, "AGENTS.md", "manual")
			render.Store(&brainAssetRevision{files: strings.TrimSuffix(brainImageFile+","+tc.next, ",")})

			out, stderr := brainExecute(t, env, "", exit.Conflict, "sync", "--check")
			if strings.Contains(out+stderr, brainScript) || strings.Contains(out+stderr, tc.local) {
				t.Fatal("check disclosed a filename or local content")
			}

			brainExecute(t, env, "", exit.Conflict, "sync")
			brainMissing(t, root, brainImage)

			if !tc.owned {
				brainMissing(t, root, brainLedger)
			} else if brainRead(t, root, brainLedger) != ledger {
				t.Fatal("collision changed the ledger")
			}

			if brainRead(t, root, brainScript) != tc.local || brainRead(t, root, "AGENTS.md") != "manual" {
				t.Fatal("sync wrote files despite a collision")
			}
		})
	}
}

func TestBrainSyncRejectsInvalidAssetLedger(t *testing.T) {
	sum := fmt.Sprintf("%x", sha256.Sum256([]byte("handwritten")))
	entry := `"docs/icon.png":"` + sum + `"`

	for name, invalid := range map[string]string{
		"traversal":        `{"docs/../other.py":"` + sum + `"}`,
		"unsupported":      `{"docs/other.txt":"` + sum + `"}`,
		"markdown":         `{"docs/notes.md":"` + sum + `"}`,
		"empty":            `{}`,
		"null":             `null`,
		"trailing":         `{` + entry + `} {}`,
		"duplicate":        `{` + entry + `,` + entry + `}`,
		"uppercase digest": `{"docs/icon.png":"` + strings.ToUpper(sum) + `"}`,
		"short digest":     `{"docs/icon.png":"abc"}`,
		"non-hex digest":   `{"docs/icon.png":"` + strings.Repeat("z", 64) + `"}`,
	} {
		t.Run(name, func(t *testing.T) {
			env, root, _ := brainAssetCheckout(t, "")
			brainFile(t, root, "docs/notes.md", "handwritten")
			brainFile(t, root, brainLedger, invalid+"\n")
			brainExecute(t, env, "", exit.Conflict, "sync")
			brainMissing(t, root, "AGENTS.md")

			if brainRead(t, root, "docs/notes.md") != "handwritten" || brainRead(t, root, brainLedger) != invalid+"\n" {
				t.Fatal("an invalid ledger authorized a write")
			}
		})
	}
}

func TestBrainSyncRejectsUnsafeAssets(t *testing.T) {
	for _, dir := range []string{brainScript, brainLedger} {
		t.Run("directory "+dir, func(t *testing.T) {
			env, root, _ := brainAssetCheckout(t, brainScriptFile)
			brainFile(t, root, dir+"/notes", "handwritten")
			brainExecute(t, env, "", exit.Usage, "sync")
			brainMissing(t, root, "AGENTS.md")

			if brainRead(t, root, dir+"/notes") != "handwritten" {
				t.Fatal("sync replaced a directory")
			}
		})
	}

	for _, link := range []string{brainLedger, brainScript, "docs/tools", "docs"} {
		t.Run(link, func(t *testing.T) {
			env, root, _ := brainAssetCheckout(t, brainScriptFile)
			other := t.TempDir()
			brainFile(t, other, brainScript, "outside")
			brainFile(t, other, brainLedger, "outside")

			path := filepath.Join(root, link)

			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}

			if err := os.Symlink(filepath.Join(other, link), path); err != nil {
				t.Fatal(err)
			}

			brainExecute(t, env, "", exit.Usage, "sync")
			brainMissing(t, root, "AGENTS.md")

			if brainRead(t, other, brainScript) != "outside" || brainRead(t, other, brainLedger) != "outside" {
				t.Fatal("sync followed a symlink")
			}
		})
	}
}
