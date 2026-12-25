package cli_test

import (
	"os"
	"strings"
	"testing"

	"github.com/hepdevorg/hep-cli/internal/exit"
	"github.com/hepdevorg/hep-cli/internal/gateway"
	"github.com/hepdevorg/hep-cli/internal/registry"
)

const (
	claudeSkill   = ".claude/skills/pdf"
	hermesSkill   = ".hermes/skills/pdf"
	openClawSkill = ".openclaw/skills/pdf"
	sharedSkill   = ".agents/skills/pdf"
)

func ownSkillsFixture(t *testing.T) *fixture {
	t.Helper()

	f, _ := newRegistryFixture(t)
	writeExecutable(t, f.path("bin/hermes"))
	writeExecutable(t, f.path("bin/openclaw"))

	return f
}

func (f *fixture) installSkill(harness string) (stderr string, code int) {
	f.t.Helper()

	_, stderr, code = f.installRegistryKey(testKey, "--key-stdin", "--yes", "--skill", "pdf", "--harness", harness)

	return stderr, code
}

// realDirectory fails unless rel is a directory, not a link: Hermes does not
// want links out of its own skills.
func (f *fixture) realDirectory(rel string) {
	f.t.Helper()

	if info, err := os.Lstat(f.path(rel)); err != nil || !info.IsDir() {
		f.t.Errorf("%s: %v, %v; want a real directory", rel, info, err)
	}
}

// TestOwnSkillsAlone: for Hermes alone the skill goes straight into its
// directory, for OpenClaw into the shared one it reads; uninstall removes it
// with its lock entry.
func TestOwnSkillsAlone(t *testing.T) {
	t.Parallel()

	for harness, c := range map[string]struct {
		path, not string
		receipts  int
	}{"hermes": {hermesSkill, sharedSkill, 1}, "openclaw": {sharedSkill, openClawSkill, 2}} {
		t.Run(harness, func(t *testing.T) {
			t.Parallel()

			f := ownSkillsFixture(t)
			if stderr, code := f.installSkill(harness); code != 0 {
				t.Fatalf("install = %d, %q", code, stderr)
			}

			f.realDirectory(c.path)

			packages := f.registryPackages()
			if last := packages[len(packages)-1]; f.exists(c.not) || len(packages) != c.receipts ||
				last.Harness != harness || last.Pending {
				t.Errorf("recorded %+v", packages)
			}

			if _, stderr, code := f.run("", "uninstall", "--yes"); code != 0 || f.exists(c.path) ||
				strings.Contains(f.read(".agents/.skill-lock.json"), `"pdf"`) {
				t.Errorf("uninstall = %d, %q", code, stderr)
			}
		})
	}
}

// TestOwnSkillsTogether: the tools that read ~/.agents/skills, OpenClaw too,
// have one copy there and none of their own; Claude Code links to it, also
// beside Hermes, which gets a copy because it wants no link; uninstall removes
// them all.
func TestOwnSkillsTogether(t *testing.T) {
	t.Parallel()

	for _, harnesses := range [][]string{
		{"hermes,openclaw"},
		{"hermes,openclaw,claude-code,codex"},
		{"claude-code", "openclaw"},
		{"openclaw", "codex"},
		{"claude-code", "codex"},
		{"claude-code,codex", "hermes"},
		{"claude-code,hermes", "codex"},
	} {
		t.Run(strings.Join(harnesses, "+"), func(t *testing.T) {
			t.Parallel()

			f := ownSkillsFixture(t)

			for _, picked := range harnesses {
				if stderr, code := f.installSkill(picked); code != 0 {
					t.Fatalf("install into %s = %d, %q", picked, code, stderr)
				}
			}

			f.realDirectory(sharedSkill)

			all := strings.Join(harnesses, ",")
			if strings.Contains(all, "hermes") {
				f.realDirectory(hermesSkill)
			}

			if strings.Contains(all, "claude-code") && !registry.LinksTo(f.path(claudeSkill), f.path(sharedSkill)) {
				t.Error("Claude Code has a second copy, which OpenCode and Cursor CLI read too")
			}

			if f.exists(openClawSkill) {
				t.Error("OpenClaw, which reads the shared copy, has a second one")
			}

			packages := f.registryPackages()
			for _, p := range packages {
				if p.Pending {
					t.Errorf("not verified: %+v", p)
				}
			}

			if want := strings.Count(all, ",") + 2; len(packages) != want {
				t.Errorf("recorded %d packages, want %d: %+v", len(packages), want, packages)
			}

			if _, stderr, code := f.run("", "uninstall", "--yes"); code != 0 || f.exists(sharedSkill) ||
				f.exists(hermesSkill) || registry.Exists(f.path(claudeSkill)) {
				t.Errorf("uninstall = %d, %q", code, stderr)
			}
		})
	}
}

