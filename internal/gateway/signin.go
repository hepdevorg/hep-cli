package gateway

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/bytedance/sonic"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

// hep's sign-in at the hepaccount customer issuer (accounts ADR 0013, 0014):
// the device authorization grant (RFC 8628) for public clients, rotating
// refresh tokens, and revocation (RFC 7009). The client is small and written
// here rather than taken from golang.org/x/oauth2: that package's refresh
// cannot send the `resource` the issuer requires (RFC 8707), it has no
// revocation, and its errors carry the issuer's response body.
const (
	// HepClient is the issuer client of `hep login`: a device client whose
	// one sign-in mints tokens for several products, one audience at a time.
	HepClient = "hep"
	// CodexClient is Codex's own code + PKCE client (gateway_oauth).
	CodexClient = "hepg-codex"
	// GatewayResource is the audience of every hepos Gateway access token.
	GatewayResource = "hepg-data"
	// signInScope is what every harness client asks for (never
	// offline_access, which the issuer refuses from first-party clients).
	signInScope = "openid profile email"
	deviceGrant = "urn:ietf:params:oauth:grant-type:device_code"
	// maxIssuerBody bounds what hep reads from the issuer.
	maxIssuerBody = 1 << 20
	// maxDeviceName is the longest device label the issuer keeps.
	maxDeviceName = 64
)

// ExtensionClient is the issuer client of the hepos extension or plugin
// in harness (omp, pi, opencode).
func ExtensionClient(harness string) string { return "hepg-" + harness }

// signInScopes is signInScope as Codex's list.
var signInScopes = strings.Fields(signInScope)

// endpoints are the issuer's discovered endpoints hep uses.
type endpoints struct {
	Issuer              string `json:"issuer"`
	Token               string `json:"token_endpoint"`
	DeviceAuthorization string `json:"device_authorization_endpoint"`
	Revocation          string `json:"revocation_endpoint"`
}

// tokenResponse is a token endpoint answer: tokens, or an OAuth error.
type tokenResponse struct {
	AccessToken  string `json:"access_token"`
	TokenType    string `json:"token_type"`
	RefreshToken string `json:"refresh_token"`
	IDToken      string `json:"id_token"`
	Error        string `json:"error"`
	ExpiresIn    int64  `json:"expires_in"`
}

// DeviceCode is what the person needs to approve a device sign-in.
type DeviceCode struct {
	// URL opens the approval page, with the code when the issuer offers it.
	URL      string
	UserCode string
}

// errSignedOut is a refresh token the issuer no longer accepts.
func errSignedOut(profile Profile) error {
	if profile.product != nil {
		return exit.With(
			exit.Auth,
			signedOut{"the " + profile.product.name + " sign-in ended or was revoked; run `" +
				profile.loginCommand() + "`"},
		)
	}

	return exit.With(exit.Auth, signedOut{"hep's hepos sign-in for --env " + profile.Name +
		" ended or was revoked; run `hep login --env " + profile.Name + "`"})
}

// errSignedOutMarker matches errSignedOut: the issuer refused the refresh
// token for good (invalid_grant).
var errSignedOutMarker = errors.New("the issuer ended the sign-in")

type signedOut struct{ message string }

func (e signedOut) Error() string { return e.message }

func (signedOut) Is(target error) bool { return target == errSignedOutMarker }

// errNotGranted is an audience hep's sign-in does not grant: the issuer
// answered invalid_target for it. Direct products are fixed when the person
// approves the sign-in, so only a new sign-in can add one.
func errNotGranted(profile Profile, audience Audience) error {
	if profile.product != nil {
		return exit.With(exit.Auth, notGranted{"the approved workspace does not grant " + profile.product.name +
			"; turn on " + profile.product.name + " in the workspace and run `" + profile.loginCommand() + "`"})
	}

	return exit.With(exit.Auth, notGranted{audience.Name + " is not part of hep's hepos sign-in for --env " +
		profile.Name + " (it was not turned on in the workspace you approved, or was turned off since); once " +
		"it is turned on, run `hep login --env " + profile.Name + "`"})
}

// errNotGrantedMarker matches errNotGranted.
var errNotGrantedMarker = errors.New("the sign-in does not grant the audience")

type notGranted struct{ message string }

func (e notGranted) Error() string { return e.message }

func (notGranted) Is(target error) bool { return target == errNotGrantedMarker }

// IsNotGranted reports whether err is an audience hep's sign-in does not
// grant.
func IsNotGranted(err error) bool { return errors.Is(err, errNotGrantedMarker) }

