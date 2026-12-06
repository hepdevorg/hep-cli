package gateway

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/bytedance/sonic"
	"github.com/puzpuzpuz/xsync/v4"

	"github.com/hepdevorg/hep-cli/internal/credentials"
	"github.com/hepdevorg/hep-cli/internal/exit"
)

// Sign-ins a new `hep login` replaced are revoked at the issuer (accounts ADR 0014). One
// the issuer does not confirm revoking is kept in a secret of its own, apart from the
// active sign-in (so ending that one never drops them), and revoked again under the
// session lock: at the next mint, sign-in or logout.

// mintRevokeBudget is all the time a mint spends revoking replaced sign-ins, well inside
// what a harness waits for its helper; what is left is kept for later.
const mintRevokeBudget = 3 * time.Second

// revokeVersion is the stored list's schema version.
const revokeVersion = 1

// pendingRevoke is one replaced sign-in still to revoke: its refresh token, the issuer it
// goes to (no other), and the sign-in's ID, which is never revoked while it is still the
// active one (a replacement that was never stored).
type pendingRevoke struct {
	Token  string `json:"token"`
	Issuer string `json:"issuer"`
	SignIn string `json:"sign_in"`
}

// revokeList is the stored list of replaced sign-ins still to revoke.
type revokeList struct {
	Entries []pendingRevoke `json:"entries"`
	Version int             `json:"version"`
}

// RevokeName is the credential store name of the environment's replaced sign-ins the issuer
// has not confirmed revoking.
func (p Profile) RevokeName() string { return p.SessionName() + "-revoke" }

// loadRevokes reads the replaced sign-ins still to revoke; inFile reports whether they are
// in hep's private file (where they are saved again). A list the OS credential store may
// hold but cannot read now is an error: writing one beside it would shadow it.
func (s *Service) loadRevokes(profile Profile) (entries []pendingRevoke, inFile bool, _ error) {
	body, location, err := s.SessionStore.Load(profile.RevokeName())
	if errors.Is(err, credentials.ErrNotFound) {
		return nil, false, nil
	}

	// No OS credential store, and hep never kept the list in one here (no marker).
	if errors.Is(err, credentials.ErrUnavailable) && !s.SessionStore.KeyringAvailable() &&
		!s.sessionCredentials().marked(profile.RevokeName()) {
		return nil, true, nil
	}

	if errors.Is(err, credentials.ErrUnavailable) {
		return nil, false, exit.With(exit.Blocked, fmt.Errorf("hep cannot read its list of earlier sign-ins "+
			"still to sign out, which a new one would shadow; unlock the OS credential store first: %w", err))
	}

	if err != nil {
		return nil, false, err
	}

	if profile.chatDevice && location != credentials.InKeyring {
		return nil, false, exit.New(exit.Blocked, "the Chat device revocation list is not in the OS credential store")
	}

	return decodeRevokes(body), location == credentials.InFile, nil
}

// decodeRevokes reads a stored list; an unreadable one holds nothing hep could revoke, and
// is replaced.
func decodeRevokes(body []byte) []pendingRevoke {
	var list revokeList
	if sonic.Unmarshal(body, &list) != nil || list.Version != revokeVersion {
		return nil
	}

	return list.Entries
}

// saveRevokes stores entries (none: deletes the list), with the list's keychain marker
// (saveMarked, deleteMarked).
func (s *Service) saveRevokes(profile Profile, entries []pendingRevoke, allowFile bool) error {
	if len(entries) == 0 {
		return s.deleteMarked(s.sessionCredentials(), profile.RevokeName())
	}

	body, err := sonic.ConfigStd.Marshal(revokeList{Version: revokeVersion, Entries: entries})
	if err != nil {
		return err
	}

	_, err = s.saveMarked(s.sessionCredentials(), profile.RevokeName(), body, allowFile)

	return err
}

// saveMarked stores the secret name. No keychain write happens without the
// marker that the keychain may hold the secret already being durable: when
// the marker is missing, hep writes and syncs it first if the keychain
// answers, and otherwise stores the secret in the private file only (so a
// keychain that recovers in between never gets it unmarked); a marker found
// in place is synced once per process before the first keychain write, since
// an earlier sync of it may have failed. A marker that cannot be made durable
// leaves the private file, when file storage is allowed (a file-backed
// sign-in always is), so a rotated refresh token is never lost.
func (s *Service) saveMarked(c credentialScope, name string, secret []byte, allowFile bool) (
	credentials.Location, error,
) {
	path := c.marker(name)

	var err error

	switch {
	case credentialPathMayExist(path):
		err = s.syncMarker(path)
	case !c.store.KeyringAvailable():
		return c.store.SaveFile(name, secret, allowFile)
	default:
		err = s.markKeyring(path)
	}

	if err != nil {
		if !allowFile {
			return "", err
		}

		return c.store.SaveFile(name, secret, allowFile)
	}

	return c.store.Save(name, secret, allowFile)
}

