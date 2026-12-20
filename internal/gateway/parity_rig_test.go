//go:build parityrig

package gateway

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/hepdevorg/hep-cli/internal/config"
)

// TestParityRigInstall writes hep's key-mode configuration of every harness
// for every payer key of hepg's parity rig into HEP_PARITY_OUT/<payer>/<harness>.
func TestParityRigInstall(t *testing.T) {
	gateway, keysFile, out := os.Getenv("HEP_PARITY_GATEWAY"), os.Getenv("HEP_PARITY_KEYS"), os.Getenv("HEP_PARITY_OUT")
	if gateway == "" || keysFile == "" || out == "" {
		t.Skip("HEP_PARITY_GATEWAY, HEP_PARITY_KEYS and HEP_PARITY_OUT are required")
	}

	raw, err := os.ReadFile(keysFile)
	if err != nil {
		t.Fatal(err)
	}

	var keys map[string]any
	if err = json.Unmarshal(raw, &keys); err != nil {
		t.Fatal(err)
	}

	profile := Profile{Name: "qa", Provider: "hep-qa", Display: "hepos Gateway (QA)", Gateway: gateway}
	versions := map[string]Version{
		"omp": {19, 2, 1}, "claude-code": {2, 1, 309}, "codex": {0, 164, 0}, "opencode": {2, 1, 3}, "pi": {1, 5, 2},
	}

	for _, payer := range []string{"claude_subscription", "chatgpt_plan", "platform"} {
		key, _ := keys[payer].(string)
		for _, harness := range Harnesses() {
			models, skipped, err := FetchModels(t.Context(), http.DefaultClient, profile, []byte(key), harness.ID)
			if err != nil {
				t.Fatalf("%s %s: %v", payer, harness.ID, err)
			}

			home := filepath.Join(out, payer, harness.ID)
			in := PlanInput{
				Source:         config.Source{"HOME": home},
				HepCommand:     filepath.Join(out, "hepkey-"+payer),
				HepPath:        filepath.Join(out, "hepkey-"+payer),
				Home:           home,
				ConfigDir:      filepath.Join(home, ".config", "hep"),
				CredentialsDir: filepath.Join(home, ".config", "hep", "credentials"),
				Profile:        profile,
				Auth:           "key",
				Scope:          "user",
				Models:         models,
				Key:            []byte(key),
				MakeDefault:    true,
				Version:        versions[harness.ID],
			}
			if harness.ID == "omp" {
				in.HarnessProfile = DefaultOMPProfile
			}

			items, err := harness.Plan(in)
			if err != nil {
				t.Fatalf("%s %s plan: %v", payer, harness.ID, err)
			}

			files := map[string][]byte{}
			modes := map[string]os.FileMode{}

			for _, it := range items {
				if it.Kind == KindFile {
					files[it.File] = it.Value
				} else {
					files[it.File], err = setValue(it.record(), files[it.File], it.Value)
					if err != nil {
						t.Fatalf("%s %s %s: %v", payer, harness.ID, it.File, err)
					}
				}

				modes[it.File] = 0o644
				if it.Mode != 0 {
					modes[it.File] = it.Mode
				}
			}

			for file, content := range files {
				if err = os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
					t.Fatal(err)
				}

				if err = os.WriteFile(file, content, modes[file]); err != nil {
					t.Fatal(err)
				}
			}

			t.Logf("%s %s: %d models (%d skipped), %d files", payer, harness.ID, len(models), len(skipped), len(files))
		}
	}
}
