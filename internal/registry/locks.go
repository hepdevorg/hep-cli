package registry

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/bytedance/sonic"

	"github.com/hepdevorg/hep-cli/internal/config"
	"github.com/hepdevorg/hep-cli/internal/edit"
)

// LockedSource is a source as agnthub's lock records it.
type LockedSource struct {
	Kind     string `json:"kind"`
	Locator  string `json:"locator"`
	Revision string `json:"revision"`
	// Transport is "ssh" for a source fetched over SSH.
	Transport string `json:"transport,omitempty"`
}

// FromRegistry reports whether agnthub fetched the source from the
// Registry's git origin git: a git source there over https; never a GitHub
// or GitLab shorthand (owner/repo), which the skills CLI resolves through
// GitHub's API, raw.githubusercontent.com or skills.sh as well as git,
// past the Registry; never SSH, a local directory or another kind.
func (s LockedSource) FromRegistry(git string) bool {
	return s.Kind == "git" && (s.Transport == "" || s.Transport == "https") &&
		strings.HasPrefix(s.Locator, strings.TrimPrefix(git, "https://")+"/")
}

// RegistrySpec reports whether spec, a source as agnthub hands it to the
// skills CLI (a URL with an optional "#ref"), is a URL at the Registry's
// git origin git, which the skills CLI only clones with git.
func RegistrySpec(spec, git string) bool {
	return strings.HasPrefix(spec, git+"/")
}

// RegistrySkillDependency reports whether a skill dependency in agnthub's
// plan comes from the Registry's git origin git: the source its skill
// installer command passes to the skills CLI (after "add") when it runs
// one, else the plan's display form of the source, which has no scheme.
func RegistrySkillDependency(command []string, display, git string) bool {
	if i := slices.Index(command, "add"); i >= 0 && i+1 < len(command) {
		return RegistrySpec(command[i+1], git)
	}

	return len(command) == 0 && strings.HasPrefix(display, strings.TrimPrefix(git, "https://")+"/")
}