// deleteMarked deletes the secret name, and its marker once the OS credential
// store answered that it holds no such secret.
func (s *Service) deleteMarked(c credentialScope, name string) error {
	err := c.store.Delete(name)
	if errors.Is(err, credentials.ErrNotFound) {
		err = nil
	}

	if err == nil && c.store.AbsentFromKeyring(name) {
		err = s.unmarkKeyring(c, name)
	}

	return err
}

// keepForRevoke records previous, a sign-in about to be replaced, among those to revoke.
func (s *Service) keepForRevoke(profile Profile, previous *Session, allowFile bool) error {
	entries, inFile, err := s.loadRevokes(profile)
	if err != nil {
		return err
	}

	if slices.ContainsFunc(entries, func(e pendingRevoke) bool { return e.Token == previous.RefreshToken }) {
		return nil
	}

	return s.saveRevokes(profile, append(entries, pendingRevoke{
		Token: previous.RefreshToken, Issuer: previous.Issuer, SignIn: previous.ID,
	}), allowFile || inFile)
}

// revokePending revokes the recorded replaced sign-ins of this issuer within budget, all of
// them sharing it, and keeps the ones the issuer did not confirm, budget left untried,
// another issuer's, and the active sign-in active (its replacement was never stored).
func (s *Service) revokePending(
	ctx context.Context,
	profile Profile,
	active string,
	budget time.Duration,
	allowFile bool,
) error {
	entries, inFile, err := s.loadRevokes(profile)
	if err != nil || len(entries) == 0 {
		return err
	}

	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), budget)
	defer cancel()

	var (
		left []pendingRevoke
		errs []error
	)

	for _, entry := range entries {
		if entry.Issuer != profile.Issuer || entry.SignIn == active || ctx.Err() != nil {
			left = append(left, entry)

			continue
		}

		if err = s.revoke(ctx, profile, profile.deviceClient(), entry.Token); err != nil {
			left, errs = append(left, entry), append(errs, err)
		}
	}

	if err = ctx.Err(); err != nil {
		errs = append(errs, err)
	}

	if len(left) < len(entries) {
		errs = append(errs, s.saveRevokes(profile, left, allowFile || inFile))
	}

	return errors.Join(errs...)
}

// credentialScope keeps a credential's keyring markers beside its private
// files and under the same lock. Only sign-ins have legacy markers.
type credentialScope struct {
	store     credentials.Store
	dir       string
	legacyDir string
}

func (s *Service) keyCredentials() credentialScope {
	return credentialScope{store: s.Store, dir: s.Dir}
}

func (s *Service) sessionCredentials() credentialScope {
	return credentialScope{store: s.SessionStore, dir: s.SessionDir, legacyDir: s.Dir}
}

func (c credentialScope) marker(name string) string {
	return filepath.Join(c.dir, "credentials", name+".keyring")
}

func (c credentialScope) legacyMarker(name string) string {
	if c.legacyDir == "" || c.legacyDir == c.dir {
		return ""
	}

	return filepath.Join(c.legacyDir, "credentials", name+".keyring")
}

// markKeyring records, durably, that the secret name may be in the OS
// credential store.
func (s *Service) markKeyring(path string) error {
	err := credentials.WritePrivateFile(path, nil)
	if errors.Is(err, credentials.ErrNotDurable) {
		// In place, but not yet durable: it does not count until synced.
		return s.syncMarker(path)
	}

	if err == nil {
		s.syncedMarkers().Store(path, struct{}{})
	}

	return err
}

// syncMarker makes the marker of name durable, once per process: a marker in
// place is not trusted until its directory synced.
func (s *Service) syncMarker(path string) error {
	synced := s.syncedMarkers()
	if _, ok := synced.Load(path); ok {
		return nil
	}

	if err := credentials.SyncDir(filepath.Dir(path)); err != nil {
		return fmt.Errorf("make the OS credential store marker durable: %w", err)
	}

	synced.Store(path, struct{}{})

	return nil
}

// syncedMarkers are the markers this process made durable.
func (s *Service) syncedMarkers() *xsync.Map[string, struct{}] {
	if synced := s.markers.Load(); synced != nil {
		return synced
	}

	s.markers.CompareAndSwap(nil, xsync.NewMap[string, struct{}]())

	return s.markers.Load()
}

// unmarkKeyring forgets the marker once the OS credential store answered that it holds no
// secret name.
func (s *Service) unmarkKeyring(c credentialScope, name string) error {
	path := c.marker(name)
	s.syncedMarkers().Delete(path)

	for _, path := range [...]string{path, c.legacyMarker(name)} {
		if path == "" {
			continue
		}

		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}

	return nil
}

// marked reports whether the secret name may be in the OS credential store.
func (c credentialScope) marked(name string) bool {
	return c.dir == "" || credentialPathMayExist(c.marker(name)) ||
		credentialPathMayExist(c.legacyMarker(name))
}

func credentialPathMayExist(path string) bool {
	if path == "" {
		return false
	}

	_, err := os.Lstat(path)

	return !errors.Is(err, os.ErrNotExist)
}
