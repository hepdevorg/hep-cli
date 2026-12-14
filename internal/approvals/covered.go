package approvals

import (
	"bytes"
	"context"
	"errors"
	"os/exec"
	"strings"
	"time"

	hepa "github.com/hepdevorg/hepos-approvals/client"
	"github.com/hepdevorg/hepos-approvals/client/manifest"

	"github.com/hepdevorg/hep-cli/internal/config"
)

// Git runs git with args and returns its standard output; a git that ran and
// failed answers an *exec.ExitError.
type Git func(ctx context.Context, args ...string) ([]byte, error)

// gitTimeout bounds one git command.
const gitTimeout = 30 * time.Second

// ExecGit runs git in dir with the environment a child may read from source
// (config.Source.Child), the network settings of a lazy partial-clone fetch
// and git's repository, configuration and SSH agent variables: no key of
// hep's or provider key reaches git or its hooks.
func ExecGit(source config.Source, dir string) Git {
	env := source.Child(nil, config.Names(config.NetworkNames, config.GitNames)...)

	return func(ctx context.Context, args ...string) ([]byte, error) {
		ctx, cancel := context.WithTimeout(ctx, gitTimeout)
		defer cancel()

		//nolint:gosec // G204: git with hep's own arguments; paths are literal pathspecs after "--".
		command := exec.CommandContext(ctx, "git", append([]string{"--literal-pathspecs"}, args...)...)
		command.Dir, command.Env = dir, env

		return command.Output()
	}
}

// ErrNoWorkTree is a directory that is not inside a git repository with a
// commit at HEAD.
var ErrNoWorkTree = errors.New("not in a git repository with a commit at HEAD")

// Why a covered path no longer matches its capture.
const (
	// ReasonChanged: the path's tree entry at HEAD differs from the one at
	// the capture commit (its content or its mode).
	ReasonChanged = "changed"
	// ReasonMissing: the path does not exist at HEAD.
	ReasonMissing = "missing_at_head"
	// ReasonNoCapture: the capture commit is not in the local repository,
	// so nothing can be established about the path (fetch it).
	ReasonNoCapture = "capture_commit_unavailable"
	// ReasonRecorded: at the capture commit the path is not the tree the
	// manifest recorded.
	ReasonRecorded = "recorded_tree_mismatch"
	// ReasonNothingCovered: the revision covers no path, so an approval is
	// bound to no content at all.
	ReasonNothingCovered = "nothing_covered"
	// ReasonNotCaptured: the repository's rule covers the path, and the
	// capture does not name it (the GitHub check's Missing).
	ReasonNotCaptured = "not_captured"
	// ReasonCoverageUnknown: the api did not say which paths the rule
	// requires, so the capture's completeness is not established.
	ReasonCoverageUnknown = "rule_coverage_unknown"
)

// StalePath is a covered path whose content at HEAD is not the content the
// approval was given for.
type StalePath struct {
	Path   string `json:"path"`
	Reason string `json:"reason"`
}

// Head resolves the local HEAD commit.
func Head(ctx context.Context, git Git) (string, error) {
	out, err := git(ctx, "rev-parse", "--verify", "--quiet", "HEAD^{commit}")
	if err != nil {
		if _, failed := errors.AsType[*exec.ExitError](err); failed {
			return "", ErrNoWorkTree
		}

		return "", err
	}

	head := strings.TrimSpace(string(out))
	if !manifest.IsGitObject(head) {
		return "", ErrNoWorkTree
	}

	return head, nil
}

// StaleCovered compares each covered path at head with the capture, as
// Approvals' GitHub check binds an approval to content: the path's tree
// entry (mode and object) at head must be the one at the capture commit,
// whose object must be the tree the manifest recorded. A capture commit the
// local repository does not hold establishes nothing: every path is stale
// until it is fetched. A revision that covers nothing binds nothing, so it
// is stale too. The answer is in covered's order; empty when all match.
func StaleCovered(ctx context.Context, git Git, head, commit string, covered []manifest.Covered) ([]StalePath, error) {
	var stale []StalePath

	if len(covered) == 0 {
		return []StalePath{{Path: ".", Reason: ReasonNothingCovered}}, nil
	}

	held, err := hasCommit(ctx, git, commit)
	if err != nil {
		return nil, err
	}

	for _, c := range covered {
		reason, err := compare(ctx, git, held, head, commit, c)
		if err != nil {
			return nil, err
		}

		if reason != "" {
			stale = append(stale, StalePath{Path: c.Path, Reason: reason})
		}
	}

	return stale, nil
}