// TestOwnSkillsHermesReadsTheSharedCopy: a Hermes configured to read
// ~/.agents/skills gets no copy of its own, and the one hep placed before goes.
func TestOwnSkillsHermesReadsTheSharedCopy(t *testing.T) {
	t.Parallel()

	f := ownSkillsFixture(t)
	f.mustInstallSkill("hermes")
	f.realDirectory(hermesSkill)
	f.write(".hermes/config.yaml", "skills:\n  external_dirs:\n    - ~/.agents/skills\n")
	f.mustRun("", "skills", "update", "--yes", "--auth", "key")
	f.realDirectory(sharedSkill)

	if f.exists(hermesSkill) {
		t.Error("Hermes keeps a second copy")
	}

	f.mustRemoveSkills(sharedSkill)
}

// TestOwnSkillsMoveOutOfOpenClaw: a copy an earlier hep placed in OpenClaw's
// own directory is a second one beside the shared copy: the list says so and
// an update leaves one. A copy the person changed stays, and hep names it.
func TestOwnSkillsMoveOutOfOpenClaw(t *testing.T) {
	t.Parallel()

	earlier := func(t *testing.T) *fixture {
		t.Helper()

		f := ownSkillsFixture(t)
		f.mustInstallSkill("openclaw,codex")
		f.write(openClawSkill+"/SKILL.md", "pdf at "+skillCommit+"\n")

		f.editManifest(func(manifest *gateway.Manifest) {
			packages := manifest.Installs["registry/qa/agnthub"].Packages
			for i := range packages {
				if packages[i].Harness == "openclaw" {
					packages[i].Path, packages[i].Hash = f.path(openClawSkill), packages[0].Hash
				}
			}
		})

		return f
	}

	f := earlier(t)

	if out := f.mustRun("", "skills", "list", "--auth", "key"); !strings.Contains(out, "update in Codex, OpenClaw") {
		t.Errorf("the list hides the second copy: %s", out)
	}

	f.mustRun("", "skills", "update", "--yes", "--auth", "key")
	f.skillAt(sharedSkill, skillCommit)

	if f.exists(openClawSkill) {
		t.Error("the update left the second copy")
	}

	runs := len(f.toolRuns())

	if out := f.mustRun(
		"",
		"skills",
		"update",
		"--yes",
		"--auth",
		"key",
	); !strings.Contains(
		out,
		"already up to date",
	) ||
		len(f.toolRuns()) != runs {
		t.Errorf("a second update changed something: %s", out)
	}

	f.mustRemoveSkills(sharedSkill)

	f = earlier(t)
	f.write(openClawSkill+"/SKILL.md", "edited")

	if _, stderr, code := f.run("", "skills", "update", "--yes", "--auth", "key"); code != 0 ||
		f.read(openClawSkill+"/SKILL.md") != "edited" {
		t.Errorf("update beside an edited copy = %d, %q", code, stderr)
	}
}

// TestOwnSkillsKeepOthers: hep neither replaces a skill it did not place nor
// removes one that changed since.
func TestOwnSkillsKeepOthers(t *testing.T) {
	t.Parallel()

	f := ownSkillsFixture(t)
	f.write(hermesSkill+"/SKILL.md", "mine")

	if stderr, code := f.installSkill("hermes,openclaw"); code != int(exit.Conflict) ||
		!strings.Contains(stderr, hermesSkill) || f.exists(sharedSkill) || f.read(hermesSkill+"/SKILL.md") != "mine" {
		t.Fatalf("install over a skill of the person's = %d, %q", code, stderr)
	}

	if err := os.RemoveAll(f.path(hermesSkill)); err != nil {
		t.Fatal(err)
	}

	f.mustInstallSkill("hermes")
	f.write(hermesSkill+"/SKILL.md", "edited")

	if _, stderr, _ := f.run("", "uninstall", "--yes"); f.read(hermesSkill+"/SKILL.md") != "edited" ||
		!strings.Contains(stderr, "no longer what hep installed") {
		t.Errorf("uninstall of an edited skill: %q", stderr)
	}
}

