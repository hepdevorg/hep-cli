package gateway

import (
	"context"
	"errors"
	"os"
	"path/filepath"

	"github.com/bytedance/sonic"

	"github.com/hepdevorg/hep-cli/internal/credentials"
	"github.com/hepdevorg/hep-cli/internal/exit"
)

// legacyCredentialDir identifies only the previous file store in the config
// root this command is using. No other root is searched.
func (s *Service) legacyCredentialDir(profile Profile) string {
	if profile.chatDevice || s.Dir == "" || s.SessionDir == "" || s.Dir == s.SessionDir {
		return ""
	}

	return filepath.Join(s.Dir, "credentials")
}

func (s *Service) legacySessionFiles(profile Profile) (session, revokes string) {
	dir := s.legacyCredentialDir(profile)
	if dir == "" {
		return "", ""
	}

	return filepath.Join(dir, profile.SessionName()+".secret"), filepath.Join(dir, profile.RevokeName()+".secret")
}

// requireLegacyRetirement prevents ordinary commands from silently switching
// to the shared sign-in when this config root previously used its own.
func (s *Service) requireLegacyRetirement(profile Profile) error {
	dir := s.legacyCredentialDir(profile)
	if dir == "" || !credentialPathMayExist(filepath.Join(dir, profile.SessionName()+".secret")) {
		return nil
	}

	shared, err := s.isSharedSessionDir(dir)
	if shared {
		return nil
	}

	blocked := exit.New(exit.Blocked, "this config directory may have an older file-backed sign-in; "+
		"run `hep login --env "+profile.Name+"` or `hep logout --env "+profile.Name+"` here before using the shared sign-in")
	if err != nil {
		return errors.Join(blocked, err)
	}

	return blocked
}

func (s *Service) isSharedSessionDir(dir string) (bool, error) {
	old, err := os.Stat(dir)
	if err != nil {
		return false, err
	}

	shared, err := os.Stat(filepath.Join(s.SessionDir, "credentials"))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}

	return err == nil && os.SameFile(old, shared), err
}

func (s *Service) retireLegacyBeforeSignIn(ctx context.Context, profile Profile) error {
	session, revokes := s.legacySessionFiles(profile)
	if !credentialPathMayExist(session) && !credentialPathMayExist(revokes) {
		return nil
	}

	unlock, err := s.lockSession(profile)
	if err != nil {
		return err
	}
	defer unlock()

	_, err = s.retireLegacySession(ctx, profile)

	return err
}

// retireLegacySession runs under the account-wide lock. It also takes the old
// lock before reading the files. Revoke their grants before removing either
// file, leaving both available to retry if Accounts cannot confirm retirement.
func (s *Service) retireLegacySession(ctx context.Context, profile Profile) (bool, error) {
	sessionPath, revokesPath := s.legacySessionFiles(profile)
	if !credentialPathMayExist(sessionPath) && !credentialPathMayExist(revokesPath) {
		return false, nil
	}

	legacyDir := filepath.Dir(sessionPath)

	shared, err := s.isSharedSessionDir(legacyDir)
	if err != nil || shared {
		return false, err
	}

	file, err := lockNamed(s.Dir, profile.SessionName()+".lock", "retiring an older hepos sign-in")
	if err != nil {
		return false, err
	}
	defer unlock(file)

	legacy, pending, err := loadLegacySession(profile, sessionPath, revokesPath)
	if err != nil || legacy == nil && len(pending) == 0 {
		return false, err
	}

	active, _, err := s.loadSharedSession(profile)
	if err != nil && (!errors.Is(err, credentials.ErrUnavailable) ||
		s.sessionCredentials().marked(profile.SessionName()) || s.SessionStore.KeyringAvailable()) {
		return false, err
	}

	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), tokenTimeout)
	defer cancel()

	if legacy != nil {
		entry := pendingRevoke{Token: legacy.RefreshToken, Issuer: legacy.Issuer, SignIn: legacy.ID}
		if err = s.revokeLegacyGrant(ctx, profile, active, entry); err != nil {
			return false, err
		}
	}

	for _, entry := range pending {
		if err = s.revokeLegacyGrant(ctx, profile, active, entry); err != nil {
			return false, err
		}
	}

	if err = errors.Join(
		removeLegacyFile(sessionPath, legacy != nil),
		removeLegacyFile(revokesPath, len(pending) != 0),
	); err != nil {
		return legacy != nil, err
	}

	return legacy != nil, credentials.SyncDir(legacyDir)
}

func loadLegacySession(profile Profile, sessionPath, revokesPath string) (*Session, []pendingRevoke, error) {
	var session *Session

	body, err := credentials.ReadPrivateFile(sessionPath)
	switch {
	case err == nil:
		session, err = profile.decodeSession(body)
		if err != nil {
			return nil, nil, errLegacySignIn
		}
	case !errors.Is(err, os.ErrNotExist):
		return nil, nil, err
	}

	body, err = credentials.ReadPrivateFile(revokesPath)
	if errors.Is(err, os.ErrNotExist) {
		return session, nil, nil
	}

	if err != nil {
		return nil, nil, err
	}

	var list revokeList
	if err = sonic.Unmarshal(body, &list); err != nil || list.Version != revokeVersion || len(list.Entries) == 0 {
		return nil, nil, errLegacySignIn
	}

	return session, list.Entries, nil
}

var errLegacySignIn = exit.New(exit.Blocked, "cannot retire an older file-backed sign-in from this config directory; "+
	"revoke it in Accounts and remove its old credential file")

func (s *Service) revokeLegacyGrant(ctx context.Context, profile Profile, active *Session, entry pendingRevoke) error {
	if entry.Token == "" || entry.SignIn == "" || entry.Issuer != profile.Issuer {
		return errLegacySignIn
	}

	// A duplicate of the shared active grant is already tracked. Dropping
	// the old copy must not revoke or refresh that shared grant.
	if active != nil && (active.ID == entry.SignIn || active.RefreshToken == entry.Token) {
		return nil
	}

	if err := s.revoke(ctx, profile, profile.deviceClient(), entry.Token); err != nil {
		return errors.Join(ErrRevokeFailed, err)
	}

	return nil
}

func removeLegacyFile(path string, present bool) error {
	if !present {
		return nil
	}

	err := os.Remove(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}

	return err
}
