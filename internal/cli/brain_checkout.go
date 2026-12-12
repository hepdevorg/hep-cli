package cli

import (
	"context"
	"crypto/rand"
	"errors"
	"io"
	"io/fs"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

const brainMaxFile = 4 << 20

var (
	errBrainPath  = exit.New(exit.Usage, "unsafe Brain checkout path; use regular files and directories, not symlinks")
	errBrainRead  = exit.New(exit.Failure, "could not read Brain checkout files")
	errBrainWrite = exit.New(exit.Failure, "could not write Brain checkout files")
)

type brainCheckoutFS struct {
	root *os.Root
}

type brainCheckoutFile struct {
	bytes  []byte
	mode   fs.FileMode
	exists bool
}

func openBrainCheckout(env *Env) (*brainCheckoutFS, error) {
	if env.Getwd == nil {
		return nil, exit.New(exit.Failure, "could not find the current checkout")
	}

	cwd, err := env.Getwd()
	if err != nil || !filepath.IsAbs(cwd) {
		return nil, exit.New(exit.Failure, "could not find the current checkout")
	}

	for dir := filepath.Clean(cwd); ; dir = filepath.Dir(dir) {
		info, err := os.Lstat(filepath.Join(dir, ".git"))
		switch {
		case err == nil:
			if !info.Mode().IsRegular() && !info.IsDir() {
				return nil, errBrainPath
			}

			root, err := os.OpenRoot(dir)
			if err != nil {
				return nil, errBrainRead
			}

			return &brainCheckoutFS{root: root}, nil
		case !errors.Is(err, fs.ErrNotExist):
			return nil, errBrainRead
		case dir == filepath.Dir(dir):
			return nil, exit.New(exit.Usage, "run `hep brain` from inside a Git checkout")
		}
	}
}

func brainOutputPath(path string) bool {
	if path == "" || len(path) > 512 {
		return false
	}

	for segment := range strings.SplitSeq(path, "/") {
		if segment == "" || segment == "." || segment == ".." || strings.EqualFold(segment, ".git") ||
			!brainName(segment, "_.-") {
			return false
		}
	}

	return true
}

func brainName(name, punctuation string) bool {
	for _, c := range name {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', strings.ContainsRune(punctuation, c):
		default:
			return false
		}
	}

	return name != ""
}

func brainMarkdownPath(path string) bool {
	return brainOutputPath(path) && strings.HasSuffix(path, ".md")
}

func brainPathsOverlap(a, b string) bool {
	a, b = strings.ToLower(a), strings.ToLower(b)

	return a == b || strings.HasPrefix(a, b+"/") || strings.HasPrefix(b, a+"/")
}

// directory checks each component instead of following even in-root symlinks.
// os.Root independently bounds every subsequent open and rename to the checkout.
func (c *brainCheckoutFS) directory(path string) (bool, error) {
	if path == "." {
		return true, nil
	}

	var prefix string

	for segment := range strings.SplitSeq(path, "/") {
		prefix = filepath.Join(prefix, segment)

		info, err := c.root.Lstat(prefix)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			return false, nil
		case err != nil:
			return false, errBrainRead
		case !info.IsDir():
			return false, errBrainPath
		}
	}

	return true, nil
}

func (c *brainCheckoutFS) read(path string) (brainCheckoutFile, error) {
	exists, err := c.directory(filepath.Dir(path))
	if err != nil || !exists {
		return brainCheckoutFile{}, err
	}

	return readBrainCheckoutFile(c.root, path)
}

func readBrainCheckoutFile(root *os.Root, path string) (brainCheckoutFile, error) {
	var state brainCheckoutFile

	info, err := root.Lstat(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return state, nil
	case err != nil:
		return state, errBrainRead
	case !info.Mode().IsRegular():
		return state, errBrainPath
	}

	file, err := root.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return state, errBrainRead
	}
	defer file.Close() //nolint:errcheck // Read errors are handled directly.

	stat, err := file.Stat()
	if err != nil || !stat.Mode().IsRegular() {
		return state, errBrainPath
	}

	body, err := io.ReadAll(io.LimitReader(file, brainMaxFile+1))
	if err != nil {
		return state, errBrainRead
	}

	if len(body) > brainMaxFile {
		return state, exit.New(exit.Usage, "Brain checkout file exceeds the 4 MiB read limit")
	}

	return brainCheckoutFile{bytes: body, mode: stat.Mode().Perm(), exists: true}, nil
}

func (c *brainCheckoutFS) write(path string, body []byte, mode fs.FileMode, exclusive bool) error {
	dir := filepath.Dir(path)

	exists, err := c.directory(dir)
	if err != nil {
		return err
	}

	if !exists && c.root.MkdirAll(dir, 0o755) != nil {
		return errBrainWrite
	}

	parent, err := c.root.OpenRoot(dir)
	if err != nil {
		return errBrainWrite
	}
	defer parent.Close() //nolint:errcheck // Closing a directory cannot change the write result.

	return writeBrainCheckoutFile(parent, filepath.Base(path), body, mode, exclusive)
}

