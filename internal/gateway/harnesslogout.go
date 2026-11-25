package gateway

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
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

// openCodeEnv is the environment that picks OpenCode's credential database
// (OPENCODE_DB, else XDG_DATA_HOME), resolved to absolute paths.
func (s *Service) openCodeEnv() map[string]string {
	env := map[string]string{}

	if data, err := s.Source.DataHome(); err == nil {
		env["XDG_DATA_HOME"] = data
	}

	if db := s.Source.Get("OPENCODE_DB"); db != "" {
		if !filepath.IsAbs(db) {
			db = filepath.Join(s.Cwd, db)
		}

		env["OPENCODE_DB"] = filepath.Clean(db)
	}

	return env
}
