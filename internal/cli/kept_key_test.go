package cli_test

import (
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bytedance/sonic"

	"github.com/hepdevorg/hep-cli/internal/credentials"
	"github.com/hepdevorg/hep-cli/internal/exit"
)

const (
	keepsKey      = "hep still keeps your workspace key for "
	staysSignedIn = "hep itself stays signed in to hepos (QA); `hep logout --env qa` signs it out.\n"
)

// TestUninstallSaysTheKeyStays: an uninstall keeps the key of the tools, says so
// before it asks and at the end once no tool uses it, and the command it names
// deletes it with nothing installed any more.
func TestUninstallSaysTheKeyStays(t *testing.T) {
	t.Parallel()

	// Nobody is signed in to hep, so nothing says that it is signed out.
	const line = keepsKey + "hepos Gateway; `hep uninstall --logout --env qa` deletes it.\n"

	f := newFixture(t)
	install := []string{"install", "--auth", "key", "--yes", "--harness", "omp,pi"}
	f.mustRun(testKey, append(install, "--key-stdin")...)

	if out := f.mustRun("", "uninstall", "--yes", "--harness", "pi"); strings.Contains(out, keepsKey) {
		t.Errorf("omp still uses the key:\n%s", out)
	}

	if out := f.mustRun("", "uninstall", "--yes", "--dry-run"); !strings.Contains(out, line) {
		t.Errorf("dry run:\n%s", out)
	}

	f.confirmAfter(func() {})

	stdout, stderr, code := f.run("", "uninstall", "--harness", "omp")
	if before, _, asked := strings.Cut(stderr, "Continue?"); code != 0 || !asked || !strings.Contains(before, line) ||
		strings.Count(stdout, line) != 1 {
		t.Errorf("uninstall = %d, %q:\n%s", code, stderr, stdout)
	}

	f.noTerminal()

	// A later install needs no key again.
	f.mustRun("", install...)

	var report struct {
		Kept []struct {
			Product    string `json:"product"`
			RemoveWith string `json:"remove_with"`
		} `json:"keys_kept"`
	}

	out := f.mustRun("", "uninstall", "--yes", "--json")
	if err := sonic.UnmarshalString(out, &report); err != nil || len(report.Kept) != 1 ||
		report.Kept[0].Product != "gateway" || report.Kept[0].RemoveWith != "hep uninstall --logout --env qa" {
		t.Errorf("--json = %s", out)
	}

	if f.storedKey() != testKey {
		t.Fatal("a plain uninstall deleted the key")
	}

	if out = f.mustRun("", "uninstall", "--yes", "--logout"); f.keyStored() ||
		!strings.Contains(out, "Deleted the stored key.") || strings.Contains(out, keepsKey) {
		t.Errorf("--logout with nothing installed:\n%s", out)
	}

	if out = f.mustRun("", "uninstall", "--yes"); strings.Contains(out, keepsKey) {
		t.Errorf("without a key:\n%s", out)
	}
}

