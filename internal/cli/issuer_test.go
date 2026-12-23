package cli_test

import (
	"encoding/base64"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bytedance/sonic"
	"github.com/google/uuid"
	"github.com/puzpuzpuz/xsync/v4"

	"github.com/hepdevorg/hep-cli/internal/credentials"
	"github.com/hepdevorg/hep-cli/internal/gateway"
)

// The audiences of hep's sign-in for --env qa, in the issuer's registry
// order (accounts ADR 0014).
const (
	gatewayAudience   = "hepg-data"
	hepmAudience      = "hepm-data"
	registryAudience  = "heps-api"
	flowsAudience     = "hepw-api"
	todoAudience      = "hept-api"
	approvalsAudience = "hepa-api"
	publishAudience   = "hepf-api"
	chatAudience      = "hepy-api"
	brainAudience     = "brains-api"
	// accountsAudience is the only resource at human sign-in.
	accountsAudience = "hepaccount-api"
	byokAudience     = "hepg-byok"
)

var hepAudiences = []string{
	gatewayAudience, hepmAudience, registryAudience, flowsAudience,
	todoAudience, approvalsAudience, publishAudience, chatAudience, brainAudience,
}

// fakeIssuer is the hepaccount customer issuer on the fixture gateway's
// origin, as it serves the device client hep: discovery, the device grant
// whose redemption names a resource, one rotating refresh token that mints
// for one granted audience per refresh, and revocation. Access tokens are
// unsigned JWTs carrying the display claims, the audience and its scope.
type fakeIssuer struct {
	t *testing.T
	// presented records every refresh token presented, so reused counts a
	// token presented twice (two refreshes not serialized by hep's lock).
	presented *xsync.Map[string, struct{}]
	base      string
	// pending is how many device polls answer authorization_pending first.
	pending atomic.Int64
	polls   atomic.Int64
	// deny answers the device grant with access_denied.
	deny atomic.Bool
	// ttl is the access token lifetime in seconds (900 when zero).
	ttl atomic.Int64
	// offset moves the issuer's clock (nanoseconds), with the fixture's.
	offset atomic.Int64
	// issued numbers the tokens; current is the refresh token still valid,
	// previous the one it replaced and answer what that refresh returned
	// (the 30-second reuse grace returns its successor again).
	issued, current, previous atomic.Int64
	answer                    atomic.Pointer[map[string]any]
	ended                     atomic.Bool
	// dropRefresh is how many refresh answers to lose after rotating.
	dropRefresh atomic.Int64
	// revokeStatus, when set, is the revocation endpoint's answer.
	revokeStatus atomic.Int64
	// verifyBase, userCode, subject and workspace replace what the issuer
	// hands out.
	verifyBase, userCode, subject, workspace atomic.Pointer[string]
	wrongWorkspace                           atomic.Pointer[string]
	// refused lists resources the issuer currently denies.
	refused atomic.Pointer[[]string]
	// The last form posted to each endpoint.
	deviceForm, refreshForm, revokeForm atomic.Pointer[url.Values]
	// resources are the resources of every token request, in order, and
	// revoked every token revoked.
	resources, revoked         atomic.Pointer[[]string]
	refreshes, revokes, reused atomic.Int64
	redemptions                atomic.Int64
	// onRefresh, when set, runs as each refresh arrives, before it is
	// answered.
	onRefresh atomic.Pointer[func()]
	// revokeHangs makes revocation answer only when the client gives up.
	revokeHangs atomic.Bool
	// codexDevice is how the issuer answers Codex's client on the device grant:
	// allowed (empty), "refused" as an issuer without the grant, or "down".
	codexDevice atomic.Pointer[string]
	// codexDeviceStarts counts the device sign-ins started for Codex.
	codexDeviceStarts atomic.Int64
	// revokeStatusOf, when set, decides each revocation's answer instead of
	// revokeStatus (0: confirmed).
	revokeStatusOf atomic.Pointer[func() int64]
}

const (
	issuerSubject   = "user_01"
	issuerEmail     = "dev@example.test"
	issuerWorkspace = acmeWorkspace
	userCode        = "ABCD-EFGH"
)

func newFakeIssuer(t *testing.T) *fakeIssuer {
	t.Helper()

	return &fakeIssuer{t: t, presented: xsync.NewMap[string, struct{}]()}
}

