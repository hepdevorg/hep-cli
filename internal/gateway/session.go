package gateway

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"time"

	"github.com/bytedance/sonic"
	"github.com/google/uuid"

	"github.com/hepdevorg/hep-cli/internal/credentials"
	"github.com/hepdevorg/hep-cli/internal/exit"
)

// Keep old refresh tokens readable for revocation or the issuer's invalid_grant.
const sessionVersion = 1

// Human tokens cached before the all-workspaces grant must not authorize commands.
const humanTokenVersion = 2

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
// access token for the selected workspace on demand, one audience at a
// time. It is a secret and lives in the credential store only
// (SessionName). Each audience's last access token is cached as a secret of
// its own (TokenName), so no one secret outgrows the OS credential store.
type Session struct {
	SignedInAt  time.Time `json:"signed_in_at"`
	RefreshedAt time.Time `json:"refreshed_at"`
	// ID binds commands and token caches to this identity and workspace selection.
	ID           string `json:"id"`
	Issuer       string `json:"issuer"`
	ClientID     string `json:"client_id"`
	RefreshToken string `json:"refresh_token"`
	// Workspace is the local selection. Only the initial account token seeds it.
	Subject   string `json:"subject"`
	Email     string `json:"email,omitempty"`
	Workspace string `json:"workspace,omitempty"`
	// WorkspaceName is the display name of Workspace once a product named it
	// (RememberWorkspaceName); tokens carry no workspace name.
	WorkspaceName string             `json:"workspace_name,omitempty"`
	SessionID     string             `json:"session_id,omitempty"`
	Version       int                `json:"version"`
	ChatDevice    *ChatDeviceBinding `json:"chat_device,omitempty"`
	location      credentials.Location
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
// environment and its hosts (StoreName); the separate Chat device uses its
// own credential.
func (p Profile) SessionName() string {
	if p.chatDevice {
		return "session-chat-device-" + p.StoreName()
	}

	return "session-" + p.StoreName()
}

// TokenName is the credential store name of the sign-in's cached access
// token for audience.
func (p Profile) TokenName(audience Audience) string { return p.SessionName() + "-" + audience.ID }

// setTokens records tokens the issuer just minted at now for audience and
// returns the access token; an answer without a new refresh token keeps the
// current one.
func (s *Session) setTokens(tokens tokenResponse, now time.Time) (AccessToken, string) {
	initial := s.RefreshToken == ""
	access := AccessToken{
		Version: sessionVersion, SignIn: s.ID, Token: tokens.AccessToken,
		ExpiresAt: now.Add(time.Duration(tokens.ExpiresIn) * time.Second).UTC(),
	}
	s.RefreshedAt = now.UTC()

	if tokens.RefreshToken != "" {
		s.RefreshToken = tokens.RefreshToken
	}

	if s.ClientID == HepClient {
		access.Version = humanTokenVersion
	}

	claims := decodeClaims(tokens.AccessToken)
	if claims.Expires > 0 {
		if exp := time.Unix(claims.Expires, 0).UTC(); exp.Before(access.ExpiresAt) {
			access.ExpiresAt = exp
		}
	}

	// Product access tokens have a workspace-specific session, not the
	// parent identity established by the initial hepos Accounts token.
	if s.ClientID == HepClient && !initial {
		return access, claims.Workspace
	}

	identity := decodeClaims(tokens.IDToken)
	for _, c := range []Claims{claims, identity} {
		s.Subject = first(s.Subject, c.Subject)
		s.Email = first(s.Email, c.Email)

		if s.ClientID != HepClient {
			s.Workspace = first(c.Workspace, s.Workspace)
		}

		s.SessionID = first(c.SessionID, s.SessionID)
	}

	return access, claims.Workspace
}

func first(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}

	return ""
}

// LoadSession reads hep's usable sign-in for profile; nil when there is none.
// An older file-backed sign-in or deletion marker must be resolved
// explicitly before switching to the shared sign-in.
func (s *Service) LoadSession(profile Profile) (*Session, credentials.Location, error) {
	if err := s.requireLegacyRetirement(profile); err != nil {
		return nil, "", err
	}

	return s.loadSharedSession(profile)
}

