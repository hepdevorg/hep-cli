package registry

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/hepdevorg/hep-cli/internal/config"
	"github.com/hepdevorg/hep-cli/internal/gateway"
)

// TestRemoveSkillLockEntryRefusesARetargetedLock: a linked lock retargeted
// after hep checked the entry is never rewritten, neither the file hep
// checked nor the one the link now names.
func TestRemoveSkillLockEntryRefusesARetargetedLock(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	checked := filepath.Join(home, "dotfiles", "checked.json")
	other := filepath.Join(home, "dotfiles", "other.json")
	link := filepath.Join(home, ".agents", ".skill-lock.json")
	commit := "ed74d115b7fb7026a22a4f816a8e3250f425e3b4"

	for _, dir := range []string{filepath.Dir(checked), filepath.Dir(link)} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	bodies := map[string]string{
		checked: `{"version":3,"skills":{"pdf":{"sourceUrl":"u","sourceType":"git","commit":"` + commit + `"}}}`,
		other:   `{"version":3,"skills":{"pdf":{"sourceUrl":"elsewhere","sourceType":"git","commit":"c"}}}`,
	}

	for path, body := range bodies {
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	if err := os.Symlink(checked, link); err != nil {
		t.Fatal(err)
	}

	retarget := func() {
		if err := os.Remove(link); err != nil {
			t.Fatal(err)
		}

		if err := os.Symlink(other, link); err != nil {
			t.Fatal(err)
		}
	}

	if err := removeSkillLockEntry(config.Source{"HOME": home}, "pdf", "u", commit, retarget); err == nil {
		t.Fatal("rewrote a lock retargeted after the check")
	}

	for path, body := range bodies {
		if got, err := os.ReadFile(path); err != nil || string(got) != body { //nolint:gosec // G304: test home.
			t.Fatalf("%s changed: %q, %v", path, got, err)
		}
	}
}

// TestSkillDependencySource: the source a dependency comes from is the
// {source} value agnthub put into the installer's templates, wherever the
// templates place it, never a literal argument of the templates.
func TestSkillDependencySource(t *testing.T) {
	t.Parallel()

	const git = "https://registry.test/git"

	registryURL := git + "/github.com/acme/skills.git#abc"
	pinned := gateway.SkillInstaller{
		Executable: "/x/skills", Args: []string{"add", "{source}", "--skill", "{skill}", "--agent", "{target}"},
		GlobalArgs: []string{"--global"},
	}
	custom := gateway.SkillInstaller{
		Executable: "inst", Args: []string{"add", git + "/github.com/acme/skills.git", "--from={source}", "{skill}"},
	}

	for _, c := range []struct {
		installer gateway.SkillInstaller
		command   []string
		want      bool
	}{
		{pinned, []string{"/x/skills", "add", registryURL, "--skill", "pdf", "--agent", "universal", "--global"}, true},
		{pinned, []string{
			"/x/skills", "add", "acme/skills#abc", "--skill", "pdf", "--agent", "universal",
			"--global",
		}, false},
		{custom, []string{"inst", "add", git + "/github.com/acme/skills.git", "--from=acme/skills#abc", "pdf"}, false},
		{custom, []string{"inst", "add", git + "/github.com/acme/skills.git", "--from=" + registryURL, "pdf"}, true},
		// Not the installer's command, or no {source} in it: unknown.
		{custom, []string{"other", "add", git + "/github.com/acme/skills.git", "--from=" + registryURL, "pdf"}, false},
		{
			gateway.SkillInstaller{Executable: "inst", Args: []string{"add", registryURL}},
			[]string{"inst", "add", registryURL},
			false,
		},
	} {
		dep := SkillDependency{Skill: "pdf", Target: "universal", Source: "registry.test/git/x", Command: c.command}
		if got := dep.FromRegistry(c.installer, git); got != c.want {
			t.Fatalf("%q = %v, want %v", c.command, got, c.want)
		}
	}
}
