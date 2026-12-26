package gateway

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/hepdevorg/hep-cli/internal/config"
	"github.com/hepdevorg/hep-cli/internal/exit"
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

// runLimit bounds a program that the caller sets no deadline for.
const runLimit = 15 * time.Second

// stopLimit is how long ExecRunner lets a program and its children clean up
// before it kills them, and lingerLimit how long it waits for the output of
// children that outlive their program. Together they are shorter than the two
// seconds an interrupted hep has to end.
const (
	stopLimit   = time.Second
	lingerLimit = 500 * time.Millisecond
)

// ExecRunner runs programs with the environment of source, but for hep's own
// keys, and in the home directory: what they set up is the person's, and the
// current directory may hold a repository's settings for them. Each gets a
// session of its own, without a terminal to ask on; when ctx ends, everything
// in it is told to stop, and killed after stopLimit.
func ExecRunner(source config.Source) Runner {
	home, homeErr := source.Home()

	env := make([]string, 0, len(source)+1)

	for key, value := range source {
		hepKey := strings.HasPrefix(key, "HEP_") && strings.HasSuffix(key, "_API_KEY")
		if key != "PWD" && !hepKey {
			env = append(env, key+"="+value)
		}
	}

	env = append(env, "PWD="+home)

	return func(ctx context.Context, path string, args ...string) ([]byte, error) {
		if homeErr != nil {
			return nil, homeErr
		}

		if _, ok := ctx.Deadline(); !ok {
			limited, cancel := context.WithTimeout(ctx, runLimit)
			defer cancel()

			ctx = limited
		}

		command := exec.CommandContext(ctx, path, args...) //nolint:gosec // G204: a harness binary found on PATH.
		command.Env, command.Dir = env, home
		command.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		command.WaitDelay = lingerLimit
		command.Cancel = func() error { return stopGroup(command.Process.Pid) }

		output, err := command.CombinedOutput()
		if errors.Is(err, exec.ErrWaitDelay) {
			// The program succeeded and left a service behind.
			err = ctx.Err()
		}

		return output, err
	}
}

// stopGroup ends the process group: git, for one, removes a half-made clone when
// told to stop, and cannot when killed.
func stopGroup(group int) error {
	if err := syscall.Kill(-group, syscall.SIGTERM); errors.Is(err, syscall.ESRCH) {
		return os.ErrProcessDone
	} else if err != nil {
		return err
	}

	limit := time.NewTimer(stopLimit)
	defer limit.Stop()

	poll := time.NewTicker(10 * time.Millisecond)
	defer poll.Stop()

	for syscall.Kill(-group, 0) == nil {
		select {
		case <-poll.C:
		case <-limit.C:
			return syscall.Kill(-group, syscall.SIGKILL)
		}
	}

	return nil
}

// Detected is a harness found (or not) on PATH.
type Detected struct {
	Path string
	// Profile is the omp profile an install targets (DefaultOMPProfile or a
	// name); empty for other harnesses and before a profile is chosen.
	Profile string
	Harness
	Version Version
	Found   bool
	// Known is whether the version could be read.
	Known bool
}

// Supports reports whether hepos Gateway installs into the detected version
// with auth.
func (d Detected) Supports(auth string) bool {
	return d.Plan != nil && d.Found && d.Known && !d.Version.Less(d.Min(auth))
}

// Target is the harness and, for omp, its profile: the last part of an
// install's key ("omp:work").
func (d Detected) Target() string { return Target(d.ID, d.Profile) }

// Label names the target for people ("omp (profile work)").
func (d Detected) Label() string { return Label(d.Name, d.Profile) }

// Target is harness id's install target in profile (empty: none).
func Target(id, profile string) string {
	if profile == "" {
		return id
	}

	return id + ":" + profile
}

// ParseTarget splits a Target into its harness ID and profile (empty: none).
func ParseTarget(target string) (id, profile string) {
	id, profile, _ = strings.Cut(target, ":")

	return id, profile
}