func (s *Service) loadSharedSession(profile Profile) (*Session, credentials.Location, error) {
	if s.SessionDir == "" {
		return nil, "", errSessionStateDir
	}

	body, location, err := s.SessionStore.Load(profile.SessionName())
	if errors.Is(err, credentials.ErrNotFound) {
		return nil, "", nil
	}

	if err != nil {
		return nil, "", err
	}

	session, err := profile.decodeSession(body)
	if err != nil {
		return nil, "", err
	}

	if profile.chatDevice && session.ChatDevice == nil {
		return nil, "", exit.New(
			exit.Blocked,
			"the stored Chat device enrollment is not usable; revoke it in Chat and Accounts",
		)
	}

	session.location = location

	return session, location, nil
}

func (p Profile) decodeSession(body []byte) (*Session, error) {
	var session Session
	if err := sonic.Unmarshal(body, &session); err != nil || session.RefreshToken == "" || session.ID == "" ||
		session.Version != sessionVersion {
		return nil, exit.New(exit.Auth, "the stored "+p.signInName()+" sign-in is unreadable; run `"+
			p.loginCommand()+"`")
	}

	if session.ClientID != p.deviceClient() {
		return nil, exit.New(exit.Auth, "the stored "+p.signInName()+
			" sign-in has the wrong client; run `"+p.loginCommand()+"`")
	}

	return &session, nil
}

// saveSession stores session, with its keychain marker (saveMarked) saying a
// sign-in may be in the OS credential store when that store does not answer;
// rotated is a refresh's successor, which must never be lost.
func (s *Service) saveSession(profile Profile, session *Session, rotated bool) (credentials.Location, error) {
	body, err := sonic.ConfigStd.Marshal(session)
	if err != nil {
		return "", err
	}

	// Another terminal may have no access to this terminal's keyring.
	if session.location == credentials.InFile {
		return s.SessionStore.SaveFile(profile.SessionName(), body)
	}

	session.location, err = s.saveMarked(s.sessionCredentials(), profile.SessionName(), body, rotated)

	return session.location, err
}

// RememberWorkspaceName records name as the display name of the workspace of
// hep's sign-in known, when that sign-in is still the stored one and is for
// workspace. Products name the workspace, tokens do not. It is only a
// display claim: a sign-in that cannot be locked, read or stored now keeps
// no name, and the next product answer tries again. A name known already
// holds takes no lock and reads nothing. It waits for the sign-in's lock no
// longer than ctx's deadline leaves.
func (s *Service) RememberWorkspaceName(ctx context.Context, profile Profile, known *Session, workspace, name string) {
	name = Clean(name, maxClaim)
	if profile.chatDevice || known == nil || known.ID == "" || workspace == "" || name == "" ||
		known.Workspace != workspace || known.WorkspaceName == name {
		return
	}

	unlock, err := s.lockSessionWithin(profile, lockWaitFor(ctx))
	if err != nil {
		return
	}
	defer unlock()

	session, _, err := s.LoadSession(profile)
	if err != nil || session == nil || session.ID != known.ID || session.Workspace != workspace {
		return
	}

	if session.WorkspaceName != name {
		session.WorkspaceName = name
		if _, err = s.saveSession(profile, session, false); err != nil {
			return
		}
	}

	known.WorkspaceName = name
}

// cachedToken is session's cached access token for audience when it stays
// valid for the caller's use and is not rejected (one a product just refused);
// nil otherwise, or when it cannot be read.
func (s *Service) cachedToken(profile Profile, session *Session, audience Audience, rejected string) *AccessToken {
	token := s.storedToken(profile, session, audience)
	if token == nil || token.Token == rejected || !audience.tokenFresh(token, s.Now()) {
		return nil
	}

	return token
}

func (a Audience) tokenFresh(token *AccessToken, now time.Time) bool {
	switch a.ID {
	case AudienceAccounts, AudienceTodo, AudienceApprovals, AudiencePublish, AudienceChat,
		AudienceChatDevice, AudienceBrain, AudienceArena:
		// The CLI uses the token immediately rather than handing it to a caching harness.
		return token.Token != "" && token.ExpiresAt.Sub(now) > cachedUse
	default:
		return token.fresh(now)
	}
}

