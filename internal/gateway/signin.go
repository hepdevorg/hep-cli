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

// hepg's harness sign-in at the hepaccount customer issuer (hep-cli#11,
// accounts ADR 0013): the device authorization grant (RFC 8628) for public
// clients, rotating refresh tokens, and revocation (RFC 7009). The client is
// small and written here rather than taken from golang.org/x/oauth2: that
// package's refresh cannot send the `resource` the issuer expects (RFC 8707),
// it has no revocation, and its errors carry the issuer's response body.
const (
	// HepClient is the issuer client of `hep gateway login` and `token`.
	HepClient = "hep-gateway"
	// CodexClient is Codex's own code + PKCE client (gateway_oauth).
	CodexClient = "hepg-codex"
	// Resource is the audience of every harness access token.
	Resource = "hepg-data"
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
	return exit.With(exit.Auth, signedOut{"the hepos Gateway sign-in for --env " + profile.Name +
		" ended or was revoked; run `hep gateway login --env " + profile.Name + "`"})
}

// errSignedOutMarker matches errSignedOut: the issuer refused the refresh
// token for good (invalid_grant).
var errSignedOutMarker = errors.New("the issuer ended the sign-in")

type signedOut struct{ message string }

func (e signedOut) Error() string { return e.message }

func (signedOut) Is(target error) bool { return target == errSignedOutMarker }

// IsSignedOut reports whether err is the issuer ending the sign-in.
func IsSignedOut(err error) bool { return errors.Is(err, errSignedOutMarker) }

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
		return nil, 0, errors.Join(errNoAnswer, err)
	}

	body, readErr := io.ReadAll(io.LimitReader(response.Body, maxIssuerBody))
	if err = errors.Join(readErr, response.Body.Close()); err != nil {
		return nil, 0, errors.Join(errNoAnswer, err)
	}

	return body, response.StatusCode, nil
}

// errNoAnswer marks a request whose answer hep did not read: the issuer may
// have acted on it (rotated a refresh token) all the same.
var errNoAnswer = errors.New("no answer from the issuer")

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

// deviceSignIn runs the device grant as client: show tells the person the
// code, then it polls until they approve, refuse, or the code expires.
func (s *Service) deviceSignIn(
	ctx context.Context,
	profile Profile,
	client string,
	show func(DeviceCode),
) (tokenResponse, error) {
	var tokens tokenResponse

	found, err := s.discover(ctx, profile)
	if err != nil {
		return tokens, err
	}

	form := url.Values{"client_id": {client}, "scope": {signInScope}, "resource": {Resource}}
	if name := s.deviceName(); name != "" {
		form.Set("hep_device_name", name)
	}

	body, status, err := s.postForm(ctx, found.DeviceAuthorization, form)
	if err != nil {
		return tokens, fmt.Errorf("start the sign-in: %w", err)
	}

	if status != http.StatusOK {
		return tokens, issuerError("start the sign-in", status, oauthError(body))
	}

	var start deviceStart

	if sonic.Unmarshal(body, &start) != nil || start.DeviceCode == "" || start.UserCode == "" || start.ExpiresIn <= 0 {
		return tokens, errors.New("start the sign-in: the issuer's answer is incomplete")
	}

	if !userCodePattern.MatchString(start.UserCode) {
		return tokens, errors.New("start the sign-in: the issuer's user code is not one hep shows")
	}

	// The approval page must be the issuer's own: hep shows its address.
	issuer, _ := secureURL(profile.Issuer)

	verification := start.VerificationURIComplete
	if !sameOrigin(issuer, verification) {
		verification = start.VerificationURI
	}

	page, ok := secureURL(verification)
	if !ok || !sameOrigin(issuer, verification) {
		return tokens, errors.New("start the sign-in: the issuer named no approval page on its own origin")
	}

	show(DeviceCode{URL: page.String(), UserCode: start.UserCode})

	return s.pollDevice(ctx, found, client, start)
}

// pollDevice polls the token endpoint at the issuer's interval (5 s by
// default, 5 s more after each slow_down) until the code is approved.
func (s *Service) pollDevice(
	ctx context.Context,
	found endpoints,
	client string,
	start deviceStart,
) (tokenResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Duration(start.ExpiresIn)*time.Second)
	defer cancel()

	interval := time.Duration(start.Interval) * time.Second
	if interval <= 0 {
		interval = 5 * time.Second
	}

	for {
		if err := s.Sleep(ctx, interval); err != nil {
			if errors.Is(err, context.DeadlineExceeded) {
				return tokenResponse{}, exit.New(exit.Auth, "the sign-in code expired before it was approved; "+
					"run the command again")
			}

			return tokenResponse{}, err
		}

		body, status, err := s.postForm(ctx, found.Token, url.Values{
			"grant_type": {deviceGrant}, "device_code": {start.DeviceCode}, "client_id": {client},
		})
		if err != nil {
			return tokenResponse{}, fmt.Errorf("finish the sign-in: %w", err)
		}

		var tokens tokenResponse
		if sonic.Unmarshal(body, &tokens) != nil {
			return tokenResponse{}, issuerError("finish the sign-in", status, "")
		}

		switch {
		case status == http.StatusOK:
			if !tokens.valid() {
				return tokenResponse{}, errors.New("finish the sign-in: the issuer's tokens are incomplete")
			}

			return tokens, nil
		case tokens.Error == "authorization_pending":
		case tokens.Error == "slow_down":
			interval += 5 * time.Second
		case tokens.Error == "access_denied":
			return tokenResponse{}, exit.New(exit.Auth, "the sign-in was refused at the approval page")
		case tokens.Error == "expired_token":
			return tokenResponse{}, exit.New(exit.Auth, "the sign-in code expired before it was approved; "+
				"run the command again")
		default:
			return tokenResponse{}, issuerError("finish the sign-in", status, tokens.Error)
		}
	}
}

// refresh trades refreshToken for new tokens. invalid_grant means the
// sign-in is over (errSignedOut).
func (s *Service) refresh(ctx context.Context, profile Profile, client, refreshToken string) (tokenResponse, error) {
	found, err := s.discover(ctx, profile)
	if err != nil {
		return tokenResponse{}, err
	}

	body, status, err := s.postForm(ctx, found.Token, url.Values{
		"grant_type": {"refresh_token"}, "refresh_token": {refreshToken}, "client_id": {client},
		"resource": {Resource},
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
	case status == http.StatusOK:
		return tokenResponse{}, errors.New("refresh the sign-in: the issuer's tokens are incomplete")
	default:
		return tokenResponse{}, issuerError("refresh the sign-in", status, tokens.Error)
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
		return issuerError("sign out at the issuer", status, oauthError(body))
	}

	return nil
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
