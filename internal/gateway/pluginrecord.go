package gateway

import "github.com/hepdevorg/hep-cli/internal/version"

// ProductPlugin is the product ID of the hepos plugins hep installed with a
// tool's own commands. Such an install has packages and no files. An earlier hep
// recorded Claude Code's with its Gateway install.
const ProductPlugin = "plugin"

// PackagePlugin is a hepos plugin (Name is Plugin.ID).
const PackagePlugin = "plugin"

// PackagePluginMarketplace is the hepos marketplace that came with it (Name
// ClaudeMarketplace).
const PackagePluginMarketplace = "plugin-marketplace"

// SetPlugin records packages as all that hep installed into d with d's own
// commands, so uninstall removes just those; without any it drops the record.
// The caller holds Lock.
func (s *Service) SetPlugin(profile Profile, d Detected, packages []Package) error {
	if !s.locked.Load() {
		return errUnlocked
	}

	manifest, err := loadManifest(s.Dir)
	if err != nil {
		return err
	}

	key := installKey(ProductPlugin, profile.Name, d.Target())
	if len(packages) == 0 {
		delete(manifest.Installs, key)

		return manifest.save(s.Dir)
	}

	manifest.Installs[key] = &Install{
		InstalledAt: s.Now().UTC(), Files: map[string]*FileRecord{}, Harness: d.ID, HarnessProfile: d.Profile,
		Env: profile.Name, Product: ProductPlugin, HepVersion: version.Current().Version, Packages: packages,
	}

	return manifest.save(s.Dir)
}