// storedToken is session's cached access token for audience, whatever its
// lifetime; nil when there is none of session's or it cannot be read.
func (s *Service) storedToken(profile Profile, session *Session, audience Audience) *AccessToken {
	body, _, err := s.SessionStore.Load(profile.TokenName(audience))
	if err != nil {
		return nil
	}

	var token AccessToken

	version := sessionVersion
	if !profile.chatDevice {
		version = humanTokenVersion
	}

	if sonic.Unmarshal(body, &token) != nil || token.Version != version || token.SignIn != session.ID {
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
func (s *Service) cacheToken(profile Profile, audience Audience, token *AccessToken, location credentials.Location) {
	body, err := sonic.ConfigStd.Marshal(token)
	if err == nil {
		if location == credentials.InFile {
			_, err = s.SessionStore.SaveFile(profile.TokenName(audience), body)
		} else {
			_, err = s.SessionStore.Save(profile.TokenName(audience), body)
		}
	}

	if err != nil && s.Warn != nil {
		s.Warn("could not cache the " + audience.Name + " access token: " + err.Error())
	}
}

// forgetTokens deletes the cached access tokens of every audience but keep
// (empty: all), including hep's on-demand audiences. They are
// bound to their sign-in's ID, which no later sign-in shares, so one left
// behind (in an unreachable keyring) is never handed out: deleting them is
// tidying, and its errors are ignored.
func (s *Service) forgetTokens(profile Profile, keep string) {
	for _, audience := range profile.sessionAudiences() {
		if audience.ID != keep {
			//nolint:errcheck,gosec // Best effort: a leftover token is bound to an ended sign-in.
			s.SessionStore.Delete(profile.TokenName(audience))
		}
	}

	if !profile.chatDevice {
		for _, audience := range onDemandAudiences {
			//nolint:errcheck,gosec // Best effort, as above.
			s.SessionStore.Delete(profile.TokenName(audience))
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

func (s *Service) reuseIdentity(ctx context.Context, profile Profile, previous *Session) (*SignedIn, error) {
	if previous == nil || previous.Issuer != profile.Issuer {
		return nil, nil
	}

	// No product's authorization is evidence of whether the person is signed in.
	minted, err := s.Mint(ctx, profile, AudienceAccounts, previous.ID, "")
	if errors.Is(err, errSignedOutMarker) {
		return nil, nil
	}

	if err != nil {
		return nil, err
	}

	return &SignedIn{Session: minted.Session, Location: minted.Session.location}, nil
}

// SignIn reuses the shared identity unless replacement was requested.
// Only a new device approval displays a code.
func (s *Service) SignIn(
	ctx context.Context,
	profile Profile,
	replace bool,
	show func(DeviceCode),
) (*SignedIn, error) {
	if s.SessionDir == "" {
		return nil, errSessionStateDir
	}

	// Refuse before the person approves anything that would replace a sign-in
	// hep cannot read to sign it out.
	if err := s.retireLegacyBeforeSignIn(ctx, profile); err != nil {
		return nil, err
	}

	previous, err := s.previousSignIn(profile)
	if err != nil {
		return nil, err
	}

	if !replace {
		if existing, reuseErr := s.reuseIdentity(ctx, profile, previous); reuseErr != nil || existing != nil {
			return existing, reuseErr
		}
	} else if previous != nil && previous.Issuer == profile.Issuer {
		if _, err = s.loadRevokes(profile); err != nil {
			return nil, err
		}
	}

	id, err := newSignInID()
	if err != nil {
		return nil, err
	}

	redeemed, err := s.deviceSignIn(ctx, profile, show, !replace, false)
	if err != nil || redeemed.existing != nil {
		return redeemed.existing, err
	}

	session, access := s.sessionFromRedemption(profile, id, redeemed)

	signedIn, err := s.keep(ctx, profile, session, redeemed.audience, &access, replace)
	if err != nil {
		// A sign-in hep could not keep must not linger at the issuer.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), tokenTimeout)
		defer cancel()

		return nil, errors.Join(err, s.revoke(ctx, profile, profile.deviceClient(), session.RefreshToken))
	}

	return signedIn, nil
}

func (s *Service) sessionFromRedemption(profile Profile, id string, redeemed redemption) (*Session, AccessToken) {
	now := s.Now()

	session := &Session{
		Version: sessionVersion, ID: id, Issuer: profile.Issuer,
		ClientID: profile.deviceClient(), SignedInAt: now.UTC(),
	}

	access, workspace := session.setTokens(redeemed.tokens, now)
	if !profile.chatDevice && uuid.Validate(workspace) == nil {
		session.Workspace = workspace
	}

	return session, access
}

func (s *Service) stageSignIn(profile Profile, session *Session) error {
	entries, err := s.loadRevokes(profile)
	if err != nil {
		return err
	}

	return s.saveRevokes(profile, append(entries, pendingRevoke{
		Token: session.RefreshToken, Issuer: session.Issuer, SignIn: session.ID,
	}))
}

// removeStagedSignIn removes only this grant, after its revocation or after
// saving it as the active sign-in. If removal fails after promotion, pending
// revocation still skips the active sign-in by ID.
func (s *Service) removeStagedSignIn(profile Profile, id string) error {
	entries, err := s.loadRevokes(profile)
	if err != nil {
		return err
	}

	left := slices.DeleteFunc(entries, func(entry pendingRevoke) bool { return entry.SignIn == id })
	if len(left) == len(entries) {
		return nil
	}

	return s.saveRevokes(profile, left)
}

// RejectedSignIn reports the sanitized cleanup outcome for a rejected Chat
// device grant, independently of the error that interrupted enrollment.
type RejectedSignIn struct {
	profile   Profile
	retained  bool
	confirmed bool
}

func (e *RejectedSignIn) Error() string {
	address := "`hep chat device disconnect --env " + e.profile.Name + "`"
	switch {
	case e.confirmed:
		return "hep revoked the unverified Chat device sign-in"
	case e.retained:
		return "Accounts did not confirm revoking the unverified Chat device sign-in; retry with " + address
	default:
		return "Accounts did not confirm revoking the unverified Chat device sign-in and hep could not keep it; revoke it in Accounts"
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
// orphaned, so hep refuses until it can read it, unless hep never stored this
// sign-in in the OS credential store (no marker):
// then that store is absent, not locked, and holds none.
func (s *Service) previousSignIn(profile Profile) (*Session, error) {
	previous, _, err := s.loadSharedSession(profile)

	switch {
	case err == nil:
		return previous, nil
	case exit.CodeOf(err) == exit.Auth && !profile.chatDevice:
		return nil, nil
	case errors.Is(err, credentials.ErrUnavailable) && !s.SessionStore.KeyringAvailable() &&
		!s.sessionCredentials().marked(profile.SessionName()):
		return nil, nil
	}

	return nil, exit.With(exit.Blocked, fmt.Errorf("hep cannot read the stored %s sign-in it "+
		"would replace without signing it out; unlock the OS credential store first: %w", profile.signInName(), err))
}

// keep stores a new sign-in under the session lock, signs the one it
// replaces out at the issuer while still holding it (so no refresh in
// flight writes the old one back, and no re-sign-in leaves an orphaned
// session). A replaced sign-in the issuer did not confirm signing out stays
// recorded (RevokeName) and is tried again. Other audiences are minted on demand.
func (s *Service) keep(
	ctx context.Context,
	profile Profile,
	session *Session,
	redeemed Audience,
	access *AccessToken,
	replace bool,
) (*SignedIn, error) {
	unlock, err := s.lockSession(profile)
	if err != nil {
		return nil, err
	}
	defer unlock()

	if _, err = s.retireLegacySession(ctx, profile); err != nil {
		return nil, err
	}

	previous, err := s.previousSignIn(profile)
	if err != nil {
		return nil, err
	}

	// A competing terminal may have finished approval while this one waited.
	// Plain login must never replace the identity that won the race.
	if !replace && previous != nil && previous.Issuer == profile.Issuer {
		return nil, ErrSignInChanged
	}

	// A sign-in of another issuer is only replaced: its refresh token goes to
	// no issuer but its own. The replaced one is recorded before the new one
	// overwrites it, so it is never lost unrevoked.
	replaced := previous != nil && previous.RefreshToken != session.RefreshToken
	if replaced && previous.Issuer == profile.Issuer {
		if err = s.keepForRevoke(profile, previous); err != nil {
			return nil, err
		}

		session.location = previous.location
	}

	// The workspace's display name stays when the new sign-in is for the same
	// workspace.
	if previous != nil && previous.Issuer == profile.Issuer && previous.Workspace != "" &&
		previous.Workspace == session.Workspace {
		session.WorkspaceName = previous.WorkspaceName
	}

	location, err := s.saveSession(profile, session, false)
	if err != nil {
		return nil, err
	}

	s.forgetTokens(profile, redeemed.ID)
	s.cacheToken(profile, redeemed, access, location)

	return &SignedIn{
		Session: session, Location: location, Replaced: replaced,
		RevokeErr: s.revokePending(ctx, profile, session.ID, tokenTimeout),
	}, nil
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

// ErrSignInChanged stops a command bound to an earlier identity or workspace.
var ErrSignInChanged = exit.New(
	exit.Auth,
	"hep's hepos sign-in changed or another terminal switched workspaces; rerun the command",
)

// UseWorkspace commits a selection from this sign-in's live account directory.
// Reload under the refresh lock so an intervening rotation is not overwritten.
func (s *Service) UseWorkspace(profile Profile, signIn, workspace, name string) error {
	if profile.chatDevice || signIn == "" || uuid.Validate(workspace) != nil {
		return exit.New(exit.Blocked, "cannot select that hepos workspace")
	}

	unlock, err := s.lockSession(profile)
	if err != nil {
		return err
	}
	defer unlock()

	session, _, err := s.usableSession(profile, profile.deviceAudience(), signIn)
	if err != nil {
		return err
	}

	if session.Workspace == workspace {
		return nil
	}

	// A failed replacement may have staged the active grant. Its old local
	// ID will no longer protect it from pending revocation after the switch.
	if err = s.removeStagedSignIn(profile, session.ID); err != nil {
		return err
	}

	if session.ID, err = newSignInID(); err != nil {
		return err
	}

	session.Workspace, session.WorkspaceName = workspace, Clean(name, maxClaim)
	if _, err = s.saveSession(profile, session, false); err != nil {
		return err
	}

	s.forgetTokens(profile, "")

	return nil
}

// Mint returns an access token for the audience id from hep's sign-in that
// stays valid for a harness's cache or a direct product command. signIn,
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

	unlock, err := s.lockSessionWithin(profile, lockWaitFor(ctx))
	if err != nil {
		return nil, err
	}
	defer unlock()

	return s.mintLocked(ctx, profile, audience, session.ID, rejected)
}

func (s *Service) mintLocked(
	ctx context.Context,
	profile Profile,
	audience Audience,
	signIn, rejected string,
) (*Minted, error) {
	session, _, err := s.usableSession(profile, audience, signIn)
	if err != nil {
		return nil, err
	}

	// Sign-ins a new one replaced that the issuer has not confirmed signing
	// out are tried again, within a small budget; a failure only leaves them
	// for next time.
	//nolint:errcheck,gosec // Kept in their own secret; retried under the next lock.
	s.revokePending(ctx, profile, session.ID, mintRevokeBudget)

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

	access, err := s.refreshAndKeep(ctx, profile, session, audience)
	if errors.Is(err, errSignedOutMarker) {
		if profile.chatDevice {
			// Keep the receipt for manual recovery when Accounts has already ended the grant.
			return nil, errChatDeviceGrantEnded
		}

		// The issuer ended the sign-in: it is of no use any more.
		return nil, errors.Join(err, s.deleteSignIn(profile))
	}

	if err != nil {
		return nil, err
	}

	// Near the session's absolute end the issuer mints shorter tokens; refuse
	// one that would expire while a harness or command is still using it.
	if !audience.tokenFresh(access, s.Now()) {
		if profile.chatDevice {
			return nil, exit.New(exit.Auth, "the Chat device sign-in is expiring; run `"+profile.loginCommand()+"`")
		}

		return nil, exit.New(exit.Auth, "hep's hepos sign-in for --env "+profile.Name+" ends at "+
			access.ExpiresAt.Format(time.RFC3339)+"; run `"+profile.loginCommand()+" --replace`")
	}

	return &Minted{Session: session, Audience: audience, Access: *access}, nil
}

// CurrentSession is hep's stored sign-in, read only: no lock, no request. One
// hep does not hold or cannot use is an error with exit.Auth.
func (s *Service) CurrentSession(profile Profile) (*Session, error) {
	session, _, err := s.usableSession(profile, profile.deviceAudience(), "")

	return session, err
}

// KeepsSignIn reports whether hep keeps a sign-in for profile, by its files alone:
// the sign-in itself, or the marker of one in the OS credential store, which is not
// asked and can take any time.
func (s *Service) KeepsSignIn(profile Profile) bool {
	return s.SessionDir != "" && (s.sessionCredentials().marked(profile.SessionName()) ||
		credentialPathMayExist(filepath.Join(s.SessionDir, "credentials", profile.SessionName()+".secret")))
}

// NoSignIn reports whether err, from LoadSession, only means that nobody has
// signed in: there is no OS credential store, and hep never kept a sign-in in
// one.
func (s *Service) NoSignIn(profile Profile, err error) bool {
	return errors.Is(err, credentials.ErrUnavailable) && !s.sessionCredentials().marked(profile.SessionName())
}

// usableSession is hep's stored sign-in when it can mint for audience.
// signIn, when set, is the only sign-in that will do: any other stored one
// (or none) is ErrSignInChanged.
func (s *Service) usableSession(profile Profile, audience Audience, signIn string) (
	*Session, credentials.Location, error,
) {
	session, location, err := s.LoadSession(profile)

	switch {
	case s.NoSignIn(profile, err):
		return nil, "", errNotSignedIn(profile, audience)
	case err != nil:
		return nil, "", err
	case signIn != "" && (session == nil || session.ID != signIn):
		return nil, "", ErrSignInChanged
	case session == nil:
		return nil, "", errNotSignedIn(profile, audience)
	case session.Issuer != profile.Issuer:
		// A sign-in of another issuer is of no use here, and its refresh
		// token goes to no issuer but its own.
		return nil, "", errOtherIssuer(profile)
	}

	if !profile.chatDevice && audience.ID != AudienceAccounts && uuid.Validate(session.Workspace) != nil {
		return nil, "", exit.With(exit.Auth, notGranted{"no workspace selected; run `hep workspaces list --env " +
			profile.Name + "`, then `hep workspaces use <name-or-id> --env " + profile.Name + "`"})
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
) (*AccessToken, error) {
	ctx = context.WithoutCancel(ctx)

	var (
		access *AccessToken
		err    error
	)

	for attempt := range 2 {
		var retry bool

		if access, retry, err = s.refreshOnce(ctx, profile, session, audience); err == nil || !retry ||
			attempt == 1 {
			return access, err
		}
	}

	return access, err
}

// refreshOnce is one refresh and save; retry reports whether the issuer
// may have rotated the token without hep storing the successor.
func (s *Service) refreshOnce(
	ctx context.Context,
	profile Profile,
	session *Session,
	audience Audience,
) (_ *AccessToken, retry bool, _ error) {
	ctx, cancel := context.WithTimeout(ctx, tokenTimeout)
	defer cancel()

	tokens, err := s.refresh(ctx, profile, session, audience)
	if err != nil {
		if IsNotGranted(err) && !profile.chatDevice {
			// A rejected cached token must not mask a live denial on the next command.
			if deleteErr := s.SessionStore.Delete(profile.TokenName(audience)); deleteErr != nil &&
				!errors.Is(deleteErr, credentials.ErrNotFound) {
				return nil, false, errors.Join(err, deleteErr)
			}
		}

		return nil, errors.Is(err, errNoAnswer), err
	}

	next := *session
	access, workspace := next.setTokens(tokens, s.Now())

	if _, err = s.saveSession(profile, &next, true); err != nil {
		return nil, true, err
	}

	*session = next

	// The successor is durable even if the access token is unusable. Accounts
	// may omit wid when membership ended; products must always bind it.
	if !profile.chatDevice && workspace != session.Workspace && (audience.ID != AudienceAccounts || workspace != "") {
		return nil, false, exit.New(exit.Auth, "hepos Accounts returned a token for the wrong workspace")
	}

	s.cacheToken(profile, audience, &access, session.location)

	return &access, false, nil
}

// deleteSignIn deletes the stored sign-in and its cached tokens; the
// sign-ins still to revoke stay. Once the OS credential store confirmed it
// holds no sign-in, its marker goes.
func (s *Service) deleteSignIn(profile Profile) error {
	err := s.deleteMarked(s.sessionCredentials(), profile.SessionName())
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

	// Deleting the active shared file also clears the keyring entry. A
	// legacy tombstone requires revoking that hidden grant first.
	_, _, deleted := s.legacySessionFiles(profile)
	if credentialPathMayExist(deleted) {
		signedIn, err = s.retireLegacySession(ctx, profile)
		if err != nil {
			return signedIn, err
		}
	}

	shared, err := s.signOutLocked(ctx, profile, nil)
	if err != nil {
		return signedIn || shared, err
	}

	retired, err := s.retireLegacySession(ctx, profile)

	return signedIn || shared || retired, err
}

func (s *Service) signOutLocked(
	ctx context.Context, profile Profile, beforeRevoke func(*Session) error,
) (bool, error) {
	session, _, err := s.loadSharedSession(profile)
	if errors.Is(err, credentials.ErrUnavailable) && !s.sessionCredentials().marked(profile.SessionName()) &&
		(profile.chatDevice || !s.SessionStore.KeyringAvailable()) {
		// No file and no record of storing a keyring sign-in.
		if err = s.revokePending(ctx, profile, "", tokenTimeout); err != nil {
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

	if err = s.revokePending(ctx, profile, "", tokenTimeout); err != nil {
		return session != nil, pendingRevokeError(profile, err)
	}

	return session != nil, nil
}

// ErrPendingRevoke is a sign-out that left pending revocations the issuer
// did not confirm; hep keeps them to try again.
var ErrPendingRevoke = exit.New(exit.Failure, "hepos did not confirm signing out earlier sign-ins of hep; hep "+
	"keeps them and tries again at the next `hep login` or `hep logout`")

func pendingRevokeError(profile Profile, err error) error {
	if profile.chatDevice {
		return exit.New(exit.Failure, "hep could not finish revoking earlier Chat device sign-ins; "+
			"retry with `hep chat device disconnect --env "+profile.Name+"`")
	}

	return errors.Join(ErrPendingRevoke, err)
}

// ErrRevokeFailed is a sign-out the issuer did not confirm; the sign-in is
// kept so it can be revoked later.
var ErrRevokeFailed = errors.New("hepos did not confirm the sign-out")

func errOtherIssuer(profile Profile) error {
	if profile.chatDevice {
		return exit.New(exit.Auth, "the stored Chat device sign-in is from another issuer; run `"+
			profile.loginCommand()+"`")
	}

	return exit.New(exit.Auth, "hep's stored hepos sign-in for --env "+profile.Name+
		" is from another issuer; sign in again: `hep login --env "+profile.Name+"`")
}

func errNotSignedIn(profile Profile, audience Audience) error {
	switch audience.ID {
	case AudienceChatDevice:
		return exit.New(exit.Auth, "hep has no Chat device sign-in; run `"+profile.loginCommand()+"`")
	case AudienceTodo, AudienceApprovals, AudiencePublish, AudienceChat, AudienceBrain, AudienceArena:
		return exit.New(exit.Auth, "hep is not signed in to "+audience.Name+" for --env "+profile.Name+
			"; run `"+profile.loginCommand()+"`")
	}

	return exit.New(exit.Auth, "hep is not signed in to hepos for --env "+profile.Name+
		"; run `hep login --env "+profile.Name+"`")
}

var errSessionStateDir = exit.New(exit.Blocked, "could not find the OS user's hepos sign-in state directory")

// lockSession serializes every read-modify-write of the stored sign-in
// (login, minting, logout) across config roots for this OS account. The
// install lock is separate, so a token helper never waits for a prompt.
func (s *Service) lockSession(profile Profile) (func(), error) {
	return s.lockSessionWithin(profile, lockWait)
}

// lockWaitFor is how long a caller waits for another hep's sign-in work: no
// longer than ctx's deadline leaves.
func lockWaitFor(ctx context.Context) time.Duration {
	if deadline, ok := ctx.Deadline(); ok {
		return min(lockWait, time.Until(deadline))
	}

	return lockWait
}

// lockSessionWithin is lockSession waiting at most wait.
func (s *Service) lockSessionWithin(profile Profile, wait time.Duration) (func(), error) {
	if s.SessionDir == "" {
		return nil, errSessionStateDir
	}

	file, err := lockNamed(s.SessionDir, profile.SessionName()+".lock", "using the hepos sign-in", wait)
	if err != nil && profile.chatDevice {
		return nil, exit.New(
			exit.Blocked,
			"could not lock the shared Chat device credential; check the OS user's state directory and retry",
		)
	}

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
