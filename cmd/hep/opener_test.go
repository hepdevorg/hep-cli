package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hepdevorg/hep-cli/internal/config"
)

// TestOpenerGetsNoKeys: the browser opener gets the environment a child may
// read and what finds the person's session, not hep's keys or the person's
// provider keys.
func TestOpenerGetsNoKeys(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	record := filepath.Join(dir, "opener.env")
	opener := filepath.Join(dir, "opener")

	//nolint:gosec // G306: a fake opener.
	if err := os.WriteFile(
		opener,
		[]byte("#!/bin/sh\n/usr/bin/env > '"+record+"'\necho \"$1\" >> '"+record+"'\n"),
		0o700,
	); err != nil {
		t.Fatal(err)
	}

	source := config.Source{ //nolint:gosec // G101: a synthetic proxy URL.
		"PATH":                 "/usr/bin:/bin",
		"HOME":                 dir,
		"DISPLAY":              ":0",
		"XDG_ACTIVATION_TOKEN": "synthetic-5",
		"HTTPS_PROXY":          "http://ada:proxy-secret@p:1",
		"HEP_PUBLISH_API_KEY":  "synthetic-1",
		"HEP_CHAT_API_KEY":     "synthetic-2",
		"OPENAI_API_KEY":       "synthetic-3",
		"GITHUB_TOKEN":         "synthetic-4",
	}

	if err := runOpener(context.Background(), source, opener, "https://publish.example.test/page"); err != nil {
		t.Fatal(err)
	}

	body, err := os.ReadFile(record) //nolint:gosec // G304: the test's own record.
	if err != nil {
		t.Fatal(err)
	}

	if strings.Contains(string(body), "synthetic-") || strings.Contains(string(body), "PROXY") ||
		strings.Contains(string(body), "XDG_ACTIVATION_TOKEN") {
		t.Fatalf("the opener got an ambient key:\n%s", body)
	}

	for _, kept := range []string{"PATH=", "HOME=" + dir, "DISPLAY=:0", "https://publish.example.test/page"} {
		if !strings.Contains(string(body), kept) {
			t.Fatalf("the opener lost %s:\n%s", kept, body)
		}
	}
}
