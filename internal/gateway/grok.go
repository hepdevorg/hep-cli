package gateway

import (
	"errors"
	"path/filepath"
	"slices"
	"strings"

	"github.com/bytedance/sonic"

	"github.com/hepdevorg/hep-cli/internal/config"
	"github.com/hepdevorg/hep-cli/internal/edit"
)

// The tables of Grok Build's config.toml that hep writes.
const (
	grokAuthProviders  = "auth_provider"
	grokModelProviders = "model_providers"
	grokModels         = "model"
)

// grokDefault is where Grok's /model saves its choice.
var grokDefault = []string{"models", "default"}

// grokHome is Grok Build's directory: $GROK_HOME, else ~/.grok.
func grokHome(source config.Source, home string) (string, error) {
	dir, err := dirVar(source, "GROK_HOME")
	if err != nil || dir != "" {
		return dir, err
	}

	return filepath.Join(home, ".grok"), nil
}

func grokConfig(in PlanInput) (string, error) {
	dir, err := grokHome(in.Source, in.Home)

	return filepath.Join(dir, "config.toml"), err
}

// grokLoadsClaudeServers reports whether Grok Build with this configuration
// loads the MCP servers of Claude Code's state file, as it does unless told not
// to.
func grokLoadsClaudeServers(file string) (bool, error) {
	content, _, _, err := readFile(file)
	if err != nil {
		return false, err
	}

	raw, found, err := edit.TOMLGetTable(content, "compat", "claude", "mcps")

	return !found || string(raw) != "false", err
}

type grokModel struct {
	Model            string       `json:"model"`
	Provider         string       `json:"model_provider"`
	Name             string       `json:"name"`
	Backend          string       `json:"api_backend"`
	ReasoningEfforts []grokEffort `json:"reasoning_efforts,omitempty"`
	ContextWindow    int64        `json:"context_window,omitempty"`
	MaxOutput        int64        `json:"max_completion_tokens"`
}

type grokEffort struct {
	Value   string `json:"value"`
	Default bool   `json:"default,omitempty"`
}

// planGrok adds hepos's models to the person's own: Grok runs hep for a
// credential, so its file holds none. Each table is a value of its own, because
// Grok rewrites the file, in another layout, for its own settings.
func planGrok(in PlanInput) ([]Item, error) {
	if len(in.Models) == 0 && !in.ModelsUnlisted {
		return nil, errNoModels(in.Profile)
	}

	file, err := grokConfig(in)
	if err != nil {
		return nil, err
	}

	provider := in.Profile.Provider

	// With args Grok starts the command itself, without a shell.
	auth, err := item(file, KindTOMLTable, map[string]any{
		"command":        in.HepPath,
		"args":           tokenArgs(in, "grok"),
		"token_ttl_secs": int64(helperCache.Seconds()),
		"timeout_secs":   int64(helperTimeout.Seconds()),
	}, grokAuthProviders, provider)
	if err != nil {
		return nil, err
	}

	endpoint, err := item(file, KindTOMLTable, map[string]any{
		"base_url":      in.Profile.API(),
		"auth_provider": provider,
		"extra_headers": harnessHeaders("grok"),
	}, grokModelProviders, provider)
	if err != nil {
		return nil, err
	}

	items := append(make([]Item, 0, len(in.Models)+2), auth, endpoint)

	for _, model := range in.Models {
		value, err := item(file, KindTOMLTable, newGrokModel(in.Profile, model), grokModels, provider+"/"+model.ID)
		if err != nil {
			return nil, err
		}

		items = append(items, value)
	}

	return items, nil
}

// grokModelValue reports whether a managed value of a Grok Build install is a
// model.
func grokModelValue(value ValueRecord) bool {
	return value.Kind == KindTOMLTable && value.Path[0] == grokModels
}

// newGrokModel says in the name whose the model is: Grok's list shows nothing
// else.
func newGrokModel(profile Profile, model Model) grokModel {
	entry := grokModel{
		Model: model.ID, Provider: profile.Provider, Name: model.Name + " · " + profile.Display,
		Backend: "chat_completions", MaxOutput: outputLimit,
	}

	if messagesWire(model) {
		entry.Backend = "messages"
	}

	if model.ContextLength > 0 {
		entry.ContextWindow = model.ContextLength
		entry.MaxOutput = max(1, min(outputLimit, model.ContextLength/4))
	}

	if reasons(model) {
		start := grokStart(model)

		// Grok drops the whole list for one level it does not know.
		for _, level := range model.ReasoningLevels {
			if slices.Contains(effortLevels, level) {
				entry.ReasoningEfforts = append(entry.ReasoningEfforts,
					grokEffort{Value: level, Default: level == start})
			}
		}
	}

	return entry
}

// grokStart is the reasoning level a model starts with. Without one marked Grok
// takes the first of the list, which is the lowest or none.
func grokStart(model Model) string {
	for _, level := range []string{model.DefaultLevel, "medium"} {
		if slices.Contains(model.ReasoningLevels, level) {
			return level
		}
	}

	return model.ReasoningLevels[slices.IndexFunc(model.ReasoningLevels, func(level string) bool { return level != "none" })]
}

// releaseGrokDefault extends out, which takes a Grok Build install out of its
// configuration: the default model goes when it is one of hepos's that is no
// longer there. Grok's /model saved it, so hep has no record of it, and Grok
// would start without a model it can use.
func releaseGrokDefault(provider string, out *planned) error {
	for _, change := range out.changes {
		if change.Delete || !change.release {
			continue
		}

		raw, found, err := edit.TOMLGetTable(change.After, grokDefault...)
		if err != nil {
			return layoutError(change.Path, err)
		}

		var model string
		if !found || sonic.Unmarshal(raw, &model) != nil || !strings.HasPrefix(model, provider+"/") {
			continue
		}

		// Left when the person has a model of their own by that name.
		if _, found, err = edit.TOMLGetTable(change.After, grokModels, model); err != nil || found {
			continue
		}

		after, err := edit.TOMLDeleteTableKey(change.After, grokDefault[1], grokDefault[0])
		if errors.Is(err, edit.ErrLayout) {
			// A dotted key or an inline table, which only the person writes.
			out.notes = append(out.notes, change.Path+" still names one of the hepos models hep takes out as Grok "+
				"Build's default; hep cannot edit it safely, so take "+strings.Join(grokDefault, ".")+" out yourself")

			continue
		}

		if err != nil {
			return layoutError(change.Path, err)
		}

		change.After = after

		change.values = append(slices.Clone(change.values), ValueRecord{Kind: KindTOMLTable, Path: grokDefault})

		// No longer the backup byte for byte, so the backup stays.
		if change.Restore != "" {
			out.kept = append(out.kept, KeptBackup{File: change.Path, Backup: change.Restore})
			change.Restore = ""
		}

		change.Delete = !change.record.Existed && emptyDocument(change.After)
	}

	return nil
}
