package cli_test

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/hepdevorg/hep-cli/internal/credentials"
	"github.com/hepdevorg/hep-cli/internal/exit"
)

const (
	chooserLabel    = "hep Chat device"
	chooserSession  = "60000000-0000-4000-8000-000000000001"
	chooserPerson   = "60000000-0000-4000-8000-000000000002"
	chooserSeat     = "60000000-0000-4000-8000-000000000003"
	ompJoinOwner    = "01980000-0000-7000-8000-000000000001"
	ompOtherSession = "01980000-0000-7000-8000-000000000002"
	chooserCode     = "BCDF-GHJK"
	chooserURL      = chatIssuer + "/device?user_code=" + chooserCode
	chooserIdentity = `{"workspace_id":"` + chatWorkspace + `","session_id":"` + chooserSession + `","user_id":"` + chooserPerson + `"}`
	chooserSeatJSON = `{"id":"` + chooserSeat + `","name":"` + chooserLabel + `","workspace_id":"` + chatWorkspace + `"}`
)

func TestChatDeviceHelperPath(t *testing.T) {
	f := newChatFixture(t)

	dir, err := filepath.EvalSymlinks(privateDir(t))
	if err != nil {
		t.Fatal(err)
	}

	target := filepath.Join(dir, "trusted hep")
	link := filepath.Join(dir, "hep")

	writeExecutable(t, target)

	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}

	f.env.Executable = func() (string, error) { return link, nil }
	if got := f.runContext(t.Context(), exit.OK, "", "device", "helper-path"); got != target+"\n" {
		t.Fatalf("helper path = %q; want %q", got, target)
	}

	f.env.Source["TMPDIR"] = dir

	out := f.runContext(t.Context(), exit.Blocked, "", "device", "helper-path")
	if !strings.Contains(out, "temporary directory") {
		t.Fatalf("helper-path did not explain the rejected executable: %q", out)
	}
}

type chatChooserFixture struct {
	*chatFixture
	calls          []string
	cancelSeatRead context.CancelFunc
	grantEnded     bool
	access         string
	identity       string
	currentSeat    string
}

func newChatChooserFixture(t *testing.T) *chatChooserFixture {
	t.Helper()

	// The unverified token payload deliberately disagrees with the API receipt.
	claims := `{"wid":"` + otherWork + `","sid":"` + ompOtherSession + `","sub":"unverified"}`
	f := &chatChooserFixture{
		chatFixture: newChatFixture(
			t,
		),
		access:      "e30." + base64.RawURLEncoding.EncodeToString([]byte(claims)) + ".signature",
		identity:    chooserIdentity,
		currentSeat: chooserSeatJSON,
	}
	f.env.Chat.HTTP.Transport = todoRoundTripFunc(f.chooserTransport)

	return f
}

func (f *chatChooserFixture) chooserTransport(r *http.Request) (*http.Response, error) {
	if r.URL.Host == "id.qa.hep.dev" && r.Method == http.MethodGet {
		return f.transport(r)
	}

	f.calls = append(f.calls, r.Method+" "+r.URL.Path)
	if r.URL.Host == "id.qa.hep.dev" {
		if r.ParseForm() != nil {
			return nil, errors.New("could not read chooser OAuth form")
		}

		if r.PostForm.Get("client_id") != "hepy-device" {
			return f.transport(r)
		}

		switch r.URL.Path {
		case "/oauth/device_authorization":
			return chooserAuthorization(f.t, r, chooserURL)
		case "/oauth/token":
			if r.PostForm.Get("grant_type") == "refresh_token" {
				if !f.grantEnded || r.PostForm.Get("refresh_token") != "chat-secret-chooser-refresh" {
					f.t.Error("unexpected refresh of a chooser grant")
				}

				return approvalsAuthReply(http.StatusBadRequest, `{"error":"invalid_grant"}`), nil
			}

			return approvalsAuthReply(http.StatusOK, `{"access_token":"`+f.access+
				`","refresh_token":"chat-secret-chooser-refresh","token_type":"Bearer","expires_in":300}`), nil
		case "/oauth/revoke":
			if r.PostForm.Get("token") != "chat-secret-chooser-refresh" {
				f.t.Error("revocation did not receive the exact chooser grant")
			}

			return approvalsAuthReply(http.StatusOK, `{}`), nil
		}
	}

	if r.URL.Path == "/v1/session" {
		return f.transport(r)
	}

	if f.grantEnded && r.Method == http.MethodDelete && r.URL.Path == "/v1/devices/"+chooserSeat {
		if r.Header.Get("Authorization") != "Bearer chat-secret-access-1" {
			f.t.Error("the exact device must be revoked by the verified person after the issuer grant ends")
		}

		return approvalsAuthReply(http.StatusNoContent, ""), nil
	}

	if r.URL.Host != "api.chat.qa.hep.dev" || r.Header.Get("Authorization") != "Bearer "+f.access ||
		r.URL.RawQuery != "" {
		f.t.Error("Chat did not receive only the dedicated bearer at the expected API")
	}

	switch r.Method + " " + r.URL.Path {
	case "GET /v1/devices/session":
		if f.grantEnded {
			return approvalsAuthReply(http.StatusUnauthorized, `{}`), nil
		}

		return approvalsAuthReply(http.StatusOK, f.identity), nil
	case "POST /v1/devices":
		body, err := io.ReadAll(r.Body)
		if err != nil || string(body) != `{"name":"`+chooserLabel+`","workspace_id":"`+chatWorkspace+`"}` {
			f.t.Error("the enrollment body did not match only the verified workspace and generic label")
		}

		return approvalsAuthReply(http.StatusOK, chooserSeatJSON), nil
	case "GET /v1/devices/current":
		if f.cancelSeatRead != nil {
			f.cancelSeatRead()

			return nil, r.Context().Err()
		}

		return approvalsAuthReply(http.StatusOK, f.currentSeat), nil
	case "DELETE /v1/devices/" + chooserSeat:
		return approvalsAuthReply(http.StatusNoContent, ""), nil
	}

	return nil, errors.New("unexpected chooser request")
}

