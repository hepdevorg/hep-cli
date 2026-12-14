package gateway

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hepdevorg/hep-cli/internal/config"
)

// TestDetectionGetsNoKeys: a harness found on PATH runs `--version` with the
// environment a child may read, not the product and provider keys the person
// exported and not the proxy; the directories the harnesses read stay.
func TestDetectionGetsNoKeys(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	record := filepath.Join(dir, "omp.env")
	// Like a Volta shim of an npm-installed harness, the fake cannot resolve
	// itself without VOLTA_HOME and then prints no version.
	script := "#!/bin/sh\n/usr/bin/env > '" + record + "'\n" +
		"test -n \"$VOLTA_HOME\" || { echo 'Volta error: could not resolve the tool' >&2; exit 1; }\necho 'omp 16.2.1'\n"

	//nolint:gosec // G306: a fake harness.
	if err := os.WriteFile(filepath.Join(dir, "omp"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}

	keys := []string{
		"HEP_FLOWS_API_KEY", "HEP_TODO_API_KEY", "HEP_APPROVALS_API_KEY", "HEP_PUBLISH_API_KEY", "HEP_CHAT_API_KEY",
		"OPENAI_API_KEY", "ANTHROPIC_API_KEY", "GITHUB_TOKEN", "HF_TOKEN", "OPENCODE_CONFIG_CONTENT",
	}
	source := config.Source{ //nolint:gosec // G101: a synthetic proxy URL.
		"PATH":                dir + ":/usr/bin:/bin",
		"HOME":                dir,
		"LANG":                "C",
		"VOLTA_HOME":          filepath.Join(dir, "volta"),
		"PI_CODING_AGENT_DIR": filepath.Join(dir, "pi"),
		"HTTPS_PROXY":         "http://ada:proxy-secret@proxy.test:3128",
	}

	for _, name := range keys {
		source[name] = "synthetic-" + name
	}

	detected := Detect(context.Background(), source, ExecRunner(source))

	var omp Detected

	for _, d := range detected {
		if d.ID == "omp" {
			omp = d
		}
	}

	if !omp.Found || !omp.Known {
		t.Fatalf("omp = %+v: the probe did not run or its version was not read", omp)
	}

	body, err := os.ReadFile(record) //nolint:gosec // G304: the test's own record.
	if err != nil {
		t.Fatal(err)
	}

	if strings.Contains(string(body), "synthetic-") {
		t.Fatalf("a harness probe got an ambient key:\n%s", body)
	}

	if strings.Contains(string(body), "PROXY") {
		t.Fatalf("a harness probe does no network I/O and got a proxy:\n%s", body)
	}

	for _, kept := range []string{"PATH=", "HOME=", "LANG=C", "VOLTA_HOME=", "PI_CODING_AGENT_DIR="} {
		if !strings.Contains(string(body), kept) {
			t.Fatalf("the probe lost %s:\n%s", kept, body)
		}
	}
}
