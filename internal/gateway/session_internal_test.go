package gateway

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/hepdevorg/hep-cli/internal/credentials"
	"github.com/hepdevorg/hep-cli/internal/exit"
)

// mapRing is an in-memory OS credential store for one test goroutine.
type mapRing map[string]string

func (m mapRing) Get(service, user string) (string, error) {
	if secret, ok := m[service+"/"+user]; ok {
		return secret, nil
	}

	return "", credentials.ErrNotFound
}

func (m mapRing) Set(service, user, secret string) error {
	m[service+"/"+user] = secret

	return nil
}

func (m mapRing) Delete(service, user string) error {
	delete(m, service+"/"+user)

	return nil
}

func TestApprovalsSessionIsolation(t *testing.T) {
	t.Parallel()

	service, _, aggregate := markedService(t)
	approvals := aggregate.ForApprovals()
	todo := aggregate.ForTodo()
	audience, ok := approvals.Audience(AudienceApprovals)

	if !ok || audience.Resource != "hepa-api" || approvals.deviceClient() != "hepa-cli" ||
		len(approvals.sessionAudiences()) != 1 {
		t.Fatal("the Approvals profile must request only hepa-api as hepa-cli")
	}

	for _, other := range []Profile{aggregate, todo} {
		if _, ok = other.Audience(AudienceApprovals); ok {
			t.Fatal("a non-Approvals sign-in serves Approvals")
		}
	}

	if approvals.SessionName() != "session-approvals-qa" ||
		approvals.TokenName(audience) != "session-approvals-qa-approvals" ||
		approvals.RevokeName() != "session-approvals-qa-revoke" ||
		todo.SessionName() != "session-todo-qa" || aggregate.SessionName() != "session-qa" ||
		(Profile{Name: "prod"}).ForApprovals().SessionName() != "session-approvals-prod" {
		t.Fatal("device credentials must stay isolated by product and environment")
	}

	session := &Session{
		Version: sessionVersion, ID: "session-1", Issuer: approvals.Issuer,
		ClientID: todo.deviceClient(), RefreshToken: "fixture-refresh-token",
	}
	if _, err := service.saveSession(approvals, session, false); err != nil {
		t.Fatal(err)
	}

	if _, _, err := service.LoadSession(approvals); exit.CodeOf(err) != exit.Auth ||
		!strings.Contains(err.Error(), "hep login --product approvals --env qa") {
		t.Fatalf("wrong-client sign-in did not give Approvals login advice: %v", err)
	}

	session.ClientID = approvals.deviceClient()
	if _, err := service.saveSession(approvals, session, false); err != nil {
		t.Fatal(err)
	}

	token := AccessToken{
		Version: sessionVersion, SignIn: session.ID, Token: "fixture-access-token",
		ExpiresAt: service.Now().Add(2 * time.Minute),
	}
	if aggregate.tokenFresh(&token, service.Now()) {
		t.Fatal("a short-lived token must not be fresh enough for the aggregate harness profile")
	}

	service.cacheToken(approvals, audience, &token, false)

	minted, err := service.Mint(t.Context(), approvals, AudienceApprovals, "", "")
	if err != nil || minted == nil || minted.Access.Token != token.Token {
		t.Fatalf("did not reuse a short-lived Approvals token: %v", err)
	}
}

func TestApprovalsStrictIssuer(t *testing.T) {
	t.Parallel()

	const echoed = "fixture_secret_that_looks_like_an_oauth_error"

	issuer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, err := w.Write([]byte(`{"issuer":"` + echoed + `"}`))
		if err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(issuer.Close)

	profile := (Profile{Name: "qa", Issuer: issuer.URL}).ForApprovals()
	service := &Service{HTTP: issuer.Client()}

	_, err := service.discover(t.Context(), profile)
	if err == nil || !strings.Contains(err.Error(), "does not match the configured Approvals issuer") ||
		strings.Contains(err.Error(), echoed) {
		t.Fatal("discovery did not reject the wrong issuer without echoing the response")
	}

	err = profile.issuerError("refresh the sign-in", http.StatusForbidden, echoed)
	if exit.CodeOf(err) != exit.Auth || strings.Contains(err.Error(), echoed) {
		t.Fatal("the issuer error did not keep auth classification and redact the response")
	}
}

