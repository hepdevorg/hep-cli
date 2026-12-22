package gateway

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hepdevorg/hep-cli/internal/config"
	"github.com/hepdevorg/hep-cli/internal/exit"
)

// privateTestDir is a new mode-0700 directory below the user cache directory:
// t.TempDir is below the system temp directory, which every user can write,
// so no hep there passes HepCommand.
func privateTestDir(t *testing.T) string {
	t.Helper()

	base, err := os.UserCacheDir() //nolint:forbidigo // a real directory no other user can write.
	if err != nil {
		t.Fatal(err)
	}

	if err = os.MkdirAll(base, 0o700); err != nil {
		t.Fatal(err)
	}

	dir, err := os.MkdirTemp(base, "hep-cli-test-")
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		if err := os.RemoveAll(dir); err != nil {
			t.Error(err)
		}
	})

	return dir
}

// placeHep writes an executable at root/rel, its new directories mode 0700,
// and returns its path.
func placeHep(t *testing.T, root, rel string) string {
	t.Helper()

	path := filepath.Join(root, rel)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}

	//nolint:gosec // G306: a fake hep executable.
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"), 0o700); err != nil {
		t.Fatal(err)
	}

	return path
}

func chmod(t *testing.T, path string, mode os.FileMode) {
	t.Helper()

	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

func symlink(t *testing.T, target, link string) {
	t.Helper()

	if err := os.MkdirAll(filepath.Dir(link), 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
}

// HepCommand refuses an executable another local user could replace before
// a harness next runs it, and names the path and the fix.
func TestHepCommandRefusesReplaceableExecutable(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		// setup places hep under root and returns its path and the
		// directory the refusal must name.
		setup func(t *testing.T, root string) (self, named string)
		env   config.Source
	}{
		{name: "shared temp directory as parent", setup: func(t *testing.T, root string) (string, string) {
			self := placeHep(t, root, "shared/hep")
			chmod(t, filepath.Dir(self), 0o777|os.ModeSticky)

			return self, filepath.Dir(self)
		}},
		{name: "below a shared temp directory", setup: func(t *testing.T, root string) (string, string) {
			self := placeHep(t, root, "shared/mine/bin/hep")
			chmod(t, filepath.Join(root, "shared"), 0o777|os.ModeSticky)

			return self, filepath.Join(root, "shared")
		}},
		{name: "other-writable parent", setup: func(t *testing.T, root string) (string, string) {
			self := placeHep(t, root, "opt/bin/hep")
			chmod(t, filepath.Dir(self), 0o707)

			return self, filepath.Dir(self)
		}},
		{name: "other-writable ancestor", setup: func(t *testing.T, root string) (string, string) {
			self := placeHep(t, root, "opt/bin/hep")
			chmod(t, filepath.Join(root, "opt"), 0o707)

			return self, filepath.Join(root, "opt")
		}},
		{name: "other-writable executable", setup: func(t *testing.T, root string) (string, string) {
			self := placeHep(t, root, "opt/bin/hep")
			chmod(t, self, 0o707)

			return self, self
		}},
		{name: "go run build cache", setup: func(t *testing.T, root string) (string, string) {
			self := placeHep(t, root, ".cache/go-build/5b/5bee0ac0-d/hep")

			return self, "go run"
		}},
		{name: "go run work directory", setup: func(t *testing.T, root string) (string, string) {
			self := placeHep(t, root, "go-build1806855103/b001/exe/hep")

			return self, "go run"
		}},
		{
			name: "custom GOCACHE",
			env:  config.Source{"GOCACHE": "cache"},
			setup: func(t *testing.T, root string) (string, string) {
				self := placeHep(t, root, "cache/5b/5bee0ac0-d/hep")

				return self, "go run"
			},
		},
		{
			name: "under TMPDIR",
			env:  config.Source{"TMPDIR": "tmp"},
			setup: func(t *testing.T, root string) (string, string) {
				self := placeHep(t, root, "tmp/build/hep")

				return self, filepath.Join(root, "tmp")
			},
		},
		{name: "missing executable", setup: func(_ *testing.T, root string) (string, string) {
			return filepath.Join(root, "gone/hep"), filepath.Join(root, "gone/hep")
		}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			root := privateTestDir(t)
			self, named := tc.setup(t, root)

			source := config.Source{"PATH": ""}
			for name, value := range tc.env {
				source[name] = filepath.Join(root, value)
			}

			shell, path, _, err := HepCommand(source, self)
			if exit.CodeOf(err) != exit.Blocked {
				t.Fatalf("HepCommand(%s) = %q, %q, %v; want refused", self, shell, path, err)
			}

			for _, want := range []string{self, named, "~/.local/bin"} {
				if !strings.Contains(err.Error(), want) {
					t.Fatalf("refusal %q does not name %q", err, want)
				}
			}
		})
	}
}

// HepCommand installs from a group-writable file or directory (a Homebrew
// /usr/local/bin is admin-writable) but warns, naming the path and group.
func TestHepCommandWarnsGroupWritable(t *testing.T) {
	t.Parallel()

	group := groupName(uint32(os.Getgid())) //nolint:gosec // G115: a gid fits uint32.

	for name, rel := range map[string]string{
		"executable": "opt/bin/hep", "parent": "opt/bin", "ancestor": "opt",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			root := privateTestDir(t)
			self := placeHep(t, root, "opt/bin/hep")
			chmod(t, filepath.Join(root, rel), 0o770)

			_, path, warnings, err := HepCommand(config.Source{"PATH": ""}, self)
			if err != nil || path != self || len(warnings) != 1 {
				t.Fatalf("HepCommand(%s) = %q, %q, %v; want it with one warning", self, path, warnings, err)
			}

			for _, want := range []string{filepath.Join(root, rel) + " is writable by group " + group, "~/.local/bin"} {
				if !strings.Contains(warnings[0], want) {
					t.Fatalf("warning %q does not name %q", warnings[0], want)
				}
			}
		})
	}
}