func TestChatDeviceChooserBindsVerifiedSeatToOriginalOMPSession(t *testing.T) {
	f := newChatChooserFixture(t)
	f.selected(exit.OK, "", "login")
	person := f.secrets[credentials.Service+"/session-chat-qa"]
	f.calls = nil
	f.currentSeat = strings.Replace(chooserSeatJSON, chooserSeat, ompOtherSession, 1)

	join := []string{"device", "join", "--omp-session", ompJoinOwner}

	out := f.run(exit.Auth, "", append(slices.Clone(join), "--device-code-json")...)
	if f.opened != chooserURL || !strings.Contains(out, `"browser_opened":true`) {
		t.Fatalf("join did not open the exact Accounts URL: %s", out)
	}

	if !strings.Contains(out, "join is pending") || strings.Contains(out, f.access) ||
		strings.Contains(out, ompJoinOwner) {
		t.Fatalf("join did not report pending recovery safely: %s", out)
	}

	want := []string{
		"POST /oauth/device_authorization", "POST /oauth/token", "GET /v1/devices/session",
		"POST /v1/devices", "GET /v1/devices/current",
	}
	if !slices.Equal(f.calls, want) {
		t.Fatalf("join did not verify the approved scope and active seat: got %v; want %v", f.calls, want)
	}

	f.calls = nil

	f.run(exit.Conflict, "", "device", "join", "--omp-session", ompOtherSession)
	f.run(exit.Auth, "", "device", "status")

	if len(f.calls) != 0 {
		t.Fatalf("an unconfirmed or differently owned seat reached the server: %v", f.calls)
	}

	for _, pair := range [][2]string{{chooserSession, ompOtherSession}, {chooserPerson, ompOtherSession}, {chatWorkspace, otherWork}} {
		f.calls = nil
		f.identity = strings.Replace(chooserIdentity, pair[0], pair[1], 1)

		f.run(exit.Auth, "", join...)

		if !slices.Equal(f.calls, []string{"GET /v1/devices/session"}) {
			t.Fatalf("retry accepted another verified identity: %v", f.calls)
		}
	}

	f.calls = nil
	f.identity = chooserIdentity
	f.currentSeat = chooserSeatJSON
	f.opened = ""

	out = f.run(exit.OK, "", join...)

	if !strings.Contains(out, chooserSeatJSON) || strings.Contains(out, f.access) ||
		strings.Contains(out, ompJoinOwner) ||
		f.opened != "" ||
		!slices.Equal(f.calls, []string{"GET /v1/devices/session", "GET /v1/devices/current"}) {
		t.Fatalf("retry did not return only the verified current seat on the original grant: %v", f.calls)
	}

	f.calls = nil

	f.run(exit.Auth, "", "device", "status", "--omp-session", ompOtherSession)
	f.run(exit.Conflict, "", "device", "join")
	f.run(exit.Usage, "", "device", "disconnect", "--omp-session", ompOtherSession)
	f.run(exit.OK, "", "device", "status")

	if !slices.Equal(f.calls, []string{"GET /v1/devices/session", "GET /v1/devices/current"}) ||
		f.secrets[credentials.Service+"/session-chat-qa"] != person {
		t.Fatalf("status retargeted or join replaced the previous person sign-in: %v", f.calls)
	}

	f.run(exit.OK, "", "device", "disconnect")
	f.run(exit.Auth, "", "device", "status")

	f.calls = nil
	f.identity = strings.Replace(chooserIdentity, chooserSession, "00000000-0000-0000-0000-000000000000", 1)

	f.run(exit.Auth, "", "device", "join")
	f.run(exit.Auth, "", "device", "status")

	if !slices.Equal(f.calls, []string{
		"POST /oauth/device_authorization", "POST /oauth/token", "GET /v1/devices/session", "POST /oauth/revoke",
	}) || f.secrets[credentials.Service+"/session-chat-qa"] != person {
		t.Fatalf("an invalid receipt was persisted or its grant was not revoked: %v", f.calls)
	}

	f.identity = chooserIdentity

	if out = f.runContext(
		t.Context(),
		exit.OK,
		"",
		"device",
		"join",
	); !strings.Contains(
		out,
		"joined to workspace "+chatWorkspace,
	) {
		t.Fatalf("standalone join did not confirm the chosen workspace: %s", out)
	}

	f.calls = nil

	f.run(exit.Auth, "", "device", "status", "--omp-session", ompJoinOwner)

	if len(f.calls) != 0 {
		t.Fatalf("an omp session used a standalone enrollment: %v", f.calls)
	}
}

