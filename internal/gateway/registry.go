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

// Package kinds besides the Registry's agents.
const (
	// PackageSkill is a skill in one harness.
	PackageSkill = "skill"
	// PackageDependency is an agent or skill agnthub installed for an agent
	// hep installed; Name is what `agnthub remove --clean-dependencies`
	// takes.
	PackageDependency = "dependency"
	// PackageSkillCopy is the one copy of a skill the skills CLI keeps in
	// ~/.agents/skills, which hep tracks apart from the harnesses using it.
	PackageSkillCopy = "skill-copy"
)

// UnprovenTree is the Hash of a pending skill whose run left no proof of what
// it placed: no tree has it, so nothing at its path passes for hep's.
const UnprovenTree = "unproven"

// Package is a receipt of what a product installed through its tool: an
// agent or a skill in one harness, a skill's copy, or an agent's
// dependency.
type Package struct {
	// Kind is "agent" (agnthub), "skill" (the skills CLI),
	// PackageSkillCopy or PackageDependency.
	Kind string `json:"kind"`
	Name string `json:"name"`
	// Harness is hep's install target (a harness ID, "omp:<profile>" for an
	// omp profile); empty for a skill's copy or a dependency.
	Harness string `json:"harness,omitempty"`
	// Source is the git URL the tool installed from, and Commit the commit.
	Source string `json:"source"`
	Commit string `json:"commit"`
	// Path is where the tool placed it, once verified; for a pending skill,
	// where the skills CLI places it.
	Path string `json:"path,omitempty"`
	// Hash is what hep verified there: an agent file's digest, a skill
	// copy's tree hash; empty for a link to the copy. A pending skill's is
	// the tree hep verified for the skill at its commit, before or since, or
	// UnprovenTree. It is empty only while the skills CLI's lock can name
	// that commit through the receipt's own run alone.
	Hash string `json:"hash,omitempty"`
	// Pending is recorded before the tool runs and cleared once hep
	// verified the result, so an interrupted install is still removed.
	Pending bool `json:"pending,omitempty"`
	// Joined marks an agent's skill hep made one copy of where agnthub had two,
	// with Hash its tree: agnthub's own digest may not be its.
	Joined bool `json:"joined,omitempty"`
	// Previous is, while Pending, the receipt hep verified there at an
	// earlier commit: it stands while the tool's lock still has that commit
	// (the run stopped before its tool changed it).
	Previous *Package `json:"previous,omitempty"`
}

// SkillInstaller is agnthub's skillInstaller: the executable and argument
// templates agnthub runs to install an agent's skills.
type SkillInstaller struct {
	Executable  string   `yaml:"executable"`
	Args        []string `yaml:"args"`
	ProjectArgs []string `yaml:"projectArgs"`
	GlobalArgs  []string `yaml:"globalArgs"`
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

// PlanAgnthubSkillInstaller sets every field of agnthub's skill installer,
// so the skills an agent requires install through the pinned skills CLI and
// no field of another installer is left to mix in.
func PlanAgnthubSkillInstaller(in PlanInput, installer SkillInstaller) ([]Item, error) {
	file, err := AgnthubConfig(in)
	if err != nil {
		return nil, err
	}

	items := make([]Item, 0, 4)

	for _, field := range []struct {
		value any
		key   string
	}{
		{installer.Executable, "executable"},
		{installer.Args, "args"},
		{installer.ProjectArgs, "projectArgs"},
		{installer.GlobalArgs, "globalArgs"},
	} {
		value, err := item(file, KindYAML, field.value, "skillInstaller", field.key)
		if err != nil {
			return nil, err
		}

		items = append(items, value)
	}

	return items, nil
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