// MatchesTarget reports whether name, a harness ID or a Target, selects target.
func MatchesTarget(name, target string) bool {
	id, _ := ParseTarget(target)

	return name == target || name == id
}

// Label is harness name's label in profile: the name alone for no profile
// or omp's default one.
func Label(name, profile string) string {
	if profile == "" || profile == DefaultOMPProfile {
		return name
	}

	return name + " (profile " + profile + ")"
}

// WithProfile is d targeting the omp profile.
func (d Detected) WithProfile(profile string) Detected {
	d.Profile = profile

	return d
}

// Detect looks for every harness on source's PATH and reads the version of
// those hep configures: some others take seconds and write files to say it.
func Detect(ctx context.Context, source config.Source, run Runner) []Detected {
	harnesses := Harnesses()
	found := make([]Detected, 0, len(harnesses))

	for _, harness := range harnesses {
		detected := Detected{Harness: harness}

		if path, ok := LookPath(source, harness.Binary); ok {
			detected.Path, detected.Found = path, true

			if harness.Plan != nil || harness.MinPlugin != (Version{}) {
				if output, err := run(ctx, path, "--version"); err == nil {
					detected.Version, detected.Known = ParseVersion(string(output))
				}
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

// HepCommand is how a harness should run this hep: its absolute path, with
// symlinks resolved (shell-quoted for helpers that run through a shell), or
// the link Homebrew keeps to it, since an upgrade deletes the version it
// resolves to. It is never the bare name "hep", whose PATH lookup hep cannot
// vouch for. It refuses (exit Blocked) a program another local user could
// replace before a harness next runs it, and warns about one a group could
// (see checkSelf).
func HepCommand(source config.Source, self string) (shell, path string, warnings []string, err error) {
	if resolved, err := filepath.EvalSymlinks(self); err == nil {
		self = resolved
	}

	groupWritable, err := checkSelf(source, self)
	if err != nil {
		return "", "", nil, err
	}

	if link, linkWritable := homebrewLink(self); link != "" {
		self = link

		for _, writable := range linkWritable {
			if !slices.Contains(groupWritable, writable) {
				groupWritable = append(groupWritable, writable)
			}
		}
	}

	for _, writable := range groupWritable {
		warnings = append(warnings, writable+", whose members can replace the hep your harness settings run; "+
			"install hep in a directory only you can write (for example ~/.local/bin) to avoid that")
	}

	return ShellQuote(self), self, warnings, nil
}

// homebrewLink is Homebrew's link in <prefix>/bin to self, a resolved
// <prefix>/Cellar/<formula>/<version>/bin/<name>, and what CheckChain says a
// group can write above it. It is "" for any other path, and when that link
// does not lead straight to self or another local user could change it.
func homebrewLink(self string) (link string, groupWritable []string) {
	cellar, prefix := self, ""
	for range 4 {
		cellar = filepath.Dir(cellar)
	}

	if prefix = filepath.Dir(cellar); filepath.Base(cellar) != "Cellar" {
		return "", nil
	}

	bin := filepath.Join(prefix, "bin")
	if resolved, err := filepath.EvalSymlinks(bin); err != nil || resolved != bin {
		return "", nil
	}

	link = filepath.Join(bin, filepath.Base(self))

	target, err := os.Readlink(link)
	if err != nil {
		return "", nil
	}

	if !filepath.IsAbs(target) {
		target = filepath.Join(bin, target)
	}

	if filepath.Clean(target) != self || !ownedByUserOrRoot(link) {
		return "", nil
	}

	groupWritable, reason := CheckChain(bin)
	if reason != "" {
		return "", nil
	}

	return link, groupWritable
}

// ownedByUserOrRoot reports whether path itself, not what it links to,
// belongs to you or root.
func ownedByUserOrRoot(path string) bool {
	info, err := os.Lstat(path)
	if err != nil {
		return false
	}

	stat, ok := info.Sys().(*syscall.Stat_t)

	return ok && userOrRoot(stat)
}

func userOrRoot(stat *syscall.Stat_t) bool {
	return int(stat.Uid) == os.Getuid() || stat.Uid == 0
}

// checkSelf refuses a hep executable (symlinks resolved) that another local
// user could replace, since every harness keeps running it: a go run build,
// one under TMPDIR (default /tmp), which is cleaned up; one writable by
// others or below a directory that is (a shared temporary directory: once a
// cleaner removes yours, anyone can recreate it); or one where the file or a
// directory up to / is owned by another user than you or root. Where those
// are group-writable instead it returns those, naming the path and group
// (a Homebrew /usr/local/bin is admin-writable, and admins can sudo anyway).
func checkSelf(source config.Source, self string) ([]string, error) {
	refuse := func(reason string) error {
		return exit.New(exit.Blocked, "hep will not write its path "+self+" into harness settings: "+reason+
			"; install hep in a directory only you can write (for example ~/.local/bin) and run it from there")
	}

	if !filepath.IsAbs(self) {
		return nil, refuse("it is not an absolute path")
	}

	if inGoBuild(source, self) {
		return nil, refuse("it is a go run build in the Go build cache")
	}

	tmp := source.Get("TMPDIR")
	if tmp == "" {
		tmp = "/tmp"
	}

	if within(self, tmp) {
		return nil, refuse("it is under the temporary directory " + tmp)
	}

	info, err := os.Lstat(self)
	if err != nil {
		return nil, refuse(err.Error())
	}

	if !info.Mode().IsRegular() {
		return nil, refuse(self + " is not a regular file")
	}

	groupWritable, reason := CheckChain(self)
	if reason != "" {
		return nil, refuse(reason)
	}

	return groupWritable, nil
}

// CheckChain checks path and every directory above it up to / (no symlinks:
// path is resolved): another owner than you or root, or writable by others,
// is the reason another user could replace it; groupWritable names the ones
// a group can write ("<path> is writable by group <name>"), but for a group
// that holds only you.
func CheckChain(path string) (groupWritable []string, reason string) {
	for ; ; path = filepath.Dir(path) {
		info, err := os.Lstat(path)
		if err != nil {
			return nil, err.Error()
		}

		stat, ok := info.Sys().(*syscall.Stat_t)
		if !ok || !userOrRoot(stat) {
			return nil, path + " is owned by another user"
		}

		if info.Mode().Perm()&0o002 != 0 {
			return nil, path + " is writable by others"
		}

		if info.Mode().Perm()&0o020 != 0 && !groupIsYou(path, stat.Gid) {
			groupWritable = append(groupWritable, path+" is writable by group "+groupName(stat.Gid))
		}

		if path == filepath.Dir(path) {
			return groupWritable, ""
		}
	}
}

// groupName is gid's group name, or the number when it has none.
func groupName(gid uint32) string {
	id := strconv.FormatUint(uint64(gid), 10)
	if group, err := user.LookupGroupId(id); err == nil {
		return group.Name
	}

	return id
}

// inGoBuild reports whether path is a go run build: in GOCACHE, or below a
// directory named like the default cache or a build's work directory
// (go-build, go-build123…).
func inGoBuild(source config.Source, path string) bool {
	if cache := source.Get("GOCACHE"); filepath.IsAbs(cache) && within(path, cache) {
		return true
	}

	for _, part := range strings.Split(filepath.Dir(path), string(filepath.Separator)) {
		if strings.HasPrefix(part, "go-build") {
			return true
		}
	}

	return false
}

// within reports whether path is below dir (symlinks in dir resolved).
func within(path, dir string) bool {
	if resolved, err := filepath.EvalSymlinks(dir); err == nil {
		dir = resolved
	}

	rel, err := filepath.Rel(dir, path)

	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

var shellSafe = regexp.MustCompile(`^[A-Za-z0-9_./+-]+$`)

// ShellQuote is value as one POSIX shell word.
func ShellQuote(value string) string {
	if shellSafe.MatchString(value) {
		return value
	}

	return "'" + regexp.MustCompile(`'`).ReplaceAllString(value, `'\''`) + "'"
}
