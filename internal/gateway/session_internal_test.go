package gateway

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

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

func TestHumanSessionDoesNotUseAnotherClient(t *testing.T) {
	t.Parallel()

	service, _, profile := markedService(t)
	session := &Session{
		Version: sessionVersion, ID: "session-1", Issuer: profile.Issuer,
		ClientID: "another-client", RefreshToken: "fixture-refresh-token",
	}

	if _, err := service.saveSession(profile, session, false); err != nil {
		t.Fatal(err)
	}

	if _, err := service.Mint(t.Context(), profile, AudienceBrain, "", ""); exit.CodeOf(err) != exit.Auth ||
		!strings.Contains(err.Error(), "hep login --env qa") {
		t.Fatalf("the shared session accepted a machine credential or gave no remedy: %v", err)
	}
}

func TestHumanSignInStrictIssuer(t *testing.T) {
	t.Parallel()

	const echoed = "fixture_secret_that_looks_like_an_oauth_error"

	issuer := httptest.NewUnstartedServer(nil)
	base := "http://" + issuer.Listener.Addr().String()

	issuer.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, err := w.Write([]byte(`{"issuer":"` + echoed + `","token_endpoint":"` + base +
			`/token","device_authorization_endpoint":"` + base + `/device","revocation_endpoint":"` + base + `/revoke"}`))
		if err != nil {
			t.Error(err)
		}
	})
	issuer.Start()
	t.Cleanup(issuer.Close)

	profile := Profile{Name: "qa", Issuer: issuer.URL}
	service := &Service{HTTP: issuer.Client()}

	_, err := service.discover(t.Context(), profile)
	if err == nil || !strings.Contains(err.Error(), "does not match the configured hepos issuer") ||
		strings.Contains(err.Error(), echoed) {
		t.Fatal("discovery did not reject the wrong issuer without echoing the response")
	}

	err = issuerError("refresh the sign-in", http.StatusForbidden, echoed)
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
		HTTP:         issuer.Client(),
		Now:          time.Now,
		SessionStore: credentials.New(mapRing{}, dir+"/credentials"),
		SessionDir:   dir,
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
		HTTP:         issuer.Client(),
		Now:          time.Now,
		SessionStore: credentials.New(mapRing{}, dir+"/credentials"),
		SessionDir:   dir,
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
	}, credentials.InKeyring)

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
		HTTP:         issuer.Client(),
		Now:          time.Now,
		SessionStore: credentials.New(mapRing{}, dir+"/credentials"),
		SessionDir:   dir,
	}
	profile := Profile{Name: "qa", Issuer: issuer.URL}

	for _, replaced := range []*Session{
		{ID: "active", RefreshToken: "rt-active", Issuer: issuer.URL},
		{ID: "old", RefreshToken: "rt-old", Issuer: issuer.URL},
		{ID: "elsewhere", RefreshToken: "rt-elsewhere", Issuer: "https://other.example"},
	} {
		if err := service.keepForRevoke(profile, replaced); err != nil {
			t.Fatal(err)
		}
	}

	if err := service.revokePending(context.Background(), profile, "active", time.Second); err != nil {
		t.Fatal(err)
	}

	if got := revoked.Load(); got == nil || len(*got) != 1 || (*got)[0] != "rt-old" {
		t.Fatalf("revoked %v, want only rt-old", got)
	}

	left, err := service.loadRevokes(profile)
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

	location, err := service.saveSession(
		profile,
		&Session{Version: sessionVersion, ID: "a", ClientID: HepClient, RefreshToken: "rt"},
		false,
	)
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
	service := &Service{Now: time.Now, SessionDir: dir}
	ring := &watchRing{mapRing: mapRing{}, seen: map[string]bool{}}
	ring.marked = service.sessionCredentials().marked
	service.SessionStore = credentials.New(ring, dir+"/credentials")

	return service, ring, Profile{Name: "qa", Issuer: "https://issuer.example"}
}

