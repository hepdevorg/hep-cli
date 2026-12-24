package gateway

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"

	"github.com/bytedance/sonic"
)

// choices is what the person decided about `hep install`.
type choices struct {
	// LeftOut are the install targets left unticked in its list, by environment.
	LeftOut map[string][]string `json:"left_out,omitempty"`
	// BrainAsks are the environments whose Brain Claude Code is to ask about.
	BrainAsks []string `json:"brain_asks,omitempty"`
}

// choicesPath is ~/.config/hep/gateway/choices.json, next to the manifest.
func choicesPath(dir string) string { return filepath.Join(manifestDir(dir), "choices.json") }

func readChoices(dir string) (choices, error) {
	var stored choices

	path := choicesPath(dir)

	body, exists, _, err := readFile(path)
	if err != nil || !exists {
		return stored, err
	}

	if err = sonic.Unmarshal(body, &stored); err != nil {
		return stored, fmt.Errorf("%s is not valid: %w", path, err)
	}

	return stored, nil
}

// LeftOut are the install targets the person left out of `hep install` for
// profile.
func (s *Service) LeftOut(profile Profile) ([]string, error) {
	stored, err := readChoices(s.Dir)

	return stored.LeftOut[profile.Name], err
}

// SetLeftOut forgets that chosen were left out for profile, and remembers
// left. The caller holds Lock.
func (s *Service) SetLeftOut(profile Profile, chosen, left []string) error {
	if !s.locked.Load() {
		return errUnlocked
	}

	stored, err := readChoices(s.Dir)
	if err != nil {
		return err
	}

	before := stored.LeftOut[profile.Name]
	targets := slices.DeleteFunc(slices.Clone(before), func(target string) bool {
		return slices.Contains(chosen, target)
	})
	targets = append(targets, left...)
	slices.Sort(targets)

	targets = slices.Compact(targets)
	if slices.Equal(targets, before) {
		return nil
	}

	if stored.LeftOut == nil {
		stored.LeftOut = map[string][]string{}
	}

	stored.LeftOut[profile.Name] = targets
	if len(targets) == 0 {
		delete(stored.LeftOut, profile.Name)
	}

	return s.writeChoices(stored)
}

// BrainAsks reports whether the person had Claude Code ask before it reads
// profile's Brain.
func (s *Service) BrainAsks(profile Profile) (bool, error) {
	stored, err := readChoices(s.Dir)

	return slices.Contains(stored.BrainAsks, profile.Name), err
}

// SetBrainAsks remembers, or forgets, that Claude Code is to ask before it reads
// profile's Brain. The caller holds Lock.
func (s *Service) SetBrainAsks(profile Profile, asks bool) error {
	if !s.locked.Load() {
		return errUnlocked
	}

	stored, err := readChoices(s.Dir)
	if err != nil || slices.Contains(stored.BrainAsks, profile.Name) == asks {
		return err
	}

	if asks {
		stored.BrainAsks = append(stored.BrainAsks, profile.Name)
	} else {
		stored.BrainAsks = slices.DeleteFunc(stored.BrainAsks, func(env string) bool { return env == profile.Name })
	}

	return s.writeChoices(stored)
}

// writeChoices stores what the person decided, or removes the file once that is
// nothing.
func (s *Service) writeChoices(stored choices) error {
	if len(stored.LeftOut) == 0 && len(stored.BrainAsks) == 0 {
		err := os.Remove(choicesPath(s.Dir))
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}

		return err
	}

	body, err := sonic.ConfigStd.MarshalIndent(stored, "", "  ")
	if err != nil {
		return err
	}

	return writeFile(choicesPath(s.Dir), append(body, '\n'), 0o600, nil)
}
