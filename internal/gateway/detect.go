package gateway

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"time"

	"github.com/hepdevorg/hep-cli/internal/config"
)

// Version is a harness's major.minor.patch.
type Version [3]int

var versionPattern = regexp.MustCompile(`(\d+)\.(\d+)\.(\d+)`)

// ParseVersion reads the first x.y.z in text.
func ParseVersion(text string) (Version, bool) {
	match := versionPattern.FindStringSubmatch(text)
	if match == nil {
		return Version{}, false
	}

	var version Version

	for i := range version {
		n, err := strconv.Atoi(match[i+1])
		if err != nil {
			return Version{}, false
		}

		version[i] = n
	}

	return version, true
}

// Less orders versions.
func (v Version) Less(other Version) bool {
	for i := range v {
		if v[i] != other[i] {
			return v[i] < other[i]
		}
	}

	return false
}

func (v Version) String() string { return fmt.Sprintf("%d.%d.%d", v[0], v[1], v[2]) }

// Runner runs a program and returns its combined output.
type Runner func(ctx context.Context, path string, args ...string) ([]byte, error)

// ExecRunner runs programs with the environment of source.
func ExecRunner(source config.Source) Runner {
	env := make([]string, 0, len(source))
	for key, value := range source {
		env = append(env, key+"="+value)
	}

	return func(ctx context.Context, path string, args ...string) ([]byte, error) {
		ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()

		command := exec.CommandContext(ctx, path, args...) //nolint:gosec // G204: a harness binary found on PATH.
		command.Env = env

		return command.CombinedOutput()
	}
}

// Detected is a harness found (or not) on PATH.
type Detected struct {
	Path string
	Harness
	Version Version
	Found   bool
	// Known is whether the version could be read.
	Known bool
}

// Supports reports whether the detected version supports auth.
func (d Detected) Supports(auth string) bool {
	return d.Found && d.Known && !d.Version.Less(d.Min(auth))
}

// Detect looks for every harness on source's PATH and reads its version.
func Detect(ctx context.Context, source config.Source, run Runner) []Detected {
	harnesses := Harnesses()
	found := make([]Detected, 0, len(harnesses))

	for _, harness := range harnesses {
		detected := Detected{Harness: harness}

		if path, ok := LookPath(source, harness.Binary); ok {
			detected.Path, detected.Found = path, true

			if output, err := run(ctx, path, "--version"); err == nil {
				detected.Version, detected.Known = ParseVersion(string(output))
			}
		}

		found = append(found, detected)
	}

	return found
}

// LookPath finds an executable on source's PATH.
func LookPath(source config.Source, name string) (string, bool) {
	for _, dir := range filepath.SplitList(source.Get("PATH")) {
		if dir == "" || !filepath.IsAbs(dir) {
			continue
		}

		candidate := filepath.Join(dir, name)

		info, err := os.Stat(candidate)
		if err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0o111 != 0 {
			return candidate, true
		}
	}

	return "", false
}

// HepCommand is how a harness should run this hep: "hep" when that name on
// PATH is this program, else its absolute path (shell-quoted for helpers
// that run through a shell).
func HepCommand(source config.Source, self string) (shell, path string) {
	if resolved, err := filepath.EvalSymlinks(self); err == nil {
		self = resolved
	}

	if found, ok := LookPath(source, "hep"); ok {
		if resolved, err := filepath.EvalSymlinks(found); err == nil && resolved == self {
			return "hep", "hep"
		}
	}

	return shellQuote(self), self
}

var shellSafe = regexp.MustCompile(`^[A-Za-z0-9_./+-]+$`)

func shellQuote(value string) string {
	if shellSafe.MatchString(value) {
		return value
	}

	return "'" + regexp.MustCompile(`'`).ReplaceAllString(value, `'\''`) + "'"
}
