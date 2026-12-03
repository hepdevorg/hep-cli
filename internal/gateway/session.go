package gateway

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/bytedance/sonic"

	"github.com/hepdevorg/hep-cli/internal/credentials"
	"github.com/hepdevorg/hep-cli/internal/exit"
)

// sessionVersion is the stored sign-in's schema version, and that of each
// cached access token.
const sessionVersion = 1

// helperCache is how long Claude Code (CLAUDE_CODE_API_KEY_HELPER_TTL_MS)
// and Codex (auth.refresh_interval_ms) keep what `hep gateway token` prints
// before asking again; hep configures both.
const helperCache = 10 * time.Minute

// refreshMargin is how long an access token must still be valid for hep to
// hand it out again rather than mint a new one first: the helpers' cache
// time plus a minute, so a cached token never expires while a harness holds
// it.
const refreshMargin = helperCache + time.Minute

// Session is hep's sign-in (client hep, `hep login`; accounts ADR 0014) for
// one environment: one device session whose rotating refresh token mints an
// access token for each product the approval granted, one audience at a
// time. It is a secret and lives in the credential store only
// (SessionName). Each audience's last access token is cached as a secret of
// its own (TokenName), so no one secret outgrows the OS credential store.
type Session struct {
	SignedInAt  time.Time `json:"signed_in_at"`
	RefreshedAt time.Time `json:"refreshed_at"`
	// Granted records, by audience ID, whether the issuer minted for the
	// audience (true) or answered invalid_target (false); an audience hep
	// has not asked for yet is absent.
	Granted map[string]bool `json:"granted,omitempty"`
	// ID names this sign-in: only tokens cached under it are handed out.
	ID           string `json:"id"`
	Issuer       string `json:"issuer"`
	ClientID     string `json:"client_id"`
	RefreshToken string `json:"refresh_token"`
	// Subject, Email, Workspace and SessionID are display claims.
	Subject    string             `json:"subject"`
	Email      string             `json:"email,omitempty"`
	Workspace  string             `json:"workspace,omitempty"`
	SessionID  string             `json:"session_id,omitempty"`
	Version    int                `json:"version"`
	ChatDevice *ChatDeviceBinding `json:"chat_device,omitempty"`
}

// AccessToken is an access token of hep's sign-in for one audience.
type AccessToken struct {
	ExpiresAt time.Time `json:"expires_at"`
	// SignIn is the Session.ID of the sign-in that minted it.
	SignIn  string `json:"sign_in"`
	Token   string `json:"token"`
	Version int    `json:"version"`
}

// fresh reports whether the token stays valid for refreshMargin.
func (t *AccessToken) fresh(now time.Time) bool {
	return t.Token != "" && t.ExpiresAt.Sub(now) > refreshMargin
}

// Who names the signed-in person: the email, else the subject.
func (s *Session) Who() string {
	if s.Email != "" {
		return s.Email
	}

	return s.Subject
}

// SessionName is the credential store name of hep's sign-in for this
// environment and, for a dedicated sign-in, its product.
func (p Profile) SessionName() string {
	if p.product != nil {
		return "session-" + p.product.audiences[0].ID + "-" + p.Name
	}

	return "session-" + p.Name
}

// TokenName is the credential store name of the sign-in's cached access
// token for audience.
func (p Profile) TokenName(audience Audience) string { return p.SessionName() + "-" + audience.ID }

// setTokens records tokens the issuer just minted at now for audience and
// returns the access token; an answer without a new refresh token keeps the
// current one.
func (s *Session) setTokens(tokens tokenResponse, audience Audience, now time.Time) AccessToken {
	access := AccessToken{
		Version: sessionVersion, SignIn: s.ID, Token: tokens.AccessToken,
		ExpiresAt: now.Add(time.Duration(tokens.ExpiresIn) * time.Second).UTC(),
	}
	s.RefreshedAt = now.UTC()

	if tokens.RefreshToken != "" {
		s.RefreshToken = tokens.RefreshToken
	}

	if s.Granted == nil {
		s.Granted = map[string]bool{}
	}

	s.Granted[audience.ID] = true

	claims := decodeClaims(tokens.AccessToken)
	if claims.Expires > 0 {
		if exp := time.Unix(claims.Expires, 0).UTC(); exp.Before(access.ExpiresAt) {
			access.ExpiresAt = exp
		}
	}

	identity := decodeClaims(tokens.IDToken)
	for _, c := range []Claims{claims, identity} {
		s.Subject = first(s.Subject, c.Subject)
		s.Email = first(s.Email, c.Email)
		s.Workspace = first(c.Workspace, s.Workspace)
		s.SessionID = first(c.SessionID, s.SessionID)
	}

	return access
}

