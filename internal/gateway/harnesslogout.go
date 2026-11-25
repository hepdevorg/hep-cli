package gateway

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"syscall"

	"github.com/bytedance/sonic"
)

// maxPiAuth bounds the Pi auth.json hep reads.
const maxPiAuth = 1 << 20

// PiRefreshToken reads the hepos refresh token Pi keeps for provider in
// agentDir/auth.json; "" when Pi holds no OAuth sign-in for it. The token is
// a secret: it goes only to the issuer's revocation endpoint.
func PiRefreshToken(agentDir, provider string) (string, error) {
	path := filepath.Join(agentDir, "auth.json")

	//nolint:gosec // G304: Pi's credential file in the agent directory hep installed into, not followed through a symlink.
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}

	if err != nil {
		return "", fmt.Errorf("read Pi's sign-in in %s: %w", path, err)
	}

	body, readErr := io.ReadAll(io.LimitReader(file, maxPiAuth))
	if err = errors.Join(readErr, file.Close()); err != nil {
		return "", fmt.Errorf("read Pi's sign-in in %s: %w", path, err)
	}

	var stored map[string]struct {
		Type    string `json:"type"`
		Refresh string `json:"refresh"`
	}

	if err = sonic.Unmarshal(body, &stored); err != nil {
		return "", fmt.Errorf("%s is not Pi's credential file", path)
	}

	if entry := stored[provider]; entry.Type == "oauth" {
		return entry.Refresh, nil
	}

	return "", nil
}

// RevokeFor revokes a harness's refresh token as its client at profile's
// issuer (RFC 7009).
func (s *Service) RevokeFor(ctx context.Context, profile Profile, client, refreshToken string) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), tokenTimeout)
	defer cancel()

	return s.revoke(ctx, profile, client, refreshToken)
}

// OpenCode's credential database (OpenCode 2.1.3 packages/cli/src/
// database-path.ts): OPENCODE_DB, resolved under $XDG_DATA_HOME/opencode
// when relative, else opencode.db there. An install records both, an
// unset OPENCODE_DB as "", so signing out later reaches the same database.
const (
	envDataHome = "XDG_DATA_HOME"
	envOpenCode = "OPENCODE_DB"
	// openCodeMemory is OpenCode's in-memory database.
	openCodeMemory = ":memory:"
)

// openCodeEnv is the environment that picks OpenCode's credential database,
// resolved as OpenCode does.
func (s *Service) openCodeEnv() map[string]string {
	data, err := s.Source.DataHome()
	if err != nil {
		return nil
	}

	db := s.Source.Get(envOpenCode)
	if db != "" && db != openCodeMemory && !filepath.IsAbs(db) {
		db = filepath.Join(data, "opencode", db)
	}

	if filepath.IsAbs(db) {
		db = filepath.Clean(db)
	}

	return map[string]string{envDataHome: data, envOpenCode: db}
}

// OpenCodeEnvArgs are the `env` arguments (options first, then the
// assignments extra and the recorded ones) that give an OpenCode child the
// database install recorded: only XDG_DATA_HOME and OPENCODE_DB, only
// absolute clean paths (or OpenCode's in-memory database), an empty
// OPENCODE_DB unset; anything else in the record is dropped.
func OpenCodeEnvArgs(install *Install, extra ...string) []string {
	var unset, set []string

	if data := install.StoreEnv[envDataHome]; filepath.IsAbs(data) && filepath.Clean(data) == data {
		set = append(set, envDataHome+"="+data)
	}

	if db, recorded := install.StoreEnv[envOpenCode]; recorded {
		switch {
		case db == "":
			unset = append(unset, "-u", envOpenCode)
		case db == openCodeMemory || filepath.IsAbs(db) && filepath.Clean(db) == db:
			set = append(set, envOpenCode+"="+db)
		}
	}

	return slices.Concat(unset, extra, set)
}

// openCodeDatabase is the database env selects: OPENCODE_DB when set,
// else the default under XDG_DATA_HOME ("" when env names neither).
func openCodeDatabase(env map[string]string) string {
	if db := env[envOpenCode]; db != "" {
		return db
	}

	if data := env[envDataHome]; data != "" {
		return filepath.Join(data, "opencode", "opencode.db")
	}

	return ""
}

// openCodeTargetChange says how the database install recorded differs from
// the one OpenCode would use now ("" when it is the same database).
func (s *Service) openCodeTargetChange(install *Install) string {
	recorded, current := openCodeDatabase(install.StoreEnv), openCodeDatabase(s.openCodeEnv())
	if recorded == "" || recorded == current {
		return ""
	}

	return fmt.Sprintf("its database (set by %s and %s) was %q at install and is now %q", envOpenCode, envDataHome,
		recorded, current)
}