// LockedArtifact is one harness's file of an agent agnthub installed.
type LockedArtifact struct {
	Harness string `json:"harness"`
	Path    string `json:"path"`
	// Digest is "sha256:<hex>" of the file agnthub wrote.
	Digest string `json:"digest"`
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

// HasSkill reports whether the lock records skill name at path.
func (l *AgnthubLock) HasSkill(name, path string) bool {
	for _, skill := range l.Skills {
		if skill.Skill == name && (path == "" || skill.Path == path) {
			return true
		}
	}

	return false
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
	SourceURL  string `json:"sourceUrl"`
	SourceType string `json:"sourceType"`
	Commit     string `json:"commit"`
}

// FromRegistry reports whether the skills CLI cloned the skill from a URL
// at the Registry's git origin git; never a GitHub or GitLab shorthand, a
// download, a well-known index or a local directory.
func (e SkillLockEntry) FromRegistry(git string) bool {
	return e.SourceType == "git" && strings.HasPrefix(e.SourceURL, git+"/")
}

// ReadSkillLock reads the skills CLI's global lock by skill name.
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

// RemoveSkillLockEntry removes skill name from the skills CLI's global lock,
// as `skills remove` would, while it is still from sourceURL at commit; the
// rest of the file stays, and it is rewritten atomically with its mode.
func RemoveSkillLockEntry(source config.Source, name, sourceURL, commit string) error {
	path, err := skillLockPath(source)
	if err != nil {
		return err
	}

	locked, err := ReadSkillLock(source)
	if err != nil {
		return err
	}

	entry, ok := locked[name]
	if !ok {
		return nil
	}

	if entry.SourceURL != sourceURL || entry.Commit != commit {
		return errors.New("the skills CLI's lock has " + name + " from another source or commit")
	}

	// A linked lock is rewritten where it lives; the link stays.
	if path, err = filepath.EvalSymlinks(path); err != nil {
		return err
	}

	info, err := os.Stat(path)
	if err != nil {
		return err
	}

	if !info.Mode().IsRegular() {
		return errors.New("the skills CLI's lock " + path + " is not a regular file")
	}

	body, err := os.ReadFile(path)
	if err != nil {
		return err
	}

	if body, err = edit.JSONDelete(body, "skills", name); err != nil {
		return err
	}

	return writeAtomic(path, body, info.Mode().Perm()&^0o022)
}

// writeAtomic replaces path with body through a temporary file beside it.
func writeAtomic(path string, body []byte, mode fs.FileMode) error {
	file, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+"-")
	if err != nil {
		return err
	}

	name := file.Name()

	_, err = file.Write(body)
	if err == nil {
		err = file.Chmod(mode)
	}

	if err = errors.Join(err, file.Sync(), file.Close()); err == nil {
		err = os.Rename(name, path)
	}

	if err != nil {
		return errors.Join(err, os.Remove(name))
	}

	return nil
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

func skillDir(name string) string {
	return strings.Trim(unsafeSkillChars.ReplaceAllString(strings.ToLower(name), "-"), ".-")
}

// SkillCopy is the skills CLI 1.9.0's one copy of skill name in user scope,
// ~/.agents/skills/<name>, which Codex, OpenCode and Pi read directly.
func SkillCopy(source config.Source, name string) (string, error) {
	home, err := source.Home()

	return filepath.Join(home, ".agents", "skills", skillDir(name)), err
}

// ClaudeSkill is where the skills CLI links skill name into Claude Code's
// user skills: $CLAUDE_CONFIG_DIR/skills, else ~/.claude/skills.
func ClaudeSkill(source config.Source, name string) (string, error) {
	home, err := source.Home()
	if err != nil {
		return "", err
	}

	dir := filepath.Join(home, ".claude", "skills")
	if claude := source.Get("CLAUDE_CONFIG_DIR"); claude != "" {
		dir = filepath.Join(claude, "skills")
	}

	return filepath.Join(dir, skillDir(name)), nil
}

// Exists reports whether path exists (a symlink counts, even dangling).
func Exists(path string) bool {
	_, err := os.Lstat(path)

	return err == nil
}

// FileDigest is "sha256:<hex>" of the regular file at path (agnthub's
// digest form).
func FileDigest(path string) (string, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return "", err
	}

	if !info.Mode().IsRegular() {
		return "", errors.New(path + " is not a regular file")
	}

	hash, err := fileHash(path)

	return "sha256:" + hash, err
}

// LinksTo reports whether path is a symlink that resolves to target.
func LinksTo(path, target string) bool {
	info, err := os.Lstat(path)
	if err != nil || info.Mode()&fs.ModeSymlink == 0 {
		return false
	}

	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return false
	}

	want, err := filepath.EvalSymlinks(target)

	return err == nil && resolved == want
}

// TreeHash is the SHA-256 of the tree at dir: each entry's path relative to
// dir, its kind, and a file's content or a symlink's target, in lexical
// order. skip names relative paths left out.
func TreeHash(dir string, skip ...string) (string, error) {
	hash := sha256.New()

	err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}

		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}

		rel = filepath.ToSlash(rel)
		for _, s := range skip {
			if rel == s {
				return nil
			}
		}

		switch {
		case entry.Type()&fs.ModeSymlink != 0:
			target, err := os.Readlink(path)
			if err != nil {
				return err
			}

			fmt.Fprintf(hash, "l %q %q\n", rel, filepath.ToSlash(target))
		case entry.IsDir():
			fmt.Fprintf(hash, "d %q\n", rel)
		case entry.Type().IsRegular():
			sum, err := fileHash(path)
			if err != nil {
				return err
			}

			fmt.Fprintf(hash, "f %q %s\n", rel, sum)
		default:
			return errors.New(path + " is neither a file, a directory nor a symlink")
		}

		return nil
	})
	if err != nil {
		return "", err
	}

	return hex.EncodeToString(hash.Sum(nil)), nil
}