func first(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}

	return ""
}

// LoadSession reads hep's sign-in for profile; nil when there is none.
func (s *Service) LoadSession(profile Profile) (*Session, credentials.Location, error) {
	body, location, err := s.Store.Load(profile.SessionName())
	if errors.Is(err, credentials.ErrNotFound) {
		return nil, "", nil
	}

	if err != nil {
		return nil, "", err
	}

	var session Session
	if err = sonic.Unmarshal(body, &session); err != nil || session.RefreshToken == "" || session.ID == "" ||
		session.Version != sessionVersion {
		if profile.product != nil {
			return nil, "", exit.New(
				exit.Auth,
				"the stored "+profile.product.name+" sign-in is unreadable; run `"+profile.loginCommand()+"`",
			)
		}

		return nil, "", exit.New(exit.Auth, "hep's stored hepos sign-in for --env "+profile.Name+
			" is unreadable; run `hep login --env "+profile.Name+"`")
	}

	if profile.product != nil && session.ClientID != profile.deviceClient() {
		return nil, "", exit.New(exit.Auth,
			"the stored "+profile.product.name+" sign-in has the wrong client; run `"+profile.loginCommand()+"`")
	}

	if profile.product == &chatSeatDevice && (location != credentials.InKeyring || session.ChatDevice == nil) {
		return nil, "", exit.New(
			exit.Blocked,
			"the Chat device enrollment is not usable in the OS credential store; revoke it in Chat and Accounts",
		)
	}

	return &session, location, nil
}

// saveSession stores session, with its keychain marker (saveMarked) saying a
// sign-in may be in the OS credential store when that store does not answer.
func (s *Service) saveSession(profile Profile, session *Session, allowFile bool) (credentials.Location, error) {
	body, err := sonic.ConfigStd.Marshal(session)
	if err != nil {
		return "", err
	}

	return s.saveMarked(profile.SessionName(), body, allowFile)
}

// cachedToken is session's cached access token for audience when it stays
// valid for the caller's use and is not rejected (one a product just refused);
// nil otherwise, or when it cannot be read.
func (s *Service) cachedToken(profile Profile, session *Session, audience Audience, rejected string) *AccessToken {
	token := s.storedToken(profile, session, audience)
	if token == nil || token.Token == rejected || !profile.tokenFresh(token, s.Now()) {
		return nil
	}

	return token
}

func (p Profile) tokenFresh(token *AccessToken, now time.Time) bool {
	if p.product != nil {
		// The CLI uses the token immediately rather than handing it to a caching harness.
		return token.Token != "" && token.ExpiresAt.Sub(now) > cachedUse
	}

	return token.fresh(now)
}

// storedToken is session's cached access token for audience, whatever its
// lifetime; nil when there is none of session's or it cannot be read.
func (s *Service) storedToken(profile Profile, session *Session, audience Audience) *AccessToken {
	body, location, err := s.Store.Load(profile.TokenName(audience))
	if err != nil || profile.product == &chatSeatDevice && location != credentials.InKeyring {
		return nil
	}

	var token AccessToken
	if sonic.Unmarshal(body, &token) != nil || token.Version != sessionVersion || token.SignIn != session.ID {
		return nil
	}

	return &token
}

// cachedUse is how long a cached token must still be valid for Cached to
// hand it out: a read-only command's few requests.
const cachedUse = time.Minute

// Cached is the cached access token for the audience id of hep's stored
// sign-in when it stays valid for a read-only command's requests, read
// only: no lock, no refresh, nothing stored or deleted. It is nil when
// there is none; a sign-in hep does not hold, or that does not grant the
// audience, is an error, and so is one other than signIn when that is set
// (ErrSignInChanged), as for Mint.
func (s *Service) Cached(profile Profile, id, signIn string) (*Minted, error) {
	audience, ok := profile.Audience(id)
	if !ok {
		return nil, errors.New("hep's sign-in serves no product " + id)
	}

	session, _, err := s.usableSession(profile, audience, signIn)
	if err != nil {
		return nil, err
	}

	token := s.storedToken(profile, session, audience)
	if token == nil || token.ExpiresAt.Sub(s.Now()) < cachedUse {
		return nil, nil
	}

	return &Minted{Session: session, Audience: audience, Access: *token}, nil
}