func TestChatDeviceChooserCanDisconnectAfterInterruptedConfirmationAndEndedGrant(t *testing.T) {
	f := newChatChooserFixture(t)
	f.selected(exit.OK, "", "login")

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	f.calls, f.cancelSeatRead = nil, cancel

	f.runContext(ctx, exit.Interrupted, "", "device", "join", "--omp-session", ompJoinOwner)
	f.run(exit.Auth, "", "device", "status")

	if !slices.Equal(f.calls, []string{
		"POST /oauth/device_authorization", "POST /oauth/token", "GET /v1/devices/session",
		"POST /v1/devices", "GET /v1/devices/current",
	}) {
		t.Fatalf("a successful POST without active confirmation was treated as joined: %v", f.calls)
	}

	f.calls, f.cancelSeatRead, f.grantEnded = nil, nil, true

	f.run(exit.OK, "", "device", "disconnect")
	f.run(exit.Auth, "", "device", "status")

	if !slices.Equal(f.calls, []string{
		"GET /v1/devices/session",
		"POST /oauth/token",
		"GET /v1/session",
		"DELETE /v1/devices/" + chooserSeat,
		"POST /oauth/revoke",
	}) {
		t.Fatalf(
			"disconnect did not recover the exact unconfirmed POST receipt through the verified person: %v",
			f.calls,
		)
	}
}

func TestChatDeviceChooserRefusesUnverifiedApprovalURLs(t *testing.T) {
	for name, address := range map[string]string{
		"missing":    "",
		"foreign":    "https://foreign.example/device?user_code=" + chooserCode,
		"wrong code": chatIssuer + "/device?user_code=XXXX-XXXX",
		"duplicate":  chooserURL + "&user_code=" + chooserCode,
		"redirect":   chooserURL + "&redirect=https://foreign.example",
		"fragment":   chooserURL + "#",
		"route":      chatIssuer + "/not-device?user_code=" + chooserCode,
		"plain HTTP": "http://id.qa.hep.dev/device?user_code=" + chooserCode,
	} {
		t.Run(name, func(t *testing.T) {
			f := newChatFixture(t)
			f.env.Chat.HTTP.Transport = todoRoundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.Path == "/oauth/device_authorization" {
					return chooserAuthorization(t, r, address)
				}

				return f.transport(r)
			})

			out := f.run(exit.Failure, "", "--env", "qa", "device", "join")
			if f.opened != "" || !strings.Contains(out, "no valid prefilled approval URL") {
				t.Fatalf("unverified approval URL was not refused: %s", out)
			}
		})
	}
}

func TestChatDeviceChooserRequiresStoreAndRecoversFromCancel(t *testing.T) {
	f := newChatChooserFixture(t)
	f.env.Keyring = nil
	f.run(exit.Blocked, "", "device", "join")

	if len(f.calls) != 0 || f.opened != "" {
		t.Fatal("the join started before checking the OS credential store")
	}

	f.env.Keyring = memRing{secrets: f.secrets}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	f.env.OpenURL = func(_ context.Context, address string) error {
		if address != chooserURL {
			t.Error("failed opener received an unverified URL")
		}

		cancel()

		return errors.New("chat-secret-opener-error")
	}

	out := f.runContext(ctx, exit.Interrupted, "", "device", "join")
	if !slices.Equal(f.calls, []string{"POST /oauth/device_authorization"}) ||
		!strings.Contains(out, chooserURL) || !strings.Contains(out, "Could not open the browser") {
		t.Fatalf("cancel polled or failed to display the verified fallback link: %s", out)
	}

	f.run(exit.Auth, "", "device", "status")
}

func chooserAuthorization(t *testing.T, r *http.Request, address string) (*http.Response, error) {
	t.Helper()

	if r.ParseForm() != nil || r.URL.RawQuery != "" || r.Header.Get("Authorization") != "" ||
		len(r.PostForm) != 4 || r.PostForm.Get("client_id") != "hepy-device" ||
		r.PostForm.Get("resource") != "hepy-api" || r.PostForm.Get("scope") != "openid profile email" ||
		r.PostForm.Get("hep_device_name") != chooserLabel {
		t.Error("chooser authorization included a workspace hint, unrelated credential, or local metadata")
	}

	return approvalsAuthReply(http.StatusOK, fmt.Sprintf(
		`{"device_code":"chat-secret-chooser-code","user_code":%q,"verification_uri":%q,`+
			`"verification_uri_complete":%q,"expires_in":600,"interval":1}`,
		chooserCode, chatIssuer+"/device", address,
	)), nil
}