// oauthError is the OAuth error code of an issuer answer, "" when it has
// none.
func oauthError(body []byte) string {
	var answer struct {
		Error string `json:"error"`
	}

	if sonic.Unmarshal(body, &answer) != nil {
		return ""
	}

	return answer.Error
}

// issuerError describes an issuer answer without echoing its body.
func issuerError(action string, status int, code string) error {
	if code != "" && safeCode(code) {
		return fmt.Errorf("%s: the issuer answered %s (HTTP %d)", action, code, status)
	}

	return fmt.Errorf("%s: the issuer answered HTTP %d", action, status)
}

// safeCode reports whether an OAuth error code is a plain RFC 6749 code, so
// printing it echoes nothing else from the response.
func safeCode(code string) bool {
	if code == "" || len(code) > 64 {
		return false
	}

	for _, c := range code {
		if (c < 'a' || c > 'z') && c != '_' {
			return false
		}
	}

	return true
}

// secureURL accepts https, and plain http only on loopback hosts (tests and
// local fixtures).
func secureURL(raw string) (*url.URL, bool) {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil || u.Fragment != "" {
		return nil, false
	}

	switch u.Scheme {
	case "https":
		return u, true
	case "http":
		host := u.Hostname()

		return u, host == "localhost" || host == "127.0.0.1" || host == "::1"
	default:
		return nil, false
	}
}

// sameOrigin reports whether endpoint is a secure URL on issuer's origin.
func sameOrigin(issuer *url.URL, endpoint string) bool {
	u, ok := secureURL(endpoint)

	return ok && u.Scheme == issuer.Scheme && strings.EqualFold(u.Host, issuer.Host)
}

// discover reads the issuer's endpoints. Every endpoint hep posts to must be
// on the issuer's own origin, which comes from the compiled-in profile.
func (s *Service) discover(ctx context.Context, profile Profile) (endpoints, error) {
	var found endpoints

	issuer, ok := secureURL(profile.Issuer)
	if !ok {
		return found, errors.New("the issuer must be an https URL")
	}

	request, err := http.NewRequestWithContext(ctx, http.MethodGet,
		strings.TrimRight(profile.Issuer, "/")+"/.well-known/openid-configuration", nil)
	if err != nil {
		return found, err
	}

	request.Header.Set("Accept", "application/json")

	body, status, err := s.issuerDo(request)
	if err != nil {
		return found, fmt.Errorf("read the issuer's configuration at %s: %w", profile.Issuer, err)
	}

	if status != http.StatusOK || sonic.Unmarshal(body, &found) != nil {
		return found, fmt.Errorf("read the issuer's configuration at %s: HTTP %d", profile.Issuer, status)
	}

	if profile.product != nil && found.Issuer != profile.Issuer {
		return found, errors.New("the issuer's discovery document does not match the configured " +
			profile.product.name + " issuer")
	}

	for _, endpoint := range []string{found.Token, found.DeviceAuthorization, found.Revocation} {
		if !sameOrigin(issuer, endpoint) {
			return found, errors.New("the issuer " + profile.Issuer +
				" names an endpoint on another origin, or none; hep refuses to sign in there")
		}
	}

	return found, nil
}

// issuerDo sends request and reads a bounded answer.
func (s *Service) issuerDo(request *http.Request) ([]byte, int, error) {
	response, err := s.HTTP.Do(request)
	if err != nil {
		return nil, 0, noIssuerAnswer(err)
	}

	body, readErr := io.ReadAll(io.LimitReader(response.Body, maxIssuerBody))
	if err = errors.Join(readErr, response.Body.Close()); err != nil {
		return nil, 0, noIssuerAnswer(err)
	}

	return body, response.StatusCode, nil
}

// errNoAnswer marks a request whose answer hep did not read: the issuer may
// have acted on it (rotated a refresh token) all the same.
var errNoAnswer = errors.New("no answer from the issuer")

// issuerTransportError preserves cancellation and deadline checks without
// retaining transport text, which can include a URL or a malformed Location.
type issuerTransportError struct {
	canceled bool
	deadline bool
}

func (issuerTransportError) Error() string { return errNoAnswer.Error() }

func (e issuerTransportError) Is(target error) bool {
	return target == errNoAnswer || (e.canceled && target == context.Canceled) ||
		(e.deadline && target == context.DeadlineExceeded)
}

func noIssuerAnswer(err error) error {
	return issuerTransportError{
		canceled: errors.Is(err, context.Canceled),
		deadline: errors.Is(err, context.DeadlineExceeded),
	}
}