func writeBrainCheckoutFile(parent *os.Root, name string, body []byte, mode fs.FileMode, exclusive bool) error {
	tmp := ".hep-brain-" + rand.Text()

	file, err := parent.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return errBrainWrite
	}
	defer parent.Remove(tmp) //nolint:errcheck // The temp name is removed by rename on success.

	_, writeErr := file.Write(body)
	modeErr := file.Chmod(mode)
	closeErr := file.Close()

	if writeErr != nil || modeErr != nil || closeErr != nil {
		return errBrainWrite
	}

	if exclusive {
		if err := parent.Link(tmp, name); errors.Is(err, fs.ErrExist) {
			return exit.New(
				exit.Conflict,
				"`.brain.yaml` already exists; keep or edit it before running `hep brain sync`",
			)
		} else if err != nil {
			return errBrainWrite
		}

		return nil
	}

	if parent.Rename(tmp, name) != nil {
		return errBrainWrite
	}

	return nil
}

func brainRepoID(repo string) bool {
	if repo == "" || repo[0] < '1' || repo[0] > '9' || strings.Trim(repo, "0123456789") != "" {
		return false
	}

	_, err := strconv.ParseInt(repo, 10, 64)

	return err == nil
}

func validBrainRepo(repo string) bool {
	owner, name, ok := strings.Cut(repo, "/")

	return brainRepoID(repo) || (ok && len(owner) <= 39 && len(name) <= 100 && brainName(owner, "-") &&
		brainName(name, "_.-") && name != "." && name != "..")
}

func brainOriginRepository(origin string) string {
	origin = strings.TrimSpace(origin)
	if repo, ok := strings.CutPrefix(origin, "git@github.com:"); ok {
		return strings.TrimSuffix(repo, ".git")
	}

	u, err := url.Parse(origin)
	if err != nil || !strings.EqualFold(u.Hostname(), "github.com") || u.RawQuery != "" || u.Fragment != "" ||
		(u.Scheme != "https" && u.Scheme != "ssh" && u.Scheme != "git" && u.Scheme != "http") {
		return ""
	}

	return strings.TrimSuffix(strings.TrimPrefix(strings.TrimSuffix(u.EscapedPath(), "/"), "/"), ".git")
}

func (c *brainCheckoutFS) repository(ctx context.Context, env *Env, explicit string, ci bool) (string, error) {
	if explicit != "" {
		if !validBrainRepo(explicit) {
			return "", exit.New(exit.Usage, "--repo must be a GitHub owner/name or a positive repository ID")
		}

		return explicit, nil
	}

	if ci && env.Source["GITHUB_REPOSITORY_ID"] != "" {
		id := env.Source.Get("GITHUB_REPOSITORY_ID")
		if !brainRepoID(id) {
			return "", exit.New(exit.Usage, "GITHUB_REPOSITORY_ID must be a positive repository ID")
		}

		return id, nil
	}

	out, err := c.git(ctx, env, "config", "--local", "--no-includes", "--get", "remote.origin.url")
	repo := brainOriginRepository(string(out))

	if err != nil || !validBrainRepo(repo) || brainRepoID(repo) {
		return "", exit.New(
			exit.Usage,
			"could not identify a GitHub origin; use `--repo owner/name` or a repository ID",
		)
	}

	return repo, nil
}

func (c *brainCheckoutFS) git(ctx context.Context, env *Env, args ...string) ([]byte, error) {
	cwd := c.root.Name()
	path := env.Source.Get("PATH")

	if path == "" {
		path = "/usr/bin:/usr/local/bin:/opt/homebrew/bin"
	}

	realCWD, err := filepath.EvalSymlinks(cwd)
	if err != nil {
		return nil, errBrainRead
	}

	for _, dir := range filepath.SplitList(path) {
		if !filepath.IsAbs(dir) {
			continue
		}

		git, err := filepath.EvalSymlinks(filepath.Join(dir, "git"))
		if err != nil || strings.HasPrefix(git, realCWD+string(filepath.Separator)) {
			continue
		}

		info, err := os.Stat(git)
		if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o111 == 0 {
			continue
		}

		base := []string{"-c", "core.fsmonitor=false", "-c", "core.hooksPath=/dev/null"}
		//nolint:gosec // The executable is absolute and outside the checkout; callers supply fixed Git operations and validated paths.
		cmd := exec.CommandContext(ctx, git, append(base, args...)...)
		cmd.Dir = cwd
		cmd.Env = []string{
			"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_OPTIONAL_LOCKS=0", "GIT_NO_LAZY_FETCH=1",
		}

		return cmd.Output()
	}

	return nil, errBrainRead
}

func (c *brainCheckoutFS) canWritePersonal(ctx context.Context, env *Env, path string) error {
	tracked, err := c.git(ctx, env, "ls-files", "--cached", "-z", "--", path)
	if err != nil {
		return exit.New(exit.Failure, "could not verify that the Brain personal output is untracked")
	}

	if len(tracked) != 0 {
		return exit.New(exit.Usage, "Brain personal output must not be tracked by Git")
	}

	if _, err := c.git(ctx, env, "check-ignore", "-q", "--", path); err != nil {
		var status *exec.ExitError
		if errors.As(err, &status) && status.ExitCode() == 1 {
			return exit.New(
				exit.Usage,
				"Brain personal output must be gitignored; run `hep brain init` or ignore its custom path",
			)
		}

		return exit.New(exit.Failure, "could not verify that the Brain personal output is gitignored")
	}

	return nil
}