func TestIssuerTransportErrorDoesNotEchoLocation(t *testing.T) {
	t.Parallel()

	const echoed = "fixture-refresh-secret"

	issuer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", "/"+echoed+"/%zz")
		w.WriteHeader(http.StatusTemporaryRedirect)
	}))
	t.Cleanup(issuer.Close)

	client := issuer.Client()
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	service := &Service{HTTP: client}

	_, _, err := service.postForm(t.Context(), issuer.URL, nil)
	if !errors.Is(err, errNoAnswer) {
		t.Fatal("malformed issuer redirect did not retain the retry classification")
	}

	if strings.Contains(err.Error(), echoed) || strings.Contains(err.Error(), issuer.URL) {
		t.Fatal("the issuer transport error disclosed a URL or the malformed Location")
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	if _, _, err = service.postForm(ctx, issuer.URL, nil); !errors.Is(err, errNoAnswer) ||
		!errors.Is(err, context.Canceled) || exit.CodeOf(err) != exit.Interrupted {
		t.Fatalf("canceled issuer request lost its classification: %v", err)
	}

	ctx, cancel = context.WithTimeout(t.Context(), 0)
	defer cancel()

	if _, _, err = service.postForm(ctx, issuer.URL, nil); !errors.Is(err, errNoAnswer) ||
		!errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expired issuer request lost its classification: %v", err)
	}
}

func TestRejectedChatSignInKeepsFailedRevocation(t *testing.T) {
	t.Parallel()

	t.Run("during verification", func(t *testing.T) { checkRejectedChatSignIn(t, false) })
	t.Run("during redemption", func(t *testing.T) { checkRejectedChatSignIn(t, true) })
}