// TestOwnSkillsElsewhere: hep installs nothing where the harness would not
// read it (TestOwnSkillsHermesProfile: into a profile HERMES_HOME names).
func TestOwnSkillsElsewhere(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		setup   func(f *fixture)
		harness string
		says    string
	}{
		"saved Hermes profile": {
			func(f *fixture) { f.write(".hermes/active_profile", "work\n") }, "hermes", `"work"`,
		},
		"saved profile of a HERMES_HOME": {func(f *fixture) {
			f.write("hermes/active_profile", "work")
			f.env["HERMES_HOME"] = f.path("hermes")
		}, "hermes", "HERMES_HOME"},
		"relative HERMES_HOME": {func(f *fixture) { f.env["HERMES_HOME"] = "hermes" }, "hermes", "absolute"},
		"OpenClaw state": {
			func(f *fixture) { f.env["OPENCLAW_STATE_DIR"] = f.path("claw") }, "openclaw", "OPENCLAW_STATE_DIR",
		},
		"OpenClaw configuration": {
			func(f *fixture) { f.env["OPENCLAW_CONFIG_PATH"] = f.path("claw/custom.json") }, "openclaw",
			"OPENCLAW_CONFIG_PATH",
		},
		"OpenClaw profile": {
			func(f *fixture) { f.env["OPENCLAW_PROFILE"] = "work" }, "openclaw", "OPENCLAW_PROFILE",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := ownSkillsFixture(t)
			if f.env == nil {
				f.env = map[string]string{}
			}

			tc.setup(f)

			if stderr, code := f.installSkill(tc.harness); code == 0 || !strings.Contains(stderr, tc.says) ||
				len(f.registryPackages()) != 0 {
				t.Errorf("install = %d, %q", code, stderr)
			}
		})
	}

	f := ownSkillsFixture(t)
	f.write(".hermes/active_profile", "default")

	if stderr, code := f.installSkill("hermes"); code != 0 {
		t.Errorf("the default profile: %d, %q", code, stderr)
	}
}

const workSkill = ".hermes/profiles/work/skills/pdf"

// useHermes points HERMES_HOME at the directory rel; "" unsets it.
func (f *fixture) useHermes(rel string) {
	if rel == "" {
		delete(f.env, "HERMES_HOME")
	} else {
		f.env["HERMES_HOME"] = f.path(rel)
	}
}

// mustInstallSkill installs pdf into harness and returns stderr.
func (f *fixture) mustInstallSkill(harness string) string {
	f.t.Helper()

	stderr, code := f.installSkill(harness)
	if code != 0 {
		f.t.Fatalf("install into %s = %d, %q", harness, code, stderr)
	}

	return stderr
}

// skillAt fails unless the skill at rel is the fake's at commit.
func (f *fixture) skillAt(rel, commit string) {
	f.t.Helper()

	if got := f.read(rel + "/SKILL.md"); got != "pdf at "+commit+"\n" {
		f.t.Errorf("%s holds %q, want the skill at %s", rel, got, commit)
	}
}

// mustRemoveSkills uninstalls the Registry and fails unless nothing hep
// installed is left: no copy at paths, no receipt, no lock entry.
func (f *fixture) mustRemoveSkills(paths ...string) {
	f.t.Helper()

	if _, stderr, code := f.run("", "uninstall", "--yes"); code != 0 {
		f.t.Fatalf("uninstall = %d, %q", code, stderr)
	}

	for _, path := range paths {
		if f.exists(path) {
			f.t.Errorf("uninstall left %s", path)
		}
	}

	if left := f.registryPackages(); len(left) != 0 || strings.Contains(f.read(".agents/.skill-lock.json"), `"pdf"`) {
		f.t.Errorf("uninstall left records %+v, lock %s", left, f.read(".agents/.skill-lock.json"))
	}
}