// TestUninstallKeyBesideOtherTools: while other tools keep hepos, hep names the
// command that deletes the key alone, which refuses as long as a tool uses it.
func TestUninstallKeyBesideOtherTools(t *testing.T) {
	t.Parallel()

	remove := []string{"key", "remove", "gateway"}

	f := newFixture(t)
	f.login()
	f.mustRun("", "install", "--yes", "--harness", "claude-code")
	f.mustRun(testKey, "install", "--auth", "key", "--key-stdin", "--yes", "--harness", "omp")

	if _, stderr, code := f.run("", remove...); code != int(exit.Blocked) || !strings.Contains(stderr, "still use") ||
		f.storedKey() != testKey {
		t.Errorf("removing a used key = %d, %q", code, stderr)
	}

	if out := f.mustRun("", "uninstall", "--yes", "--harness", "omp"); !strings.Contains(out,
		keepsKey+"hepos Gateway; `hep key remove gateway --env qa` deletes it.\n") {
		t.Errorf("uninstall of omp alone:\n%s", out)
	}

	// OpenCode's copy goes with it, wherever it is left from.
	const copied = ".config/hep/credentials/opencode-hep-qa-infra.key"

	f.write(copied, testKey)

	for _, want := range []string{"Deleted the stored hepos Gateway key", "No stored hepos Gateway key"} {
		if out := f.mustRun("", remove...); !strings.Contains(out, want) {
			t.Errorf("%q: %s", want, out)
		}

		if f.exists(copied) {
			t.Error("OpenCode's copy of the key is left")
		}
	}

	f.write(copied, testKey)

	if out := f.mustRun("", remove...); !strings.Contains(out, "Deleted") || f.exists(copied) {
		t.Errorf("OpenCode's copy alone: %s", out)
	}

	if f.session() == "" || !strings.Contains(f.read(claudeSettings), "apiKeyHelper") {
		t.Error("the key took the sign-in or Claude Code along")
	}

	if _, stderr, code := f.run(testKey, "key", "store", "gateway", "--key-stdin"); code != int(exit.Usage) {
		t.Errorf("key store gateway = %d, %q", code, stderr)
	}
}

// TestUninstallRegistryKeyStays: the key given to hep skills or hep subagent is
// named too.
func TestUninstallRegistryKeyStays(t *testing.T) {
	t.Parallel()

	f, _ := newRegistryFixture(t)
	f.mustRun(testKey, "skills", "add", "pdf", "--harness", "codex", "--auth", "key", "--key-stdin", "--yes")

	out := f.mustRun("", "uninstall", "--yes")
	if !strings.Contains(out, keepsKey+"hepos Registry; `hep uninstall --logout --env qa` deletes it") ||
		f.ring.secrets[credentials.Service+"/registry-qa.hep.dev"] != testKey {
		t.Errorf("uninstall:\n%s", out)
	}

	f.mustRun("", "uninstall", "--yes", "--logout")

	if f.keyStored() {
		t.Error("--logout kept the Registry's key")
	}
}

// TestUninstallAsksNoSilentStore: an OS credential store that never answers is not
// asked at all where the tools used the sign-in, and only for a while, once, where
// they used a key. The uninstall goes on either way.
func TestUninstallAsksNoSilentStore(t *testing.T) {
	t.Parallel()

	const unchecked = "hep could not check whether it still keeps your workspace key for hepos Gateway: the credential store " +
		"did not answer; `hep uninstall --logout --env qa` deletes it and signs hep out.\n"

	for _, keyed := range []bool{false, true} {
		f := newFixture(t)
		f.keyLimit = 50 * time.Millisecond

		f.login()

		if keyed {
			f.mustRun(testKey, "install", "--auth", "key", "--key-stdin", "--yes", "--harness", "omp,pi")
		} else {
			f.mustRun("", "install", "--yes", "--harness", "omp,pi")
		}

		f.silentRing = &atomic.Int64{}

		want := map[bool]int{true: 1}[keyed]

		dry := f.mustRun("", "uninstall", "--yes", "--dry-run")
		if strings.Count(dry, unchecked) != want {
			t.Errorf("keyed=%v: dry run:\n%s", keyed, dry)
		}

		f.confirmAfter(func() {})

		stdout, stderr, code := f.run("", "uninstall", "--harness", "omp,pi")
		before, _, asked := strings.Cut(stderr, "Continue?")

		// Its own files tell hep of its sign-in.
		if !strings.Contains(before, staysSignedIn) || !strings.Contains(stdout, staysSignedIn) {
			t.Errorf("keyed=%v: nothing says that hep stays signed in: %q\n%s", keyed, stderr, stdout)
		}

		if code != 0 || !asked || strings.Count(before, unchecked) != want ||
			strings.Count(stdout, unchecked) != want ||
			f.exists(".omp/agent/models.yml") ||
			f.exists(".omp/agent/extensions") ||
			f.exists(".pi/agent/extensions") {
			t.Errorf("keyed=%v: uninstall = %d, %q:\n%s", keyed, code, stderr, stdout)
		}

		// One question in each of the two runs.
		if got := f.silentRing.Load(); got != int64(2*want) {
			t.Errorf("keyed=%v: the store was asked %d times", keyed, got)
		}
	}
}