func checkRejectedChatSignIn(t *testing.T, cancelOnRedeem bool) {
	t.Helper()

	priorToken, err := newSignInID()
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	var beforeTokens func()
	if cancelOnRedeem {
		beforeTokens = cancel
	}

	issuer, rejectedRevokes := rejectedChatIssuer(t, priorToken, beforeTokens)
	service, _, profile := markedService(t)
	profile = profile.ForChat()
	profile.Issuer = issuer.URL
	service.HTTP = issuer.Client()

	probeWait := chatApprovalLockProbe(t, service, profile)
	waits := 0
	service.Sleep = func(ctx context.Context, _ time.Duration) error {
		probeWait()

		waits++

		return ctx.Err()
	}

	previous := &Session{
		Version: sessionVersion, ID: "prior", Issuer: profile.Issuer,
		ClientID: profile.deviceClient(), RefreshToken: priorToken,
	}
	if _, err := service.saveSession(profile, previous, false); err != nil {
		t.Fatal(err)
	}

	verifyCalls := 0

	signedIn, err := service.SignInVerified(
		ctx,
		profile,
		func(DeviceCode) { probeWait() },
		func(verifyCtx context.Context, token string) error {
			verifyCalls++

			if token != "fixture-rejected-access" {
				t.Fatal("verification did not receive the freshly redeemed access token")
			}

			// The verifier may block until the process is forced to exit.
			// The exact new handle must already be in the keyring when it starts.
			entries, inFile, err := service.loadRevokes(profile)
			if err != nil || inFile || len(entries) != 1 || entries[0].Token != "fixture-rejected-refresh" {
				t.Fatalf("verification began before the new handle reached the keyring: %v", err)
			}

			cancel()

			return verifyCtx.Err()
		},
	)
	if signedIn != nil || !errors.Is(err, context.Canceled) || exit.CodeOf(err) != exit.Interrupted {
		t.Fatalf("interrupted sign-in did not report cancellation: %v", err)
	}

	if _, ok := errors.AsType[*RejectedSignIn](err); !ok {
		t.Fatalf("interrupted sign-in did not report its cleanup: %v", err)
	}

	if waits != 2 || (verifyCalls == 0) != cancelOnRedeem || verifyCalls > 1 {
		t.Fatalf("issuer's pending response or cancellation not honored: waits %d; verification %d", waits, verifyCalls)
	}

	if rejectedRevokes.Load() != 0 {
		t.Fatal("an interrupted grant should be recoverable without waiting on network revocation")
	}

	saved, _, err := service.LoadSession(profile)
	if err != nil || saved == nil || saved.ID != previous.ID || saved.RefreshToken != previous.RefreshToken {
		t.Fatalf("workspace rejection did not preserve the prior sign-in: %v", err)
	}

	if _, location, err := service.Store.Load(profile.RevokeName()); err != nil || location != credentials.InKeyring {
		t.Fatalf("failed revocation was not retained in the OS credential store: %v", err)
	}

	disconnector := &Service{HTTP: service.HTTP, Store: service.Store, Dir: service.Dir}

	unrelated := Profile{Name: "prod", Issuer: profile.Issuer}.ForChat()
	if signedOut, err := disconnector.SignOut(t.Context(), unrelated); signedOut || err != nil {
		t.Fatalf("disconnect crossed environments: %v", err)
	}

	if rejectedRevokes.Load() != 0 {
		t.Fatal("another environment attempted to revoke the rejected grant")
	}

	if _, err := disconnector.SignOut(t.Context(), profile); err == nil {
		t.Fatal("disconnect reported success before the issuer confirmed revocation")
	}

	if _, err := disconnector.SignOut(t.Context(), profile); err != nil {
		t.Fatalf("disconnect did not complete after revocation recovered: %v", err)
	}

	if rejectedRevokes.Load() != 2 {
		t.Fatal("disconnect did not retry revoking the rejected grant")
	}

	if _, _, err := service.Store.Load(profile.RevokeName()); !errors.Is(err, credentials.ErrNotFound) {
		t.Fatalf("confirmed revocation did not clear pending state: %v", err)
	}
}

func TestSessionLockObservesCancellation(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	held, err := lockNamed(t.Context(), dir, "chat-test.lock", "checking cancellation")
	if err != nil {
		t.Fatal(err)
	}
	defer unlock(held)

	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()

	f, err := lockNamed(ctx, dir, "chat-test.lock", "waiting to refresh")
	if !errors.Is(err, context.DeadlineExceeded) {
		if f != nil {
			unlock(f)
		}

		t.Fatalf("expected context deadline for a held credential lock, got %v", err)
	}
}

func chatApprovalLockProbe(t *testing.T, service *Service, profile Profile) func() {
	t.Helper()

	file, err := lockNamed(t.Context(), service.Dir, profile.SessionName()+".lock", "checking the approval wait")
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { unlock(file) })

	unlockProbe := func() {
		if err := unix.Flock(int(file.Fd()), unix.LOCK_UN); err != nil {
			t.Fatal(err)
		}
	}
	unlockProbe()

	return func() {
		if err := unix.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
			t.Fatalf("device approval or a poll interval held the session lock: %v", err)
		}

		unlockProbe()
	}
}