// cacheToken keeps token for audience. A token hep could not cache is only
// minted again next time, so a failure is a warning.
func (s *Service) cacheToken(profile Profile, audience Audience, token *AccessToken, allowFile bool) {
	body, err := sonic.ConfigStd.Marshal(token)
	if err == nil {
		_, err = s.Store.Save(profile.TokenName(audience), body, allowFile)
	}

	if err != nil && s.Warn != nil {
		s.Warn("could not cache the " + audience.Name + " access token: " + err.Error())
	}
}

// forgetTokens deletes the cached access tokens of every audience but keep
// (empty: all). They are bound to their sign-in's ID, which no later
// sign-in shares, so one left behind (in an unreachable keyring) is never
// handed out: deleting them is tidying, and its errors are ignored.
func (s *Service) forgetTokens(profile Profile, keep string) {
	for _, audience := range profile.sessionAudiences() {
		if audience.ID != keep {
			//nolint:errcheck,gosec // Best effort: a leftover token is bound to an ended sign-in.
			s.Store.Delete(profile.TokenName(audience))
		}
	}
}

// newSignInID names a new sign-in.
func newSignInID() (string, error) {
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		return "", err
	}

	return hex.EncodeToString(id[:]), nil
}

// SignedIn is a finished `hep login`: the stored sign-in and where it is
// stored. Replaced is whether it replaced an earlier sign-in, and
// RevokeErr why that one could not be signed out at the issuer.
type SignedIn struct {
	Session   *Session
	RevokeErr error
	Location  credentials.Location
	Replaced  bool
}

// SignIn runs the device grant as hep and stores the new sign-in, which
// replaces (and signs out) any earlier one. show tells the person the code.
func (s *Service) SignIn(
	ctx context.Context,
	profile Profile,
	allowFile bool,
	show func(DeviceCode),
) (*SignedIn, error) {
	return s.signIn(ctx, profile, allowFile, show, nil, nil)
}

// SignInVerified checks the freshly redeemed access token before replacing a
// stored sign-in. A rejected sign-in is revoked or kept only for revocation.
func (s *Service) SignInVerified(
	ctx context.Context, profile Profile, show func(DeviceCode), verify func(context.Context, string) error,
) (*SignedIn, error) {
	return s.signIn(ctx, profile, false, show, func(ctx context.Context, _ *Session, token string) error {
		return verify(ctx, token)
	}, nil)
}

func (s *Service) signIn(
	ctx context.Context,
	profile Profile,
	allowFile bool,
	show func(DeviceCode),
	verify func(context.Context, *Session, string) error,
	rollback func(context.Context, *Session, string) error,
) (*SignedIn, error) {
	// Refuse before the person approves anything that could not be stored,
	// or that would replace a sign-in hep cannot read to sign it out.
	if !allowFile && !s.Store.KeyringAvailable() {
		return nil, credentials.ErrNoSecureStorage
	}

	// A replaced or rejected sign-in may need to join the list of pending
	// revocations, so that list must be readable too.
	previous, err := s.previousSignIn(profile, allowFile)
	if err != nil {
		return nil, err
	}

	if profile.product == &chatSeatDevice && previous != nil {
		return nil, errChatDeviceAlreadyJoined
	}

	if verify != nil || (previous != nil && previous.Issuer == profile.Issuer) {
		if _, _, err = s.loadRevokes(profile); err != nil {
			return nil, err
		}
	}

	id, err := newSignInID()
	if err != nil {
		return nil, err
	}

	// Approval and the wait between polls are outside the lock. A verified
	// redemption takes it before the issuer can mint a revocable grant.
	redeemed, err := s.deviceSignIn(ctx, profile, show, verify != nil)
	if err != nil {
		return nil, err
	}

	if redeemed.finish != nil {
		defer redeemed.finish()
	}

	now := s.Now()
	session := &Session{
		Version:    sessionVersion,
		ID:         id,
		Issuer:     profile.Issuer,
		ClientID:   profile.deviceClient(),
		SignedInAt: now.UTC(),
		Granted:    make(map[string]bool, audienceCount),
	}

	for _, refused := range redeemed.refused {
		session.Granted[refused] = false
	}

	access := session.setTokens(redeemed.tokens, redeemed.audience, now)
	if verify != nil {
		return s.verifyAndKeep(ctx, profile, session, redeemed.audience, &access, verify, rollback)
	}

	signedIn, err := s.keep(ctx, profile, session, redeemed.audience, &access, allowFile)
	if err != nil {
		// A sign-in hep could not keep must not linger at the issuer.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), tokenTimeout)
		defer cancel()

		return nil, errors.Join(err, s.revoke(ctx, profile, profile.deviceClient(), session.RefreshToken))
	}

	return signedIn, nil
}

