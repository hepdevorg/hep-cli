package gateway_test

import (
	"slices"
	"testing"

	"github.com/hepdevorg/hep-cli/internal/config"
	"github.com/hepdevorg/hep-cli/internal/gateway"
)

// TestUserSkillDirsOfPluginOnlyTools: hep looks for second copies of hepos's
// skills where Kiro and Antigravity read them.
func TestUserSkillDirsOfPluginOnlyTools(t *testing.T) {
	t.Parallel()

	for id, want := range map[string][]string{
		"kiro": {"/h/.kiro/skills"},
		"antigravity": {
			"/h/.gemini/config/skills", "/h/.gemini/skills", "/h/.gemini/antigravity-cli/skills",
		},
	} {
		if got := gateway.UserSkillDirs(config.Source{"HOME": "/h"}, id, ""); !slices.Equal(got, want) {
			t.Errorf("%s reads %q, want %q", id, got, want)
		}
	}

	if got := gateway.UserSkillDirs(config.Source{"HOME": "/h", "KIRO_HOME": "/k"}, "kiro", ""); !slices.Equal(got,
		[]string{"/k/skills"}) {
		t.Errorf("KIRO_HOME: %q", got)
	}
}
