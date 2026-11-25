package gateway

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"syscall"

	"github.com/bytedance/sonic"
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
	CheckedAt string `json:"checked_at"`
	Error     string `json:"error"`
	Count     int    `json:"count"`
	OK        bool   `json:"ok"`
}

// ReadExtensionStatus reads harness's status file for profile; nil when the
// extension has not written one (never signed in).
func ReadExtensionStatus(configDir string, profile Profile, harness string) (*ExtensionStatus, error) {
	path := StatusFile(configDir, profile, harness)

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

	return &status, nil
}

// RemoveExtensionStatus removes harness's status file for profile, which
// describes a sign-in through an extension hep no longer installs.
func RemoveExtensionStatus(configDir string, profile Profile, harness string) error {
	err := os.Remove(StatusFile(configDir, profile, harness))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}

	return err
}