// verifyAndKeep runs with the session lock held from before redemption and
// keeps the new handle recoverable before contacting Chat. The grant does
// not become the active sign-in until its workspace has been verified.
func (s *Service) verifyAndKeep(
	ctx context.Context,
	profile Profile,
	session *Session,
	redeemed Audience,
	access *AccessToken,
	verify func(context.Context, *Session, string) error,
	rollback func(context.Context, *Session, string) error,
) (*SignedIn, error) {
	if err := s.stageSignIn(profile, session); err != nil {
		return nil, errors.Join(
			exit.New(exit.Blocked, "hep could not stage the new Chat sign-in in the OS credential store"),
			s.revokeRejected(ctx, profile, session, false),
		)
	}

	err := ctx.Err()
	if err == nil {
		err = verify(ctx, session, access.Token)
		if err == nil {
			err = ctx.Err()
		}
	}

	reject := func(err error) error {
		if rollback != nil && session.ChatDevice != nil {
			if ctx.Err() == nil {
				cleanup, cancel := context.WithTimeout(ctx, tokenTimeout)
				err = errors.Join(err, rollback(cleanup, session, access.Token))

				cancel()
			} else {
				err = errors.Join(
					err,
					exit.New(exit.Failure, "Chat did not confirm revoking the new seat; check the device in Chat"),
				)
			}
		}

		return errors.Join(err, s.revokeRejected(ctx, profile, session, true))
	}

	if err != nil {
		return nil, reject(err)
	}

	signedIn, err := s.keepLocked(ctx, profile, session, redeemed, access, false, true)
	if err != nil {
		if interrupted := ctx.Err(); interrupted != nil {
			err = interrupted
		} else {
			err = exit.New(exit.CodeOf(err), "hep could not save the verified Chat sign-in")
		}

		return nil, reject(err)
	}

	return signedIn, nil
}

func (s *Service) stageSignIn(profile Profile, session *Session) error {
	entries, _, err := s.loadRevokes(profile)
	if err != nil {
		return err
	}

	return s.saveRevokes(profile, append(entries, pendingRevoke{
		Token: session.RefreshToken, Issuer: session.Issuer, SignIn: session.ID,
	}), false)
}

// removeStagedSignIn removes only this grant, after its revocation or after
// saving it as the active sign-in. If removal fails after promotion, pending
// revocation still skips the active sign-in by ID.
func (s *Service) removeStagedSignIn(profile Profile, id string) error {
	entries, _, err := s.loadRevokes(profile)
	if err != nil {
		return err
	}

	left := slices.DeleteFunc(entries, func(entry pendingRevoke) bool { return entry.SignIn == id })
	if len(left) == len(entries) {
		return nil
	}

	return s.saveRevokes(profile, left, false)
}

// RejectedSignIn reports the sanitized cleanup outcome for an unverified
// Chat grant, independently of the error that interrupted or refused login.
type RejectedSignIn struct {
	profile   Profile
	retained  bool
	confirmed bool
}

func (e *RejectedSignIn) Error() string {
	if e.profile.product == &chatSeatDevice {
		switch {
		case e.confirmed:
			return "hep revoked the unverified Chat device sign-in"
		case e.retained:
			return "Accounts did not confirm revoking the unverified Chat device sign-in; retry with `hep chat device disconnect --env " +
				e.profile.Name + "`"
		default:
			return "Accounts did not confirm revoking the unverified Chat device sign-in and hep could not keep it; revoke it in Accounts"
		}
	}

	switch {
	case e.confirmed:
		return "hep revoked the unverified Chat sign-in"
	case e.retained:
		return "the issuer did not confirm revoking the unverified Chat sign-in; hep kept it for another attempt: " +
			"`hep chat disconnect --env " + e.profile.Name + "`"
	default:
		return "the issuer did not confirm revoking the unverified Chat sign-in and hep could not keep it; " +
			"revoke the sign-in in Accounts"
	}
}