func (i *fakeIssuer) clock() time.Time { return time.Now().Add(time.Duration(i.offset.Load())) }

func or(value *string, fallback string) string {
	if value != nil {
		return *value
	}

	return fallback
}

// refuse changes which resources the issuer currently denies.
func (i *fakeIssuer) refuse(audiences ...string) { i.refused.Store(&audiences) }

// granted reports whether a refresh currently mints for audience.
func (i *fakeIssuer) granted(audience string) bool {
	refused := i.refused.Load()

	return (slices.Contains(hepAudiences, audience) || audience == accountsAudience || audience == byokAudience) &&
		(refused == nil || !slices.Contains(*refused, audience))
}

// appendTo appends value to the list in list.
func appendTo(list *atomic.Pointer[[]string], value string) {
	for {
		current := list.Load()

		var next []string
		if current != nil {
			next = slices.Clone(*current)
		}

		next = append(next, value)

		if list.CompareAndSwap(current, &next) {
			return
		}
	}
}

func listOf(list *atomic.Pointer[[]string]) []string {
	if current := list.Load(); current != nil {
		return *current
	}

	return nil
}

// serve answers the issuer's routes; false for any other path.
func (i *fakeIssuer) serve(w http.ResponseWriter, r *http.Request) bool {
	switch r.URL.Path {
	case "/.well-known/openid-configuration":
		i.json(w, http.StatusOK, map[string]any{
			"issuer":                        i.base,
			"authorization_endpoint":        i.base + "/oauth/authorize",
			"token_endpoint":                i.base + "/oauth/token",
			"device_authorization_endpoint": i.base + "/oauth/device_authorization",
			"revocation_endpoint":           i.base + "/oauth/revoke",
		})
	case "/oauth/device_authorization":
		form := i.form(r)
		if form.Get("client_id") == gateway.CodexClient {
			i.codexDeviceGrant(w, form)

			return true
		}

		i.deviceForm.Store(&form)

		if form.Get("client_id") == gateway.HepClient && form.Get("resource") != accountsAudience {
			i.json(w, http.StatusBadRequest, map[string]any{"error": "invalid_target"})

			return true
		}

		code, verify := or(i.userCode.Load(), userCode), or(i.verifyBase.Load(), i.base)
		i.json(w, http.StatusOK, map[string]any{
			"device_code": "dc-1", "user_code": code, "verification_uri": verify + "/device",
			"verification_uri_complete": verify + "/device?user_code=" + code, "expires_in": 600, "interval": 1,
		})
	case "/oauth/token":
		i.token(w, i.form(r))
	case "/oauth/revoke":
		form := i.form(r)
		i.revokeForm.Store(&form)
		i.revokes.Add(1)
		appendTo(&i.revoked, form.Get("token"))

		if i.revokeHangs.Load() {
			<-r.Context().Done()

			return true
		}

		status := i.revokeStatus.Load()
		if decide := i.revokeStatusOf.Load(); decide != nil {
			status = (*decide)()
		}

		if status != 0 {
			w.WriteHeader(int(status))

			return true
		}

		if form.Get("token") == i.refreshToken() {
			i.ended.Store(true)
		}

		i.json(w, http.StatusOK, map[string]any{})
	default:
		return false
	}

	return true
}