// TestOwnSkillsHermesProfile: a skill the default Hermes profile has still
// installs into the profile HERMES_HOME names; each copy has its receipt,
// also through a link to the profile, and uninstall removes both.
func TestOwnSkillsHermesProfile(t *testing.T) {
	t.Parallel()

	f := ownSkillsFixture(t)
	f.mustInstallSkill("hermes")
	f.useHermes(".hermes/profiles/work")
	f.write(".hermes/profiles/work/skills/mine/SKILL.md", "mine")
	// Hermes follows a saved profile only from its root.
	f.write(".hermes/profiles/work/active_profile", "other")
	f.mustInstallSkill("hermes")
	f.realDirectory(workSkill)
	f.realDirectory(hermesSkill)

	status, _, code := f.run("", "status")
	if code != 0 || !strings.Contains(status, "in ~/"+workSkill) || !strings.Contains(status, "in ~/"+hermesSkill) {
		t.Errorf("status = %d, %s", code, status)
	}

	if err := os.Symlink(f.path(".hermes/profiles/work"), f.path(".hermes/profiles/linked")); err != nil {
		t.Fatal(err)
	}

	runs := len(f.toolRuns())

	for _, home := range []string{".hermes/profiles/work", ".hermes/profiles/linked", ""} {
		f.useHermes(home)
		f.mustInstallSkill("hermes")
	}

	if packages := f.registryPackages(); len(f.toolRuns()) != runs || len(packages) != 2 {
		t.Errorf("up to date in both, yet %d more tool runs; recorded %+v", len(f.toolRuns())-runs, packages)
	}

	f.mustRemoveSkills(workSkill, hermesSkill)

	if f.read(".hermes/profiles/work/skills/mine/SKILL.md") != "mine" {
		t.Error("uninstall removed a skill of the person's")
	}
}

// TestOwnSkillsStayInTheirDirectory: an upgrade for another harness leaves a
// recorded copy in a Hermes profile this environment does not select where it
// is, says so, and writes none elsewhere; uninstall still removes it.
func TestOwnSkillsStayInTheirDirectory(t *testing.T) {
	t.Parallel()

	for name, setup := range map[string]func(f *fixture){
		"saved profile": func(f *fixture) {
			f.useHermes("")
			f.write(".hermes/active_profile", "work\n")
		},
		"relative HERMES_HOME": func(f *fixture) { f.env["HERMES_HOME"] = "hermes" },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f, fake := newRegistryFixture(t)
			writeExecutable(t, f.path("bin/hermes"))
			f.useHermes(".hermes/profiles/work")
			f.mustInstallSkill("hermes")
			setup(f)

			newer := strings.Repeat("4", 40)
			fake.skill.Store(&newer)

			if stderr := f.mustInstallSkill("codex"); !strings.Contains(stderr, "~/"+workSkill+" stays at") ||
				!strings.Contains(stderr, "HERMES_HOME="+f.path(".hermes/profiles/work")) {
				t.Errorf("the copy left behind is not named: %q", stderr)
			}

			f.skillAt(sharedSkill, newer)
			f.skillAt(workSkill, skillCommit)

			if f.exists(hermesSkill) || f.exists("hermes") {
				t.Error("the run placed a copy Hermes does not read")
			}

			f.mustRemoveSkills(sharedSkill, workSkill)
		})
	}
}

// TestOwnSkillsUninstallNamesWhatIsLeft: with a profile's copy at a newer
// commit than the default profile's, uninstall removes each copy that is
// still hep's, names the edited one, and removes the rest once that is gone.
func TestOwnSkillsUninstallNamesWhatIsLeft(t *testing.T) {
	t.Parallel()

	f, fake := newRegistryFixture(t)
	writeExecutable(t, f.path("bin/hermes"))
	f.mustInstallSkill("hermes")

	newer := strings.Repeat("4", 40)
	fake.skill.Store(&newer)
	f.useHermes(".hermes/profiles/work")
	f.mustInstallSkill("hermes")
	f.skillAt(hermesSkill, skillCommit)
	f.skillAt(workSkill, newer)
	f.write(hermesSkill+"/SKILL.md", "edited")

	_, stderr, code := f.run("", "uninstall", "--yes")
	if code != int(exit.Blocked) || !strings.Contains(stderr, f.path(hermesSkill)+" is no longer what hep installed") ||
		f.exists(workSkill) || f.read(hermesSkill+"/SKILL.md") != "edited" {
		t.Fatalf("uninstall = %d, %q", code, stderr)
	}

	if err := os.RemoveAll(f.path(hermesSkill)); err != nil {
		t.Fatal(err)
	}

	f.mustRemoveSkills()
}

