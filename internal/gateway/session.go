package gateway

import (
	"context"
	"errors"
	"time"

	"github.com/bytedance/sonic"

	"github.com/hepdevorg/hep-cli/internal/credentials"
	"github.com/hepdevorg/hep-cli/internal/exit"
)

// sessionVersion is the stored session's schema version.
const sessionVersion = 1

// helperCache is how long Claude Code (CLAUDE_CODE_API_KEY_HELPER_TTL_MS)
// and Codex (auth.refresh_interval_ms) keep what `hep gateway token` prints
// before asking again; hep configures both.
const helperCache = 10 * time.Minute

// refreshMargin is how long an access token must still be valid for hep to
// hand it out again rather than refresh it first: the helpers' cache time
// plus a minute, so a cached token never expires while a harness holds it.
const refreshMargin = helperCache + time.Minute

// Session is hep's own hepos sign-in (client hep-gateway) for one
// environment: what `hep gateway token` hands Claude Code and Codex's
// auth.command in login mode. It is a secret and lives in the credential
// store only.
type Session struct {
	AccessExpiresAt time.Time `json:"access_expires_at"`
	SignedInAt      time.Time `json:"signed_in_at"`
	RefreshedAt     time.Time `json:"refreshed_at"`
	Issuer          string    `json:"issuer"`
	ClientID        string    `json:"client_id"`
	RefreshToken    string    `json:"refresh_token"`
	AccessToken     string    `json:"access_token"`
	// Subject, Email, Workspace and SessionID are display claims.
	Subject   string `json:"subject"`
	Email     string `json:"email,omitempty"`
	Workspace string `json:"workspace,omitempty"`
	SessionID string `json:"session_id,omitempty"`
	Version   int    `json:"version"`
}

// Who names the signed-in person: the email, else the subject.
func (s *Session) Who() string {
	if s.Email != "" {
		return s.Email
	}

	return s.Subject
}

// SessionName is the credential store name of hep's session for the
// environment.
func (p Profile) SessionName() string { return "gateway-" + p.Name + "-session" }

// setTokens records tokens the issuer just issued at now; a refresh answer
// without a new refresh token keeps the current one.
func (s *Session) setTokens(tokens tokenResponse, now time.Time) {
	s.AccessToken = tokens.AccessToken
	s.AccessExpiresAt = now.Add(time.Duration(tokens.ExpiresIn) * time.Second).UTC()
	s.RefreshedAt = now.UTC()

	if tokens.RefreshToken != "" {
		s.RefreshToken = tokens.RefreshToken
	}

	claims := decodeClaims(tokens.AccessToken)
	if claims.Expires > 0 {
		if exp := time.Unix(claims.Expires, 0).UTC(); exp.Before(s.AccessExpiresAt) {
			s.AccessExpiresAt = exp
		}
	}

	identity := decodeClaims(tokens.IDToken)
	for _, c := range []Claims{claims, identity} {
		s.Subject = first(s.Subject, c.Subject)
		s.Email = first(s.Email, c.Email)
		s.Workspace = first(c.Workspace, s.Workspace)
		s.SessionID = first(c.SessionID, s.SessionID)
	}
}

func first(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}

	return ""
}

// fresh reports whether the access token stays valid for refreshMargin.
func (s *Session) fresh(now time.Time) bool {
	return s.AccessToken != "" && s.AccessExpiresAt.Sub(now) > refreshMargin
}

// LoadSession reads hep's session for profile; nil when there is none.
func (s *Service) LoadSession(profile Profile) (*Session, credentials.Location, error) {
	body, location, err := s.Store.Load(profile.SessionName())
	if errors.Is(err, credentials.ErrNotFound) {
		return nil, "", nil
	}

	if err != nil {
		return nil, "", err
	}

	var session Session
	if err = sonic.Unmarshal(body, &session); err != nil || session.RefreshToken == "" ||
		session.Version != sessionVersion {
		return nil, "", exit.New(exit.Auth, "the stored hepos Gateway sign-in for --env "+profile.Name+
			" is unreadable; run `hep gateway login --env "+profile.Name+"`")
	}

	return &session, location, nil
}

func (s *Service) saveSession(profile Profile, session *Session, allowFile bool) (credentials.Location, error) {
	body, err := sonic.ConfigStd.Marshal(session)
	if err != nil {
		return "", err
	}

	return s.Store.Save(profile.SessionName(), body, allowFile)
}

// SignedIn is a finished sign-in: the stored session, where it is stored,
// and the earlier session it replaced (nil when none), which the caller
// signs out with SignOutSession.
type SignedIn struct {
	Session  *Session
	Replaced *Session
	Location credentials.Location
}

