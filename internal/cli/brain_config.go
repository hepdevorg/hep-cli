package cli

import (
	"bytes"
	"errors"
	"io"
	"strings"

	"gopkg.in/yaml.v3"

	brainclient "github.com/hepdevorg/hep-cli/pkg/brain"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

const (
	brainConfigName    = ".brain.yaml"
	brainLocalConfig   = ".brain.local.yaml"
	brainGlobalConfig  = "global brain.yaml"
	brainAgentsFile    = "AGENTS.md"
	brainLearningsFile = "LEARNINGS.md"
	brainRulesPath     = ".claude/rules/brain"
	brainLocalFile     = "CLAUDE.local.md"
	brainIgnoreFile    = ".gitignore"
)

// errBrainOff is a checkout whose .brain.yaml opts out of Brain.
var errBrainOff = exit.New(exit.Blocked, "Brain is off in this repository: "+brainConfigName+" has `enabled: false`. "+
	"Nothing was written; to use Brain here, change that file first")

// brainOptOut is the .brain.yaml that keeps Brain out of a repository.
const brainOptOut = `# hepos Brain is off in this repository, so hep does not offer it or write here.
# To use it, delete this file and run: hep brain init
version: 1
enabled: false
`

type brainConfig struct {
	// Enabled is false in a repository that opted out; without it Brain is on.
	Enabled               *bool  `yaml:"enabled,omitempty"`
	Version               int    `yaml:"version"`
	Project               string `yaml:"project"`
	brainclient.Selection `             yaml:",inline"`
	Outputs               brainOutputs `yaml:"outputs,omitempty"`
	BudgetTokens          int          `yaml:"budget_tokens,omitempty"`
}

type brainPersonalConfig struct {
	brainclient.Selection `yaml:",inline"`
	Version               int `yaml:"version,omitempty"`
	Outputs               struct {
		Local string `yaml:"local"`
	} `yaml:"outputs,omitempty"`
}

type brainOutputs struct {
	Agents string `yaml:"agents_md,omitempty"`
	Rules  string `yaml:"path_rules,omitempty"`
}

func brainConfigError(file, problem string) error {
	return exit.New(exit.Usage, "invalid "+file+": "+problem)
}

func decodeBrainConfig(body []byte, target any, optional bool) bool {
	decoder := yaml.NewDecoder(bytes.NewReader(body))

	var doc, extra yaml.Node

	err := decoder.Decode(&doc)
	if optional && errors.Is(err, io.EOF) {
		return true
	}

	if err != nil || len(doc.Content) != 1 || doc.Content[0].Kind != yaml.MappingNode ||
		!brainYAMLTypes(doc.Content[0], "") || !errors.Is(decoder.Decode(&extra), io.EOF) {
		return false
	}

	strict := yaml.NewDecoder(bytes.NewReader(body))
	strict.KnownFields(true)

	return strict.Decode(target) == nil
}

// yaml.v3 normally coerces scalars (such as a boolean to a string).
// Reject those coercions, aliases, merge keys and explicit nulls here.
func brainYAMLTypes(node *yaml.Node, key string) bool {
	if node.Style&yaml.TaggedStyle != 0 || node.Anchor != "" {
		return false
	}

	switch node.Kind {
	case yaml.MappingNode:
		for i := 0; i < len(node.Content); i += 2 {
			k := node.Content[i]
			if k.Kind != yaml.ScalarNode || k.Tag != "!!str" || !brainYAMLTypes(node.Content[i+1], k.Value) {
				return false
			}
		}

		return true
	case yaml.SequenceNode:
		for _, child := range node.Content {
			if !brainYAMLTypes(child, "") {
				return false
			}
		}

		return true
	case yaml.ScalarNode:
		if key == "version" || key == "budget_tokens" {
			return node.Tag == "!!int" && node.Value == strings.TrimSpace(node.Value) &&
				strings.Trim(node.Value, "0123456789") == "" && node.Value[0] != '0'
		}

		if key == "enabled" {
			return node.Tag == "!!bool"
		}

		return node.Tag == "!!str" && strings.TrimSpace(node.Value) != ""
	default:
		return false
	}
}

func brainScopePath(scope, project string, personal bool) bool {
	if !brainclient.ValidScope(scope) {
		return false
	}

	if slug, ok := strings.CutPrefix(scope, "/projects/"); ok {
		return slug == project
	}

	return personal || (scope != "/me" && !strings.HasPrefix(scope, "/people/"))
}

func brainSelectorsValid(selection brainclient.Selection, project string, personal bool) bool {
	for _, list := range [][]brainclient.Selector{selection.Include, selection.Exclude} {
		for _, s := range list {
			if s.Scope != "" && !brainScopePath(s.Scope, project, personal) {
				return false
			}

			hasTarget := s.AppliesTo != nil && len(s.AppliesTo.Paths)+len(s.AppliesTo.Languages) != 0
			if s.Scope == "" && s.Subject == "" && s.Path == "" && !hasTarget &&
				len(s.Tags)+len(s.Kinds)+len(s.Enforcement)+len(s.Status)+len(s.IDs) == 0 {
				return false
			}
		}
	}

	return true
}

func brainCommittedConfig(root *brainCheckoutFS) (brainConfig, error) {
	var cfg brainConfig

	body, err := root.read(brainConfigName)
	if err != nil {
		return cfg, err
	}

	if !body.exists {
		return cfg, brainConfigError(brainConfigName, "file is missing; run `hep brain init`")
	}

	if !decodeBrainConfig(body.bytes, &cfg, false) || cfg.Version != 1 {
		return cfg, brainConfigError(brainConfigName, "expected version 1 and valid project, selectors and outputs")
	}

	if cfg.Enabled != nil && !*cfg.Enabled {
		return cfg, errBrainOff
	}

	if cfg.BudgetTokens > 64000 {
		return cfg, brainConfigError(brainConfigName, "budget_tokens must be between 1 and 64000")
	}

	if !brainclient.ValidProjectSlug(cfg.Project) {
		return cfg, brainConfigError(brainConfigName, "project must be a slug such as accounts")
	}

	if !brainSelectorsValid(cfg.Selection, cfg.Project, false) {
		return cfg, brainConfigError(brainConfigName, "expected valid committed selectors for this project")
	}

	if cfg.Outputs.Agents == "" {
		cfg.Outputs.Agents = brainAgentsFile
	}

	if cfg.Outputs.Rules == "" {
		cfg.Outputs.Rules = brainRulesPath
	}

	cfg.Outputs.Rules = strings.TrimSuffix(cfg.Outputs.Rules, "/")
	if !brainMarkdownPath(cfg.Outputs.Agents) || !brainOutputPath(cfg.Outputs.Rules) ||
		brainPathsOverlap(cfg.Outputs.Agents, cfg.Outputs.Rules) ||
		brainPathsOverlap(cfg.Outputs.Agents, brainLocalFile) || brainPathsOverlap(cfg.Outputs.Rules, brainLocalFile) {
		return cfg, brainConfigError(brainConfigName, "outputs must be distinct paths inside the checkout")
	}

	return cfg, nil
}

func applyBrainPersonal(body []byte, file string, request *brainclient.RenderRequest, output *string) error {
	var personal brainPersonalConfig

	if !decodeBrainConfig(body, &personal, true) || personal.Version > 1 ||
		!brainSelectorsValid(personal.Selection, request.Project, true) {
		return brainConfigError(file, "expected valid personal selectors and local output")
	}

	request.Selection.Include = append(request.Selection.Include, personal.Include...)
	request.Selection.Exclude = append(request.Selection.Exclude, personal.Exclude...)

	if personal.Outputs.Local != "" {
		if !brainMarkdownPath(personal.Outputs.Local) {
			return brainConfigError(file, "local output must be a Markdown path inside the checkout")
		}

		*output = personal.Outputs.Local
	}

	return nil
}