// TestOwnSkillsStoppedUpgradeBesideAnotherDirectory: an upgrade of one
// profile's copy that stops before its tool ran, when another profile already
// has the newer commit, can be run again or uninstalled.
func TestOwnSkillsStoppedUpgradeBesideAnotherDirectory(t *testing.T) {
	t.Parallel()

	for _, retry := range []bool{true, false} {
		f, fake := newRegistryFixture(t)
		writeExecutable(t, f.path("bin/hermes"))
		f.mustInstallSkill("hermes")

		newer := strings.Repeat("4", 40)
		fake.skill.Store(&newer)
		f.useHermes(".hermes/profiles/work")
		f.mustInstallSkill("hermes")
		f.useHermes("")
		stopAsToolRuns(t, f, true, "--skill", "pdf", "--harness", "hermes")

		if retry {
			f.mustInstallSkill("hermes")
			f.skillAt(hermesSkill, newer)
		}

		f.mustRemoveSkills(workSkill, hermesSkill)
	}
}

// TestOwnSkillsStoppedAsHermesGetsItsCopy: Hermes gets its copy in a run after
// the shared copy's. When hep stops there, that copy is still hep's to install
// over and to remove; a skill the person put there since is not.
func TestOwnSkillsStoppedAsHermesGetsItsCopy(t *testing.T) {
	t.Parallel()

	stopped := func(t *testing.T) *fixture {
		t.Helper()

		f := ownSkillsFixture(t)
		// An install record for the receipts of the stopped run.
		f.mustAdd(testKey, "--auth", "key", "--key-stdin", "--yes", "--agent", "reviewer", "--harness", "omp")
		stopAsToolRuns(t, f, false, "--skill", "pdf", "--harness", "claude-code,codex,hermes")
		f.realDirectory(hermesSkill)

		return f
	}

	f := stopped(t)
	f.mustInstallSkill("hermes")

	for _, p := range f.registryPackages() {
		if p.Pending {
			t.Errorf("after the retry: %+v", p)
		}
	}

	f.mustRemoveSkills(claudeSkill, hermesSkill, sharedSkill)

	f = stopped(t)
	f.mustRemoveSkills(claudeSkill, hermesSkill, sharedSkill)

	f = stopped(t)
	f.write(hermesSkill+"/SKILL.md", "mine")

	if _, stderr, code := f.run("", "uninstall", "--yes"); code != int(exit.Blocked) ||
		f.read(hermesSkill+"/SKILL.md") != "mine" || !strings.Contains(stderr, f.path(hermesSkill)) {
		t.Errorf("uninstall with a skill of the person's = %d, %q", code, stderr)
	}
}

// TestOwnSkillsLinkedFromTwoClaudeDirectories: links from two Claude Code
// directories lead to one shared copy, so an upgrade moves both receipts.
func TestOwnSkillsLinkedFromTwoClaudeDirectories(t *testing.T) {
	t.Parallel()

	f, fake := newRegistryFixture(t)
	f.mustInstallSkill("claude-code,codex")
	f.env["CLAUDE_CONFIG_DIR"] = f.path("claude")
	f.mustInstallSkill("claude-code")

	newer := strings.Repeat("4", 40)
	fake.skill.Store(&newer)
	f.mustInstallSkill("codex")

	for _, path := range []string{".claude/skills/pdf", "claude/skills/pdf"} {
		f.skillAt(path, newer)
	}

	for _, p := range f.registryPackages() {
		if p.Commit != newer {
			t.Errorf("recorded at the earlier commit: %+v", p)
		}
	}

	f.mustRemoveSkills(".claude/skills/pdf", "claude/skills/pdf", sharedSkill)
}

// TestOwnSkillsOpenClawDirectory: OpenClaw reads ~/.agents/skills with its usual
// state directory, one of an earlier name too, and not with another.
func TestOwnSkillsOpenClawDirectory(t *testing.T) {
	t.Parallel()

	f := ownSkillsFixture(t)
	f.write(".clawdbot/clawdbot.json", "{}")
	f.env["OPENCLAW_STATE_DIR"] = f.path(".clawdbot")
	f.env["OPENCLAW_CONFIG_PATH"] = f.path(".clawdbot/clawdbot.json")
	f.mustInstallSkill("openclaw")
	f.realDirectory(sharedSkill)

	if err := os.Rename(f.path(".clawdbot"), f.path(".openclaw")); err != nil {
		t.Fatal(err)
	}

	// Two settings now lead elsewhere: the error always names the first.
	for range 20 {
		if err := gateway.ReadsInstalledSkills(f.source(), "openclaw"); exit.CodeOf(err) != exit.Blocked ||
			!strings.Contains(err.Error(), "OPENCLAW_STATE_DIR") {
			t.Fatalf("a moved state directory: %v", err)
		}
	}
}

