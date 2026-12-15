package cli

import (
	"bytes"
	"context"
	"errors"
	"os/exec"
	"path/filepath"

	brainclient "github.com/hepdevorg/hep-cli/pkg/brain"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

// Git provides discovery, not authority to delete. Outside the public
// destinations only inspect tracked candidates, never private local files.
func (c *brainCheckoutFS) retiredCandidates(
	ctx context.Context,
	env *Env,
	input *brainSyncInput,
) (map[string]struct{}, error) {
	current := input.cfg.Outputs
	candidates := make(map[string]struct{})

	for _, search := range [][]string{
		{"--cached", "--", "*.md", ":(exclude,icase)" + brainLocalFile},
		{"--untracked", "--exclude-standard", "--", "docs/*.md"},
	} {
		args := []string{
			"grep", "--no-textconv", "--no-recurse-submodules", "--no-color", "-l", "-z", "-F",
			"-e", brainAgentsOwner, "-e", brainFileOwner, "-e", brainRuleOwner,
		}

		paths, err := c.git(ctx, env, append(args, search...)...)
		if err != nil {
			var status *exec.ExitError
			if !errors.As(err, &status) || status.ExitCode() != 1 { // git grep returns 1 for no matches.
				return nil, exit.New(exit.Failure, "could not check Brain destinations")
			}
		}

		for name := range bytes.SplitSeq(paths, []byte{0}) {
			path := string(name)
			if brainMarkdownPath(path) && path != current.Agents && filepath.Dir(path) != current.Rules {
				candidates[path] = struct{}{}
			}
		}
	}

	for _, path := range []string{brainAgentsFile, brainLearningsFile} {
		if !brainPathsOverlap(path, current.Agents) && !brainPathsOverlap(path, current.Rules) {
			candidates[path] = struct{}{}
		}
	}

	if current.Rules != brainRulesPath {
		rules, err := c.listRules(brainRulesPath, true)
		if err != nil {
			return nil, err
		}

		for name := range rules {
			path := filepath.Join(brainRulesPath, name)
			if path != current.Agents {
				candidates[path] = struct{}{}
			}
		}
	}

	for _, file := range input.files {
		delete(candidates, file.Path)
	}

	return candidates, nil
}

func (c *brainCheckoutFS) retiredChanges(
	ctx context.Context,
	env *Env,
	input *brainSyncInput,
	check bool,
) ([]brainFileChange, error) {
	candidates, err := c.retiredCandidates(ctx, env, input)
	if err != nil {
		return nil, err
	}

	var changes []brainFileChange

	for path := range candidates {
		file, err := c.read(path)
		if err != nil {
			return nil, err
		}

		rule, err := brainOwnedRule(path, file.bytes)
		if err != nil {
			return nil, err
		}

		switch {
		case rule:
			changes = append(changes, brainFileChange{path: path, before: file, remove: true})
		case brainOwnedBlock(path, file.bytes):
			change, err := planBrainBlock(path, file, nil, brainFileOwner, check)
			if err != nil {
				return nil, err
			}

			changes = append(changes, change)
		}
	}

	return changes, nil
}

// Bind ownership to the precise destination, not just an example of a marker
// in another Markdown file. A personal block never has an ownership line.
func brainOwnerLine(path string, line []byte) bool {
	if bytes.HasPrefix(line, []byte(brainAgentsOwner)) {
		return bytes.Equal(line, []byte(brainAgentsOwner+path+" -->"))
	}

	return bytes.HasPrefix(line, []byte(brainFileOwner)) && bytes.Equal(line, []byte(brainFileOwner+path+" -->")) &&
		brainclient.ValidContributionPath(path)
}

func brainOwnedBlock(path string, body []byte) bool {
	for line := range bytes.SplitSeq(body, []byte("\n")) {
		if brainOwnerLine(path, bytes.TrimSuffix(line, []byte("\r"))) {
			return true
		}
	}

	return false
}

func brainOwnedRule(path string, body []byte) (bool, error) {
	if !bytes.Contains(body, []byte(brainRuleOwner)) {
		return false, nil
	}

	marker := []byte(brainRuleOwner + path + " -->")

	for line := range bytes.SplitSeq(body, []byte("\n")) {
		if bytes.Equal(bytes.TrimSuffix(line, []byte("\r")), marker) {
			if bytes.Count(body, []byte("<!-- hep-brain:")) != 1 {
				return false, errBrainOwnership
			}

			return true, nil
		}
	}

	return false, nil
}