// postForm posts an OAuth form to endpoint.
func (s *Service) postForm(ctx context.Context, endpoint string, form url.Values) ([]byte, int, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, 0, err
	}

	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	request.Header.Set("Accept", "application/json")

	return s.issuerDo(request)
}

// userCodePattern is what hep shows as a device user code.
var userCodePattern = regexp.MustCompile(`^[A-Z0-9-]{1,32}$`)

// deviceStart is a device authorization answer.
type deviceStart struct {
	DeviceCode              string `json:"device_code"`
	UserCode                string `json:"user_code"`
	VerificationURI         string `json:"verification_uri"`
	VerificationURIComplete string `json:"verification_uri_complete"`
	ExpiresIn               int64  `json:"expires_in"`
	Interval                int64  `json:"interval"`
}

// redemption is a finished device sign-in: the tokens, the audience they are
// for, and the audiences the issuer answered invalid_target for before it,
// which the approval did not grant.
type redemption struct {
	refused  []string
	audience Audience
	tokens   tokenResponse
	finish   func() // on a verified redemption, releases the session lock and exit hold
}

// deviceSignIn runs the selected device grant. The aggregate client starts
// without a resource (approval decides the products); a dedicated client
// names its sole resource when starting and redeeming the grant.
func (s *Service) deviceSignIn(
	ctx context.Context, profile Profile, show func(DeviceCode), guarded, requireComplete bool,
) (redemption, error) {
	found, err := s.discover(ctx, profile)
	if err != nil {
		return redemption{}, err
	}

	form := url.Values{"client_id": {profile.deviceClient()}, "scope": {signInScope}}
	if profile.product != nil {
		form.Set("resource", profile.product.audiences[0].Resource)
	}

	switch {
	case requireComplete:
		form.Set("hep_device_name", ChatDeviceLabel)
	case profile.product != &chatSeatDevice:
		if name := s.deviceName(); name != "" {
			form.Set("hep_device_name", name)
		}
	}

	body, status, err := s.postForm(ctx, found.DeviceAuthorization, form)
	if err != nil {
		return redemption{}, fmt.Errorf("start the sign-in: %w", err)
	}

	if status != http.StatusOK {
		return redemption{}, profile.issuerError("start the sign-in", status, oauthError(body))
	}

	var start deviceStart

	if sonic.Unmarshal(body, &start) != nil || start.DeviceCode == "" || start.UserCode == "" || start.ExpiresIn <= 0 {
		return redemption{}, errors.New("start the sign-in: the issuer's answer is incomplete")
	}

	if !userCodePattern.MatchString(start.UserCode) {
		return redemption{}, errors.New("start the sign-in: the issuer's user code is not one hep shows")
	}

	// The approval page must be the issuer's own: hep shows its address.
	issuer, _ := secureURL(profile.Issuer)

	if requireComplete {
		page, ok := completeDeviceApproval(issuer, start.VerificationURIComplete, start.UserCode)
		if !ok {
			return redemption{}, errors.New("start the sign-in: Accounts returned no valid prefilled approval URL")
		}

		show(DeviceCode{URL: page.String(), UserCode: start.UserCode})

		return s.pollDevice(ctx, profile, found, start, guarded)
	}

	verification := start.VerificationURIComplete
	if profile.product != nil || !sameOrigin(issuer, verification) {
		verification = start.VerificationURI
	}

	page, ok := secureURL(verification)
	if !ok || !sameOrigin(issuer, verification) {
		return redemption{}, errors.New("start the sign-in: the issuer named no approval page on its own origin")
	}

	show(DeviceCode{URL: page.String(), UserCode: start.UserCode})

	return s.pollDevice(ctx, profile, found, start, guarded)
}

// The Accounts chooser's complete URL may carry only the displayed user
// code. Never open a different route, a redirect parameter, or plain HTTP.
func completeDeviceApproval(issuer *url.URL, address, code string) (*url.URL, bool) {
	page, ok := secureURL(address)
	if !ok || issuer.Scheme != "https" || page.Scheme != issuer.Scheme || !strings.EqualFold(page.Host, issuer.Host) ||
		page.EscapedPath() != strings.TrimRight(issuer.EscapedPath(), "/")+"/device" ||
		strings.Contains(address, "#") {
		return nil, false
	}

	return page, page.RawQuery == "user_code="+code
}