// failSkill has the skills CLI stop before its lock entry as it installs pdf
// into harness, then removes what it left at rel, as hep asks.
func (f *fixture) failSkill(harness, rel string) {
	f.t.Helper()

	f.env["FAKE_SKILLS_INTERRUPTED"] = "1"
	stderr, code := f.installSkill(harness)
	delete(f.env, "FAKE_SKILLS_INTERRUPTED")

	if code == 0 || !f.exists(rel) {
		f.t.Fatalf("interrupted install = %d, %q", code, stderr)
	}

	if err := os.RemoveAll(f.path(rel)); err != nil {
		f.t.Fatal(err)
	}
}

// keepsMine uninstalls the Registry and fails unless it leaves the person's
// skill at rel, names it and ends blocked.
func (f *fixture) keepsMine(rel string) {
	f.t.Helper()

	_, stderr, code := f.run("", "uninstall", "--yes")
	if !f.exists(rel) || f.read(rel+"/SKILL.md") != "mine" {
		f.t.Fatalf("uninstall deleted the person's %s: %d, %q", rel, code, stderr)
	}

	if code != int(exit.Blocked) || !strings.Contains(stderr, f.path(rel)) {
		f.t.Errorf("uninstall = %d, %q; want it to name %s", code, stderr, rel)
	}
}

// TestOwnSkillsLockOfAnotherRun: a failed install's receipt does not make the
// person's skill at its path hep's once another directory's install at that
// commit wrote the skills CLI's lock.
func TestOwnSkillsLockOfAnotherRun(t *testing.T) {
	t.Parallel()

	hermes := func(t *testing.T) *fixture {
		t.Helper()

		f := ownSkillsFixture(t)
		f.useHermes(".hermes/profiles/work")
		f.failSkill("hermes", workSkill)
		f.useHermes("")
		f.mustInstallSkill("hermes")
		f.write(workSkill+"/SKILL.md", "mine")

		return f
	}

	t.Run("uninstall", func(t *testing.T) {
		t.Parallel()

		f := hermes(t)
		f.keepsMine(workSkill)

		if f.exists(hermesSkill) {
			t.Error("uninstall left hep's own copy")
		}
	})

	t.Run("re-install", func(t *testing.T) {
		t.Parallel()

		f := hermes(t)
		f.useHermes(".hermes/profiles/work")

		if stderr, code := f.installSkill("hermes"); code != int(exit.Conflict) ||
			!strings.Contains(stderr, f.path(workSkill)) || f.read(workSkill+"/SKILL.md") != "mine" {
			t.Fatalf("re-install over the person's skill = %d, %q", code, stderr)
		}
	})

	t.Run("Claude Code", func(t *testing.T) {
		t.Parallel()

		f := ownSkillsFixture(t)
		f.env["CLAUDE_CONFIG_DIR"] = f.path("claude")
		f.failSkill("claude-code", "claude/skills/pdf")
		delete(f.env, "CLAUDE_CONFIG_DIR")
		f.mustInstallSkill("claude-code")
		f.write("claude/skills/pdf/SKILL.md", "mine")
		f.keepsMine("claude/skills/pdf")
	})

	// The other install stopped too, after its tool wrote the lock.
	t.Run("stopped", func(t *testing.T) {
		t.Parallel()

		f := ownSkillsFixture(t)
		f.useHermes(".hermes/profiles/work")
		f.failSkill("hermes", workSkill)
		f.useHermes("")
		stopAsToolRuns(t, f, false, "--skill", "pdf", "--harness", "hermes")
		f.write(workSkill+"/SKILL.md", "mine")
		f.keepsMine(workSkill)

		if f.exists(hermesSkill) {
			t.Error("uninstall left what the stopped run placed")
		}
	})

	// The lock is a stopped run's, and the next stopped before its tool.
	t.Run("stopped before", func(t *testing.T) {
		t.Parallel()

		f := ownSkillsFixture(t)
		f.mustInstallSkill("codex")
		f.mustRemoveSkills(sharedSkill)
		stopAsToolRuns(t, f, false, "--skill", "pdf", "--harness", "hermes")
		f.useHermes(".hermes/profiles/work")
		stopAsToolRuns(t, f, true, "--skill", "pdf", "--harness", "hermes")
		f.write(workSkill+"/SKILL.md", "mine")
		f.keepsMine(workSkill)

		if f.exists(hermesSkill) {
			t.Error("uninstall left what the first stopped run placed")
		}
	})
}