func rejectedChatIssuer(t *testing.T, priorToken string, beforeTokens func()) (*httptest.Server, *atomic.Int32) {
	t.Helper()

	var polls, rejectedRevokes atomic.Int32

	issuer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		addr, ok := r.Context().Value(http.LocalAddrContextKey).(net.Addr)
		if !ok {
			t.Error("OAuth fixture request has no listener address")
			w.WriteHeader(http.StatusInternalServerError)

			return
		}

		origin := "http://" + addr.String()
		status := http.StatusOK

		var body string

		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			body = `{"issuer":"` + origin + `","token_endpoint":"` + origin +
				`/oauth/token","device_authorization_endpoint":"` + origin +
				`/oauth/device","revocation_endpoint":"` + origin + `/oauth/revoke"}`
		case "/oauth/device":
			body = `{"device_code":"fixture-device","user_code":"CHAT-1","verification_uri":"` + origin +
				`/approve","expires_in":600}`
		case "/oauth/token":
			if polls.Add(1) == 1 {
				status, body = http.StatusBadRequest, `{"error":"authorization_pending"}`

				break
			}

			if beforeTokens != nil {
				beforeTokens()
			}

			body = `{"access_token":"fixture-rejected-access","refresh_token":"fixture-rejected-refresh",` +
				`"expires_in":300,"token_type":"Bearer"}`
		case "/oauth/revoke":
			if err := r.ParseForm(); err != nil || r.PostForm.Get("client_id") != "hepy-cli" {
				t.Error("revocation did not use the Chat device client")
				w.WriteHeader(http.StatusBadRequest)

				return
			}

			switch r.PostForm.Get("token") {
			case priorToken:
				w.WriteHeader(http.StatusOK)
			case "fixture-rejected-refresh":
				if rejectedRevokes.Add(1) == 1 {
					w.WriteHeader(http.StatusServiceUnavailable)
				} else {
					w.WriteHeader(http.StatusOK)
				}
			default:
				t.Error("revocation did not use a Chat refresh token")
				w.WriteHeader(http.StatusBadRequest)
			}

			return
		default:
			w.WriteHeader(http.StatusNotFound)

			return
		}

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)

		//nolint:gosec // G705: only the local listener address is interpolated into the JSON fixture.
		if _, err := io.WriteString(w, body); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(issuer.Close)

	return issuer, &rejectedRevokes
}

// TestMintCancelledRefreshesNothing: Mint called with a context already
// cancelled returns before talking to the issuer, so no refresh token is
// rotated (hep-cli#33).
func TestMintCancelledRefreshesNothing(t *testing.T) {
	t.Parallel()

	var requests atomic.Int64

	issuer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(issuer.Close)

	dir := t.TempDir()
	service := &Service{
		HTTP: issuer.Client(), Now: time.Now, Store: credentials.New(mapRing{}, dir+"/credentials"), Dir: dir,
	}
	profile := Profile{Name: "qa", Issuer: issuer.URL}

	// A stored sign-in with no cached access token: it needs a refresh.
	stale := &Session{
		Version: sessionVersion, ID: "s1", Issuer: issuer.URL, ClientID: HepClient, RefreshToken: "rt-1",
	}
	if _, err := service.saveSession(profile, stale, false); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if _, err := service.Mint(ctx, profile, AudienceGateway, "", ""); err == nil || requests.Load() != 0 {
		t.Fatalf("Mint after cancellation = %v with %d issuer requests", err, requests.Load())
	}
}

// TestMintBoundToItsSignIn: Mint bound to one sign-in refuses another
// stored one (ErrSignInChanged) before refreshing it or handing out its
// cached token; Cached does too.
func TestMintBoundToItsSignIn(t *testing.T) {
	t.Parallel()

	var requests atomic.Int64

	issuer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(issuer.Close)

	dir := t.TempDir()
	service := &Service{
		HTTP: issuer.Client(), Now: time.Now, Store: credentials.New(mapRing{}, dir+"/credentials"), Dir: dir,
	}
	profile := Profile{Name: "qa", Issuer: issuer.URL}

	// Another hep's sign-in, s2, replaced s1; s2 needs a refresh.
	other := &Session{
		Version: sessionVersion, ID: "s2", Issuer: issuer.URL, ClientID: HepClient, RefreshToken: "rt-2",
	}
	if _, err := service.saveSession(profile, other, false); err != nil {
		t.Fatal(err)
	}

	if _, err := service.Mint(t.Context(), profile, AudienceRegistry, "s1", ""); !errors.Is(err, ErrSignInChanged) ||
		requests.Load() != 0 {
		t.Fatalf("Mint bound to s1 with s2 stored = %v with %d issuer requests", err, requests.Load())
	}

	// s2's cached token is not handed out either.
	audience, _ := profile.Audience(AudienceRegistry)
	service.cacheToken(profile, audience, &AccessToken{
		Version: sessionVersion, SignIn: "s2", Token: "at-2", ExpiresAt: time.Now().Add(time.Hour),
	}, false)

	if _, err := service.Mint(t.Context(), profile, AudienceRegistry, "s1", ""); !errors.Is(err, ErrSignInChanged) {
		t.Fatalf("Mint bound to s1 with s2's token cached = %v", err)
	}

	if _, err := service.Cached(profile, AudienceRegistry, "s1"); !errors.Is(err, ErrSignInChanged) {
		t.Fatalf("Cached bound to s1 with s2's token cached = %v", err)
	}
}

