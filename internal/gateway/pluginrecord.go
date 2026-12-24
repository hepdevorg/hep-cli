package gateway

import "github.com/hepdevorg/hep-cli/internal/version"

// ProductPlugin is the product ID of the hepos plugins hep installed with a
// tool's own commands. Such an install has a package and no files. Claude Code's
// plugin is recorded with its Gateway install instead.
const ProductPlugin = "plugin"

// PackagePlugin is a hepos plugin (Name is Plugin.ID).
const PackagePlugin = "plugin"

// RecordPlugin records that hep installed the plugin id into d, so uninstall
// removes it. The caller holds Lock.
func (s *Service) RecordPlugin(profile Profile, d Detected, id string) error {
	if !s.locked.Load() {
		return errUnlocked
	}

	manifest, err := loadManifest(s.Dir)
	if err != nil {
		return err
	}

	manifest.Installs[installKey(ProductPlugin, profile.Name, d.Target())] = &Install{
		InstalledAt: s.Now().UTC(), Files: map[string]*FileRecord{}, Harness: d.ID, HarnessProfile: d.Profile,
		Env: profile.Name, Product: ProductPlugin, HepVersion: version.Current().Version,
		Packages: []Package{{Kind: PackagePlugin, Name: id, Harness: d.Target(), Source: ClaudeMarketplaceRepo}},
	}

	return manifest.save(s.Dir)
}

// ForgetPlugin drops target's RecordPlugin. The caller holds Lock.
func (s *Service) ForgetPlugin(profile Profile, target string) error {
	if !s.locked.Load() {
		return errUnlocked
	}

	manifest, err := loadManifest(s.Dir)
	if err != nil {
		return err
	}

	delete(manifest.Installs, installKey(ProductPlugin, profile.Name, target))

	return manifest.save(s.Dir)
}
