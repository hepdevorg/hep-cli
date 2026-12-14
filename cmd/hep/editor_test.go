package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hepdevorg/hep-cli/internal/config"
)

// TestEditorGetsNoKeys: the person's editor gets the environment a child may
// read and what finds their desktop session, not hep's keys or provider keys.
func TestEditorGetsNoKeys(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	record := filepath.Join(dir, "editor.env")
	editor := filepath.Join(dir, "editor")

	//nolint:gosec // G306: a fake editor.
	if err := os.WriteFile(editor, []byte("#!/bin/sh\n/usr/bin/env > '"+record+"'\n"), 0o700); err != nil {
		t.Fatal(err)
	}

	source := config.Source{
		"PATH":                "/usr/bin:/bin",
		"HOME":                dir,
		"TERM":                "xterm",
		"DISPLAY":             ":0",
		"HEP_BRAIN_API_KEY":   "synthetic-1",
		"HEP_CHAT_API_KEY":    "synthetic-2",
		"OPENAI_API_KEY":      "synthetic-3",
		"HEP_BRAIN_API_URL":   "https://api.brain.custom.example",
		"NODE_OPTIONS":        "--inspect",
		"ANTHROPIC_API_KEY":   "synthetic-4",
		"HEP_PUBLISH_API_KEY": "synthetic-5",
	}

	if err := runEditor(context.Background(), source, editor, filepath.Join(dir, "draft.md")); err != nil {
		t.Fatal(err)
	}

	body, err := os.ReadFile(record) //nolint:gosec // G304: the test's own record.
	if err != nil {
		t.Fatal(err)
	}

	if strings.Contains(string(body), "synthetic-") || strings.Contains(string(body), "HEP_") ||
		strings.Contains(string(body), "NODE_OPTIONS") {
		t.Fatalf("the editor got an ambient key:\n%s", body)
	}

	for _, kept := range []string{"PATH=", "HOME=" + dir, "TERM=xterm", "DISPLAY=:0"} {
		if !strings.Contains(string(body), kept) {
			t.Fatalf("the editor lost %s:\n%s", kept, body)
		}
	}
}