// revokeRejected runs with the lock held, without touching the prior sign-in.
func (s *Service) revokeRejected(ctx context.Context, profile Profile, rejected *Session, retained bool) error {
	outcome := &RejectedSignIn{profile: profile, retained: retained}
	if ctx.Err() != nil {
		// The handle is already staged, or the operator must revoke it in
		// Accounts. Do not spend the remaining interruption budget on I/O.
		return outcome
	}

	ctx, cancel := context.WithTimeout(ctx, tokenTimeout)
	defer cancel()

	confirmed := s.revoke(ctx, profile, rejected.ClientID, rejected.RefreshToken) == nil
	if confirmed && retained && ctx.Err() == nil {
		//nolint:errcheck,gosec // A later retry of an already revoked grant is safe.
		s.removeStagedSignIn(profile, rejected.ID)
	}

	outcome.confirmed = confirmed

	return outcome
}

// previousSignIn is the stored sign-in a new one replaces. An unreadable one
// is simply replaced. One in a credential store that does not answer would be
// orphaned, so hep refuses until it can read it, unless file storage is opted
// in and hep never stored the sign-in in the OS credential store (no marker):
// then that store is absent, not locked, and holds none.
func (s *Service) previousSignIn(profile Profile, allowFile bool) (*Session, error) {
	previous, _, err := s.LoadSession(profile)

	switch {
	case err == nil:
		return previous, nil
	case exit.CodeOf(err) == exit.Auth && profile.product != &chatSeatDevice:
		return nil, nil
	case allowFile && errors.Is(err, credentials.ErrUnavailable) && !s.Store.KeyringAvailable() &&
		!s.keyringMarked(profile.SessionName()):
		return nil, nil
	}

	if profile.product != nil {
		return nil, exit.With(exit.Blocked, fmt.Errorf("hep cannot read its stored %s sign-in; "+
			"unlock the OS credential store before replacing it: %w", profile.product.name, err))
	}

	return nil, exit.With(exit.Blocked, fmt.Errorf("hep cannot read its stored hepos sign-in, which a new one "+
		"would replace without signing it out; unlock the OS credential store first: %w", err))
}

// keep stores a new sign-in under the session lock, signs the one it
// replaces out at the issuer while still holding it (so no refresh in
// flight writes the old one back, and no re-sign-in leaves an orphaned
// session), then asks for the audiences the redemption did not reach, so the
// sign-in knows which products it grants. A replaced sign-in the issuer did
// not confirm signing out stays recorded (RevokeName) and is tried again.
func (s *Service) keep(
	ctx context.Context,
	profile Profile,
	session *Session,
	redeemed Audience,
	access *AccessToken,
	allowFile bool,
) (*SignedIn, error) {
	unlock, err := s.lockSession(profile)
	if err != nil {
		return nil, err
	}
	defer unlock()

	return s.keepLocked(ctx, profile, session, redeemed, access, allowFile, false)
}

func (s *Service) keepLocked(
	ctx context.Context,
	profile Profile,
	session *Session,
	redeemed Audience,
	access *AccessToken,
	allowFile, staged bool,
) (*SignedIn, error) {
	previous, err := s.previousSignIn(profile, allowFile)
	if err != nil {
		return nil, err
	}

	// A sign-in of another issuer is only replaced: its refresh token goes to
	// no issuer but its own. The replaced one is recorded before the new one
	// overwrites it, so it is never lost unrevoked.
	replaced := previous != nil && previous.RefreshToken != session.RefreshToken
	if replaced && previous.Issuer == profile.Issuer {
		if err = s.keepForRevoke(profile, previous, allowFile); err != nil {
			return nil, err
		}
	}

	if staged && ctx.Err() != nil {
		return nil, ctx.Err()
	}

	location, err := s.saveSession(profile, session, allowFile)
	if err != nil {
		return nil, err
	}

	inFile := location == credentials.InFile

	s.forgetTokens(profile, redeemed.ID)
	s.cacheToken(profile, redeemed, access, inFile)

	var stageErr error
	if staged {
		stageErr = s.removeStagedSignIn(profile, session.ID)
	}

	signedIn := &SignedIn{
		Session: session, Location: location, Replaced: replaced,
		RevokeErr: s.revokePending(ctx, profile, session.ID, tokenTimeout, inFile),
	}
	if stageErr != nil {
		signedIn.RevokeErr = errors.Join(stageErr, signedIn.RevokeErr)
	}

	for _, audience := range profile.sessionAudiences() {
		if _, asked := session.Granted[audience.ID]; asked {
			continue
		}

		// An interrupt stops before the next exchange, never inside one.
		select {
		case <-ctx.Done():
			return signedIn, nil
		default:
		}

		release := exit.Hold()
		_, err = s.refreshAndKeep(ctx, profile, session, audience, inFile)

		release()

		// The answer is recorded either way; anything but a grant or a
		// refusal leaves the rest unasked, to be learnt when minted.
		switch {
		case err == nil, IsNotGranted(err):
			continue
		case errors.Is(err, errSignedOutMarker):
			// The issuer ended the new sign-in: it is of no use.
			return nil, errors.Join(err, s.deleteSignIn(profile))
		}

		break
	}

	return signedIn, nil
}