func (i *fakeIssuer) token(w http.ResponseWriter, form url.Values) {
	resource := form.Get("resource")
	appendTo(&i.resources, resource)

	switch form.Get("grant_type") {
	case "urn:ietf:params:oauth:grant-type:device_code":
		switch {
		case i.deny.Load():
			i.json(w, http.StatusBadRequest, map[string]any{"error": "access_denied"})
		case i.polls.Add(1) <= i.pending.Load():
			i.json(w, http.StatusBadRequest, map[string]any{"error": "authorization_pending"})
		case !i.granted(resource) || form.Get("client_id") == gateway.HepClient && resource != accountsAudience:
			i.json(w, http.StatusBadRequest, map[string]any{"error": "invalid_target"})
		default:
			i.redemptions.Add(1)
			i.ended.Store(false)
			i.answer.Store(nil)
			i.json(w, http.StatusOK, i.mint(form.Get("client_id"), resource, or(i.workspace.Load(), issuerWorkspace)))
		}
	case "refresh_token":
		i.refreshForm.Store(&form)
		i.refreshes.Add(1)

		if hook := i.onRefresh.Load(); hook != nil {
			(*hook)()
		}

		presented := form.Get("refresh_token")
		if _, seen := i.presented.LoadOrStore(presented, struct{}{}); seen {
			i.reused.Add(1)
		}

		answer := i.answer.Load()

		workspace := form.Get("workspace_id")
		if form.Get("client_id") == gateway.HepClient && resource != accountsAudience &&
			uuid.Validate(workspace) != nil {
			i.t.Error("a product refresh omitted the workspace UUID")
		}

		workspace = or(i.wrongWorkspace.Load(), workspace)

		switch {
		case i.ended.Load():
			i.json(w, http.StatusBadRequest, map[string]any{"error": "invalid_grant"})
		case presented == i.refreshToken() && !i.granted(resource):
			// Not a grant of this sign-in: nothing rotates.
			i.json(w, http.StatusBadRequest, map[string]any{"error": "invalid_target"})
		case presented == i.refreshToken():
			i.previous.Store(i.current.Load())
			fresh := i.mint(form.Get("client_id"), resource, workspace)
			i.answer.Store(&fresh)
			i.send(w, fresh)
		case answer != nil && presented == "rt-"+strconv.FormatInt(i.previous.Load(), 10) &&
			i.granted(resource):
			// The reuse grace: the same successor, with an access token for
			// the resource this retry names.
			again := maps.Clone(*answer)
			again["access_token"] = i.accessToken(form.Get("client_id"), resource, workspace, i.current.Load())
			i.send(w, again)
		default:
			// Replaying a rotated token ends the sign-in.
			i.ended.Store(true)
			i.json(w, http.StatusBadRequest, map[string]any{"error": "invalid_grant"})
		}
	default:
		i.json(w, http.StatusBadRequest, map[string]any{"error": "unsupported_grant_type"})
	}
}

// send answers a refresh, or loses the answer (dropRefresh).
func (i *fakeIssuer) send(w http.ResponseWriter, answer map[string]any) {
	if i.dropRefresh.Add(-1) >= 0 {
		hijacker, ok := w.(http.Hijacker)
		if !ok {
			i.t.Error("the test server cannot drop an answer")

			return
		}

		conn, _, err := hijacker.Hijack()
		if err != nil {
			i.t.Error(err)

			return
		}

		if err = conn.Close(); err != nil {
			i.t.Error(err)
		}

		return
	}

	i.json(w, http.StatusOK, answer)
}

func (i *fakeIssuer) lifetime() int64 {
	if ttl := i.ttl.Load(); ttl != 0 {
		return ttl
	}

	return 900
}

// mint issues the next refresh token and an access token for resource.
func (i *fakeIssuer) mint(client, resource, workspace string) map[string]any {
	n := i.issued.Add(1)
	i.current.Store(n)

	return map[string]any{
		"access_token": i.accessToken(
			client,
			resource,
			workspace,
			n,
		),
		"token_type":    "Bearer",
		"expires_in":    i.lifetime(),
		"refresh_token": "rt-" + strconv.FormatInt(n, 10),
	}
}

// accessToken is the n-th access token for resource: the grant's scope plus
// mcp for an MCP resource.
func (i *fakeIssuer) accessToken(client, resource, workspace string, n int64) string {
	scope := "openid profile email"
	if resource == hepmAudience {
		scope += " mcp"
	}

	sid := "ds_01"
	if resource != accountsAudience {
		sid = "workspace-" + workspace
	}

	claims := map[string]any{
		"sub": or(
			i.subject.Load(),
			issuerSubject,
		),
		"email":     issuerEmail,
		"sid":       sid,
		"client_id": client,
		"aud":       resource,
		"scope":     scope,
		"exp":       i.clock().Add(time.Duration(i.lifetime()) * time.Second).Unix(),
	}

	if workspace != "" {
		claims["wid"] = workspace
	}

	payload, err := sonic.Marshal(claims)
	if err != nil {
		panic(err)
	}

	encode := base64.RawURLEncoding.EncodeToString

	return encode([]byte(`{"alg":"none","typ":"at+jwt"}`)) + "." + encode(payload) + ".sig" + strconv.FormatInt(n, 10)
}

