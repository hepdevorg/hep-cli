package gateway

import (
	"slices"
	"strings"

	"github.com/hepdevorg/hep-cli/internal/edit"
)

const (
	// claudeCacheSetting is how long Claude Code keeps the main conversation in
	// Anthropic's prompt cache. Through a gateway it takes 5 minutes, where a
	// direct Claude sign-in gives an hour (Claude Code 2.1.242 and later).
	claudeCacheSetting = "promptCacheTtl"
	claudeCacheHour    = "1h"
)

// claudePlan reports whether c is one Claude plan of the person's own. Their
// other connections, an OpenRouter key too, are billed as a subscription.
func (c Credential) claudePlan() bool {
	return c.Provider == "anthropic" && c.Billing == "provider_subscription" && c.ConnectionID != ""
}

// claudeCacheVariables also choose the lifetime, over the setting or beside it.
var claudeCacheVariables = []string{
	"CLAUDE_CODE_PROMPT_CACHE_TTL", "ENABLE_PROMPT_CACHING_1H", "FORCE_PROMPT_CACHING_5M",
}

// maybeClaude reports whether Claude can serve model: its ID says so, or it is a
// virtual model, whose listing names no members. One OpenAI connection serves
// every member of a virtual model it pays for, so none of them is Claude.
func maybeClaude(model Model) bool {
	if _, claude := parseClaude(model.ID); claude {
		return true
	}

	return strings.HasPrefix(model.ID, "hep/virtual/") &&
		(model.Credential.Provider != "openai" || model.Credential.ConnectionID == "")
}

// ClaudePlanPays reports whether the person's own Claude plan pays for every
// listed model that can be Claude: a one-hour cache write costs more, and Claude
// Code asks for it whatever the model, so with another payer hep leaves the
// lifetime alone.
func ClaudePlanPays(models []Model) bool {
	pays := false

	for _, model := range models {
		if !maybeClaude(model) {
			continue
		}

		if !model.Credential.claudePlan() {
			return false
		}

		pays = true
	}

	return pays
}

// ClaudeCacheUnset reports whether nothing chooses a cache lifetime for Claude
// Code yet: neither hep, nor the person in their user settings or environment.
func (s *Service) ClaudeCacheUnset() (bool, error) {
	home, err := s.Source.Home()
	if err != nil {
		return false, err
	}

	file, err := ClaudeUserSettings(s.Source, home)
	if err != nil {
		return false, err
	}

	content, _, _, err := readFile(file)
	if err != nil {
		return false, err
	}

	_, found, err := edit.JSONGet(content, claudeCacheSetting)
	if err != nil {
		return false, layoutError(file, err)
	}

	for _, name := range claudeCacheVariables {
		if found || s.Source.Get(name) != "" {
			return false, nil
		}

		if _, found, err = claudeEnv(file, name); err != nil {
			return false, err
		}
	}

	return !found, nil
}

// planClaudeCache is the one-hour cache the person agreed to, for as long as
// their own Claude plan pays. A value they set themselves stays theirs.
func planClaudeCache(in PlanInput, file string) ([]Item, error) {
	if !in.ClaudeCacheHour || in.Scope == ScopeProject || !ClaudePlanPays(in.Models) {
		return nil, nil
	}

	value, err := item(file, KindJSON, claudeCacheHour, claudeCacheSetting)
	value.Yields = true

	return []Item{value}, err
}

// keepsClaudeCache reports whether the person's earlier yes still holds: install
// wrote the cache lifetime, and they have not deleted it since.
func keepsClaudeCache(install *Install) (bool, error) {
	if install == nil {
		return false, nil
	}

	for path, record := range install.Files {
		if !slices.ContainsFunc(record.Values, func(v ValueRecord) bool {
			return v.Kind == KindJSON && slices.Equal(v.Path, []string{claudeCacheSetting})
		}) {
			continue
		}

		content, _, _, err := readFile(path)
		if err != nil {
			return false, err
		}

		_, found, err := edit.JSONGet(content, claudeCacheSetting)
		if err != nil {
			return false, layoutError(path, err)
		}

		return found, nil
	}

	return false, nil
}
