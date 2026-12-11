package registry

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/bytedance/sonic"
	"gopkg.in/yaml.v3"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

const (
	projectSkillLock = "skills-lock.json"
	projectAgentLock = "agnthub-lock.json"
	projectSkillBase = ".agents/skills"
	claudeSkillBase  = ".claude/skills"
	claudeAgentBase  = ".claude/agents"
)

var (
	claudeAgentID = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,127}$`)
	projectJSON   = sonic.Config{SortMapKeys: true}.Froze()
)

// InstallProject installs the verified artifact into Claude Code in project.
// dir is hep's private config directory, for backups of existing project locks.
// The caller serializes this operation with other hep harness writes.
func (b *Bundle) InstallProject(project, dir string) (destination string, changed bool, err error) {
	root, err := os.OpenRoot(project)
	if err != nil {
		return "", false, projectIO("open the project", err)
	}

	defer root.Close() //nolint:errcheck // Closing the project directory does not change disk state.

	plan, err := b.planProject(root)
	if err != nil {
		return "", false, err
	}

	if plan.installed {
		return plan.destination, false, nil
	}

	if err = plan.apply(root, dir); err != nil {
		return "", false, err
	}

	return plan.destination, true, nil
}

func (b *Bundle) planProject(root *os.Root) (*projectInstall, error) {
	if b.manifest.Kind == KindSkill {
		return b.planSkill(root)
	}

	return b.planAgent(root)
}

func (b *Bundle) planSkill(root *os.Root) (*projectInstall, error) {
	m := &b.manifest
	name := skillDir(m.Name)
	files := slices.DeleteFunc(slices.Clone(m.Files), func(f bundleFile) bool { return skillExcluded(f.Path) })

	var definition bool

	for _, file := range m.Files {
		definition = definition || file.Path == "SKILL.md" && len(file.data) != 0
	}

	if !definition || path.Base(m.Version.Path) != "SKILL.md" || name == "" {
		return nil, invalidBundle("skill is missing its SKILL.md definition")
	}

	slices.SortFunc(files, func(a, b bundleFile) int { return strings.Compare(a.Path, b.Path) })
	entry := projectSkillEntry{
		Source:       strings.TrimPrefix(m.Source.URL, githubSourceBase),
		SourceURL:    m.Source.URL,
		SourceType:   "github",
		Commit:       m.Version.Commit,
		SkillPath:    m.Version.Path,
		ComputedHash: projectSkillHash(files),
	}
	plan := &projectInstall{
		canonical: projectSkillBase + "/" + name, destination: claudeSkillBase + "/" + name,
		files: files, lockName: projectSkillLock,
	}

	return plan, plan.planSkillLock(root, name, entry)
}

func skillExcluded(name string) bool {
	if path.Base(name) == "metadata.json" {
		return true
	}

	for dir := path.Dir(name); dir != "."; dir = path.Dir(dir) {
		switch path.Base(dir) {
		case "metadata.json", "__pycache__", "__pypackages__":
			return true
		}
	}

	return false
}

// projectSkillHash is the skills 1.9.0 v2 hash. The paths are already sorted
// by their UTF-8 bytes. Files themselves are always written byte for byte.
func projectSkillHash(files []bundleFile) string {
	hash := sha256.New()

	for _, file := range files {
		body := file.data
		if bytes.IndexByte(body, 0) < 0 && bytes.Contains(body, []byte("\r\n")) {
			body = bytes.ReplaceAll(body, []byte("\r\n"), []byte("\n"))
		}

		fmt.Fprintf(hash, "%s\x00%d\x00", file.Path, len(body))
		hash.Write(body)
	}

	return hex.EncodeToString(hash.Sum(nil))
}

type projectSkillEntry struct {
	Source       string `json:"source"`
	SourceURL    string `json:"sourceUrl"`
	SourceType   string `json:"sourceType"`
	Commit       string `json:"commit"`
	SkillPath    string `json:"skillPath"`
	ComputedHash string `json:"computedHash"`
}

func (p *projectInstall) planSkillLock(root *os.Root, name string, expected projectSkillEntry) error {
	fields, err := p.loadLock(root, 2, "skills", `{}`)
	if err != nil {
		return err
	}

	var entries map[string]json.RawMessage
	if sonic.Unmarshal(fields["skills"], &entries) != nil || entries == nil {
		return projectConflict("invalid skills-lock.json; expected a version 2 skills map")
	}

	if raw, found := entries[name]; found {
		var existing projectSkillEntry
		if sonic.Unmarshal(raw, &existing) != nil || existing != expected {
			return projectConflict("the skills lock already records a different install for this name")
		}

		return p.checkInstalledSkill(root)
	}

	entries[name], err = projectJSON.Marshal(expected)
	if err != nil {
		return err
	}

	return p.prepareNew(root, fields, "skills", entries)
}

func (p *projectInstall) checkInstalledSkill(root *os.Root) error {
	if err := checkProjectDirs(root, path.Dir(p.destination), p.canonical); err != nil {
		return err
	}

	target, err := root.Readlink(p.destination)
	if err != nil || target != "../../"+p.canonical {
		return projectConflict("the installed Claude skill link is missing or changed")
	}

	index := 0

	err = fs.WalkDir(root.FS(), p.canonical, func(name string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}

		if d.IsDir() {
			return nil
		}

		// WalkDir sorts per directory, not by full path; find the verified file by name.
		rel := strings.TrimPrefix(name, p.canonical+"/")

		i, found := slices.BinarySearchFunc(p.files, rel, func(f bundleFile, s string) int {
			return strings.Compare(f.Path, s)
		})
		if !found || !d.Type().IsRegular() || !projectFileMatches(root, name, p.files[i].data, p.files[i].mode) {
			return projectConflict("the installed skill was changed; refusing to adopt or overwrite it")
		}

		index++

		return nil
	})
	if err != nil || index != len(p.files) {
		return projectConflict("the installed skill is missing or changed; refusing to overwrite it")
	}

	p.installed = true

	return nil
}

func (b *Bundle) planAgent(root *os.Root) (*projectInstall, error) {
	file, err := b.claudeDefinition()
	if err != nil {
		return nil, err
	}

	m := &b.manifest
	plan := &projectInstall{
		destination: claudeAgentBase + "/" + m.Name + ".md", files: []bundleFile{*file},
		lockName: projectAgentLock,
	}
	entry := projectAgentEntry{
		Source: LockedSource{
			Kind:     "github",
			Locator:  strings.TrimPrefix(m.Source.URL, githubSourceBase),
			Revision: m.Version.Commit,
		},
		Agent:  m.Name,
		Origin: "direct",
		Artifacts: []projectAgentArtifact{{
			Harness: "claude", Variant: "native", SourcePath: file.Path, SourceDigest: "sha256:" + file.SHA256,
			Path: plan.destination, Digest: "sha256:" + file.SHA256, Requires: []string{},
		}},
	}

	return plan, plan.planAgentLock(root, entry)
}

func (b *Bundle) claudeDefinition() (*bundleFile, error) {
	m := &b.manifest
	if m.Layout != "native_layout" || !claudeAgentID.MatchString(m.Name) {
		return nil, exit.New(
			exit.Blocked,
			"this preview requires an authored Claude Code agent, not a portable or plugin layout",
		)
	}

	var definition *bundleFile

	for i := range m.Files {
		f := &m.Files[i]
		if f.Role != "variant" || f.Harness != "claude" {
			continue
		}

		if definition != nil || !strings.HasPrefix(f.Path, claudeAgentBase+"/") || path.Ext(f.Path) != ".md" {
			return nil, exit.New(exit.Blocked, "this preview requires exactly one native Claude Code definition")
		}

		definition = f
	}

	if definition == nil || !safeClaudeDefinition(definition.data, m.Name) {
		return nil, exit.New(
			exit.Blocked,
			"the agent is not a standalone Claude Code definition this preview can install unchanged",
		)
	}

	return definition, nil
}

// Reject unknown/ignored frontmatter (especially capability fields that
// Claude does not enforce), plugin references, aliases and YAML merge keys.
// Accepted definitions keep the exact bytes, including the tool restrictions.
func safeClaudeDefinition(body []byte, name string) bool {
	if !utf8.Valid(body) || bytes.IndexByte(body, 0) >= 0 || bytes.Contains(body, []byte("${CLAUDE_PLUGIN_")) ||
		bytes.Contains(body, []byte("${user_config.")) {
		return false
	}

	first, tail, ok := bytes.Cut(body, []byte("\n"))
	if !ok || !bytes.Equal(bytes.TrimSuffix(first, []byte("\r")), []byte("---")) {
		return false
	}

	front, instructions, ok := bytes.Cut(tail, []byte("\n---\n"))
	if !ok {
		front, instructions, ok = bytes.Cut(tail, []byte("\n---\r\n"))
	}

	if !ok || len(bytes.TrimSpace(instructions)) == 0 {
		return false
	}

	var doc yaml.Node
	if yaml.Unmarshal(front, &doc) != nil || len(doc.Content) != 1 || doc.Content[0].Kind != yaml.MappingNode {
		return false
	}

	return safeClaudeFrontmatter(doc.Content[0], name)
}

func safeClaudeFrontmatter(mapping *yaml.Node, name string) bool {
	seen := make(map[string]bool, len(mapping.Content)/2)

	for i := 0; i < len(mapping.Content); i += 2 {
		key, value := mapping.Content[i], mapping.Content[i+1]
		if !yamlText(key) || seen[key.Value] {
			return false
		}

		seen[key.Value] = true

		switch key.Value {
		case "name":
			if !yamlText(value) || value.Value != name {
				return false
			}
		case "description", "model":
			if !yamlText(value) {
				return false
			}
		case "tools", "disallowedTools":
			if !yamlToolList(value) {
				return false
			}
		default:
			return false
		}
	}

	return seen["name"] && seen["description"]
}

func yamlText(value *yaml.Node) bool {
	return value.Kind == yaml.ScalarNode && value.Tag == "!!str" && strings.TrimSpace(value.Value) != ""
}

func yamlToolList(value *yaml.Node) bool {
	if yamlText(value) {
		return true
	}

	if value.Kind != yaml.SequenceNode || len(value.Content) == 0 {
		return false
	}

	for _, tool := range value.Content {
		if !yamlText(tool) {
			return false
		}
	}

	return true
}

type projectAgentEntry struct {
	Source    LockedSource           `json:"source"`
	Agent     string                 `json:"agent"`
	Origin    string                 `json:"origin"`
	Artifacts []projectAgentArtifact `json:"artifacts"`
}

type projectAgentArtifact struct {
	Harness      string   `json:"harness"`
	Variant      string   `json:"variant"`
	SourcePath   string   `json:"sourcePath"`
	SourceDigest string   `json:"sourceDigest"`
	Path         string   `json:"path"`
	Digest       string   `json:"digest"`
	Requires     []string `json:"requires"`
}

func (p *projectInstall) planAgentLock(root *os.Root, expected projectAgentEntry) error {
	fields, err := p.loadLock(root, 1, "agents", `[]`)
	if err != nil {
		return err
	}

	var entries []json.RawMessage
	if sonic.Unmarshal(fields["agents"], &entries) != nil || entries == nil {
		return projectConflict("invalid agnthub-lock.json; expected a version 1 agents array")
	}

	found := false

	for _, raw := range entries {
		var existing projectAgentEntry

		if sonic.Unmarshal(raw, &existing) != nil || existing.Agent == "" || existing.Source.Locator == "" {
			return projectConflict("invalid agent lock entry")
		}

		for _, artifact := range existing.Artifacts {
			if !strings.EqualFold(artifact.Path, p.destination) {
				continue
			}

			if found || existing.Source != expected.Source || existing.Agent != expected.Agent ||
				!sameProjectArtifact(artifact, expected.Artifacts[0]) {
				return projectConflict("the agent lock already records a different install for this path")
			}

			found = true
		}

		if !found && existing.Agent == expected.Agent && existing.Source.Kind == expected.Source.Kind &&
			existing.Source.Locator == expected.Source.Locator {
			return projectConflict("the agent lock already records this agent for another harness")
		}
	}

	if found {
		if err := checkProjectDirs(root, path.Dir(p.destination)); err != nil {
			return err
		}

		if !projectFileMatches(root, p.destination, p.files[0].data, 0o644) {
			return projectConflict("the installed agent file is missing or changed")
		}

		p.installed = true

		return nil
	}

	raw, err := projectJSON.Marshal(expected)
	if err != nil {
		return err
	}

	return p.prepareNew(root, fields, "agents", append(entries, raw))
}

func sameProjectArtifact(a, b projectAgentArtifact) bool {
	return a.Harness == b.Harness && a.Variant == b.Variant && a.SourcePath == b.SourcePath &&
		a.SourceDigest == b.SourceDigest && a.Path == b.Path && a.Digest == b.Digest &&
		a.Requires != nil && len(a.Requires) == 0
}

func (p *projectInstall) loadLock(
	root *os.Root,
	version int,
	key, fallback string,
) (map[string]json.RawMessage, error) {
	body, info, err := readProjectFile(root, p.lockName, maxProjectLock)
	if err != nil {
		return nil, err
	}

	p.original, p.originalInfo = body, info

	encodedVersion := strconv.Itoa(version)
	if info == nil {
		return map[string]json.RawMessage{
			"version": json.RawMessage(encodedVersion),
			key:       json.RawMessage(fallback),
		}, nil
	}

	var fields map[string]json.RawMessage
	if sonic.Unmarshal(body, &fields) != nil || string(fields["version"]) != encodedVersion || fields[key] == nil {
		return nil, projectConflict("project lock is malformed or uses an unsupported schema version")
	}

	return fields, nil
}

func (p *projectInstall) prepareNew(root *os.Root, fields map[string]json.RawMessage, key string, entries any) error {
	var err error

	fields[key], err = projectJSON.Marshal(entries)
	if err != nil {
		return err
	}

	p.lockBody, err = projectJSON.MarshalIndent(fields, "", "  ")
	if err != nil {
		return err
	}

	p.lockBody = append(p.lockBody, '\n')
	if len(p.lockBody) > maxProjectLock {
		return projectConflict("project lock is too large")
	}

	if err = refuseExistingProjectPath(root, p.destination); err != nil {
		return err
	}

	if p.canonical != "" {
		return refuseExistingProjectPath(root, p.canonical)
	}

	return nil
}