// tokenClaims are the claims tests check on an access token.
type tokenClaims struct {
	Workspace string `json:"wid"`
	Audience  string `json:"aud"`
	Scope     string `json:"scope"`
	ClientID  string `json:"client_id"`
	Exp       int64  `json:"exp"`
}

func claimsOf(token string) (tokenClaims, bool) {
	var claims tokenClaims

	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return claims, false
	}

	body, err := base64.RawURLEncoding.DecodeString(parts[1])

	return claims, err == nil && sonic.Unmarshal(body, &claims) == nil
}

// validAccess reports whether auth is a Bearer access token this issuer
// issued for audience that has not expired and whose session was not
// revoked.
func (i *fakeIssuer) validAccess(auth, audience string) bool {
	token, ok := strings.CutPrefix(auth, "Bearer ")
	if !ok || i.ended.Load() {
		return false
	}

	claims, ok := claimsOf(token)

	return ok && claims.Audience == audience && claims.Exp > i.clock().Unix()
}

// refreshToken is the refresh token the issuer accepts now.
func (i *fakeIssuer) refreshToken() string { return "rt-" + strconv.FormatInt(i.current.Load(), 10) }

func (i *fakeIssuer) form(r *http.Request) url.Values {
	if err := r.ParseForm(); err != nil {
		i.t.Error(err)
	}

	return r.PostForm
}

func (i *fakeIssuer) json(w http.ResponseWriter, status int, value any) {
	body, err := sonic.Marshal(value)
	if err != nil {
		i.t.Error(err)
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)

	if _, err = w.Write(body); err != nil {
		i.t.Error(err)
	}
}

// session is hep's stored sign-in for qa, "" when none.
func (f *fixture) session() string {
	return f.ring.secrets[credentials.Service+"/session-qa.hep.dev"]
}

// cachedToken is hep's cached access token for the audience id for qa, ""
// when none.
func (f *fixture) cachedToken(id string) string {
	return f.ring.secrets[credentials.Service+"/session-qa.hep.dev-"+id]
}

// pendingRevoke is hep's record of replaced sign-ins still to revoke for qa, "" when none.
func (f *fixture) pendingRevoke() string {
	return f.ring.secrets[credentials.Service+"/session-qa.hep.dev-revoke"]
}

// shift moves the clock of hep and of the issuer by d from now.
func (f *fixture) shift(d time.Duration) {
	f.now = func() time.Time { return time.Now().Add(d) }
	f.issuer.offset.Store(int64(d))
}

// statusFile is the status file (relative to home) of harness's extension
// installed in dir (relative to home).
func (f *fixture) statusFile(harness, dir string) string {
	path := gateway.StatusFile(f.path(".config/hep"), gateway.Profile{Name: "qa"}, harness, f.path(dir))

	return strings.TrimPrefix(path, f.home+"/")
}

// ranMatching reports whether one harness command hep ran contains every
// fragment.
func (f *fixture) ranMatching(fragments ...string) bool {
	return slices.ContainsFunc(*f.ran, func(command string) bool {
		for _, fragment := range fragments {
			if !strings.Contains(command, fragment) {
				return false
			}
		}

		return true
	})
}

// codexDeviceGrant answers Codex's client as accounts does: the grant is
// checked before the scope, and only a valid scope starts a sign-in.
func (i *fakeIssuer) codexDeviceGrant(w http.ResponseWriter, form url.Values) {
	switch or(i.codexDevice.Load(), "") {
	case "down":
		w.WriteHeader(http.StatusServiceUnavailable)
	case "refused":
		i.json(w, http.StatusBadRequest, map[string]any{"error": "unauthorized_client"})
	default:
		if !slices.Contains(strings.Fields(form.Get("scope")), "openid") {
			i.json(w, http.StatusBadRequest, map[string]any{"error": "invalid_scope"})

			return
		}

		i.codexDeviceStarts.Add(1)
		w.WriteHeader(http.StatusOK)
	}
}

// login runs `hep login` and requires it to succeed.
func (f *fixture) login(args ...string) (stdout, stderr string) {
	f.t.Helper()

	stdout, stderr, code := f.run("", append([]string{"login"}, args...)...)
	if code != 0 {
		f.t.Fatalf("login = %d, %q, %q", code, stdout, stderr)
	}

	return stdout, stderr
}
