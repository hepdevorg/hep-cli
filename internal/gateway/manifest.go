package gateway

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/bytedance/sonic"
)

// manifestVersion is the manifest's schema version.
const manifestVersion = 1

// Manifest records everything hep gateway install wrote, so a re-run changes
// only what differs, a person's edit is never overwritten silently, and
// uninstall restores what was there before. It holds no secrets: a secret
// value is recorded only by its hash.
type Manifest struct {
	// Installs is keyed by "<env>/<harness>".
	Installs map[string]*Install `json:"installs"`
	Version  int                 `json:"version"`
}

// Install is one harness installed for one environment.
type Install struct {
	InstalledAt time.Time              `json:"installed_at"`
	Files       map[string]*FileRecord `json:"files"`
	Harness     string                 `json:"harness"`
	Env         string                 `json:"env"`
	Auth        string                 `json:"auth"`
	Scope       string                 `json:"scope,omitempty"`
	HepVersion  string                 `json:"hep_version"`
	// HarnessVersion is the harness version detected at install.
	HarnessVersion string `json:"harness_version,omitempty"`
}

// FileRecord is one file hep changed.
type FileRecord struct {
	// Backup is the copy of the file taken before hep's first change; empty
	// when the file did not exist.
	Backup string `json:"backup,omitempty"`
	// Written is the hash of the whole file after hep's last write. When the
	// file still has it, uninstall restores the backup byte for byte.
	Written string `json:"written"`
	// CreatedDirs are the directories hep created for the file, outermost
	// first; uninstall removes them when empty.
	CreatedDirs []string      `json:"created_dirs,omitempty"`
	Values      []ValueRecord `json:"values"`
	Mode        fs.FileMode   `json:"mode"`
	// Existed is whether the file existed before hep's first change.
	Existed bool `json:"existed"`
	// Pristine is whether the file changed only through hep since the backup
	// (or since hep created it), so restoring the backup loses nothing.
	Pristine bool `json:"pristine"`
}

// ValueRecord is one value hep manages in a file.
type ValueRecord struct {
	// Previous is the value before hep's first change (canonical JSON), nil
	// when there was none. Never set for secrets.
	Previous *string `json:"previous,omitempty"`
	Kind     Kind    `json:"kind"`
	// Hash is the hash of the canonical value hep wrote.
	Hash string   `json:"hash"`
	Path []string `json:"path"`
	// Prune removes parents left empty on removal (hep created them).
	Prune  bool `json:"prune,omitempty"`
	Secret bool `json:"secret,omitempty"`
}

// key names a value within its file.
func (v ValueRecord) key() string { return string(v.Kind) + ":" + fmt.Sprintf("%q", v.Path) }

func installKey(env, harness string) string { return env + "/" + harness }

// manifestPath is ~/.config/hep/gateway/install.json.
func manifestPath(dir string) string { return filepath.Join(dir, "gateway", "install.json") }

// loadManifest reads the manifest under hep's config dir; a missing one is
// empty.
func loadManifest(dir string) (*Manifest, error) {
	path := manifestPath(dir)

	body, exists, _, err := readFile(path)
	if err != nil {
		return nil, err
	}

	manifest := &Manifest{Version: manifestVersion, Installs: map[string]*Install{}}
	if !exists {
		return manifest, nil
	}

	if err = sonic.Unmarshal(body, manifest); err != nil {
		return nil, fmt.Errorf("%s is not a valid install manifest: %w", path, err)
	}

	if manifest.Version != manifestVersion {
		return nil, fmt.Errorf("%s has manifest version %d; this hep reads version %d",
			path, manifest.Version, manifestVersion)
	}

	if manifest.Installs == nil {
		manifest.Installs = map[string]*Install{}
	}

	return manifest, nil
}

// save writes the manifest atomically with mode 0600 in a 0700 directory.
func (m *Manifest) save(dir string) error {
	path := manifestPath(dir)
	if _, err := makeDirs(filepath.Dir(path)); err != nil {
		return err
	}

	if len(m.Installs) == 0 {
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}

		return nil
	}

	body, err := sonic.ConfigStd.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}

	return writeFile(path, append(body, '\n'), 0o600)
}

// sortedKeys lists the install keys in order.
func (m *Manifest) sortedKeys() []string {
	keys := make([]string, 0, len(m.Installs))
	for key := range m.Installs {
		keys = append(keys, key)
	}

	sort.Strings(keys)

	return keys
}
