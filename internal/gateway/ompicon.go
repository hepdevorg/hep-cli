package gateway

import (
	"path/filepath"

	"golang.org/x/sys/unix"

	extension "github.com/hepdevorg/hep-cli/harness"
	"github.com/hepdevorg/hep-cli/internal/edit"
)

// ompIconsKey is the mapping of models.yml that names a provider's picture, by
// a path relative to the file, and ompIconsDir the directory beside it where
// omp itself keeps such pictures. An omp before 19.8 ignores the key.
const (
	ompIconsKey = "providerIcons"
	ompIconsDir = "provider-icons"
)

// planOMPIcon plans the hepos picture omp shows beside the provider. The
// picture is only for looks, so nothing about it fails an install: it is nil,
// and what is there stays, where the person chose or removed one, where omp has
// yet to migrate its models.json (ompModelsFile), and where hep cannot edit
// models.yml.
//
// omp reads a picture once per path, so the name holds the picture's hash, as
// in the names omp gives: a session that runs shows a new one as well.
func planOMPIcon(in PlanInput, previous *Install) []Item {
	dir, err := ompAgentDir(in)
	if err != nil {
		return nil
	}

	file, err := ompModelsFile(dir)
	if err != nil {
		return nil
	}

	name := filepath.Join(ompIconsDir, in.Profile.Provider+"-"+digest(extension.Icon)[:8]+".png")

	entry, err := item(file, KindYAML, name, ompIconsKey, in.Profile.Provider)
	if err != nil {
		return nil
	}

	entry.Yields = true

	if !ompIconFits(entry, previous) {
		return nil
	}

	picture := filepath.Join(dir, name)

	// A picture of that name hep did not write is the same one, by its hash.
	if record, _, err := previousRecord(previous, picture); err != nil {
		return nil
	} else if _, exists, _, err := readFile(picture); err != nil {
		return nil
	} else if exists && record == nil {
		return []Item{entry}
	}

	// The picture first: models.yml never names one hep has yet to write.
	return []Item{
		{File: picture, Kind: KindFile, Value: extension.Icon, Mode: 0o644, Yields: true},
		entry,
	}
}

// ompIconFits reports whether hep can write entry, and whether it is hep's to
// write: the previous install wrote what is there, or there is none and hep
// never wrote one.
func ompIconFits(entry Item, previous *Install) bool {
	content, exists, _, err := readFile(entry.File)
	if err != nil {
		return false
	}

	if exists {
		// It can be a link into a directory hep cannot write to.
		target, err := resolve(entry.File)
		if err != nil || unix.Access(filepath.Dir(target), unix.W_OK) != nil {
			return false
		}
	}

	if _, err = edit.YAMLSet(content, entry.Path[0], entry.Path[1], entry.Value); err != nil {
		return false
	}

	current, present, err := getValue(entry.record(), content)
	if err != nil {
		return false
	}

	record, _, err := previousRecord(previous, entry.File)
	if err != nil {
		return false
	}

	if record != nil {
		for _, value := range record.Values {
			if value.key() == entry.record().key() {
				return present && digest(current) == value.Hash
			}
		}
	}

	return !present
}

// ompIconValue reports whether v is the entry that names the picture.
func ompIconValue(v ValueRecord) bool { return v.Kind == KindYAML && v.Path[0] == ompIconsKey }