// pollDevice polls the token endpoint at the issuer's interval (5 s by
// default, 5 s more after each slow_down) until the code is approved, naming
// the first of hep's audiences as the resource. An approved code the issuer
// answers invalid_target for stays unredeemed (the approval did not grant
// that audience), so it tries the next audience at once; the first success
// redeems it. When no audience is granted the sign-in fails.
func (s *Service) pollDevice(
	ctx context.Context,
	profile Profile,
	found endpoints,
	start deviceStart,
	guarded bool,
) (redemption, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Duration(start.ExpiresIn)*time.Second)
	defer cancel()

	interval := time.Duration(start.Interval) * time.Second
	if interval <= 0 {
		interval = 5 * time.Second
	}

	audiences := profile.sessionAudiences()
	next := 0

	var refused []string

	for wait := true; ; {
		if wait {
			if err := s.Sleep(ctx, interval); err != nil {
				return redemption{}, deviceWaitError(err)
			}
		}

		wait = true
		audience := audiences[next]

		tokens, status, finish, err := s.pollToken(ctx, profile, found.Token, url.Values{
			"grant_type": {deviceGrant}, "device_code": {start.DeviceCode}, "client_id": {profile.deviceClient()},
			"resource": {audience.Resource},
		}, guarded)
		if err != nil {
			return redemption{}, err
		}

		switch {
		case status == http.StatusOK:
			return redemption{tokens: tokens, audience: audience, refused: refused, finish: finish}, nil
		case tokens.Error == "invalid_target":
			if profile.product != nil {
				return redemption{}, errNotGranted(profile, audience)
			}

			refused = append(refused, audience.ID)

			if next++; next == len(audiences) {
				return redemption{}, exit.New(exit.Auth, "the workspace you approved grants hep none of its "+
					"products; turn one on in the workspace and run `hep login --env "+profile.Name+"` again")
			}

			wait = false
		case tokens.Error == "authorization_pending":
		case tokens.Error == "slow_down":
			interval += 5 * time.Second
		case tokens.Error == "access_denied":
			return redemption{}, exit.New(exit.Auth, "the sign-in was refused at the approval page")
		case tokens.Error == "expired_token":
			return redemption{}, deviceWaitError(context.DeadlineExceeded)
		default:
			return redemption{}, profile.issuerError("finish the sign-in", status, tokens.Error)
		}
	}
}

func deviceWaitError(err error) error {
	if errors.Is(err, context.DeadlineExceeded) {
		return exit.New(exit.Auth, "the sign-in code expired before it was approved; run the command again")
	}

	return err
}

// A verified sign-in must have the lock before the exchange can mint a grant.
// Release it on an unsuccessful poll: the person approves and waits outside
// the lock. On success the caller takes it to stage the revocation handle.
func (s *Service) pollToken(
	ctx context.Context, profile Profile, address string, form url.Values, guarded bool,
) (_ tokenResponse, status int, finish func(), _ error) {
	var end func()

	if guarded {
		unlock, err := s.lockSession(ctx, profile)
		if err != nil {
			return tokenResponse{}, 0, nil, deviceWaitError(err)
		}

		if err = ctx.Err(); err != nil {
			unlock()

			return tokenResponse{}, 0, nil, deviceWaitError(err)
		}

		release := exit.Hold()
		end = func() {
			unlock()
			release()
		}

		defer func() {
			if finish == nil {
				end()
			}
		}()

		// The issuer may already have redeemed the code when cancellation
		// arrives. Give its response and the keyring write time to finish.
		exchange, cancel := context.WithTimeout(context.WithoutCancel(ctx), tokenTimeout)
		defer cancel()

		ctx = exchange
	}

	body, status, err := s.postForm(ctx, address, form)
	if err != nil {
		return tokenResponse{}, 0, nil, fmt.Errorf("finish the sign-in: %w", err)
	}

	var tokens tokenResponse
	if sonic.Unmarshal(body, &tokens) != nil {
		return tokenResponse{}, 0, nil, profile.issuerError("finish the sign-in", status, "")
	}

	if status != http.StatusOK {
		return tokens, status, nil, nil
	}

	if !tokens.valid() {
		return tokenResponse{}, 0, nil, errors.New("finish the sign-in: the issuer's tokens are incomplete")
	}

	return tokens, status, end, nil
}

