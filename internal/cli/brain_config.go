package cli

import (
	"bytes"
	"errors"
	"io"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/hepdevorg/hep-cli/internal/brainclient"
	"github.com/hepdevorg/hep-cli/internal/exit"
)

const (
	brainConfigName  = ".brain.yaml"
	brainLocalConfig = ".brain.local.yaml"
	brainAgentsFile  = "AGENTS.md"
	brainRulesPath   = ".claude/rules/brain"
	brainLocalFile   = "CLAUDE.local.md"
)

type brainConfig struct {
	brainclient.Selection `             yaml:",inline"`
	Version               int          `yaml:"version"`
	Outputs               brainOutputs `yaml:"outputs,omitempty"`
	BudgetLines           int          `yaml:"budget_lines,omitempty"`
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
		if key == "version" || key == "budget_lines" {
			return node.Tag == "!!int" && node.Value == strings.TrimSpace(node.Value) &&
				strings.Trim(node.Value, "0123456789") == "" && node.Value[0] != '0'
		}

		return node.Tag == "!!str" && strings.TrimSpace(node.Value) != ""
	default:
		return false
	}
}

func brainScopePath(scope string, personal bool) bool {
	if !brainclient.ValidPath(scope) || strings.HasSuffix(scope, "/") {
		return false
	}

	kind, name, hasName := strings.Cut(scope[1:], "/")
	switch kind {
	case "company":
		return !hasName
	case "me":
		return personal && !hasName
	case "people":
		return personal && hasName && !strings.Contains(name, "/")
	case "teams", "divisions", "projects":
		return hasName && !strings.Contains(name, "/")
	case "repos":
		return strings.Count(name, "/") == 1
	default:
		return false
	}
}

func brainSelectorsValid(selection brainclient.Selection, personal bool) bool {
	for _, list := range [][]brainclient.Selector{selection.Include, selection.Exclude} {
		for _, s := range list {
			if s.Scope != "" && !brainScopePath(s.Scope, personal) {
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

	if !decodeBrainConfig(body.bytes, &cfg, false) || cfg.Version != 1 || !brainSelectorsValid(cfg.Selection, false) {
		return cfg, brainConfigError(brainConfigName, "expected version 1 and valid committed selectors and outputs")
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

func applyBrainPersonal(body []byte, file string, selection *brainclient.Selection, output *string) error {
	var personal brainPersonalConfig

	if !decodeBrainConfig(body, &personal, true) || personal.Version > 1 ||
		!brainSelectorsValid(personal.Selection, true) {
		return brainConfigError(file, "expected valid personal selectors and local output")
	}

	selection.Include = append(selection.Include, personal.Include...)
	selection.Exclude = append(selection.Exclude, personal.Exclude...)

	if personal.Outputs.Local != "" {
		if !brainMarkdownPath(personal.Outputs.Local) {
			return brainConfigError(file, "local output must be a Markdown path inside the checkout")
		}

		*output = personal.Outputs.Local
	}

	return nil
}
