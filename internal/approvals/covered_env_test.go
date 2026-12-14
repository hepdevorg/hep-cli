package approvals_test

import (
	"context"
	"os/exec"
	"strings"
	"testing"

	"github.com/hepdevorg/hep-cli/internal/approvals"
	"github.com/hepdevorg/hep-cli/internal/config"
)

// TestExecGitGetsNoKeys: git (and the hooks and aliases it runs) gets the
// environment a child may read and git's repository settings, not hep's keys
// or the person's provider keys, but its partial-clone behavior (the SSH
// agent and GIT_NO_LAZY_FETCH) and network settings. The alias is a real git running `env`.
func TestExecGitGetsNoKeys(t *testing.T) {
	t.Parallel()

	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}

	dir := t.TempDir()
	source := config.Source{
		"PATH":                  config.FromEnviron().Get("PATH"),
		"HOME":                  dir,
		"LANG":                  "C",
		"GIT_CONFIG_NOSYSTEM":   "1",
		"GIT_CONFIG_GLOBAL":     "/dev/null",
		"HTTPS_PROXY":           "http://proxy.test:3128",
		"HEP_FLOWS_API_KEY":     "synthetic-1",
		"HEP_APPROVALS_API_KEY": "synthetic-2",
		"OPENAI_API_KEY":        "synthetic-3",
		"GITHUB_TOKEN":          "synthetic-4",
		"SSH_AUTH_SOCK":         "/agent.sock",
		"GIT_NO_LAZY_FETCH":     "1",
		"GIT_CONFIG_COUNT":      "1",
		"GIT_CONFIG_KEY_0":      "http.extraHeader",
		"GIT_CONFIG_VALUE_0":    "Authorization: Bearer synthetic-5",
	}

	out, err := approvals.ExecGit(source, dir)(context.Background(), "-c", "alias.dump=!env", "dump")
	if err != nil {
		t.Fatal(err)
	}

	if strings.Contains(string(out), "synthetic-") || strings.Contains(string(out), "GIT_CONFIG_COUNT") {
		t.Fatalf("git got an ambient key:\n%s", out)
	}

	for _, kept := range []string{
		"PATH=", "HOME=" + dir, "LANG=C", "HTTPS_PROXY=", "GIT_CONFIG_NOSYSTEM=1", "SSH_AUTH_SOCK=/agent.sock",
		"GIT_NO_LAZY_FETCH=1",
	} {
		if !strings.Contains(string(out), kept) {
			t.Fatalf("git lost %s:\n%s", kept, out)
		}
	}
}