// TestPendingRevokeSkipsTheActiveSignIn: a replaced sign-in recorded to revoke is never
// revoked while it is still the active one (its replacement was never stored), and one of
// another issuer is never sent to this one; both stay recorded.
func TestPendingRevokeSkipsTheActiveSignIn(t *testing.T) {
	t.Parallel()

	var revoked atomic.Pointer[[]string]

	var issuer *httptest.Server

	issuer = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			w.Header().Set("Content-Type", "application/json")

			_, err := w.Write([]byte(`{"issuer":"` + issuer.URL + `","token_endpoint":"` + issuer.URL +
				`/oauth/token","device_authorization_endpoint":"` + issuer.URL +
				`/oauth/device","revocation_endpoint":"` + issuer.URL + `/oauth/revoke"}`))
			if err != nil {
				t.Error(err)
			}
		case "/oauth/revoke":
			if err := r.ParseForm(); err != nil {
				t.Error(err)
			}

			list := []string{r.PostForm.Get("token")}
			if current := revoked.Load(); current != nil {
				list = append(*current, list...)
			}

			revoked.Store(&list)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(issuer.Close)

	dir := t.TempDir()
	service := &Service{
		HTTP: issuer.Client(), Now: time.Now, Store: credentials.New(mapRing{}, dir+"/credentials"), Dir: dir,
	}
	profile := Profile{Name: "qa", Issuer: issuer.URL}

	for _, replaced := range []*Session{
		{ID: "active", RefreshToken: "rt-active", Issuer: issuer.URL},
		{ID: "old", RefreshToken: "rt-old", Issuer: issuer.URL},
		{ID: "elsewhere", RefreshToken: "rt-elsewhere", Issuer: "https://other.example"},
	} {
		if err := service.keepForRevoke(profile, replaced, false); err != nil {
			t.Fatal(err)
		}
	}

	if err := service.revokePending(context.Background(), profile, "active", time.Second, false); err != nil {
		t.Fatal(err)
	}

	if got := revoked.Load(); got == nil || len(*got) != 1 || (*got)[0] != "rt-old" {
		t.Fatalf("revoked %v, want only rt-old", got)
	}

	left, _, err := service.loadRevokes(profile)
	if err != nil || len(left) != 2 || left[0].Token != "rt-active" || left[1].Token != "rt-elsewhere" {
		t.Fatalf("kept %+v (%v), want rt-active and rt-elsewhere", left, err)
	}
}

// watchRing is a mapRing that records, at each write, whether the secret's keychain marker
// already exists; sticky makes deletions report success without deleting, and probeDown is
// how many probes of the keychain fail before it answers again.
type watchRing struct {
	mapRing
	marked    func(user string) bool
	seen      map[string]bool
	sticky    bool
	probeDown int
}

func (w *watchRing) Get(service, user string) (string, error) {
	if user == "keyring-probe" && w.probeDown > 0 {
		w.probeDown--

		return "", errors.New("the keychain is locked")
	}

	return w.mapRing.Get(service, user)
}

func (w *watchRing) Set(service, user, secret string) error {
	w.seen[user] = w.marked(user)

	return w.mapRing.Set(service, user, secret)
}