// TestOwnSkillsStoppedBeforeAnotherMovedTheLock: what a stopped run placed in
// one profile is still hep's, to upgrade and to remove, once an install into
// another moved the skills CLI's lock to a newer commit.
func TestOwnSkillsStoppedBeforeAnotherMovedTheLock(t *testing.T) {
	t.Parallel()

	for name, retry := range map[string]bool{"uninstall": false, "retry": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f, fake := newRegistryFixture(t)
			writeExecutable(t, f.path("bin/hermes"))
			f.mustInstallSkill("hermes")

			second, third := strings.Repeat("4", 40), strings.Repeat("5", 40)
			fake.skill.Store(&second)
			f.useHermes(".hermes/profiles/work")
			stopAsToolRuns(t, f, false, "--skill", "pdf", "--harness", "hermes")
			fake.skill.Store(&third)
			f.useHermes("")
			f.mustInstallSkill("hermes")
			f.skillAt(workSkill, second)

			if retry {
				f.useHermes(".hermes/profiles/work")
				f.mustInstallSkill("hermes")
				f.skillAt(workSkill, third)
			}

			f.mustRemoveSkills(workSkill, hermesSkill)
		})
	}
}

// TestOwnSkillsDeletedProfile: a stopped run's receipt in a profile deleted
// since does not make the person's skill in another one hep's.
func TestOwnSkillsDeletedProfile(t *testing.T) {
	t.Parallel()

	f := ownSkillsFixture(t)
	f.mustInstallSkill("codex")
	f.mustRemoveSkills(sharedSkill)
	f.useHermes(".hermes/profiles/work")
	stopAsToolRuns(t, f, false, "--skill", "pdf", "--harness", "hermes")

	if err := os.RemoveAll(f.path(".hermes/profiles/work")); err != nil {
		t.Fatal(err)
	}

	f.useHermes("")
	f.write(hermesSkill+"/SKILL.md", "mine")

	if stderr, code := f.installSkill("hermes"); code != int(exit.Conflict) ||
		!strings.Contains(stderr, f.path(hermesSkill)) || f.read(hermesSkill+"/SKILL.md") != "mine" {
		t.Fatalf("install over the person's skill = %d, %q", code, stderr)
	}
}

// TestOwnSkillsHalfWrittenIsNotInstalled: a failed install beside another
// directory's at the same commit is not taken for installed: the lock entry
// is the other's.
func TestOwnSkillsHalfWrittenIsNotInstalled(t *testing.T) {
	t.Parallel()

	f := ownSkillsFixture(t)
	f.mustInstallSkill("hermes")
	f.useHermes(".hermes/profiles/work")
	f.env["FAKE_SKILLS_INTERRUPTED"] = "partial"

	if stderr, code := f.installSkill("hermes"); code == 0 {
		t.Fatalf("interrupted install = %d, %q", code, stderr)
	}

	delete(f.env, "FAKE_SKILLS_INTERRUPTED")

	if stderr, code := f.installSkill("hermes"); code != int(exit.Conflict) ||
		!strings.Contains(stderr, f.path(workSkill)) {
		t.Fatalf("install over a half-written skill = %d, %q", code, stderr)
	}

	if err := os.RemoveAll(f.path(workSkill)); err != nil {
		t.Fatal(err)
	}

	f.mustInstallSkill("hermes")
	f.skillAt(workSkill, skillCommit)
	f.mustRemoveSkills(workSkill, hermesSkill)
}