// tokenTimeout bounds one exchange with the issuer on the token path (a
// refresh and storing its result, or a revocation), well inside what a
// harness waits for its helper (Codex auth.timeout_ms, helperTimeout).
const tokenTimeout = 10 * time.Second

// Minted is an access token of hep's sign-in for one audience.
type Minted struct {
	Session  *Session
	Audience Audience
	Access   AccessToken
}

// ErrSignInChanged: the stored sign-in is not the one the caller is bound
// to (another `hep login` replaced it, perhaps with another workspace's).
var ErrSignInChanged = exit.New(exit.Auth, "hep's hepos sign-in changed (another `hep login`, perhaps to "+
	"another workspace)")

// Mint returns an access token for the audience id from hep's sign-in that
// stays valid for a harness's cache or a dedicated product command. signIn,
// when set, is the ID of the only sign-in to mint from: any other stored
// one is ErrSignInChanged before anything is refreshed or handed out. rejected is a token the
// product just refused (empty: none), which is never handed out again. A
// token is minted under the session lock, after reading the stored sign-in
// again (another hep may have minted or signed in meanwhile), and the
// rotated refresh token is stored before the access token is returned.
func (s *Service) Mint(ctx context.Context, profile Profile, id, signIn, rejected string) (*Minted, error) {
	audience, ok := profile.Audience(id)
	if !ok {
		return nil, errors.New("hep's sign-in serves no product " + id)
	}

	session, _, err := s.usableSession(profile, audience, signIn)
	if err != nil {
		return nil, err
	}

	if access := s.cachedToken(profile, session, audience, rejected); access != nil {
		return &Minted{Session: session, Audience: audience, Access: *access}, nil
	}

	unlock, err := s.lockSession(profile)
	if err != nil {
		return nil, err
	}
	defer unlock()

	return s.mintLocked(ctx, profile, audience, signIn, rejected)
}

func (s *Service) mintLocked(
	ctx context.Context,
	profile Profile,
	audience Audience,
	signIn, rejected string,
) (*Minted, error) {
	session, location, err := s.usableSession(profile, audience, signIn)
	if err != nil {
		return nil, err
	}

	// Sign-ins a new one replaced that the issuer has not confirmed signing
	// out are tried again, within a small budget; a failure only leaves them
	// for next time.
	//nolint:errcheck,gosec // Kept in their own secret; retried under the next lock.
	s.revokePending(ctx, profile, session.ID, mintRevokeBudget, location == credentials.InFile)

	if access := s.cachedToken(profile, session, audience, rejected); access != nil {
		return &Minted{Session: session, Audience: audience, Access: *access}, nil
	}

	// Nothing is rotated yet: an interrupted command stops here.
	if err = ctx.Err(); err != nil {
		return nil, err
	}

	// The issuer may rotate the token: an interrupt waits for it to be
	// stored (bounded by the signal handling's own limit).
	release := exit.Hold()
	defer release()

	access, err := s.refreshAndKeep(ctx, profile, session, audience, location == credentials.InFile)
	if errors.Is(err, errSignedOutMarker) {
		if profile.product == &chatSeatDevice {
			// Keep the receipt for manual recovery when Accounts has already ended the grant.
			return nil, exit.New(exit.Auth, "Accounts ended the Chat device sign-in; revoke the seat in Chat")
		}

		// The issuer ended the sign-in: it is of no use any more.
		return nil, errors.Join(err, s.deleteSignIn(profile))
	}

	if err != nil {
		return nil, err
	}

	// Near the session's absolute end the issuer mints shorter tokens; refuse
	// one that would expire while a harness or command is still using it.
	if !profile.tokenFresh(access, s.Now()) {
		if profile.product != nil {
			return nil, exit.New(exit.Auth, "the "+profile.product.name+" sign-in is expiring; run `"+
				profile.loginCommand()+"`")
		}

		return nil, exit.New(exit.Auth, "hep's hepos sign-in for --env "+profile.Name+" ends at "+
			access.ExpiresAt.Format(time.RFC3339)+"; run `hep login --env "+profile.Name+"`")
	}

	return &Minted{Session: session, Audience: audience, Access: *access}, nil
}