// refresh trades refreshToken for an access token for audience and the
// refresh token's successor. invalid_grant means the sign-in is over
// (errSignedOut); invalid_target that it does not grant audience
// (errNotGranted), and the issuer rotated nothing.
func (s *Service) refresh(
	ctx context.Context,
	profile Profile,
	client, refreshToken string,
	audience Audience,
) (tokenResponse, error) {
	found, err := s.discover(ctx, profile)
	if err != nil {
		return tokenResponse{}, err
	}

	body, status, err := s.postForm(ctx, found.Token, url.Values{
		"grant_type": {"refresh_token"}, "refresh_token": {refreshToken}, "client_id": {client},
		"resource": {audience.Resource},
	})
	if err != nil {
		return tokenResponse{}, fmt.Errorf("refresh the sign-in: %w", err)
	}

	var tokens tokenResponse

	parseErr := sonic.Unmarshal(body, &tokens)

	switch {
	case status == http.StatusOK && parseErr == nil && tokens.AccessToken != "" && tokens.ExpiresIn > 0:
		return tokens, nil
	case tokens.Error == "invalid_grant":
		return tokenResponse{}, errSignedOut(profile)
	case tokens.Error == "invalid_target":
		return tokenResponse{}, errNotGranted(profile, audience)
	case status == http.StatusOK:
		return tokenResponse{}, errors.New("refresh the sign-in: the issuer's tokens are incomplete")
	default:
		return tokenResponse{}, profile.issuerError("refresh the sign-in", status, tokens.Error)
	}
}

// revoke ends the sign-in behind refreshToken (RFC 7009). The issuer answers
// 200 for unknown and already revoked tokens.
func (s *Service) revoke(ctx context.Context, profile Profile, client, refreshToken string) error {
	found, err := s.discover(ctx, profile)
	if err != nil {
		return err
	}

	body, status, err := s.postForm(ctx, found.Revocation, url.Values{
		"client_id": {client}, "token": {refreshToken}, "token_type_hint": {"refresh_token"},
	})
	if err != nil {
		return fmt.Errorf("sign out at the issuer: %w", err)
	}

	if status != http.StatusOK {
		return profile.issuerError("sign out at the issuer", status, oauthError(body))
	}

	return nil
}

func (p Profile) issuerError(action string, status int, code string) error {
	if p.product == nil {
		return issuerError(action, status, code)
	}

	// An unexpected response may echo a credential even in its OAuth error code.
	err := issuerError(action, status, "")

	switch code {
	case "invalid_client", "unauthorized_client", "access_denied", "invalid_target":
		return exit.With(exit.Auth, err)
	default:
		if status == http.StatusUnauthorized || status == http.StatusForbidden {
			return exit.With(exit.Auth, err)
		}

		return err
	}
}

func (t *tokenResponse) valid() bool {
	return t.AccessToken != "" && t.RefreshToken != "" && t.ExpiresIn > 0 && strings.EqualFold(t.TokenType, "Bearer")
}

// deviceName labels the session in the account console: the host name, cut
// to what the issuer keeps.
func (s *Service) deviceName() string {
	if s.Hostname == nil {
		return ""
	}

	name, err := s.Hostname()
	if err != nil {
		return ""
	}

	name = strings.TrimSpace(name)
	for len(name) > maxDeviceName {
		_, size := utf8.DecodeLastRuneInString(name)
		name = name[:len(name)-size]
	}

	return name
}

// Claims are the display claims of a token: decoded without verification,
// only to show who is signed in (the gateway verifies the token).
type Claims struct {
	Subject   string `json:"sub"`
	Email     string `json:"email"`
	Workspace string `json:"wid"`
	SessionID string `json:"sid"`
	ClientID  string `json:"client_id"`
	Expires   int64  `json:"exp"`
}

// decodeClaims reads a JWT's payload; anything else is no claims.
func decodeClaims(token string) Claims {
	var claims Claims

	_, rest, found := strings.Cut(token, ".")
	payload, _, valid := strings.Cut(rest, ".")

	if !found || !valid {
		return claims
	}

	body, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(payload, "="))
	if err != nil || sonic.Unmarshal(body, &claims) != nil {
		return Claims{}
	}

	claims.Subject, claims.Email = Clean(claims.Subject, maxClaim), Clean(claims.Email, maxClaim)
	claims.Workspace, claims.SessionID = Clean(claims.Workspace, maxClaim), Clean(claims.SessionID, maxClaim)
	claims.ClientID = Clean(claims.ClientID, maxClaim)

	return claims
}

// maxClaim bounds a display claim hep keeps and prints.
const maxClaim = 128

// Clean makes text from the issuer, a token or another program safe to
// print: no control, format or bidirectional characters (they could rewrite
// the terminal or disguise what is shown), at most limit bytes.
func Clean(text string, limit int) string {
	var b strings.Builder

	for _, r := range text {
		if r == utf8.RuneError || unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			continue
		}

		if b.Len()+utf8.RuneLen(r) > limit {
			break
		}

		b.WriteRune(r)
	}

	return b.String()
}