// TestUninstallSaysHepStaysSignedIn: a plain uninstall of everything says that hep
// keeps its own sign-in, and how to end it; not while a tool still has hepos, and
// not without a sign-in.
func TestUninstallSaysHepStaysSignedIn(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.login()
	f.mustRun("", "install", "--yes", "--harness", "claude-code,pi")

	if out := f.mustRun("", "uninstall", "--yes", "--harness", "pi"); strings.Contains(out, "stays signed in") {
		t.Errorf("Claude Code still has hepos:\n%s", out)
	}

	if out := f.mustRun(
		"",
		"uninstall",
		"--yes",
		"--json",
		"--dry-run",
	); !strings.Contains(
		out,
		`"sign_in_kept":"hep logout --env qa"`,
	) {
		t.Errorf("--json = %s", out)
	}

	if out := f.mustRun("", "uninstall", "--yes"); !strings.Contains(out, staysSignedIn) || f.session() == "" {
		t.Errorf("uninstall:\n%s", out)
	}

	f.mustRun("", "logout")

	if out := f.mustRun("", "uninstall", "--yes"); strings.Contains(out, "stays signed in") {
		t.Errorf("signed out:\n%s", out)
	}
}

// TestUninstallLogoutOfOMP: only the report of hep's extension tells whether omp is
// signed in. Without one, as after an install that omp has not run since, a sign-in
// from before can still be there. The command works without the extension, in the omp
// profile it is for.
func TestUninstallLogoutOfOMP(t *testing.T) {
	t.Parallel()

	const command = "; run `omp --profile work auth-broker logout hep-qa-infra`"

	f := newFixture(t)
	f.codexVersion = "codex-cli 0.172.0"
	f.write(".omp/profiles/work/agent/config.yml", "")

	file := f.statusFile("omp", ".omp/profiles/work/agent/extensions/hepos-gateway-hep-qa-infra")

	for _, tc := range []struct{ report, says, result string }{
		{`{"version":1,"signed_in":true}`, "still signed in" + command, "left"},
		// The uninstall took the report away, and omp has not run since.
		{"", "may still be signed in" + command, "left"},
		{`{"version":1,"signed_in":false}`, "was not signed in\n", "not_signed_in"},
	} {
		for _, asJSON := range []bool{false, true} {
			f.mustRun("", "install", "--yes", "--harness", "omp,codex", "--omp-profile", "work")

			if tc.report != "" {
				f.write(file, tc.report)
			}

			if !asJSON {
				out := f.mustRun("", "uninstall", "--yes", "--logout")
				if !strings.Contains(out, "omp (profile work) "+tc.says) ||
					!strings.Contains(out, "Codex        was not signed in\n") {
					t.Errorf("report %q:\n%s", tc.report, out)
				}

				continue
			}

			var report struct {
				Logout struct {
					Harnesses []struct {
						ID     string `json:"id"`
						Result string `json:"result"`
						Unsure bool   `json:"unsure"`
					} `json:"harnesses"`
				} `json:"logout"`
			}

			out := f.mustRun("", "uninstall", "--yes", "--logout", "--json")
			if err := sonic.UnmarshalString(out, &report); err != nil || len(report.Logout.Harnesses) != 2 {
				t.Fatalf("report %q: --json = %s", tc.report, out)
			}

			for _, h := range report.Logout.Harnesses {
				if h.ID == "omp" && (h.Result != tc.result || h.Unsure != (tc.report == "")) {
					t.Errorf("report %q: omp = %+v", tc.report, h)
				}
			}
		}
	}
}
