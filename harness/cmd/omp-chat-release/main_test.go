package main

import (
	"bytes"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeModules(t *testing.T, dir string, modules map[string]string) {
	t.Helper()

	for name, body := range modules {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func TestStageCopiesRegularModulesAndRefusesSymlinks(t *testing.T) {
	t.Parallel()

	modules := map[string]string{
		"omp-chat.ts":    `import { x } from "./omp-chat-dm.ts";`,
		"omp-chat-dm.ts": `export const x = 1;`,
	}
	source, stageDir := t.TempDir(), t.TempDir()
	writeModules(t, source, modules)
	writeModules(t, source, map[string]string{"omp-chat.test.ts": `import "./omp-chat.ts";`})

	var out bytes.Buffer
	if err := run(&out, []string{"stage", source, stageDir}); err != nil {
		t.Fatal(err)
	}

	if out.String() != "omp-chat-dm.ts\nomp-chat.ts\n" {
		t.Fatalf("staged %q", out.String())
	}

	for name, want := range modules {
		got, err := fs.ReadFile(os.DirFS(stageDir), name)
		if err != nil || string(got) != want {
			t.Fatalf("%s was not staged byte for byte: %v", name, err)
		}
	}

	// A committed symlink module is refused before anything is written, even
	// one pointing inside the source.
	writeModules(t, source, map[string]string{"notes.ts": `export const unreviewed = true;`})

	if err := os.Symlink("notes.ts", filepath.Join(source, "omp-chat-x.ts")); err != nil {
		t.Fatal(err)
	}

	empty := t.TempDir()

	out.Reset()

	err := run(&out, []string{"stage", source, empty})
	if err == nil || !strings.Contains(err.Error(), "omp-chat-x.ts is not a regular file") {
		t.Fatalf("a symlinked module was staged: %v", err)
	}

	entries, err := os.ReadDir(empty)
	if err != nil || len(entries) != 0 || out.Len() != 0 {
		t.Fatalf("a refused stage wrote %v (%v) and printed %q", entries, err, out.String())
	}
}
