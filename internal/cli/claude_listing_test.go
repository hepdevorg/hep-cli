package cli_test

import (
	"strings"
	"testing"

	"github.com/bytedance/sonic"
)

// claudeCodeModelList is claudeModelList as the Gateway answers Claude Code: with a
// model that only Messages serves, which it does not list for hep itself.
var claudeCodeModelList = strings.Replace(claudeModelList, `{"id":"local/qwen"`,
	`{"id":"hep/virtual/anthropic-coding","model_slug":null,"name":"anthropic-coding","owned_by":"hep",`+
		`"supported_endpoint_types":["anthropic"]},{"id":"local/qwen"`, 1)

// TestClaudeCodeListsWhatOnlyMessagesServes: /model shows a model that only
// Messages serves after an install and after a refresh, `hep status` counts it and
// finds nothing outdated, and a tool set up beside Claude Code does not get it.
func TestClaudeCodeListsWhatOnlyMessagesServes(t *testing.T) {
	t.Parallel()

	const model = "hep/virtual/anthropic-coding"

	for name, login := range map[string]bool{"key": false, "sign-in": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newFixture(t)
			f.models, f.claudeCodeModels = claudeModelList, claudeCodeModelList

			shown := func() bool {
				for _, row := range f.claudeUserSettings().ModelPicker.Options {
					if row.Model == model {
						return true
					}
				}

				return false
			}

			install := []string{"install", "--harness", "claude-code,copilot", "--yes"}

			if login {
				f.login()
				f.mustRun("", install...)
			} else {
				f.mustRun(testKey, append(install, "--auth", "key", "--key-stdin")...)
			}

			if !shown() {
				t.Errorf("/model lacks %s after an install:\n%s", model, f.read(claudeSettingsFile))
			}

			if _, models := f.copilotConfig(copilotFile); len(models) == 0 || models[model] != "" {
				t.Errorf("Copilot CLI has the models %v", models)
			}

			var status struct {
				Gateway gatewayStatus `json:"gateway"`
			}

			if err := sonic.UnmarshalString(f.mustRun("", "status", "--json"), &status); err != nil {
				t.Fatal(err)
			}

			counts := map[string]int{}

			for _, entry := range status.Gateway.Installs {
				if entry.Outdated {
					t.Errorf("%s is outdated right after an install", entry.Harness)
				}

				if login {
					counts[entry.Harness] = entry.SignIn.Models.Count
				}
			}

			if login && counts["claude-code"] != counts["copilot"]+1 {
				t.Errorf("hep status counts %v models", counts)
			}

			// The workspace takes it away, then brings it back.
			f.claudeCodeModels = claudeModelList
			f.mustRun("", "gateway", "refresh", "--harness", "claude-code")

			if shown() {
				t.Errorf("/model still has %s", model)
			}

			f.claudeCodeModels = claudeCodeModelList
			f.mustRun("", "gateway", "refresh", "--harness", "claude-code")

			if !shown() {
				t.Errorf("/model lacks %s after a refresh:\n%s", model, f.read(claudeSettingsFile))
			}
		})
	}
}
