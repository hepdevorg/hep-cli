package keyrequest_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/hepdevorg/hep-cli/pkg/accounts"
	"github.com/hepdevorg/hep-cli/pkg/accounts/keyrequest"
)

const (
	requestID = "0d9f3f6e-5f0c-4c53-9d0a-0c6a3c1d8f11"
	pageURL   = "https://app.accounts.example/api-keys/new?request=" + requestID
	created   = `{"id":"` + requestID + `","url":"` + pageURL + `","expires_at":"2026-12-27T14:05:00Z"}`
)

// answering is an Accounts API that answers every request the same way.
func answering(t *testing.T, status int, header, body string) *httptest.Server {
	t.Helper()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if header != "" {
			w.Header().Set("Retry-After", header)
		}

		w.WriteHeader(status)

		if _, err := io.WriteString(w, body); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(server.Close)

	return server
}

// The wire form is the contract with Accounts: a key's request without a
// workspace must leave workspace_id out, since "" or the nil UUID is refused.
func TestCreateSendsTheContract(t *testing.T) {
	t.Parallel()

	workspace := uuid.MustParse("60000000-0000-4000-8000-000000000001")

	for name, test := range map[string]struct {
		workspace uuid.UUID
		want      string
	}{
		"key's own workspace": {uuid.Nil, `{"permissions":["gateway.read","todo.read"]}`},
		"named workspace": {
			workspace,
			`{"permissions":["gateway.read","todo.read"],"workspace_id":"` + workspace.String() + `"}`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				if err != nil || string(body) != test.want || r.Method != http.MethodPost ||
					r.URL.Path != "/v1/key-requests" || r.Header.Get("Authorization") != "Bearer secret" ||
					r.Header.Get("Content-Type") != "application/json" {
					t.Errorf("%s %s %v %s, %v", r.Method, r.URL, r.Header, body, err)
				}

				w.WriteHeader(http.StatusCreated)

				if _, err = io.WriteString(w, created); err != nil {
					t.Error(err)
				}
			}))
			defer server.Close()

			link, err := keyrequest.New(server.URL, server.Client()).Create(context.Background(), "secret",
				keyrequest.Request{Permissions: []string{"gateway.read", "todo.read"}, WorkspaceID: test.workspace})
			if err != nil || link.ID.String() != requestID || link.URL != pageURL ||
				!link.ExpiresAt.Equal(time.Date(2026, 12, 27, 14, 5, 0, 0, time.UTC)) {
				t.Fatalf("link = %+v, %v", link, err)
			}
		})
	}
}

func TestCreateRefusals(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name, retryAfter, body string
		status                 int
		want                   error
	}{
		{"unknown permission", "", `{"code":"invalid_key_request"}`, 400, &accounts.Error{
			Status: 400, Code: keyrequest.InvalidRequest,
		}},
		{"bad token", "", `{"code":"invalid_token"}`, 401, &accounts.Error{Status: 401, Code: accounts.InvalidToken}},
		{"ended", "", `{"code":"session_ended"}`, 401, &accounts.Error{Status: 401, Code: accounts.SessionEnded}},
		{"other credential", "", `{"code":"credential_not_allowed"}`, 403, &accounts.Error{
			Status: 403, Code: accounts.NotInteractive,
		}},
		{"not a member", "", `{"code":"workspace_not_found"}`, 404, &accounts.Error{
			Status: 404, Code: keyrequest.WorkspaceNotFound,
		}},
		{"archived", "", `{"code":"workspace_archived"}`, 409, &accounts.Error{
			Status: 409, Code: keyrequest.WorkspaceArchived,
		}},
		{"rate limited", "42", `{"code":"rate_limited"}`, 429, &accounts.Error{
			Status: 429, Code: accounts.RateLimited, RetryAfter: 42 * time.Second,
		}},
		{"older Accounts", "", `{"type":"about:blank","title":"Not Found","status":404}`, 404, keyrequest.ErrUnsupported},
		{"outage", "", `{"status":503}`, 503, keyrequest.ErrNoAnswer},
		{"garbled", "", `<html>`, 201, keyrequest.ErrNoAnswer},
		{
			"script address", "", `{"id":"` + requestID + `","url":"javascript:alert(1)","expires_at":"2026-12-27T14:05:00Z"}`,
			201, keyrequest.ErrNoAnswer,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			server := answering(t, test.status, test.retryAfter, test.body)
			_, err := keyrequest.New(server.URL, nil).Create(context.Background(), "secret",
				keyrequest.Request{Permissions: []string{"gateway.read"}})

			var want, got *accounts.Error
			if errors.As(test.want, &want) {
				if !errors.As(err, &got) || *got != *want {
					t.Fatalf("Create = %#v, want %#v", err, want)
				}
			} else if !errors.Is(err, test.want) {
				t.Fatalf("Create = %v, want %v", err, test.want)
			}
		})
	}
}

// Go resends a POST and its Authorization on a same-host 307.
func TestCreateNeverFollowsARedirect(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/key-requests" {
			t.Errorf("the credential was sent on to %s", r.URL.Path)

			return
		}

		w.Header().Set("Location", "/elsewhere")
		w.WriteHeader(http.StatusTemporaryRedirect)
	}))
	defer server.Close()

	_, err := keyrequest.New(server.URL, server.Client()).Create(context.Background(), "secret",
		keyrequest.Request{Permissions: []string{"gateway.read"}})

	if refusal, ok := errors.AsType[*accounts.Error](err); !ok || refusal.Status != http.StatusTemporaryRedirect {
		t.Fatalf("Create = %v", err)
	}
}