// Uncaptured are the stale paths of a gate entry's rule coverage: each path
// the rule requires that the capture does not name, and the whole
// repository when the api did not say (an older api): the GitHub check
// refuses either, so no local check may pass them.
func Uncaptured(entry hepa.GateEntry) []StalePath {
	if entry.Missing == nil {
		return []StalePath{{Path: ".", Reason: ReasonCoverageUnknown}}
	}

	stale := make([]StalePath, 0, len(entry.Missing))
	for _, path := range entry.Missing {
		stale = append(stale, StalePath{Path: path, Reason: ReasonNotCaptured})
	}

	return stale
}

func compare(ctx context.Context, git Git, held bool, head, commit string, c manifest.Covered) (string, error) {
	if !held || !manifest.IsGitObject(commit) {
		return ReasonNoCapture, nil
	}

	at, err := entryAt(ctx, git, head, c.Path)
	if err != nil {
		return "", err
	}

	if at == "" {
		return ReasonMissing, nil
	}

	before, err := entryAt(ctx, git, commit, c.Path)
	if err != nil {
		return "", err
	}

	switch {
	case before == "" || !strings.HasSuffix(before, " "+c.Tree):
		return ReasonRecorded, nil
	case at != before:
		return ReasonChanged, nil
	default:
		return "", nil
	}
}

// hasCommit reports whether the repository holds commit.
func hasCommit(ctx context.Context, git Git, commit string) (bool, error) {
	if !manifest.IsGitObject(commit) {
		return false, nil
	}

	if _, err := git(ctx, "cat-file", "-e", commit+"^{commit}"); err != nil {
		if _, failed := errors.AsType[*exec.ExitError](err); failed {
			return false, nil
		}

		return false, err
	}

	return true, nil
}

// entryAt is path's tree entry at commit rev as "<mode> <object>", "" when
// the path does not exist there; "." is the commit's root tree.
func entryAt(ctx context.Context, git Git, rev, path string) (string, error) {
	if path == "." {
		out, err := git(ctx, "rev-parse", "--verify", "--quiet", rev+"^{tree}")
		if err != nil {
			return "", err
		}

		return "040000 " + strings.TrimSpace(string(out)), nil
	}

	out, err := git(ctx, "ls-tree", "-z", "--full-tree", rev, "--", path)
	if err != nil {
		return "", err
	}

	for record := range bytes.SplitSeq(out, []byte{0}) {
		meta, name, ok := bytes.Cut(record, []byte{'\t'})
		if !ok || string(name) != path {
			continue
		}

		fields := strings.Fields(string(meta))
		if len(fields) != 3 {
			return "", errors.New("git ls-tree answered an entry hep cannot read")
		}

		return fields[0] + " " + fields[2], nil
	}

	return "", nil
}

// Repository is the github.com/<owner>/<repository> of the origin remote.
func Repository(ctx context.Context, git Git) (string, error) {
	out, err := git(ctx, "remote", "get-url", "origin")
	if err != nil {
		if _, failed := errors.AsType[*exec.ExitError](err); failed {
			return "", errors.New("this repository has no origin remote; pass --repository github.com/<owner>/<repo>")
		}

		return "", err
	}

	repository, ok := GitHubRepository(strings.TrimSpace(string(out)))
	if !ok {
		return "", errors.New("the origin remote is not a GitHub repository; " +
			"pass --repository github.com/<owner>/<repo>")
	}

	return repository, nil
}

// GitHubRepository reads github.com/<owner>/<repository> from a GitHub
// remote URL (https, ssh or scp-like) or from that form itself.
func GitHubRepository(remote string) (string, bool) {
	rest := remote

	for _, prefix := range []string{
		"https://github.com/", "http://github.com/", "ssh://git@github.com/", "git@github.com:", "github.com/",
	} {
		if after, ok := strings.CutPrefix(remote, prefix); ok {
			rest = after

			break
		}
	}

	if rest == remote {
		return "", false
	}

	rest = strings.TrimSuffix(strings.TrimSuffix(rest, "/"), ".git")

	owner, name, ok := strings.Cut(rest, "/")
	if !ok || !repoName(owner) || !repoName(name) {
		return "", false
	}

	return "github.com/" + owner + "/" + name, true
}

func repoName(s string) bool {
	if s == "" || s == "." || s == ".." || len(s) > 100 {
		return false
	}

	return strings.Trim(s, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_.-") == ""
}