func (w *watchRing) Delete(service, user string) error {
	if w.sticky {
		return nil
	}

	return w.mapRing.Delete(service, user)
}

// TestNoUnmarkedKeychainWrite: a keychain that did not answer the probe, then answers the
// write, never gets the secret without its marker: the secret goes to the private file.
func TestNoUnmarkedKeychainWrite(t *testing.T) {
	t.Parallel()

	service, ring, profile := markedService(t)
	ring.probeDown = 1

	location, err := service.saveSession(profile, &Session{Version: sessionVersion, ID: "a", RefreshToken: "rt"},
		true)
	if err != nil {
		t.Fatal(err)
	}

	if marked, written := ring.seen[profile.SessionName()]; written && !marked {
		t.Fatal("the sign-in reached the keychain without its marker")
	}

	if location != credentials.InFile {
		t.Fatalf("stored in %s, want the private file", location)
	}
}

func markedService(t *testing.T) (*Service, *watchRing, Profile) {
	t.Helper()

	dir := t.TempDir()
	service := &Service{Now: time.Now, Dir: dir}
	ring := &watchRing{mapRing: mapRing{}, seen: map[string]bool{}}
	ring.marked = service.keyringMarked
	service.Store = credentials.New(ring, dir+"/credentials")

	return service, ring, Profile{Name: "qa", Issuer: "https://issuer.example"}
}

// TestUnsyncedMarkerIsNotTrusted: a marker whose directory did not sync does not count:
// no keychain write follows it, in this process or in a later one that finds it in place,
// until the directory syncs.
func TestUnsyncedMarkerIsNotTrusted(t *testing.T) {
	t.Parallel()

	service, ring, profile := markedService(t)
	credentialsDir := service.Dir + "/credentials"

	if err := os.Mkdir(credentialsDir, 0o700); err != nil {
		t.Fatal(err)
	}

	// Without read permission the directory cannot be opened to sync.
	if err := os.Chmod(credentialsDir, 0o300); err != nil { //nolint:gosec // G302: a directory that cannot sync.
		t.Fatal(err)
	}

	t.Cleanup(func() {
		if err := os.Chmod(credentialsDir, 0o700); err != nil { //nolint:gosec // G302: a private directory again.
			t.Error(err)
		}
	})

	session := &Session{Version: sessionVersion, ID: "a", RefreshToken: "rt"}

	if _, err := service.saveSession(profile, session, false); err == nil {
		t.Fatal("a sign-in was saved after its marker failed to sync")
	}

	// A later process finds the marker in place, still unsynced.
	later := &Service{Now: time.Now, Dir: service.Dir, Store: service.Store}
	if _, err := later.saveSession(profile, session, false); err == nil {
		t.Fatal("a later process trusted the unsynced marker")
	}

	if _, written := ring.seen[profile.SessionName()]; written {
		t.Fatal("the sign-in reached the keychain behind a marker that may not survive a crash")
	}

	if err := os.Chmod(credentialsDir, 0o700); err != nil { //nolint:gosec // G302: a private directory again.
		t.Fatal(err)
	}

	if location, err := later.saveSession(profile, session, false); err != nil || location != credentials.InKeyring {
		t.Fatalf("save once the marker syncs = %q, %v", location, err)
	}
}

