package gateway

import (
	"errors"
	"path/filepath"
)

// Inspection is a read-only snapshot of the managed installations
// for one environment and target. Registry receipts share one tools record.
type Inspection struct {
	Gateway  *Install
	Stdio    *Install
	Registry *Install
	Brain    *Install
}

// Inspect never locks, settles pending writes, runs a harness or emits a
// warning. Earlier manifests with installations are not evidence of absence.
func (s *Service) Inspect(profile Profile, target string) (Inspection, error) {
	manifest, err := readManifest(s.Dir)
	if err != nil {
		return Inspection{}, err
	}

	if manifest.discarded {
		return Inspection{}, errors.New("obsolete install records")
	}

	return Inspection{
		Gateway:  manifest.Installs[installKey(ProductGateway, profile.Name, target)],
		Stdio:    manifest.Installs[installKey(AudienceHepm, profile.Name, target)],
		Registry: manifest.Installs[installKey(ProductRegistry, profile.Name, RegistryTools.ID)],
		Brain:    manifest.Installs[installKey(ProductBrain, profile.Name, target)],
	}, nil
}

// ConfigurationChanges separates a different provider in saved settings
// from changes to hep's managed configuration. Neither implies live use.
func (i *Install) ConfigurationChanges() (changed, otherProvider bool) {
	drift, otherProvider := inspectDrift(i, true)

	return len(drift) != 0, otherProvider
}

// PendingWrite reports whether an installation has an unresolved write.
func (i *Install) PendingWrite() bool {
	for _, record := range i.Files {
		if record == nil || record.Pending != nil {
			return true
		}
	}

	return false
}

// TargetsCurrentConfig checks the install against this invocation's roots.
// A manifest key alone cannot distinguish a changed agent directory or checkout.
func (s *Service) TargetsCurrentConfig(i *Install, profile Profile) bool {
	home, err := s.Source.Home()
	if err != nil {
		return false
	}

	in := PlanInput{Source: s.Source, Home: home, Cwd: s.Cwd, Scope: i.Scope, HarnessProfile: i.HarnessProfile}

	// Also through another path to the same file, as a re-install finds it.
	manages := func(file string, err error) bool {
		if err != nil {
			return false
		}

		record, _, err := previousRecord(i, file)

		return err == nil && record != nil
	}

	if i.Product == AudienceHepm && i.Harness == "claude-code" {
		return manages(claudeState(in))
	}

	var root string

	switch i.Harness {
	case "omp":
		root, err = ompAgentDir(in)
	case "pi":
		root, err = piAgentDir(in)
	case "opencode":
		root, err = openCodeConfigDir(in)
	case "codex":
		root, err = codexHome(in)
	case "claude-code":
		return manages(claudeSettings(in))
	case "grok":
		return manages(grokConfig(in))
	case "copilot":
		return manages(copilotProviders(in))
	default:
		return false
	}

	if err != nil {
		return false
	}

	if i.SignIn == SignInHarness && i.Harness != "codex" && i.Product == ProductGateway {
		parent := "extensions"
		if i.Harness == "opencode" {
			parent = "plugins"
		}

		return InstalledExtensionDir(i, profile) == filepath.Join(root, parent, ExtensionDir(profile))
	}

	for path := range i.Files {
		if filepath.Dir(path) == root {
			return true
		}
	}

	return false
}
