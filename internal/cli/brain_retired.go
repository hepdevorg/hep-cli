package cli

import (
	"bytes"
	"context"
	"errors"
	"os/exec"
	"path/filepath"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

// The index provides discovery on a fresh checkout, not authority to delete a
// file. Never search the worktree for markers: it includes private local files.
// Inspect only the two public defaults and tracked candidates through os.Root.
func (c *brainCheckoutFS) retiredCandidates(
	ctx context.Context,
	env *Env,
	current brainOutputs,
) (map[string]struct{}, error) {
	paths, err := c.git(ctx, env, "grep", "--cached", "--no-textconv", "--no-recurse-submodules", "--no-color",
		"-l", "-z", "-F", "-e", brainAgentsOwner, "-e", brainRuleOwner, "--", "*.md", ":(exclude,icase)"+brainLocalFile)
	if err != nil {
		var status *exec.ExitError
		if !errors.As(err, &status) || status.ExitCode() != 1 { // git grep returns 1 for no matches.
			return nil, exit.New(exit.Failure, "could not check tracked Brain destinations")
		}
	}

	candidates := make(map[string]struct{})

	for name := range bytes.SplitSeq(paths, []byte{0}) {
		path := string(name)
		if brainMarkdownPath(path) && path != current.Agents && filepath.Dir(path) != current.Rules {
			candidates[path] = struct{}{}
		}
	}

	if !brainPathsOverlap(brainAgentsFile, current.Agents) && !brainPathsOverlap(brainAgentsFile, current.Rules) {
		candidates[brainAgentsFile] = struct{}{}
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

	return candidates, nil
}

func (c *brainCheckoutFS) retiredChanges(
	ctx context.Context,
	env *Env,
	input *brainSyncInput,
	check bool,
) ([]brainFileChange, error) {
	current := input.cfg.Outputs

	candidates, err := c.retiredCandidates(ctx, env, current)
	if err != nil {
		return nil, err
	}

	// A former rule may itself become the configured instructions file.
	if brainOwnedRule(current.Agents, input.agents.bytes) {
		input.agents.bytes = nil
	}

	var changes []brainFileChange

	for path := range candidates {
		file, err := c.read(path)
		if err != nil {
			return nil, err
		}

		switch {
		case brainOwnedRule(path, file.bytes):
			changes = append(changes, brainFileChange{path: path, remove: true})
		case brainOwnedBlock(path, file.bytes):
			change, err := planBrainBlock(path, file, nil, file.mode, check)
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
func brainOwnedBlock(path string, body []byte) bool {
	var begin bool

	for line := range bytes.SplitSeq(body, []byte("\n")) {
		if begin && bytes.Equal(bytes.TrimSuffix(line, []byte("\r")), []byte(brainAgentsOwner+path+" -->")) {
			return true
		}

		begin = bytes.HasPrefix(line, []byte(brainMarkerBegin+" etag="))
	}

	return false
}

func brainOwnedRule(path string, body []byte) bool {
	marker := []byte(brainRuleOwner + path + " -->")

	for line := range bytes.SplitSeq(body, []byte("\n")) {
		if bytes.Equal(bytes.TrimSuffix(line, []byte("\r")), marker) {
			return true
		}
	}

	return false
}
