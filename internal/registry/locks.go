package registry

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/bytedance/sonic"

	"github.com/hepdevorg/hep-cli/internal/config"
)

// LockedSource is a source as agnthub's lock records it.
type LockedSource struct {
	Kind     string `json:"kind"`
	Locator  string `json:"locator"`
	Revision string `json:"revision"`
}

// LockedArtifact is one harness's file of an agent agnthub installed.
type LockedArtifact struct {
	Harness string `json:"harness"`
	Path    string `json:"path"`
}

// LockedAgent is an agent agnthub installed.
type LockedAgent struct {
	Source    LockedSource     `json:"source"`
	Agent     string           `json:"agent"`
	Origin    string           `json:"origin"`
	Artifacts []LockedArtifact `json:"artifacts"`
}

// Key is agnthub's key of the agent (AgentKey for the Registry's).
func (a LockedAgent) Key() string { return a.Source.Kind + ":" + a.Source.Locator + "::" + a.Agent }

// Artifact is the agent's file for agnthub's harness, or nil.
func (a LockedAgent) Artifact(harness string) *LockedArtifact {
	for i := range a.Artifacts {
		if a.Artifacts[i].Harness == harness {
			return &a.Artifacts[i]
		}
	}

	return nil
}

// LockedSkill is a skill agnthub installed (Mode "installed") or reused
// for an agent.
type LockedSkill struct {
	Source LockedSource `json:"source"`
	Skill  string       `json:"skill"`
	Path   string       `json:"path"`
	Mode   string       `json:"mode"`
}

// AgnthubLock is agnthub's user-scope lock.
type AgnthubLock struct {
	Agents []LockedAgent `json:"agents"`
	Skills []LockedSkill `json:"skills"`
}

// Agent is the locked agent with key, or nil.
func (l *AgnthubLock) Agent(key string) *LockedAgent {
	for i := range l.Agents {
		if l.Agents[i].Key() == key {
			return &l.Agents[i]
		}
	}

	return nil
}

// ReadAgnthubLock reads agnthub's user-scope lock,
// <config home>/agnthub/global-lock.json; an absent lock is empty.
func ReadAgnthubLock(source config.Source) (*AgnthubLock, error) {
	dir, err := source.ConfigHome()
	if err != nil {
		return nil, err
	}

	lock := &AgnthubLock{}

	return lock, readJSON(filepath.Join(dir, "agnthub", "global-lock.json"), lock)
}

// SkillLockEntry is the skills CLI's lock entry of a skill.
type SkillLockEntry struct {
	SourceURL string `json:"sourceUrl"`
	Commit    string `json:"commit"`
}

// ReadSkillLock reads the skills CLI's global lock by skill name:
// $XDG_STATE_HOME/skills/.skill-lock.json, else ~/.agents/.skill-lock.json.
func ReadSkillLock(source config.Source) (map[string]SkillLockEntry, error) {
	path, err := skillLockPath(source)
	if err != nil {
		return nil, err
	}

	var lock struct {
		Skills map[string]SkillLockEntry `json:"skills"`
	}

	if err = readJSON(path, &lock); err != nil {
		return nil, err
	}

	if lock.Skills == nil {
		lock.Skills = map[string]SkillLockEntry{}
	}

	return lock.Skills, nil
}

func skillLockPath(source config.Source) (string, error) {
	if state := source["XDG_STATE_HOME"]; state != "" {
		return filepath.Join(state, "skills", ".skill-lock.json"), nil
	}

	home, err := source.Home()

	return filepath.Join(home, ".agents", ".skill-lock.json"), err
}

func readJSON(path string, into any) error {
	body, err := os.ReadFile(path) //nolint:gosec // G304: a tool's lock in the user's configuration.
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}

	if err != nil {
		return err
	}

	if err = sonic.Unmarshal(body, into); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}

	return nil
}

var unsafeSkillChars = regexp.MustCompile(`[^a-z0-9._]+`)

// SkillPath is where the skills CLI 1.9.0 puts skill name for a hep
// harness in user scope: Claude Code's skills directory, or the shared
// ~/.agents/skills Codex, OpenCode and Pi read.
func SkillPath(source config.Source, harness, name string) (string, error) {
	home, err := source.Home()
	if err != nil {
		return "", err
	}

	dir := filepath.Join(home, ".agents", "skills")

	if harness == "claude-code" {
		dir = filepath.Join(home, ".claude", "skills")
		if claude := source.Get("CLAUDE_CONFIG_DIR"); claude != "" {
			dir = filepath.Join(claude, "skills")
		}
	}

	sanitized := strings.Trim(unsafeSkillChars.ReplaceAllString(strings.ToLower(name), "-"), ".-")

	return filepath.Join(dir, sanitized), nil
}

// Exists reports whether path exists (a symlink counts, even dangling).
func Exists(path string) bool {
	_, err := os.Lstat(path)

	return err == nil
}
