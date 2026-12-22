package gateway

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"

	"github.com/bytedance/sonic"
	"github.com/google/uuid"

	extension "github.com/hepdevorg/hep-cli/harness"
)

// maxStatusFile bounds the extension status file hep reads.
const maxStatusFile = 64 << 10

// ExtensionStatus is what a hepos extension reports about its sign-in in
// its status file (profile.json's status_file): display claims and its last
// /v1/models result, never a token.
type ExtensionStatus struct {
	Models             *ExtensionModels `json:"models"`
	SessionExpiresHint *string          `json:"session_expires_hint"`
	Subject            string           `json:"subject"`
	Workspace          string           `json:"workspace"`
	ClientID           string           `json:"client_id"`
	AccessExpiresAt    string           `json:"access_expires_at"`
	UpdatedAt          string           `json:"updated_at"`
	Version            int              `json:"version"`
	SignedIn           bool             `json:"signed_in"`
}

// ExtensionModels is an extension's last /v1/models result.
type ExtensionModels struct {
	// WorkspaceID came from the authenticated catalog response, not the
	// extension's unverified workspace display claim.
	WorkspaceID string `json:"workspace_id,omitempty"`
	CheckedAt   string `json:"checked_at"`
	Error       string `json:"error"`
	Count       int    `json:"count"`
	OK          bool   `json:"ok"`
}

// InstalledExtensionDir is the extension directory install recorded (the
// directory of its entry module), "" when it has none.
func InstalledExtensionDir(install *Install, profile Profile) string {
	for path := range install.Files {
		dir := filepath.Dir(path)
		if filepath.Base(path) == extension.Entry && filepath.Base(dir) == ExtensionDir(profile) {
			return dir
		}
	}

	return ""
}

// ReadExtensionStatus reads the status file of install's extension; nil
// when the extension has not written one (never signed in).
func ReadExtensionStatus(configDir string, profile Profile, install *Install) (*ExtensionStatus, error) {
	dir := InstalledExtensionDir(install, profile)
	if dir == "" {
		return nil, nil
	}

	path := StatusFile(configDir, profile, install.Harness, dir)

	//nolint:gosec // G304: the status file in hep's own configuration directory, not followed through a symlink.
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}

	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}

	body, readErr := io.ReadAll(io.LimitReader(file, maxStatusFile))
	if err = errors.Join(readErr, file.Close()); err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}

	var status ExtensionStatus
	if err = sonic.Unmarshal(body, &status); err != nil {
		return nil, fmt.Errorf("%s is not a hepos extension status file", path)
	}

	// Another program wrote it: keep only what is safe to print.
	for _, field := range []*string{
		&status.Subject, &status.Workspace, &status.ClientID, &status.AccessExpiresAt, &status.UpdatedAt,
	} {
		*field = Clean(*field, maxClaim)
	}

	if status.SessionExpiresHint != nil {
		hint := Clean(*status.SessionExpiresHint, maxClaim)
		status.SessionExpiresHint = &hint
	}

	if status.Models != nil {
		id, err := uuid.Parse(status.Models.WorkspaceID)
		if err != nil || id == uuid.Nil || len(status.Models.WorkspaceID) != 36 || !status.Models.OK ||
			!status.SignedIn {
			status.Models.WorkspaceID = ""
		} else {
			status.Models.WorkspaceID = id.String()
		}

		status.Models.CheckedAt, status.Models.Error = Clean(status.Models.CheckedAt, maxClaim),
			Clean(status.Models.Error, maxStatusError)
	}

	return &status, nil
}

// maxStatusError bounds an extension's error text hep prints.
const maxStatusError = 200

// RemoveExtensionStatus removes the status file of install's extension,
// which describes a sign-in through an extension hep no longer installs.
func RemoveExtensionStatus(configDir string, profile Profile, install *Install) error {
	dir := InstalledExtensionDir(install, profile)
	if dir == "" {
		return nil
	}

	err := os.Remove(StatusFile(configDir, profile, install.Harness, dir))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}

	return err
}