// TestUnsyncedMarkerFallsBackToTheFile: a rotated sign-in whose marker cannot be made
// durable is kept in the private file when file storage is allowed (as for a file-backed
// sign-in), never written to the keychain behind that marker, and never lost.
func TestUnsyncedMarkerFallsBackToTheFile(t *testing.T) {
	t.Parallel()

	service, ring, profile := markedService(t)
	credentialsDir := service.Dir + "/credentials"
	first := &Session{Version: sessionVersion, ID: "a", RefreshToken: "rt-1"}

	if location, err := service.saveSession(profile, first, false); err != nil || location != credentials.InKeyring {
		t.Fatalf("first save = %q, %v", location, err)
	}

	delete(ring.seen, profile.SessionName())

	// Without read permission the directory cannot be opened to sync.
	if err := os.Chmod(credentialsDir, 0o300); err != nil { //nolint:gosec // G302: a directory that cannot sync.
		t.Fatal(err)
	}

	t.Cleanup(func() {
		if err := os.Chmod(credentialsDir, 0o700); err != nil { //nolint:gosec // G302: a private directory again.
			t.Error(err)
		}
	})

	// A later process rotates the refresh token while the marker it finds cannot sync.
	later := &Service{Now: time.Now, Dir: service.Dir, Store: service.Store}
	rotated := &Session{Version: sessionVersion, ID: "a", RefreshToken: "rt-2"}

	location, err := later.saveSession(profile, rotated, true)
	if err != nil || location != credentials.InFile {
		t.Fatalf("save with file storage allowed = %q, %v; want the file", location, err)
	}

	if _, written := ring.seen[profile.SessionName()]; written {
		t.Fatal("the sign-in reached the keychain behind a marker that may not survive a crash")
	}

	if err = os.Chmod(credentialsDir, 0o700); err != nil { //nolint:gosec // G302: a private directory again.
		t.Fatal(err)
	}

	loaded, _, err := later.LoadSession(profile)
	if err != nil || loaded == nil || loaded.RefreshToken != "rt-2" {
		t.Fatalf("the rotated refresh token was lost: %+v, %v", loaded, err)
	}
}

// TestKeychainMarkerBeforeTheWrite: the marker that a secret may be in the keychain exists
// before the keychain holds it, for the sign-in and for the list of sign-ins to revoke.
func TestKeychainMarkerBeforeTheWrite(t *testing.T) {
	t.Parallel()

	service, ring, profile := markedService(t)

	if _, err := service.saveSession(profile, &Session{Version: sessionVersion, ID: "a", RefreshToken: "rt"},
		false); err != nil {
		t.Fatal(err)
	}

	if err := service.keepForRevoke(profile, &Session{ID: "old", RefreshToken: "rt-old"}, false); err != nil {
		t.Fatal(err)
	}

	for _, name := range []string{profile.SessionName(), profile.RevokeName()} {
		if marked, written := ring.seen[name]; !written || !marked {
			t.Fatalf("%s reached the keychain before its marker (written %v)", name, written)
		}
	}
}

// TestKeychainMarkerStaysUntilAbsent: a deletion the keychain reports but does not carry
// out leaves the marker: only a keychain that answers that it holds no such secret clears
// it.
func TestKeychainMarkerStaysUntilAbsent(t *testing.T) {
	t.Parallel()

	service, ring, profile := markedService(t)

	if _, err := service.saveSession(profile, &Session{Version: sessionVersion, ID: "a", RefreshToken: "rt"},
		false); err != nil {
		t.Fatal(err)
	}

	if err := service.keepForRevoke(profile, &Session{ID: "old", RefreshToken: "rt-old"}, false); err != nil {
		t.Fatal(err)
	}

	ring.sticky = true

	if err := errors.Join(service.deleteSignIn(profile), service.saveRevokes(profile, nil, false)); err != nil {
		t.Fatal(err)
	}

	for _, name := range []string{profile.SessionName(), profile.RevokeName()} {
		if !service.keyringMarked(name) {
			t.Fatalf("the marker of %s, still in the keychain, went", name)
		}
	}

	// Once the keychain no longer holds them, the markers go.
	ring.sticky = false

	if err := errors.Join(service.deleteSignIn(profile), service.saveRevokes(profile, nil, false)); err != nil {
		t.Fatal(err)
	}

	for _, name := range []string{profile.SessionName(), profile.RevokeName()} {
		if _, err := os.Lstat(service.keyringMarker(name)); err == nil {
			t.Fatalf("the marker of %s stayed after the keychain confirmed it gone", name)
		}
	}
}