// usableSession is hep's stored sign-in when it can mint for audience.
// signIn, when set, is the only sign-in that will do: any other stored one
// (or none) is ErrSignInChanged.
func (s *Service) usableSession(profile Profile, audience Audience, signIn string) (
	*Session, credentials.Location, error,
) {
	session, location, err := s.LoadSession(profile)

	switch {
	case profile.product != nil && errors.Is(err, credentials.ErrUnavailable) && !s.keyringMarked(profile.SessionName()):
		return nil, "", errNotSignedIn(profile)
	case err != nil:
		return nil, "", err
	case signIn != "" && (session == nil || session.ID != signIn):
		return nil, "", ErrSignInChanged
	case session == nil:
		return nil, "", errNotSignedIn(profile)
	case session.Issuer != profile.Issuer:
		// A sign-in of another issuer is of no use here, and its refresh
		// token goes to no issuer but its own.
		return nil, "", errOtherIssuer(profile)
	}

	if granted, asked := session.Granted[audience.ID]; asked && !granted {
		return nil, "", errNotGranted(profile, audience)
	}

	return session, location, nil
}

// refreshAndKeep mints for audience and stores the rotated refresh token,
// neither of which the caller's cancellation may cut in half: once the
// issuer rotated the token, only the stored successor keeps the sign-in.
// When the answer may have been lost, or storing it failed, it tries once
// more at once with the same token; within the issuer's 30-second reuse
// grace that returns the same successor.
func (s *Service) refreshAndKeep(
	ctx context.Context,
	profile Profile,
	session *Session,
	audience Audience,
	allowFile bool,
) (*AccessToken, error) {
	ctx = context.WithoutCancel(ctx)

	var (
		access *AccessToken
		err    error
	)

	for attempt := range 2 {
		var retry bool

		if access, retry, err = s.refreshOnce(ctx, profile, session, audience, allowFile); err == nil || !retry ||
			attempt == 1 {
			return access, err
		}
	}

	return access, err
}

// refreshOnce is one refresh and save; retry reports whether the issuer
// may have rotated the token without hep storing the successor. An audience
// the issuer does not grant (it rotated nothing) is recorded, so later
// requests are answered without asking.
func (s *Service) refreshOnce(
	ctx context.Context,
	profile Profile,
	session *Session,
	audience Audience,
	allowFile bool,
) (_ *AccessToken, retry bool, _ error) {
	ctx, cancel := context.WithTimeout(ctx, tokenTimeout)
	defer cancel()

	tokens, err := s.refresh(ctx, profile, session.ClientID, session.RefreshToken, audience)
	if IsNotGranted(err) {
		next := *session
		next.Granted = maps.Clone(session.Granted)

		if next.Granted == nil {
			next.Granted = map[string]bool{}
		}

		next.Granted[audience.ID] = false

		// Unrecorded, it is only asked again.
		if _, saveErr := s.saveSession(profile, &next, allowFile); saveErr == nil {
			*session = next
		}

		return nil, false, err
	}

	if err != nil {
		return nil, errors.Is(err, errNoAnswer), err
	}

	next := *session
	next.Granted = maps.Clone(session.Granted)
	access := next.setTokens(tokens, audience, s.Now())

	if _, err = s.saveSession(profile, &next, allowFile); err != nil {
		return nil, true, err
	}

	*session = next

	s.cacheToken(profile, audience, &access, allowFile)

	return &access, false, nil
}

// deleteSignIn deletes the stored sign-in and its cached tokens; the
// sign-ins still to revoke stay. Once the OS credential store confirmed it
// holds no sign-in, its marker goes.
func (s *Service) deleteSignIn(profile Profile) error {
	err := s.deleteMarked(profile.SessionName())
	s.forgetTokens(profile, "")

	return err
}

// SignOut revokes hep's sign-in at the issuer and deletes it, under the
// session lock so no refresh in flight writes it back; signedIn is false
// when there was none. When the issuer cannot be reached the sign-in stays,
// so a later logout can still revoke it. Pending revocations go next; those
// the issuer does not confirm stay recorded for another attempt.
func (s *Service) SignOut(ctx context.Context, profile Profile) (signedIn bool, err error) {
	unlock, err := s.lockSession(profile)
	if err != nil {
		return false, err
	}
	defer unlock()

	return s.signOutLocked(ctx, profile, nil)
}