// TestOwnSkillsMovedDirectory: uninstall removes a copy that moved with its
// Hermes profile into the one the environment selects; elsewhere it says the
// copy is not where hep placed it, rather than removed.
func TestOwnSkillsMovedDirectory(t *testing.T) {
	t.Parallel()

	const moved = ".hermes/profiles/job/skills/pdf"

	for _, tc := range []struct {
		home, content string
		removed       bool
	}{
		{".hermes/profiles/job", "", true},
		{".hermes/profiles/job", "edited", false},
		{"", "", false},
	} {
		f := ownSkillsFixture(t)
		f.useHermes(".hermes/profiles/work")
		f.mustInstallSkill("hermes")

		if err := os.Rename(f.path(".hermes/profiles/work"), f.path(".hermes/profiles/job")); err != nil {
			t.Fatal(err)
		}

		if tc.content != "" {
			f.write(moved+"/SKILL.md", tc.content)
		}

		f.useHermes(tc.home)

		stdout, stderr, code := f.run("", "uninstall", "--yes")
		if code != 0 || f.exists(moved) == tc.removed ||
			strings.Contains(stdout, "removed from Hermes") != tc.removed ||
			strings.Contains(stdout, "not found at ~/"+workSkill) == tc.removed ||
			len(f.registryPackages()) != 0 {
			t.Errorf("%+v: uninstall = %d, %q, %q", tc, code, stdout, stderr)
		}
	}
}

// TestOwnSkillsMovedOntoTheSharedCopy: a Claude Code directory replaced by one
// whose skills are the shared ones does not cost Codex its copy.
func TestOwnSkillsMovedOntoTheSharedCopy(t *testing.T) {
	t.Parallel()

	f := ownSkillsFixture(t)
	f.env["CLAUDE_CONFIG_DIR"] = f.path("claude")
	f.mustInstallSkill("claude-code")
	delete(f.env, "CLAUDE_CONFIG_DIR")
	f.mustInstallSkill("codex")

	if err := os.RemoveAll(f.path("claude")); err != nil {
		t.Fatal(err)
	}

	f.write(".claude/settings.json", "{}")

	if err := os.Symlink(f.path(".agents/skills"), f.path(".claude/skills")); err != nil {
		t.Fatal(err)
	}

	if _, stderr, code := f.run("", "uninstall", "--yes", "--harness", "claude-code"); code != 0 ||
		!f.exists(sharedSkill) {
		t.Fatalf("uninstall --harness claude-code = %d, %q", code, stderr)
	}

	f.skillAt(sharedSkill, skillCommit)
	f.mustRemoveSkills(sharedSkill)
}

// TestOwnSkillsStaysAtHint: the note on a copy left behind suggests no
// command hep refuses, and is not given for the shared copy the run upgraded.
func TestOwnSkillsStaysAtHint(t *testing.T) {
	t.Parallel()

	newer := strings.Repeat("4", 40)

	f, fake := newRegistryFixture(t)
	writeExecutable(t, f.path("bin/hermes"))
	f.mustInstallSkill("hermes")
	fake.skill.Store(&newer)
	f.write(".hermes/active_profile", "work")
	f.useHermes(".hermes/profiles/work")

	if stderr := f.mustInstallSkill("hermes"); !strings.Contains(stderr, "~/"+hermesSkill+" stays at") ||
		strings.Contains(stderr, "HERMES_HOME=") {
		t.Errorf("a hint hep refuses: %q", stderr)
	}

	f, fake = newRegistryFixture(t)
	f.write(".agents/skills/other/SKILL.md", "other")
	f.write(".claude/settings.json", "{}")

	if err := os.Symlink(f.path(".agents/skills"), f.path(".claude/skills")); err != nil {
		t.Fatal(err)
	}

	f.mustInstallSkill("claude-code")
	f.mustInstallSkill("codex")
	fake.skill.Store(&newer)

	f.env["CLAUDE_CONFIG_DIR"] = f.path("claude")

	if stderr := f.mustInstallSkill("codex"); strings.Contains(stderr, "stays at") {
		t.Errorf("the upgraded copy is said to stay: %q", stderr)
	}

	for _, p := range f.registryPackages() {
		if p.Commit != newer {
			t.Errorf("recorded at the earlier commit: %+v", p)
		}
	}

	f.mustRemoveSkills(sharedSkill)
}

// TestOwnSkillsManifestVersion: an older hep, which would forget Hermes's
// copy, refuses the manifest only while it has one.
func TestOwnSkillsManifestVersion(t *testing.T) {
	t.Parallel()

	f := ownSkillsFixture(t)

	version := func(want string) {
		t.Helper()

		if body := f.read(".config/hep/gateway/install.json"); !strings.Contains(body, `"version": `+want) {
			t.Errorf("want manifest version %s:\n%s", want, body)
		}
	}

	f.mustInstallSkill("codex")
	version("4")
	f.mustInstallSkill("hermes")
	version("5")
	f.mustRun("", "uninstall", "--yes", "--harness", "hermes")
	version("4")
}