// TestUnsyncedMarkerIsNotTrusted: a marker whose directory did not sync does not count:
// no keychain write follows it, in this process or in a later one that finds it in place,
// until the directory syncs. A new sign-in is refused meanwhile: only a rotated one
// falls back to the private file (TestUnsyncedMarkerFallsBackToTheFile).
func TestUnsyncedMarkerIsNotTrusted(t *testing.T) {
	t.Parallel()

	service, ring, profile := markedService(t)
	credentialsDir := service.SessionDir + "/credentials"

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

	session := &Session{Version: sessionVersion, ID: "a", ClientID: HepClient, RefreshToken: "rt"}

	if _, err := service.saveSession(profile, session, false); err == nil {
		t.Fatal("a sign-in was saved after its marker failed to sync")
	}

	// A later process finds the marker in place, still unsynced.
	later := &Service{Now: time.Now, SessionDir: service.SessionDir, SessionStore: service.SessionStore}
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
// durable is kept in the private file, never written to the keychain behind that marker, and never lost.
func TestUnsyncedMarkerFallsBackToTheFile(t *testing.T) {
	t.Parallel()

	service, ring, profile := markedService(t)
	credentialsDir := service.SessionDir + "/credentials"
	first := &Session{Version: sessionVersion, ID: "a", ClientID: HepClient, RefreshToken: "rt-1"}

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
	later := &Service{Now: time.Now, SessionDir: service.SessionDir, SessionStore: service.SessionStore}
	rotated := &Session{Version: sessionVersion, ID: "a", ClientID: HepClient, RefreshToken: "rt-2"}

	location, err := later.saveSession(profile, rotated, true)
	if err != nil || location != credentials.InFile {
		t.Fatalf("save with an unsynced marker = %q, %v; want the file", location, err)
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

	if _, err := service.saveSession(
		profile,
		&Session{Version: sessionVersion, ID: "a", ClientID: HepClient, RefreshToken: "rt"},
		false,
	); err != nil {
		t.Fatal(err)
	}

	if err := service.keepForRevoke(profile, &Session{ID: "old", RefreshToken: "rt-old"}); err != nil {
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

	if _, err := service.saveSession(
		profile,
		&Session{Version: sessionVersion, ID: "a", ClientID: HepClient, RefreshToken: "rt"},
		false,
	); err != nil {
		t.Fatal(err)
	}

	if err := service.keepForRevoke(profile, &Session{ID: "old", RefreshToken: "rt-old"}); err != nil {
		t.Fatal(err)
	}

	ring.sticky = true

	if err := errors.Join(service.deleteSignIn(profile), service.saveRevokes(profile, nil)); err != nil {
		t.Fatal(err)
	}

	for _, name := range []string{profile.SessionName(), profile.RevokeName()} {
		if !service.sessionCredentials().marked(name) {
			t.Fatalf("the marker of %s, still in the keychain, went", name)
		}
	}

	// Once the keychain no longer holds them, the markers go.
	ring.sticky = false

	if err := errors.Join(service.deleteSignIn(profile), service.saveRevokes(profile, nil)); err != nil {
		t.Fatal(err)
	}

	for _, name := range []string{profile.SessionName(), profile.RevokeName()} {
		if _, err := os.Lstat(service.sessionCredentials().marker(name)); err == nil {
			t.Fatalf("the marker of %s stayed after the keychain confirmed it gone", name)
		}
	}
}

// behindUnsyncedMarker is a sign-in in the keychain, rt-1, whose marker can no
// longer be made durable, and a later process that refreshes it at an issuer
// answering every token request with status and body. sessionFile is where
// the private file of the sign-in would be; ring holds the keychain copy.
func behindUnsyncedMarker(t *testing.T, status int, body string) (
	later *Service, profile Profile, ring *watchRing, sessionFile string,
) {
	t.Helper()

	var issuer *httptest.Server

	issuer = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		var err error

		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			_, err = w.Write([]byte(`{"issuer":"` + issuer.URL + `","token_endpoint":"` + issuer.URL +
				`/oauth/token","revocation_endpoint":"` + issuer.URL + `/oauth/revoke",` +
				`"device_authorization_endpoint":"` + issuer.URL + `/oauth/device_authorization"}`))
		case "/oauth/token":
			w.WriteHeader(status)
			_, err = w.Write([]byte(body))
		default:
			w.WriteHeader(http.StatusNotFound)
		}

		if err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(issuer.Close)

	service, ring, profile := markedService(t)
	profile.Issuer = issuer.URL
	session := &Session{
		Version: sessionVersion, ID: "a", Issuer: issuer.URL, ClientID: HepClient, RefreshToken: "rt-1",
		Workspace: "10000000-0000-4000-8000-000000000001",
	}

	if location, err := service.saveSession(profile, session, false); err != nil || location != credentials.InKeyring {
		t.Fatalf("first save = %q, %v", location, err)
	}

	credentialsDir := service.SessionDir + "/credentials"

	// Without read permission the directory cannot be opened to sync.
	if err := os.Chmod(credentialsDir, 0o300); err != nil { //nolint:gosec // G302: a directory that cannot sync.
		t.Fatal(err)
	}

	t.Cleanup(func() {
		if err := os.Chmod(credentialsDir, 0o700); err != nil { //nolint:gosec // G302: a private directory again.
			t.Error(err)
		}
	})

	later = &Service{
		HTTP: issuer.Client(), Now: time.Now, SessionDir: service.SessionDir, SessionStore: service.SessionStore,
	}

	return later, profile, ring, credentialsDir + "/" + profile.SessionName() + ".secret"
}

// TestRefreshKeepsItsRotatedTokenBehindAnUnsyncedMarker: a refresh whose
// marker cannot be made durable keeps the rotated refresh token in the
// private file, through Mint.
func TestRefreshKeepsItsRotatedTokenBehindAnUnsyncedMarker(t *testing.T) {
	t.Parallel()

	later, profile, _, sessionFile := behindUnsyncedMarker(t, http.StatusOK,
		`{"access_token":"at-2.eyJ3aWQiOiIxMDAwMDAwMC0wMDAwLTQwMDAtODAwMC0wMDAwMDAwMDAwMDEifQ.sig",`+
			`"refresh_token":"rt-rotated","token_type":"Bearer","expires_in":900}`)

	if _, err := later.Mint(t.Context(), profile, AudienceRegistry, "", ""); err != nil {
		t.Fatalf("Mint behind an unsynced marker = %v", err)
	}

	if err := os.Chmod(filepath.Dir(sessionFile), 0o700); err != nil { //nolint:gosec // G302: private again.
		t.Fatal(err)
	}

	body, err := os.ReadFile(sessionFile) //nolint:gosec // G304: the test's own credentials file.
	if err != nil || !strings.Contains(string(body), "rt-rotated") {
		t.Fatalf("the rotated refresh token is not in the private file: %v", err)
	}
}

// TestNotGrantedRefreshRotatesNothing: an issuer that does not grant an
// approved audience rotated nothing, so recording that behind an unsynced
// marker writes no private file and leaves the keychain sign-in as it was.
func TestNotGrantedRefreshRotatesNothing(t *testing.T) {
	t.Parallel()

	later, profile, ring, sessionFile := behindUnsyncedMarker(t, http.StatusBadRequest,
		`{"error":"invalid_target"}`)
	before := ring.mapRing[credentials.Service+"/"+profile.SessionName()]

	if _, err := later.Mint(t.Context(), profile, AudienceRegistry, "", ""); !IsNotGranted(err) {
		t.Fatalf("Mint of an audience the issuer does not grant = %v", err)
	}

	if err := os.Chmod(filepath.Dir(sessionFile), 0o700); err != nil { //nolint:gosec // G302: private again.
		t.Fatal(err)
	}

	if _, err := os.Lstat(sessionFile); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a refresh that rotated nothing wrote the private file: %v", err)
	}

	if ring.mapRing[credentials.Service+"/"+profile.SessionName()] != before {
		t.Fatal("the keychain sign-in changed")
	}
}
