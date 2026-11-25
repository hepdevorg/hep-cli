package gateway

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/bytedance/sonic"

	"github.com/hepdevorg/hep-cli/internal/credentials"
)

// Sign-ins a new `hep login` replaced are revoked at the issuer (accounts ADR 0014). One
// the issuer does not confirm revoking is kept in a secret of its own, apart from the
// active sign-in (so ending that one never drops them), and revoked again under the
// session lock: at the next mint, sign-in or logout.

// mintRevokeBudget is all the time a mint spends revoking replaced sign-ins, well inside
// what a harness waits for its helper; what is left is kept for later.
const mintRevokeBudget = 3 * time.Second

// revokeList is the stored list of replaced sign-ins' refresh tokens.
type revokeList struct {
	Tokens  []string `json:"tokens"`
	Version int      `json:"version"`
}

// RevokeName is the credential store name of the environment's replaced sign-ins the issuer
// has not confirmed revoking.
func (p Profile) RevokeName() string { return p.SessionName() + "-revoke" }

// loadRevokes reads the replaced sign-ins still to revoke; inFile reports whether they are
// in hep's private file (where they are saved again).
func (s *Service) loadRevokes(profile Profile) (tokens []string, inFile bool, _ error) {
	body, location, err := s.Store.Load(profile.RevokeName())
	if errors.Is(err, credentials.ErrNotFound) {
		return nil, false, nil
	}

	// No OS credential store, and hep never used one here (no marker): no list can be in it.
	if errors.Is(err, credentials.ErrUnavailable) && !s.Store.KeyringAvailable() && !s.keyringMarked(profile) {
		return nil, true, nil
	}

	if err != nil {
		return nil, false, err
	}

	return decodeRevokes(body), location == credentials.InFile, nil
}

// decodeRevokes reads a stored list; an unreadable one holds nothing hep could revoke, and
// is replaced.
func decodeRevokes(body []byte) []string {
	var list revokeList
	if sonic.Unmarshal(body, &list) != nil || list.Version != sessionVersion {
		return nil
	}

	return list.Tokens
}

func (s *Service) saveRevokes(profile Profile, tokens []string, allowFile bool) error {
	if len(tokens) == 0 {
		if err := s.Store.Delete(profile.RevokeName()); err != nil && !errors.Is(err, credentials.ErrNotFound) {
			return err
		}

		return nil
	}

	body, err := sonic.ConfigStd.Marshal(revokeList{Version: sessionVersion, Tokens: tokens})
	if err != nil {
		return err
	}

	_, err = s.Store.Save(profile.RevokeName(), body, allowFile)

	return err
}

// keepForRevoke records token among the sign-ins to revoke.
func (s *Service) keepForRevoke(profile Profile, token string, allowFile bool) error {
	tokens, inFile, err := s.loadRevokes(profile)
	if err != nil {
		return err
	}

	return s.saveRevokes(profile, append(tokens, token), allowFile || inFile)
}

// revokePending revokes the recorded replaced sign-ins within budget, all of them sharing
// it, and keeps the ones the issuer did not confirm or budget left untried.
func (s *Service) revokePending(ctx context.Context, profile Profile, budget time.Duration, allowFile bool) error {
	tokens, inFile, err := s.loadRevokes(profile)
	if err != nil || len(tokens) == 0 {
		return err
	}

	allowFile = allowFile || inFile

	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), budget)
	defer cancel()

	var (
		left []string
		errs []error
	)

	for i, token := range tokens {
		if err = ctx.Err(); err != nil {
			left, errs = append(left, tokens[i:]...), append(errs, err)

			break
		}

		if err = s.revoke(ctx, profile, HepClient, token); err != nil {
			left, errs = append(left, token), append(errs, err)
		}
	}

	if len(left) < len(tokens) {
		errs = append(errs, s.saveRevokes(profile, left, allowFile))
	}

	return errors.Join(errs...)
}

// keyringMarker is a non-secret file hep writes whenever it stores the environment's
// sign-in in the OS credential store: then a credential store that does not answer may be
// locked, not absent, and may hold a sign-in a new one must not shadow unrevoked.
func (s *Service) keyringMarker(profile Profile) string {
	return filepath.Join(s.Dir, "credentials", profile.SessionName()+".keyring")
}

// markKeyring records that the sign-in is in the OS credential store.
func (s *Service) markKeyring(profile Profile) error {
	return credentials.WritePrivateFile(s.keyringMarker(profile), nil)
}

// unmarkKeyring forgets the marker once the OS credential store answered that it holds no
// sign-in.
func (s *Service) unmarkKeyring(profile Profile) error {
	if err := os.Remove(s.keyringMarker(profile)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}

	return nil
}

// keyringMarked reports whether a sign-in may be in the OS credential store.
func (s *Service) keyringMarked(profile Profile) bool {
	_, err := os.Lstat(s.keyringMarker(profile))

	return !errors.Is(err, os.ErrNotExist)
}