// HepCommand accepts, without a warning, an executable only its owner can
// replace, follows a symlink to it, and names it by its absolute path even
// when "hep" on PATH is the same program.
func TestHepCommandAcceptsPrivateExecutable(t *testing.T) {
	t.Parallel()

	root := privateTestDir(t)
	self := placeHep(t, root, "private/bin/hep")
	link := filepath.Join(root, "bin", "hep")
	symlink(t, self, link)

	for _, dirs := range []string{"", filepath.Dir(link), filepath.Dir(self)} {
		source := config.Source{"PATH": dirs}

		for _, run := range []string{self, link} {
			shell, path, warnings, err := HepCommand(source, run)
			if err != nil || shell != self || path != self || len(warnings) != 0 {
				t.Fatalf("HepCommand(%s) on PATH %q = %q, %q, %q, %v; want %s",
					run, source["PATH"], shell, path, warnings, err, self)
			}
		}
	}
}

// placeBrew places hep as Homebrew does: below its version in the Cellar,
// with a relative link in the prefix's bin. It returns both paths.
func placeBrew(t *testing.T, root, version string) (self, link string) {
	t.Helper()

	rel := filepath.Join("Cellar", "hep", version, "bin", "hep")
	self = placeHep(t, root, rel)
	link = filepath.Join(root, "bin", "hep")

	if err := os.RemoveAll(link); err != nil {
		t.Fatal(err)
	}

	symlink(t, filepath.Join("..", rel), link)

	return self, link
}

// HepCommand names a Homebrew install by its link in bin, which still runs
// hep after an upgrade deletes the version that wrote it (hep-cli#177).
func TestHepCommandNamesHomebrewLink(t *testing.T) {
	t.Parallel()

	root := privateTestDir(t)
	self, link := placeBrew(t, root, "0.1.11")

	for _, run := range []string{self, link} {
		shell, path, warnings, err := HepCommand(config.Source{"PATH": ""}, run)
		if err != nil || shell != link || path != link || len(warnings) != 0 {
			t.Fatalf("HepCommand(%s) = %q, %q, %q, %v; want %s", run, shell, path, warnings, err, link)
		}
	}

	upgraded, _ := placeBrew(t, root, "0.1.16")
	if err := os.RemoveAll(filepath.Join(root, "Cellar", "hep", "0.1.11")); err != nil {
		t.Fatal(err)
	}

	if got, err := filepath.EvalSymlinks(link); err != nil || got != upgraded {
		t.Fatalf("after an upgrade %s runs %q, %v; want %s", link, got, err, upgraded)
	}
}

// HepCommand keeps the versioned path when Homebrew's link is missing, is
// not this hep, or could be changed by another local user.
func TestHepCommandIgnoresOtherLinks(t *testing.T) {
	t.Parallel()

	for name, change := range map[string]func(t *testing.T, root, link string){
		"unlinked": func(*testing.T, string, string) {},
		"another program": func(t *testing.T, root, _ string) {
			t.Helper()
			placeHep(t, root, "bin/hep")
		},
		"another version": func(t *testing.T, root, link string) {
			t.Helper()
			symlink(t, placeHep(t, root, "Cellar/hep/0.1.16/bin/hep"), link)
		},
		"through another link": func(t *testing.T, root, link string) {
			t.Helper()
			symlink(t, "../Cellar/hep/0.1.11/bin/hep", filepath.Join(root, "shared", "hep"))
			chmod(t, filepath.Join(root, "shared"), 0o777)
			symlink(t, "../shared/hep", link)
		},
		"bin is a link": func(t *testing.T, root, _ string) {
			t.Helper()
			symlink(t, "../Cellar/hep/0.1.11/bin/hep", filepath.Join(root, "elsewhere", "hep"))
			symlink(t, "elsewhere", filepath.Join(root, "bin"))
		},
		"writable by others": func(t *testing.T, root, link string) {
			t.Helper()
			symlink(t, "../Cellar/hep/0.1.11/bin/hep", link)
			chmod(t, filepath.Dir(link), 0o777)
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			root := privateTestDir(t)
			self, link := placeBrew(t, root, "0.1.11")

			if err := os.RemoveAll(filepath.Dir(link)); err != nil {
				t.Fatal(err)
			}

			change(t, root, link)

			_, path, _, err := HepCommand(config.Source{"PATH": ""}, self)
			if err != nil || path != self {
				t.Fatalf("HepCommand(%s) = %q, %v; want the same path", self, path, err)
			}
		})
	}
}

// HepCommand warns about each directory a group can write on the way to
// Homebrew's link and to the program, naming a shared one once.
func TestHepCommandWarnsForHomebrewLink(t *testing.T) {
	t.Parallel()

	root := privateTestDir(t)
	self, link := placeBrew(t, root, "0.1.11")

	writable := []string{root, filepath.Dir(link), filepath.Join(root, "Cellar")}
	for _, dir := range writable {
		chmod(t, dir, 0o770)
	}

	_, path, warnings, err := HepCommand(config.Source{"PATH": ""}, self)
	if err != nil || path != link || len(warnings) != len(writable) {
		t.Fatalf(
			"HepCommand(%s) = %q, %q, %v; want %s with %d warnings",
			self,
			path,
			warnings,
			err,
			link,
			len(writable),
		)
	}

	for _, dir := range writable {
		if !strings.Contains(strings.Join(warnings, "\n"), dir+" is writable by group ") {
			t.Errorf("warnings %q do not name %s", warnings, dir)
		}
	}
}
