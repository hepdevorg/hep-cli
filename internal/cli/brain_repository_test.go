package cli_test

import (
	"crypto/rand"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/bytedance/sonic"

	"github.com/hepdevorg/hep-cli/internal/cli"
	"github.com/hepdevorg/hep-cli/internal/exit"
)

const (
	brainRepositoryID     = "40321"
	brainRepositoryItemID = "00000000-0000-7000-8000-000000000001"
	brainCredentialPath   = "/v1/repositories/" + brainRepositoryID + "/render-credentials"
)

func TestBrainRepositoryExportApproval(t *testing.T) {
	env := brainFixture(t, func(w http.ResponseWriter, r *http.Request) {
		wantPath := "/v1/repositories/" + brainRepositoryID + "/exports/" + brainRepositoryItemID
		if r.URL.Path != wantPath {
			t.Errorf("export request path: got %q, want %q", r.URL.Path, wantPath)
		}

		switch r.Method {
		case http.MethodPut:
			var request struct {
				Revision    int64 `json:"revision"`
				Acknowledge bool  `json:"acknowledge_publication"`
			}
			if err := sonic.ConfigDefault.NewDecoder(r.Body).
				Decode(&request); err != nil || request.Revision != 3 ||
				!request.Acknowledge {
				t.Errorf("export approval did not pin the acknowledged revision: %+v (%v)", request, err)
			}
		case http.MethodDelete:
			if r.ContentLength != 0 {
				t.Error("unexpected revoke request body")
			}
		default:
			t.Errorf("unexpected export method %s", r.Method)
		}

		w.WriteHeader(http.StatusNoContent)
	})

	out, _ := brainExecute(
		t,
		env,
		"",
		exit.OK,
		"repository",
		"export-allow",
		brainRepositoryID,
		brainRepositoryItemID,
		"--revision",
		"3",
		"--acknowledge-publication",
	)
	if !strings.Contains(out, "approved") {
		t.Fatalf("approval was not reported: %q", out)
	}

	out, _ = brainExecute(
		t,
		env,
		"",
		exit.OK,
		"repository",
		"export-revoke",
		brainRepositoryID,
		brainRepositoryItemID,
		"--json",
	)
	if !strings.Contains(out, `"changed":true`) {
		t.Fatalf("revocation was not reported: %q", out)
	}
}

func TestBrainRenderCredentialIssue(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	issuedToken := "brv1." + rand.Text()
	env := brainFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != brainCredentialPath || r.Method != http.MethodPost {
			t.Errorf("unexpected issue route: %s %s", r.Method, r.URL)
		}

		var request struct {
			ExpiresAt time.Time `json:"expires_at"`
		}

		want := now.Add(48 * time.Hour)
		if err := sonic.ConfigDefault.NewDecoder(r.Body).
			Decode(&request); err != nil ||
			!request.ExpiresAt.Equal(want) {
			t.Errorf("wrong credential expiry: got %s, want %s (%v)", request.ExpiresAt, want, err)
		}

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		fmt.Fprintf(
			w,
			`{"id":%q,"token":%q,"expires_at":%q}`,
			brainRepositoryItemID,
			issuedToken,
			want.Format(time.RFC3339),
		)
	})
	env.Gateway = &cli.GatewayHooks{Now: func() time.Time { return now }}
	args := []string{"render-credential", "issue", brainRepositoryID, "--expires-in", "48h"}

	out, stderr := brainExecute(t, env, "", exit.OK, args...)
	if out != issuedToken+"\n" || strings.Contains(stderr, issuedToken) ||
		!strings.Contains(stderr, brainRepositoryItemID) {
		t.Fatal("credential did not go exclusively to issue stdout with revocation metadata on stderr")
	}

	out, stderr = brainExecute(t, env, "", exit.OK, append(args, "--json")...)

	var issued struct {
		Token string `json:"token"`
		ID    string `json:"id"`
	}
	if err := sonic.Unmarshal(
		[]byte(out),
		&issued,
	); err != nil || issued.ID != brainRepositoryItemID || issued.Token != issuedToken ||
		strings.Contains(stderr, issuedToken) {
		t.Fatal("structured issuance did not confine the token to stdout")
	}
}

func TestBrainRenderCredentialRevokeAndFreshness(t *testing.T) {
	refusalToken := "brv1." + rand.Text()
	env := brainFixture(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case http.MethodDelete + " " + brainCredentialPath + "/" + brainRepositoryItemID:
			w.WriteHeader(http.StatusNoContent)
		case http.MethodPost + " " + brainCredentialPath:
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(http.StatusPreconditionRequired)
			fmt.Fprintf(w, `{"code":"fresh_authentication_required","detail":%q}`, refusalToken)
		default:
			t.Errorf("unexpected credential route: %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusNotFound)
		}
	})

	out, _ := brainExecute(t, env, "", exit.OK, "render-credential", "revoke", brainRepositoryID, brainRepositoryItemID)
	if !strings.Contains(out, "revoked") {
		t.Fatalf("revocation was not reported: %q", out)
	}

	out, stderr := brainExecute(
		t,
		env,
		"",
		exit.Blocked,
		"render-credential",
		"issue",
		brainRepositoryID,
		"--expires-in",
		"24h",
	)
	if out != "" || strings.Contains(stderr, refusalToken) || !strings.Contains(stderr, "fresh sign-in") {
		t.Fatal("stale authentication should provide a credential-free sign-in instruction")
	}
}

func TestBrainRepositoryInvalidAdminRequests(t *testing.T) {
	env := brainFixture(t, func(w http.ResponseWriter, _ *http.Request) {
		t.Error("invalid command reached the server")
		w.WriteHeader(http.StatusInternalServerError)
	})
	for _, args := range [][]string{
		{"repository", "export-allow", brainRepositoryID, brainRepositoryItemID, "--revision", "3"},
		{"repository", "export-allow", brainRepositoryID, brainRepositoryItemID, "--revision", "0", "--acknowledge-publication"},
		{"repository", "export-revoke", "040321", brainRepositoryItemID},
		{"repository", "export-revoke", brainRepositoryID, "../item"},
		{"render-credential", "issue", "9999999999999999999", "--expires-in", "1h"},
		{"render-credential", "issue", brainRepositoryID, "--expires-in", "721h"},
		{"api", "POST", brainCredentialPath},
	} {
		brainExecute(t, env, "", exit.Usage, args...)
	}

	env.Terminal = func(any) bool { return true }
	brainExecute(t, env, "", exit.Blocked, "render-credential", "issue", brainRepositoryID, "--expires-in", "24h")
}
