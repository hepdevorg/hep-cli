package gateway

import (
	"path/filepath"
	"slices"

	"github.com/hepdevorg/hep-cli/internal/config"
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

// effortLevels are the reasoning levels that Copilot CLI and Grok Build know.
var effortLevels = []string{"none", "minimal", "low", "medium", "high", "xhigh", "max"}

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

// CopilotProvider is the provider hep lists model under in Copilot CLI, where
// a provider has one wire: Messages models have a provider of their own.
func CopilotProvider(profile Profile, model Model) string {
	if messagesWire(model) {
		return copilotMessages(profile)
	}

	return profile.Provider
}

func copilotMessages(profile Profile) string { return profile.Provider + "-messages" }

// planCopilot adds hepos to the person's own providers: Copilot runs hep for
// a credential before each request, so its file holds none. A duplicate
// provider or a model without its provider stops Copilot from starting,
// hence both providers (CopilotProvider) are always there and replace any of
// the same name.
func planCopilot(in PlanInput) ([]Item, error) {
	if len(in.Models) == 0 && !in.ModelsUnlisted {
		return nil, errNoModels(in.Profile)
	}

	file, err := copilotProviders(in)
	if err != nil {
		return nil, err
	}

	command := tokenCommand(in, "copilot")
	models := map[string][]copilotModel{}

	for _, model := range in.Models {
		provider := CopilotProvider(in.Profile, model)
		models[provider] = append(models[provider], newCopilotModel(in.Profile, model))
	}

	items := make([]Item, 0, 4)

	for _, provider := range []copilotProvider{
		{Name: in.Profile.Provider, Type: "openai", WireAPI: "completions", BaseURL: in.Profile.API()},
		{Name: copilotMessages(in.Profile), Type: "anthropic", BaseURL: in.Profile.Gateway},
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

// newCopilotModel says in the name whose the model is: Copilot CLI's picker
// shows nothing else, and the same model from GitHub is billed there.
func newCopilotModel(profile Profile, model Model) copilotModel {
	entry := copilotModel{
		ID: model.ID, Provider: CopilotProvider(profile, model),
		Name: model.Name + " · " + profile.Display, MaxOutput: outputLimit,
	}

	if model.ContextLength > 0 {
		entry.MaxOutput = max(1, min(outputLimit, model.ContextLength/4))
		entry.MaxContextWindow = model.ContextLength
		entry.MaxPrompt = max(1, model.ContextLength-entry.MaxOutput)
	}

	if reasons(model) {
		var efforts []string

		for _, level := range model.ReasoningLevels {
			if slices.Contains(effortLevels, level) {
				efforts = append(efforts, level)
			}
		}

		if len(efforts) > 0 {
			entry.Capabilities = &copilotCapabilities{Supports: copilotSupports{ReasoningEffort: efforts}}
		}
	}

	return entry
}
