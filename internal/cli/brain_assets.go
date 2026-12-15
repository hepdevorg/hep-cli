package cli

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"maps"
	"strings"

	"github.com/bytedance/sonic"

	brainclient "github.com/hepdevorg/hep-cli/pkg/brain"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

const (
	brainAssetLedger = "docs/.brain-assets.json"
	brainAssetMode   = 0o644
)

var errBrainAssetLedger = exit.New(
	exit.Conflict,
	"invalid Brain asset ownership file; restore "+brainAssetLedger+" before syncing",
)

func brainAssetHash(body []byte) string {
	sum := sha256.Sum256(body)

	return hex.EncodeToString(sum[:])
}

func encodeBrainAssets(hashes map[string]string) ([]byte, error) {
	body, err := sonic.ConfigStd.Marshal(hashes)
	if err != nil {
		return nil, errBrainAssetLedger
	}

	return append(body, '\n'), nil
}

func decodeBrainAssets(ledger brainCheckoutFile) (map[string]string, error) {
	if !ledger.exists {
		return nil, nil
	}

	var hashes map[string]string
	if sonic.ConfigStd.Unmarshal(ledger.bytes, &hashes) != nil || len(hashes) == 0 {
		return nil, errBrainAssetLedger
	}

	for path, hash := range hashes {
		if !brainclient.ValidContributionPath(path) || !brainclient.IsReferenceAsset(path) ||
			len(hash) != sha256.Size*2 || strings.Trim(hash, "0123456789abcdef") != "" {
			return nil, errBrainAssetLedger
		}
	}

	// Only a ledger written in the canonical form can authorize deletion. In
	// particular, unmarshalling alone would silently accept duplicate keys.
	canonical, err := encodeBrainAssets(hashes)
	if err != nil || !bytes.Equal(canonical, ledger.bytes) {
		return nil, errBrainAssetLedger
	}

	return hashes, nil
}

func (c *brainCheckoutFS) readAsset(path, hash string) (brainCheckoutFile, error) {
	file, err := c.read(path)
	if err != nil {
		return brainCheckoutFile{}, err
	}

	if file.exists && (hash == "" || brainAssetHash(file.bytes) != hash) {
		return brainCheckoutFile{}, exit.New(exit.Conflict,
			"Brain cannot replace or remove "+path+"; move the unowned or locally edited file aside before syncing")
	}

	return file, nil
}

func (c *brainCheckoutFS) planAssets(files []brainclient.Contribution, check bool) ([]brainFileChange, error) {
	ledger, err := c.read(brainAssetLedger)
	if err != nil {
		return nil, err
	}

	previous, err := decodeBrainAssets(ledger)
	if err != nil {
		return nil, err
	}

	var (
		changes []brainFileChange
		next    map[string]string
	)

	for _, file := range files {
		if !brainclient.IsReferenceAsset(file.Path) {
			continue
		}

		current, err := c.readAsset(file.Path, previous[file.Path])
		if err != nil {
			return nil, err
		}

		body, err := file.AssetBytes()
		if err != nil {
			return nil, brainclient.ErrResponse
		}

		if next == nil {
			next = make(map[string]string, len(previous))
		}

		if current.exists && bytes.Equal(body, current.bytes) {
			next[file.Path] = previous[file.Path]

			if current.mode == brainAssetMode {
				continue
			}
		} else {
			next[file.Path] = brainAssetHash(body)
		}

		if check {
			body = nil
		}

		changes = append(changes, brainFileChange{path: file.Path, before: current, body: body, mode: brainAssetMode})
	}

	for path, hash := range previous {
		if _, wanted := next[path]; wanted {
			continue
		}

		current, err := c.readAsset(path, hash)
		if err != nil {
			return nil, err
		}

		if current.exists {
			changes = append(changes, brainFileChange{path: path, before: current, remove: true})
		}
	}

	// Restoring a missing asset or fixing its mode doesn't change the ledger,
	// but the ownership snapshot must still hold when we apply the plan.
	change := brainFileChange{path: brainAssetLedger, before: ledger, mode: brainAssetMode}
	switch {
	case maps.Equal(previous, next) && (!ledger.exists || ledger.mode == change.mode):
		if len(changes) == 0 {
			return nil, nil
		}

		change.verifyOnly = true
	case len(next) == 0:
		change.remove = true
	case !check:
		change.body, err = encodeBrainAssets(next)
		if err != nil {
			return nil, err
		}
	}

	return append(changes, change), nil
}
