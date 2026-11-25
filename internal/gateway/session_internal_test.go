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
