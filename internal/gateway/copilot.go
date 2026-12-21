package gateway

import (
	"path/filepath"
	"slices"

	"github.com/hepdevorg/hep-cli/internal/config"
	"github.com/hepdevorg/hep-cli/internal/exit"
)

type copilotProvider struct {
	Headers       map[string]string `json:"headers"`
	Name          string            `json:"name"`
	Type          string            `json:"type"`
	WireAPI       string            `json:"wireApi,omitempty"`
	BaseURL       string            `json:"baseUrl"`
	APIKeyCommand string            `json:"apiKeyCommand"`
}

type copilotModel struct {
	Capabilities     *copilotCapabilities `json:"capabilities,omitempty"`
	ID               string               `json:"id"`
	Provider         string               `json:"provider"`
	Name             string               `json:"name"`
	MaxContextWindow int64                `json:"maxContextWindowTokens,omitempty"`
	MaxPrompt        int64                `json:"maxPromptTokens,omitempty"`
	MaxOutput        int64                `json:"maxOutputTokens"`
}

type copilotCapabilities struct {
	Supports copilotSupports `json:"supports"`
}

type copilotSupports struct {
	ReasoningEffort []string `json:"reasoning_effort"`
}

// copilotEfforts are the reasoning levels Copilot CLI knows.
var copilotEfforts = []string{"none", "minimal", "low", "medium", "high", "xhigh", "max"}

// copilotDir is Copilot CLI's configuration directory: $COPILOT_HOME, else
// ~/.copilot.
func copilotDir(source config.Source, home string) (string, error) {
	dir, err := dirVar(source, "COPILOT_HOME")
	if err != nil || dir != "" {
		return dir, err
	}

	return filepath.Join(home, ".copilot"), nil
}

// copilotProviders is the providers file Copilot CLI reads:
// $COPILOT_PROVIDERS_CONFIG, else providers.json in its directory.
func copilotProviders(in PlanInput) (string, error) {
	file, err := dirVar(in.Source, "COPILOT_PROVIDERS_CONFIG")
	if err != nil || file != "" {
		return file, err
	}

	dir, err := copilotDir(in.Source, in.Home)

	return filepath.Join(dir, "providers.json"), err
}

// CopilotReadsSharedSkills checks that Copilot CLI loads ~/.agents/skills,
// where the skills CLI installs: not with a COPILOT_HOME of its own.
func CopilotReadsSharedSkills(source config.Source) error {
	home, err := source.Home()
	if err != nil {
		return err
	}

	dir, err := copilotDir(source, home)
	if err != nil || dir == filepath.Join(home, ".copilot") {
		return err
	}

	return exit.New(exit.Blocked, "GitHub Copilot CLI does not read ~/.agents/skills, where hep installs skills, "+
		"while COPILOT_HOME is set; unset it to install skills for Copilot CLI")
}

// planCopilot adds hepos to the person's own providers: Copilot runs hep for
// a credential before each request, so its file holds none. A provider has
// one wire, so Messages models get a provider of their own. A duplicate
// provider or a model without its provider stops Copilot from starting,
// hence both providers are always there and replace any of the same name.
func planCopilot(in PlanInput) ([]Item, error) {
	if len(in.Models) == 0 && !in.ModelsUnlisted {
		return nil, errNoModels(in.Profile)
	}

	file, err := copilotProviders(in)
	if err != nil {
		return nil, err
	}

	chat, messages := in.Profile.Provider, in.Profile.Provider+"-messages"
	command := tokenCommand(in, "copilot")
	models := map[string][]copilotModel{}

	for _, model := range in.Models {
		provider := chat
		if messagesWire(model) {
			provider = messages
		}

		models[provider] = append(models[provider], newCopilotModel(provider, model))
	}

	items := make([]Item, 0, 4)

	for _, provider := range []copilotProvider{
		{Name: chat, Type: "openai", WireAPI: "completions", BaseURL: in.Profile.API()},
		{Name: messages, Type: "anthropic", BaseURL: in.Profile.Gateway},
	} {
		provider.APIKeyCommand, provider.Headers = command, harnessHeaders("copilot")

		value, err := item(file, KindJSONItems, []copilotProvider{provider}, "providers", "name", provider.Name)
		if err != nil {
			return nil, err
		}

		items = append(items, value)

		if len(models[provider.Name]) == 0 {
			continue
		}

		if value, err = item(file, KindJSONItems, models[provider.Name], copilotModels, "provider",
			provider.Name); err != nil {
			return nil, err
		}

		items = append(items, value)
	}

	return items, nil
}

const copilotModels = "models"

// copilotModelValue reports whether a managed value of a Copilot CLI install
// is a provider's model list.
func copilotModelValue(value ValueRecord) bool {
	return value.Kind == KindJSONItems && value.Path[0] == copilotModels
}

func newCopilotModel(provider string, model Model) copilotModel {
	entry := copilotModel{ID: model.ID, Provider: provider, Name: model.Name, MaxOutput: outputLimit}

	if model.ContextLength > 0 {
		entry.MaxOutput = max(1, min(outputLimit, model.ContextLength/4))
		entry.MaxContextWindow = model.ContextLength
		entry.MaxPrompt = max(1, model.ContextLength-entry.MaxOutput)
	}

	if reasons(model) {
		var efforts []string

		for _, level := range model.ReasoningLevels {
			if slices.Contains(copilotEfforts, level) {
				efforts = append(efforts, level)
			}
		}

		if len(efforts) > 0 {
			entry.Capabilities = &copilotCapabilities{Supports: copilotSupports{ReasoningEffort: efforts}}
		}
	}

	return entry
}