func (s *Service) signOutLocked(
	ctx context.Context, profile Profile, beforeRevoke func(*Session) error,
) (bool, error) {
	session, location, err := s.LoadSession(profile)
	if profile.product != nil && errors.Is(err, credentials.ErrUnavailable) && !s.keyringMarked(profile.SessionName()) {
		// No file and no record of storing a keyring sign-in.
		if err = s.revokePending(ctx, profile, "", tokenTimeout, false); err != nil {
			return false, pendingRevokeError(profile, err)
		}

		return false, nil
	}

	if err != nil && (beforeRevoke != nil || exit.CodeOf(err) != exit.Auth) {
		return false, err
	}

	if session != nil && beforeRevoke != nil {
		if err = beforeRevoke(session); err != nil {
			return false, err
		}
	}

	// A sign-in of another issuer is only deleted: its refresh token goes to
	// no issuer but its own.
	if session != nil && session.Issuer == profile.Issuer {
		revokeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), tokenTimeout)
		defer cancel()

		if err = s.revoke(revokeCtx, profile, session.ClientID, session.RefreshToken); err != nil {
			return true, errors.Join(ErrRevokeFailed, err)
		}
	}

	if err = s.deleteSignIn(profile); err != nil {
		return session != nil, err
	}

	if err = s.revokePending(ctx, profile, "", tokenTimeout, location == credentials.InFile); err != nil {
		return session != nil, pendingRevokeError(profile, err)
	}

	return session != nil, nil
}

// ErrPendingRevoke is a sign-out that left pending revocations the issuer
// did not confirm; hep keeps them to try again.
var ErrPendingRevoke = exit.New(exit.Failure, "the issuer did not confirm signing out earlier hep sign-ins; hep "+
	"keeps them and tries again at the next `hep login` or `hep logout`")

func pendingRevokeError(profile Profile, err error) error {
	if profile.product == &chatSeatDevice {
		return exit.New(exit.Failure, "hep could not finish revoking earlier Chat device sign-ins; "+
			"retry with `hep chat device disconnect --env "+profile.Name+"`")
	}

	if profile.product == &chatDevice {
		return exit.New(exit.Failure, "hep could not finish revoking earlier Chat sign-ins; "+
			"retry with `hep chat disconnect --env "+profile.Name+"`")
	}

	return errors.Join(ErrPendingRevoke, err)
}

// ErrRevokeFailed is a sign-out the issuer did not confirm; the sign-in is
// kept so it can be revoked later.
var ErrRevokeFailed = errors.New("the issuer did not confirm the sign-out")

func errOtherIssuer(profile Profile) error {
	if profile.product != nil {
		return exit.New(exit.Auth, "the stored "+profile.product.name+" sign-in is from another issuer; run `"+
			profile.loginCommand()+"`")
	}

	return exit.New(exit.Auth, "hep's stored hepos sign-in for --env "+profile.Name+
		" is from another issuer; sign in again: `hep login --env "+profile.Name+"`")
}

func errNotSignedIn(profile Profile) error {
	if profile.product == &chatSeatDevice {
		return exit.New(exit.Auth, "hep has no Chat device sign-in; run `"+profile.loginCommand()+"`")
	}

	if profile.product == &chatDevice {
		return exit.New(exit.Auth, "hep is not signed in to Chat; run `"+profile.loginCommand()+"`")
	}

	if profile.product != nil {
		return exit.New(exit.Auth, "hep is not signed in to "+profile.product.name+"; run `"+profile.loginCommand()+
			"` (device sign-in), store a hep_ key with `"+profile.loginCommand()+" --auth key`, or set "+
			profile.keyEnvironment())
	}

	return exit.New(exit.Auth, "hep is not signed in to hepos for --env "+profile.Name+
		"; run `hep login --env "+profile.Name+"`")
}

// lockSession serializes every read-modify-write of the environment's
// stored sign-in (login, minting, logout) with an exclusive OS file lock,
// apart from the install lock, so a harness's key helper never waits for an
// install's confirmation prompt.
func (s *Service) lockSession(profile Profile) (func(), error) {
	file, err := lockNamed(s.Dir, profile.SessionName()+".lock", "using the hepos sign-in")
	if err != nil {
		return nil, err
	}

	return func() { unlock(file) }, nil
}

// Sleep waits d or until ctx ends.
func Sleep(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
