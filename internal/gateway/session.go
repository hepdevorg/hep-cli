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

	signedIn, err := s.keep(profile, session, allowFile)
	if err != nil {
		// A sign-in hep could not keep must not linger at the issuer.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), tokenTimeout)
		defer cancel()

		return nil, errors.Join(err, s.revoke(ctx, profile, HepClient, session.RefreshToken))
	}

	return signedIn, nil
}

// keep stores a new session under the session lock.
func (s *Service) keep(profile Profile, session *Session, allowFile bool) (*SignedIn, error) {
	unlock, err := s.lockSession(profile)
	if err != nil {
		return nil, err
	}
	defer unlock()

	// An unreadable earlier session is simply replaced.
	previous, _, loadErr := s.LoadSession(profile)
	if loadErr != nil || (previous != nil && previous.RefreshToken == session.RefreshToken) {
		previous = nil
	}

	location, err := s.saveSession(profile, session, allowFile)
	if err != nil {
		return nil, err
	}

	return &SignedIn{Session: session, Replaced: previous, Location: location}, nil
}

// tokenTimeout bounds one exchange with the issuer on the token path (a
// refresh and storing its result, or a revocation), well inside what a
// harness waits for its helper (Codex auth.timeout_ms, helperTimeout).
const tokenTimeout = 10 * time.Second

// SignOutSession revokes session at the issuer (RFC 7009).
func (s *Service) SignOutSession(ctx context.Context, profile Profile, session *Session) error {
	if session.Issuer != profile.Issuer {
		return errOtherIssuer(profile)
	}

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

	// A sign-in of another issuer is of no use here, fresh or not, and its
	// refresh token goes to no issuer but its own.
	if session.Issuer != profile.Issuer {
		return nil, errOtherIssuer(profile)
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

	if session.Issuer != profile.Issuer {
		return nil, errOtherIssuer(profile)
	}

	if session.fresh(s.Now()) {
		return session, nil
	}

	// Nothing is rotated yet: an interrupted command stops here.
	if err = ctx.Err(); err != nil {
		return nil, err
	}

	// The issuer may rotate the token: an interrupt waits for it to be
	// stored (bounded by the signal handling's own limit).
	release := exit.Hold()
	defer release()

	err = s.refreshAndKeep(ctx, profile, session, location == credentials.InFile)
	if errors.Is(err, errSignedOutMarker) {
		// The issuer ended the sign-in: it is of no use any more.
		return nil, errors.Join(err, s.Store.Delete(profile.SessionName()))
	}

	if err != nil {
		return nil, err
	}

	// Near the session's absolute end the issuer issues shorter tokens; one
	// a helper would keep past its expiry is of no use.
	if !session.fresh(s.Now()) {
		return nil, exit.New(exit.Auth, "the hepos Gateway sign-in for --env "+profile.Name+" ends at "+
			session.AccessExpiresAt.Format(time.RFC3339)+"; run `hep gateway login --env "+profile.Name+"`")
	}

	return session, nil
}

// refreshAndKeep refreshes session and stores the rotated refresh token,
// neither of which the caller's cancellation may cut in half: once the
// issuer rotated the token, only the stored successor keeps the sign-in.
// When the answer may have been lost, or storing it failed, it tries once
// more at once with the same token; within the issuer's 30-second reuse
// grace that returns the same successor.
func (s *Service) refreshAndKeep(ctx context.Context, profile Profile, session *Session, allowFile bool) error {
	ctx = context.WithoutCancel(ctx)

	var err error

	for attempt := range 2 {
		var retry bool

		if retry, err = s.refreshOnce(ctx, profile, session, allowFile); err == nil || !retry || attempt == 1 {
			return err
		}
	}

	return err
}

// refreshOnce is one refresh and save; retry reports whether the issuer
// may have rotated the token without hep storing the successor.
func (s *Service) refreshOnce(
	ctx context.Context,
	profile Profile,
	session *Session,
	allowFile bool,
) (retry bool, _ error) {
	ctx, cancel := context.WithTimeout(ctx, tokenTimeout)
	defer cancel()

	tokens, err := s.refresh(ctx, profile, session.ClientID, session.RefreshToken)
	if err != nil {
		return errors.Is(err, errNoAnswer), err
	}

	next := *session
	next.setTokens(tokens, s.Now())

	if _, err = s.saveSession(profile, &next, allowFile); err != nil {
		return true, err
	}

	*session = next

	return false, nil
}

// SignOut revokes hep's session at the issuer and deletes it; signedIn is
// false when there was none. When the issuer cannot be reached the session
// stays, so a later logout can still revoke it.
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

	// A session of another issuer is only deleted: its refresh token goes
	// to no issuer but its own.
	if session != nil && session.Issuer == profile.Issuer {
		revokeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), tokenTimeout)
		defer cancel()

		if err = s.revoke(revokeCtx, profile, session.ClientID, session.RefreshToken); err != nil {
			return true, errors.Join(ErrRevokeFailed, err)
		}
	}

	if err = s.Store.Delete(profile.SessionName()); err != nil {
		return session != nil, err
	}

	return session != nil, nil
}

// ErrRevokeFailed is a sign-out the issuer did not confirm; the sign-in is
// kept so it can be revoked later.
var ErrRevokeFailed = errors.New("the issuer did not confirm the sign-out")

func errOtherIssuer(profile Profile) error {
	return exit.New(exit.Auth, "the stored hepos Gateway sign-in for --env "+profile.Name+
		" is from another issuer; sign in again: `hep gateway login --env "+profile.Name+"`")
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
