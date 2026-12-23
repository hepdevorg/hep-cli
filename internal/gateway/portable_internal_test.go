package gateway

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// runHelper runs command as Claude Code does, with a shell, an empty PATH
// and home.
func runHelper(t *testing.T, command, home string) (string, error) {
	t.Helper()

	//nolint:gosec // G204: the command under test, run as Claude Code runs it.
	cmd := exec.CommandContext(context.Background(), "/bin/sh", "-c", command)
	cmd.Env = []string{"HOME=" + home, "PATH="}
	out, err := cmd.CombinedOutput()

	return strings.TrimSpace(string(out)), err
}

// sayHep writes a fake hep at path that prints its name and arguments.
func sayHep(t *testing.T, path, name string) {
	t.Helper()

	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}

	//nolint:gosec // G306: a fake hep executable.
	if err := os.WriteFile(path, []byte("#!/bin/sh\necho "+name+" \"$@\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
}

// Catches a shared Claude Code setting that works on only one of a person's
// computers, or finds a hep it should not run.
func TestPortableCommandRunsTheHepOfEachComputer(t *testing.T) {
	t.Parallel()

	args := []string{"gateway", "token", "--env", "qa"}

	for name, tc := range map[string]struct {
		place []string
		want  string
	}{
		"Homebrew on a Mac":        {[]string{"mac/bin/hep"}, "mac/bin/hep"},
		"Homebrew on Linux":        {[]string{"linux/bin/hep"}, "linux/bin/hep"},
		"the shell installer":      {[]string{"home it is/.local/bin/hep"}, "home it is/.local/bin/hep"},
		"two of them, in order":    {[]string{"home it is/.local/bin/hep", "linux/bin/hep"}, "linux/bin/hep"},
		"a file that does not run": {[]string{"mac/bin/hep!", "linux/bin/hep"}, "linux/bin/hep"},
		"none":                     {nil, ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			root := t.TempDir()
			home := filepath.Join(root, "home it is")
			locations := []string{filepath.Join(root, "mac/bin/hep"), filepath.Join(root, "linux/bin/hep"), homeHep}

			for _, rel := range tc.place {
				path, broken := strings.CutSuffix(filepath.Join(root, rel), "!")
				sayHep(t, path, "'"+path+"'")

				if broken {
					chmod(t, path, 0o600)
				}
			}

			out, err := runHelper(t, portableCommand(locations, args), home)
			target := portableTarget(locations, home)

			if tc.want == "" {
				if err == nil || target != "" || !strings.Contains(out, "hep is not installed") {
					t.Fatalf("ran %q, %v and found %q; want a failure that says so", out, err, target)
				}

				return
			}

			want := filepath.Join(root, tc.want)
			if err != nil || out != want+" gateway token --env qa" || target != want {
				t.Fatalf("ran %q, %v and found %q; want %s", out, err, target, want)
			}
		})
	}
}

// Catches a character a JSON writer may escape: hep would then report its
// own setting as modified.
func TestPortableCommandSurvivesAJSONRewrite(t *testing.T) {
	t.Parallel()

	if command := portableCommand(hepLocations, []string{"gateway"}); strings.ContainsAny(command, "&<>") {
		t.Errorf("command %q has a character JSON writers escape", command)
	}
}

// Catches the command running a hep another local user could have put there:
// / belongs to root, and so does everything these name.
func TestPortableCommandSkipsWhatIsNotYours(t *testing.T) {
	t.Parallel()

	if os.Geteuid() == 0 {
		t.Skip("root owns everything")
	}

	home := t.TempDir()
	dir := filepath.Join(home, "bin")

	symlink(t, "/bin/sh", filepath.Join(dir, "hep"))

	for _, location := range []string{"/bin/sh", filepath.Join(dir, "hep")} {
		if target := portableTarget([]string{location}, home); target != "" {
			t.Errorf("found %s, which belongs to root", target)
		}

		if out, err := runHelper(t, portableCommand([]string{location}, []string{"-c", "true"}), home); err == nil {
			t.Errorf("ran %s, which belongs to root: %q", location, out)
		}
	}
}

// Catches status and the doctor naming "for" as the helper, or a person's
// own command being taken for hep's.
func TestHelperTarget(t *testing.T) {
	t.Parallel()

	home := t.TempDir()

	if got, want := helperTarget(portableCommand(hepLocations, []string{"gateway"}), home),
		portableTarget(hepLocations, home); got != want {
		t.Errorf("portable helper runs %q, want %q", got, want)
	}

	if got := helperTarget("/opt/hep/bin/hep gateway token", home); got != "/opt/hep/bin/hep" {
		t.Errorf("a path runs %q", got)
	}

	if got := helperTarget("for x in mine; do echo $x; done", home); got != "for" {
		t.Errorf("a person's own loop runs %q", got)
	}
}

// Catches the settings naming a portable command that would run another hep
// than the one the person installed from.
func TestClaudeHelperIsPortableOnlyForThisHep(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	locations := []string{filepath.Join(root, "brew/bin/hep"), homeHep}
	brew, home := locations[0], filepath.Join(root, ".local/bin/hep")

	sayHep(t, brew, "brew")
	sayHep(t, home, "home")

	for path, portable := range map[string]bool{brew: true, home: false, filepath.Join(root, "opt/hep"): false} {
		in := PlanInput{HepCommand: path, HepPath: path, Home: root, Auth: AuthLogin, Profile: Profile{Name: "qa"}}
		want := path + " gateway token --harness claude-code --env qa --auth login"

		if portable {
			want = portableCommand(locations, tokenArgs(in, "claude-code"))
		}

		if got := claudeHelper(in, locations); got != want {
			t.Errorf("helper from %s = %q, want %q", path, got, want)
		}
	}
}
