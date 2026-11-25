package gateway

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hepdevorg/hep-cli/internal/credentials"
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

	if _, err := service.Mint(ctx, profile, AudienceGateway, ""); err == nil || requests.Load() != 0 {
		t.Fatalf("Mint after cancellation = %v with %d issuer requests", err, requests.Load())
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
