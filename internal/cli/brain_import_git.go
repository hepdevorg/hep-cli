package cli

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

var brainGitObject = regexp.MustCompile(`^(?:[a-f0-9]{40}|[a-f0-9]{64})$`)

func validBrainRepo(repo string) bool {
	owner, name, ok := strings.Cut(repo, "/")

	return ok && len(owner) <= 39 && len(name) <= 100 && brainName(owner, "-") &&
		brainName(name, "_.-") && name != "." && name != ".."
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

func brainGitHubSource(source string) string {
	u, err := url.Parse(source)
	if err != nil || u.Scheme != "https" || u.Host != "github.com" || u.User != nil || u.RawQuery != "" ||
		u.ForceQuery ||
		u.Fragment != "" ||
		u.RawPath != "" {
		return ""
	}

	slug := strings.TrimSuffix(strings.TrimPrefix(u.Path, "/"), ".git")
	if !validBrainRepo(slug) {
		return ""
	}

	return strings.ToLower(slug)
}

type brainGitBuffer struct {
	bytes.Buffer
	limit int
}

func (b *brainGitBuffer) Write(data []byte) (int, error) {
	if len(data) > b.limit-b.Len() {
		return 0, errBrainImportLimit
	}

	return b.Buffer.Write(data)
}

func (req *brainImportRequest) repository(ctx context.Context, env *Env, source string) error {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()

	root, err := filepath.Abs(source)
	if err != nil {
		return errBrainPath
	}

	remote := strings.Contains(source, "://")
	if remote {
		req.Source = brainGitHubSource(source)
		if req.Source == "" {
			return exit.New(exit.Usage, "use a local Git checkout or an HTTPS github.com/owner/repo URL")
		}

		root, err = os.MkdirTemp("", "hep-brain-import-*")
		if err != nil {
			return errBrainWrite
		}
		defer os.RemoveAll(root) //nolint:errcheck // The directory contains only the isolated clone.
	} else {
		info, statErr := os.Lstat(root)
		if statErr != nil || !info.IsDir() {
			return errBrainPath
		}

		git, statErr := os.Lstat(filepath.Join(root, ".git"))
		if statErr != nil || (!git.IsDir() && !git.Mode().IsRegular()) {
			return exit.New(
				exit.Usage,
				"provide the root of a local Git checkout, or use --as obsidian for a plain directory",
			)
		}
	}

	git := brainImportGit(env, root)
	if git == "" {
		return exit.New(exit.Failure, "could not locate Git outside the import source")
	}

	if remote {
		_, err = runBrainImportGit(
			ctx,
			git,
			root,
			0,
			"clone",
			"--quiet",
			"--bare",
			"--depth=1",
			"--no-tags",
			"--template=",
			"--",
			"https://github.com/"+req.Source+".git",
			".",
		)
		if err != nil {
			return err
		}
	} else {
		origin, err := runBrainImportGit(
			ctx,
			git,
			root,
			1024,
			"config",
			"--local",
			"--no-includes",
			"--get",
			"remote.origin.url",
		)
		if err != nil {
			return err
		}

		req.Source = strings.ToLower(brainOriginRepository(string(origin)))
		if !validBrainRepo(req.Source) {
			return exit.New(
				exit.Usage,
				"the local Git checkout must have a GitHub origin; use --as obsidian to import "+
					"its files from disk",
			)
		}
	}

	head, err := runBrainImportGit(ctx, git, root, 128, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return err
	}

	req.Revision = strings.TrimSpace(string(head))
	if !brainGitObject.MatchString(req.Revision) {
		return errBrainRead
	}

	args := []string{"ls-tree", "-r", "-z", req.Revision, "--"}
	for _, mapping := range req.Mappings {
		if mapping.Directory == "." {
			args = args[:5]
			break
		}

		args = append(args, mapping.Directory)
	}

	tree, err := runBrainImportGit(ctx, git, root, 1<<20, args...)
	if err != nil {
		return err
	}

	for record := range strings.SplitSeq(strings.TrimSuffix(string(tree), "\x00"), "\x00") {
		if record == "" {
			continue
		}

		entry, name, ok := strings.Cut(record, "\t")
		if !ok {
			return errBrainRead
		}

		if !req.mapped(name, false) {
			continue
		}

		mode, rest, _ := strings.Cut(entry, " ")
		typ, hash, _ := strings.Cut(rest, " ")

		if mode == "120000" || mode == "160000" {
			return errBrainPath
		}

		if !brainImportMarkdown(name) {
			continue
		}

		if (mode != "100644" && mode != "100755") || typ != "blob" || !brainGitObject.MatchString(hash) ||
			!validBrainImportPath(name) {
			return errBrainPath
		}

		if len(req.Files) >= brainImportFiles {
			return errBrainImportLimit
		}

		blob, err := runBrainImportGit(
			ctx,
			git,
			root,
			min(brainImportFileBytes, brainImportBytes-req.bytes),
			"show",
			"--no-ext-diff",
			"--no-textconv",
			hash,
			"--",
		)
		if err != nil {
			return err
		}

		if err := req.add(name, blob); err != nil {
			return err
		}
	}

	return nil
}

func brainImportGit(env *Env, source string) string {
	search := env.Source.Get("PATH")
	if search == "" {
		search = "/usr/bin:/usr/local/bin:/opt/homebrew/bin"
	}

	source, err := filepath.EvalSymlinks(source)
	if err != nil {
		return ""
	}

	for _, dir := range filepath.SplitList(search) {
		if !filepath.IsAbs(dir) {
			continue
		}

		git, err := filepath.EvalSymlinks(filepath.Join(dir, "git"))
		if err != nil || strings.HasPrefix(git, source+string(filepath.Separator)) {
			continue
		}

		info, err := os.Stat(git)
		if err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0o111 != 0 {
			return git
		}
	}

	return ""
}

func runBrainImportGit(ctx context.Context, git, root string, limit int, args ...string) ([]byte, error) {
	base := []string{
		"--no-pager",
		"--literal-pathspecs",
		"-c",
		"core.fsmonitor=false",
		"-c",
		"core.hooksPath=/dev/null",
		"-c",
		"http.followRedirects=false",
		"-c",
		"credential.helper=",
		"-c",
		"protocol.allow=never",
		"-c",
		"protocol.https.allow=always",
	}
	//nolint:gosec // Absolute Git binary with fixed operations and validated arguments.
	cmd := exec.CommandContext(ctx, git, append(base, args...)...)
	cmd.Dir = root
	cmd.Env = []string{
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_TERMINAL_PROMPT=0",
		"GIT_NO_REPLACE_OBJECTS=1",
		"GIT_NO_LAZY_FETCH=1",
	}
	cmd.WaitDelay = time.Second
	out := &brainGitBuffer{limit: limit}

	cmd.Stdout, cmd.Stderr = out, io.Discard
	if err := cmd.Run(); err != nil {
		if errors.Is(err, errBrainImportLimit) {
			return nil, err
		}

		return nil, exit.New(exit.Failure, "could not read the pinned Git import source")
	}

	return out.Bytes(), nil
}
