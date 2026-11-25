package harness_test

import (
	"bytes"
	"io/fs"
	"os"
	"testing"

	"github.com/hepdevorg/hep-cli/harness"
)

// TestExtensionFiles: each harness gets its own entry as index.ts and the
// shared module as gateway.ts, which the entry imports under that name.
func TestExtensionFiles(t *testing.T) {
	t.Parallel()

	sources := os.DirFS(".")

	shared, err := fs.ReadFile(sources, "gateway.ts")
	if err != nil {
		t.Fatal(err)
	}

	for _, id := range []string{"omp", "pi", "opencode"} {
		files, err := harness.Extension(id)
		if err != nil {
			t.Fatalf("Extension(%q) = %v", id, err)
		}

		entry, err := fs.ReadFile(sources, id+".ts")
		if err != nil {
			t.Fatal(err)
		}

		if len(files) != 2 || !bytes.Equal(files[harness.Entry], entry) || !bytes.Equal(files[harness.Shared], shared) {
			t.Fatalf("Extension(%q) files are not %s.ts and gateway.ts", id, id)
		}

		if !bytes.Contains(entry, []byte(`from "./`+harness.Shared+`"`)) {
			t.Fatalf("%s.ts does not import ./%s", id, harness.Shared)
		}
	}
}

func TestExtensionUnknownHarness(t *testing.T) {
	t.Parallel()

	for _, id := range []string{"claude-code", "codex", "", "../omp"} {
		if files, err := harness.Extension(id); err == nil || files != nil {
			t.Fatalf("Extension(%q) = %v, %v; want an error", id, files, err)
		}
	}
}