// SignIn runs the device grant as hep-gateway and stores the new session.
// show tells the person the code.
func (s *Service) SignIn(
	ctx context.Context,
	profile Profile,
	allowFile bool,
	show func(DeviceCode),
) (*SignedIn, error) {
	// Refuse before the person approves anything that could not be stored.
	if !allowFile && !s.Store.KeyringAvailable() {
		return nil, credentials.ErrNoSecureStorage
	}

	// No lock while the person approves: only storing the result needs it.
	tokens, err := s.deviceSignIn(ctx, profile, HepClient, show)
	if err != nil {
		return nil, err
	}

	now := s.Now()
	session := &Session{
		Version: sessionVersion, Issuer: profile.Issuer, ClientID: HepClient, SignedInAt: now.UTC(),
	}
	session.setTokens(tokens, now)

	unlock, err := s.lockSession(profile)
	if err != nil {
		return nil, err
	}

	// An unreadable earlier session is simply replaced.
	previous, _, loadErr := s.LoadSession(profile)
	if loadErr != nil || (previous != nil && previous.RefreshToken == session.RefreshToken) {
		previous = nil
	}

	location, err := s.saveSession(profile, session, allowFile)

	unlock()

	if err != nil {
		// A sign-in hep could not keep must not linger at the issuer.
		return nil, errors.Join(err, s.revoke(ctx, profile, HepClient, session.RefreshToken))
	}

	return &SignedIn{Session: session, Replaced: previous, Location: location}, nil
}

// SignOutSession revokes session at the issuer (RFC 7009).
func (s *Service) SignOutSession(ctx context.Context, profile Profile, session *Session) error {
	return s.revoke(ctx, profile, session.ClientID, session.RefreshToken)
}

// AccessToken returns a hepg-data access token from hep's session that stays
// valid for at least refreshMargin, refreshing it under the session lock
// and storing the rotated refresh token before returning it.
func (s *Service) AccessToken(ctx context.Context, profile Profile) (*Session, error) {
	session, _, err := s.LoadSession(profile)
	if err != nil {
		return nil, err
	}

	if session == nil {
		return nil, errNotSignedIn(profile)
	}

	if session.fresh(s.Now()) {
		return session, nil
	}

	unlock, err := s.lockSession(profile)
	if err != nil {
		return nil, err
	}
	defer unlock()

	// Another hep may have refreshed while this one waited for the lock.
	session, location, err := s.LoadSession(profile)
	if err != nil {
		return nil, err
	}

	if session == nil {
		return nil, errNotSignedIn(profile)
	}

	if session.fresh(s.Now()) {
		return session, nil
	}

	tokens, err := s.refresh(ctx, profile, session.ClientID, session.RefreshToken)
	if err != nil {
		return nil, err
	}

	session.setTokens(tokens, s.Now())

	// The issuer already rotated the refresh token: the new one must be
	// stored before any token is used, or the sign-in is lost.
	if _, err = s.saveSession(profile, session, location == credentials.InFile); err != nil {
		return nil, err
	}

	return session, nil
}

// SignOut revokes hep's session at the issuer and deletes it; signedIn is
// false when there was none.
func (s *Service) SignOut(ctx context.Context, profile Profile) (signedIn bool, err error) {
	unlock, err := s.lockSession(profile)
	if err != nil {
		return false, err
	}
	defer unlock()

	session, _, err := s.LoadSession(profile)
	if err != nil && exit.CodeOf(err) != exit.Auth {
		return false, err
	}

	if session != nil {
		if err = s.revoke(ctx, profile, session.ClientID, session.RefreshToken); err != nil {
			return true, err
		}
	}

	if err = s.Store.Delete(profile.SessionName()); err != nil {
		return session != nil, err
	}

	return session != nil, nil
}

func errNotSignedIn(profile Profile) error {
	return exit.New(exit.Auth, "not signed in to hepos Gateway for --env "+profile.Name+
		"; run `hep gateway login --env "+profile.Name+"`")
}

// lockSession serializes the commands that change the environment's stored
// session (login, token refreshes, logout), apart from the install lock, so
// a harness's key helper never waits for an install's confirmation prompt.
func (s *Service) lockSession(profile Profile) (func(), error) {
	file, err := lockNamed(s.Dir, "session-"+profile.Name+".lock")
	if err != nil {
		return nil, err
	}

	return func() { unlock(file) }, nil
}

// sleep waits d or until ctx ends.
func sleep(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
