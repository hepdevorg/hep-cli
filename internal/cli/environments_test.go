package cli_test

import (
	"slices"
	"strings"
	"testing"
)

// TestBothEnvironmentsLeaveNothing: QA and production in one file, taken out in
// either order or by switching one to the sign-in first, leave the person's file
// byte for byte, and none that hep created: whichever goes last removes the objects
// and arrays the other one created.
func TestBothEnvironmentsLeaveNothing(t *testing.T) {
	t.Parallel()

	for _, hc := range harnessCases {
		// Claude Code takes one environment at a time.
		if hc.id == "claude-code" {
			continue
		}

		for _, auth := range []string{"key", "login"} {
			for _, own := range []bool{false, true} {
				for _, order := range [][]string{{"qa", "prod"}, {"prod", "qa"}} {
					name := strings.Join(
						[]string{hc.id, auth, map[bool]string{true: "own file", false: "no file"}[own], order[0]},
						" ",
					)

					t.Run(name, func(t *testing.T) {
						t.Parallel()

						f := newFixture(t)
						f.login()

						if own {
							for rel, body := range hc.existing {
								f.write(rel, body)
							}
						}

						before, stdin := f.snapshot(), ""

						install := []string{"install", "--no-plugin", "--yes", "--harness", hc.id}
						install = append(install, hc.flags...)

						if auth == "key" {
							install, stdin = append(install, "--auth", "key", "--key-stdin"), testKey
						} else {
							install = slices.DeleteFunc(
								install,
								func(arg string) bool { return arg == "--opencode-key-file" },
							)
						}

						for _, env := range []string{"qa", "prod"} {
							f.mustRun(stdin, append(slices.Clone(install), "--env", env)...)
						}

						for _, env := range order {
							f.mustRun("", "uninstall", "--yes", "--env", env)
						}

						clear(f.ring.secrets)
						assertSame(t, before, withoutManifest(f.snapshot()), "uninstall")
					})
				}
			}
		}
	}
}

// TestSwitchingOneEnvironmentLeavesNothing: the same when the first one leaves the
// file for the sign-in instead.
func TestSwitchingOneEnvironmentLeavesNothing(t *testing.T) {
	t.Parallel()

	for _, id := range []string{"omp", "pi", "opencode"} {
		f := newFixture(t)
		before := f.snapshot()
		install := []string{"install", "--no-plugin", "--yes", "--harness", id}

		for _, env := range []string{"qa", "prod"} {
			f.mustRun(
				testKey,
				append(slices.Clone(install), "--auth", "key", "--key-stdin", "--opencode-key-file", "--env", env)...)
		}

		f.mustRun("", append(slices.Clone(install), "--auth", "login", "--env", "qa")...)

		for _, env := range []string{"prod", "qa"} {
			f.mustRun("", "uninstall", "--yes", "--env", env)
		}

		assertSame(t, before, withoutManifest(f.snapshot()), id+": uninstall")
	}
}
