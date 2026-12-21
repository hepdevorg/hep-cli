package cli_test

import (
	"os"
	"strings"
	"testing"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

const (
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

// realDirectory fails unless rel is a directory, not a link: OpenClaw and
// Hermes do not want links out of their own skills.
func (f *fixture) realDirectory(rel string) {
	f.t.Helper()

	if info, err := os.Lstat(f.path(rel)); err != nil || !info.IsDir() {
		f.t.Errorf("%s: %v, %v; want a real directory", rel, info, err)
	}
}

// TestOwnSkillsAlone: for Hermes or OpenClaw alone the skill goes straight
// into its directory, and uninstall removes it with its lock entry.
func TestOwnSkillsAlone(t *testing.T) {
	t.Parallel()

	for harness, path := range map[string]string{"hermes": hermesSkill, "openclaw": openClawSkill} {
		t.Run(harness, func(t *testing.T) {
			t.Parallel()

			f := ownSkillsFixture(t)
			if stderr, code := f.installSkill(harness); code != 0 {
				t.Fatalf("install = %d, %q", code, stderr)
			}

			f.realDirectory(path)

			if packages := f.registryPackages(); f.exists(sharedSkill) || len(packages) != 1 ||
				packages[0].Harness != harness || packages[0].Pending {
				t.Errorf("recorded %+v", packages)
			}

			if _, stderr, code := f.run("", "uninstall", "registry", "--yes"); code != 0 || f.exists(path) ||
				strings.Contains(f.read(".agents/.skill-lock.json"), `"pdf"`) {
				t.Errorf("uninstall = %d, %q", code, stderr)
			}
		})
	}
}

// TestOwnSkillsTogether: beside other harnesses each gets a copy of the
// shared one; adding a harness later turns nothing into a link; uninstall
// removes them all.
func TestOwnSkillsTogether(t *testing.T) {
	t.Parallel()

	for _, harnesses := range [][]string{
		{"hermes,openclaw"}, {"hermes,openclaw,claude-code,codex"}, {"claude-code", "openclaw"}, {"openclaw", "codex"},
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
			f.realDirectory(openClawSkill)

			all := strings.Join(harnesses, ",")
			if strings.Contains(all, "hermes") {
				f.realDirectory(hermesSkill)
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

			if _, stderr, code := f.run("", "uninstall", "registry", "--yes"); code != 0 || f.exists(sharedSkill) ||
				f.exists(openClawSkill) || f.exists(hermesSkill) || f.exists(".claude/skills/pdf") {
				t.Errorf("uninstall = %d, %q", code, stderr)
			}
		})
	}
}

// TestOwnSkillsKeepOthers: hep neither replaces a skill it did not place nor
// removes one that changed since.
func TestOwnSkillsKeepOthers(t *testing.T) {
	t.Parallel()

	f := ownSkillsFixture(t)
	f.write(hermesSkill+"/SKILL.md", "mine")

	if stderr, code := f.installSkill("hermes,openclaw"); code != int(exit.Conflict) ||
		!strings.Contains(stderr, hermesSkill) || f.exists(openClawSkill) || f.read(hermesSkill+"/SKILL.md") != "mine" {
		t.Fatalf("install over a skill of the person's = %d, %q", code, stderr)
	}

	if stderr, code := f.installSkill("openclaw"); code != 0 {
		t.Fatalf("install = %d, %q", code, stderr)
	}

	f.write(openClawSkill+"/SKILL.md", "edited")

	if _, stderr, _ := f.run("", "uninstall", "registry", "--yes"); f.read(openClawSkill+"/SKILL.md") != "edited" ||
		!strings.Contains(stderr, "no longer what hep installed") {
		t.Errorf("uninstall of an edited skill: %q", stderr)
	}
}

// TestOwnSkillsElsewhere: hep installs nothing where the harness would not
// read it, and into a Hermes profile that HERMES_HOME names.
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
