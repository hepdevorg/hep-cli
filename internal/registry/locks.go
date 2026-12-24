package registry

import (
	"bytes"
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
	"gopkg.in/yaml.v3"

	"github.com/hepdevorg/hep-cli/internal/config"
	"github.com/hepdevorg/hep-cli/internal/edit"
	"github.com/hepdevorg/hep-cli/internal/gateway"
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

// SkillDependency is a skill agnthub's plan (`agnthub add --diff --json`)
// installs or reuses for an agent.
type SkillDependency struct {
	Skill string `json:"skill"`
	// Source is the plan's display form of the source, which has no scheme.
	Source   string `json:"source"`
	Target   string `json:"target"`
	Path     string `json:"path"`
	Decision string `json:"decision"`
	// Command is the skill installer's command line agnthub would run: the
	// installer's templates with the dependency's values substituted.
	Command []string `json:"command"`
}

// FromRegistry reports whether the dependency comes from the Registry's git
// origin git. With a command, that is the {source} value agnthub put into
// installer's templates to make it: what any installer receives, the pinned
// skills CLI too, never an argument the templates themselves carry. Without
// one (nothing to install), it is the plan's display form of the source.
func (d SkillDependency) FromRegistry(installer gateway.SkillInstaller, git string) bool {
	if len(d.Command) == 0 {
		return strings.HasPrefix(d.Source, strings.TrimPrefix(git, "https://")+"/")
	}

	source, ok := d.installedSource(installer)

	return ok && RegistrySpec(source, git)
}

// installerPlaceholder is agnthub's "{name}" token in installer templates.
var installerPlaceholder = regexp.MustCompile(`\{[A-Za-z_][A-Za-z0-9_.-]*\}`)

// installedSource recovers the {source} value from the command installer's
// global-scope templates made: agnthub substitutes each value literally,
// and the skill and target are known. It is false unless the command is
// installer's and every {source} in it has one value.
func (d SkillDependency) installedSource(installer gateway.SkillInstaller) (string, bool) {
	templates := slices.Concat(installer.Args, installer.GlobalArgs)
	if len(d.Command) != len(templates)+1 || d.Command[0] != installer.Executable {
		return "", false
	}

	source, found := "", false

	for i, template := range templates {
		var pattern strings.Builder

		pattern.WriteString("(?s)^")

		last := 0

		for _, at := range installerPlaceholder.FindAllStringIndex(template, -1) {
			pattern.WriteString(regexp.QuoteMeta(template[last:at[0]]))

			switch template[at[0]:at[1]] {
			case "{source}":
				pattern.WriteString("(.*)")
			case "{skill}":
				pattern.WriteString(regexp.QuoteMeta(d.Skill))
			case "{target}":
				pattern.WriteString(regexp.QuoteMeta(d.Target))
			default:
				return "", false
			}

			last = at[1]
		}

		pattern.WriteString(regexp.QuoteMeta(template[last:]) + "$")

		match := regexp.MustCompile(pattern.String()).FindStringSubmatch(d.Command[i+1])
		if match == nil {
			return "", false
		}

		for _, value := range match[1:] {
			if found && value != source {
				return "", false
			}

			source, found = value, true
		}
	}

	return source, found
}

// ReadSkillInstaller is the skill installer agnthub's user configuration
// (<config home>/agnthub/config.yaml) sets, else agnthub's default: the
// skills CLI through npx.
func ReadSkillInstaller(source config.Source) (gateway.SkillInstaller, error) {
	dir, err := source.ConfigHome()
	if err != nil {
		return gateway.SkillInstaller{}, err
	}

	path := filepath.Join(dir, "agnthub", "config.yaml")

	body, err := os.ReadFile(path) //nolint:gosec // G304: agnthub's configuration in the user's.
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return gateway.SkillInstaller{}, err
	}

	var file struct {
		SkillInstaller *gateway.SkillInstaller `yaml:"skillInstaller"`
	}

	if err = yaml.Unmarshal(body, &file); err != nil {
		return gateway.SkillInstaller{}, fmt.Errorf("%s: %w", path, err)
	}

	if file.SkillInstaller == nil {
		return gateway.SkillInstaller{
			Executable: "npx",
			Args: []string{
				"--yes", "skills", "add", "{source}", "--skill", "{skill}", "--agent", "{target}", "--yes",
			},
			ProjectArgs: []string{},
			GlobalArgs:  []string{"--global"},
		}, nil
	}

	return *file.SkillInstaller, nil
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

// Artifact is the agent's file for hep's install target, or nil: agnthub's
// harness's, and for an omp profile the one in that profile's agents
// directory (OMPAgentsDir).
func (a LockedAgent) Artifact(source config.Source, target string) (*LockedArtifact, error) {
	harness, dir := AgnthubHarness(target), ""

	if _, profile := gateway.ParseTarget(target); profile != "" {
		agents, err := OMPAgentsDir(source, profile)
		if err != nil {
			return nil, err
		}

		dir = agents + string(filepath.Separator)
	}

	for i := range a.Artifacts {
		if a.Artifacts[i].Harness == harness && strings.HasPrefix(a.Artifacts[i].Path, dir) {
			return &a.Artifacts[i], nil
		}
	}

	return nil, nil
}

// OMPAgentsDir is where agnthub installs user agents for the omp profile it
// is given (--extra omp.profile): <home>/<PI_CONFIG_DIR, else .omp>/agent/
// agents, or .../profiles/<name>/agent/agents for a named profile.
func OMPAgentsDir(source config.Source, profile string) (string, error) {
	home, err := source.Home()
	if err != nil {
		return "", err
	}

	configDir := source.Get("PI_CONFIG_DIR")
	if configDir == "" {
		configDir = ".omp"
	}

	root := filepath.Join(home, configDir)
	if profile != gateway.DefaultOMPProfile {
		root = filepath.Join(root, "profiles", profile)
	}

	return filepath.Join(root, "agent", "agents"), nil
}

// LockedSkill is a skill agnthub installed (Mode "installed") or reused
// for an agent, in agnthub's harnesses.
type LockedSkill struct {
	Source    LockedSource `json:"source"`
	Skill     string       `json:"skill"`
	Path      string       `json:"path"`
	Mode      string       `json:"mode"`
	Harnesses []string     `json:"harnesses"`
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

// SkillHarness reports whether the lock records skill name at path for agnthub's
// harness.
func (l *AgnthubLock) SkillHarness(name, path, harness string) bool {
	return slices.ContainsFunc(l.Skills, func(skill LockedSkill) bool {
		return skill.Skill == name && skill.Path == path && slices.Contains(skill.Harnesses, harness)
	})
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

// AgnthubRecord is agnthub's proof it installed the file (a skill's
// directory: Skill names it) at Path for one harness binding: its harness
// and settings (omp's profile). A user-scope one has no project root.
type AgnthubRecord struct {
	Settings    map[string]string `json:"settings,omitempty"`
	Path        string            `json:"path"`
	Harness     string            `json:"harness"`
	Skill       string            `json:"skill,omitempty"`
	ProjectRoot string            `json:"projectRoot,omitempty"`
}

// AgnthubRecords are agnthub's ownership records on this machine.
type AgnthubRecords []AgnthubRecord

// ReadAgnthubRecords reads agnthub's ownership records,
// <state home>/agnthub/installations.json; none when absent.
func ReadAgnthubRecords(source config.Source) (AgnthubRecords, error) {
	dir, err := source.StateHome()
	if err != nil {
		return nil, err
	}

	var file struct {
		Records AgnthubRecords `json:"records"`
	}

	return file.Records, readJSON(filepath.Join(dir, "agnthub", "installations.json"), &file)
}

// Selects reports whether `agnthub remove` with hep's install targets run
// (none: unbound) selects the user-scope file at path agnthub's lock has
// for harness (a skill's directory: skill names it): one of the run's
// harnesses, and for an omp target a record with its profile, wherever the
// file is (agnthub matches the binding, not the directory).
func (records AgnthubRecords) Selects(run []string, harness, path, skill string) bool {
	if len(run) == 0 {
		return true
	}

	for _, target := range run {
		if AgnthubHarness(target) != harness {
			continue
		}

		_, profile := gateway.ParseTarget(target)
		if profile == "" {
			return true
		}

		return slices.ContainsFunc(records, func(r AgnthubRecord) bool {
			return r.Path == path && r.Harness == harness && r.Skill == skill && r.ProjectRoot == "" &&
				r.Settings["profile"] == profile
		})
	}

	return false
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
	return removeSkillLockEntry(source, name, sourceURL, commit, func() {})
}

// removeSkillLockEntry is RemoveSkillLockEntry; between runs after the
// entry is checked and removed, before the lock is rewritten.
func removeSkillLockEntry(source config.Source, name, sourceURL, commit string, between func()) error {
	path, err := skillLockPath(source)
	if err != nil {
		return err
	}

	// A linked lock is rewritten where it lives; the link stays. The entry
	// is checked and removed in one snapshot of that file.
	target, body, mode, err := readSkillLockFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}

	if err != nil {
		return err
	}

	var lock struct {
		Skills map[string]SkillLockEntry `json:"skills"`
	}

	if err = sonic.Unmarshal(body, &lock); err != nil {
		return fmt.Errorf("%s: %w", target, err)
	}

	entry, ok := lock.Skills[name]
	if !ok {
		return nil
	}

	if entry.SourceURL != sourceURL || entry.Commit != commit {
		return errors.New("the skills CLI's lock has " + name + " from another source or commit")
	}

	edited, err := edit.JSONDelete(body, "skills", name)
	if err != nil {
		return err
	}

	between()

	// Nothing is written over a lock that changed or moved since.
	again, current, _, err := readSkillLockFile(path)
	if err != nil || again != target || !bytes.Equal(current, body) {
		return errors.Join(errors.New("the skills CLI's lock changed while hep edited it; hep left it as it is"),
			err)
	}

	return writeAtomic(target, edited, mode)
}

// readSkillLockFile resolves the lock at path to the regular file it is or
// links to, and reads it.
func readSkillLockFile(path string) (target string, body []byte, mode fs.FileMode, err error) {
	if target, err = filepath.EvalSymlinks(path); err != nil {
		return "", nil, 0, err
	}

	info, err := os.Stat(target)
	if err != nil {
		return "", nil, 0, err
	}

	if !info.Mode().IsRegular() {
		return "", nil, 0, errors.New("the skills CLI's lock " + target + " is not a regular file")
	}

	body, err = os.ReadFile(target)

	return target, body, info.Mode().Perm() &^ 0o022, err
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

// SkillDir is the name of skill name's directory, as the skills CLI makes it.
func SkillDir(name string) string {
	return strings.Trim(unsafeSkillChars.ReplaceAllString(strings.ToLower(name), "-"), ".-")
}

// SkillCopy is the skills CLI 1.9.0's one copy of skill name in user scope,
// ~/.agents/skills/<name>, which the harnesses without a skills directory of
// their own (HasOwnSkills) read directly.
func SkillCopy(source config.Source, name string) (string, error) {
	dir, err := gateway.SharedSkills(source)

	return filepath.Join(dir, SkillDir(name)), err
}

// HasOwnSkills reports whether harness, as source configures it, needs its
// skills in a directory of its own (OwnSkill), besides or instead of SkillCopy.
func HasOwnSkills(source config.Source, harness string) bool {
	own, ok := gateway.LookupOwnSkills(harness)

	return ok && !own.ReadsShared(source)
}

// OwnSkill is where the skills CLI places skill name for harness, one with a
// skills directory of its own, in the directory source selects.
func OwnSkill(source config.Source, harness, name string) (string, error) {
	own, ok := gateway.LookupOwnSkills(harness)
	if !ok {
		return "", errors.New(harness + " has no skills directory of its own")
	}

	dir, err := own.Dir(source)
	if err != nil {
		return "", err
	}

	return filepath.Join(dir, SkillDir(name)), nil
}

// SamePlace reports whether a and b name one entry of one directory, also
// when a link leads to that directory.
func SamePlace(a, b string) bool {
	if a == b {
		return true
	}

	if filepath.Base(a) != filepath.Base(b) {
		return false
	}

	dirA, err := filepath.EvalSymlinks(filepath.Dir(a))
	if err != nil {
		return false
	}

	dirB, err := filepath.EvalSymlinks(filepath.Dir(b))

	return err == nil && dirA == dirB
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

// Aliases reports whether path, not a symlink itself, is the same file as
// other: reached through a linked parent directory, as a skill in
// ~/.claude/skills when that links to ~/.agents/skills.
func Aliases(path, other string) bool {
	info, err := os.Lstat(path)
	if err != nil || info.Mode()&fs.ModeSymlink != 0 {
		return false
	}

	target, err := os.Stat(other)

	return err == nil && os.SameFile(info, target)
}

// LinksTo reports whether path is a symlink that resolves to target; a
// path is never a link to itself (a symlink at target resolves elsewhere).
func LinksTo(path, target string) bool {
	info, err := os.Lstat(path)
	if err != nil || info.Mode()&fs.ModeSymlink == 0 || filepath.Clean(path) == filepath.Clean(target) {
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
