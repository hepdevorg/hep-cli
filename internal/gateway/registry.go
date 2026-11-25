package gateway

import (
	"errors"
	"path/filepath"
)

// ProductRegistry is hepos Registry's product ID: the workspace's approved
// agents and skills, installed through the pinned agnthub and skills tools.
const ProductRegistry = "registry"

// RegistryTools is the one install the Registry records per environment,
// "registry/<env>/agnthub": the agnthub configuration hep manages (its skill
// installer) and every package the tools installed, each naming its harness.
// One record keeps the shared configuration with a single owner.
var RegistryTools = Detected{Harness: Harness{ID: "agnthub", Name: "agnthub"}, Found: true, Known: true}

// Package is an agent or a skill a product installed into one harness
// through its tool.
type Package struct {
	// Kind is "agent" (agnthub) or "skill" (the skills CLI).
	Kind string `json:"kind"`
	Name string `json:"name"`
	// Harness is hep's harness ID.
	Harness string `json:"harness"`
	// Source is the git URL the tool installed from, and Commit the commit.
	Source string `json:"source"`
	Commit string `json:"commit"`
}

// AgnthubConfig is agnthub's user configuration file:
// $XDG_CONFIG_HOME/agnthub/config.yaml, else ~/.config/agnthub/config.yaml.
func AgnthubConfig(in PlanInput) (string, error) {
	dir, err := in.Source.ConfigHome()
	if err != nil {
		return "", err
	}

	return filepath.Join(dir, "agnthub", "config.yaml"), nil
}

// PlanAgnthubSkillInstaller points agnthub's skill installer
// (skillInstaller.executable) at skills, the pinned skills CLI, so the
// skills an agent requires install through the same pinned tool.
func PlanAgnthubSkillInstaller(in PlanInput, skills string) ([]Item, error) {
	file, err := AgnthubConfig(in)
	if err != nil {
		return nil, err
	}

	value, err := item(file, KindYAML, skills, "skillInstaller", "executable")

	return []Item{value}, err
}

// SetPackages records the packages of product's install for harness. The
// caller holds Lock, and the install exists (Apply recorded it).
func (s *Service) SetPackages(product string, profile Profile, harness string, packages []Package) error {
	if !s.locked.Load() {
		return errUnlocked
	}

	manifest, err := loadManifest(s.Dir)
	if err != nil {
		return err
	}

	install := manifest.Installs[installKey(product, profile.Name, harness)]
	if install == nil {
		return errors.New("gateway: no " + product + " install for " + harness + " to record packages in")
	}

	install.Packages = packages

	return manifest.save(s.Dir)
}
