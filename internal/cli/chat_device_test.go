package cli_test

import (
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/hepdevorg/hep-cli/internal/credentials"
	"github.com/hepdevorg/hep-cli/internal/exit"
)

func TestChatDeviceSeatLifecycle(t *testing.T) {
	const (
		seatID = "50000000-0000-4000-8000-000000000001"
		label  = "Fixture workstation"
		seat   = `{"id":"` + seatID + `","name":"` + label + `","workspace_id":"` + chatWorkspace + `"}`
	)

	f := newChatFixture(t)
	f.secrets[credentials.Service+"/session-chat-bff-qa"] = "preserve-bff"
	f.selected(exit.OK, "", "login")
	person := f.secrets[credentials.Service+"/session-chat-qa"]

	var (
		events                       []string
		wrongConsent, wrongReceipt   bool
		chatOffline, accountsOffline bool
		revoked                      bool
	)

	f.env.Chat.HTTP.Transport = todoRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch {
		case strings.HasPrefix(r.URL.String(), chatAPI+"/v1/devices"):
			if r.Header.Get("Authorization") != "Bearer chat-secret-seat-access" {
				t.Error("seat request used a different credential")
			}

			events = append(events, r.Method+" "+r.URL.Path)
			switch r.Method + " " + r.URL.Path {
			case "POST /v1/devices":
				body, err := io.ReadAll(r.Body)
				if err != nil || string(body) != `{"name":"`+label+`","workspace_id":"`+chatWorkspace+`"}` {
					t.Error("enrollment did not send only the explicit label and workspace")
				}

				if wrongConsent {
					return approvalsAuthReply(http.StatusForbidden, `{"detail":"chat-secret-server-body"}`), nil
				}

				if wrongReceipt {
					return approvalsAuthReply(http.StatusOK, strings.Replace(seat, chatWorkspace, otherWork, 1)), nil
				}

				return approvalsAuthReply(http.StatusOK, seat), nil
			case "GET /v1/devices/current":
				if revoked {
					return approvalsAuthReply(http.StatusNotFound, `{}`), nil
				}

				return approvalsAuthReply(http.StatusOK, seat), nil
			case "DELETE /v1/devices/" + seatID:
				if chatOffline {
					return nil, errors.New("chat-secret-transport")
				}

				revoked = true

				return approvalsAuthReply(http.StatusNoContent, ""), nil
			}
		case strings.HasPrefix(r.URL.String(), chatIssuer) && r.Method == http.MethodPost:
			if err := r.ParseForm(); err != nil {
				return nil, err
			}

			if r.PostForm.Get("client_id") != "hepy-device" {
				return f.transport(r)
			}

			if r.URL.RawQuery != "" || r.Header.Get("Authorization") != "" || r.PostForm.Has("hep_device_name") {
				t.Error("device auth leaked local metadata or sent credentials outside its form")
			}

			if r.URL.Path != "/oauth/revoke" && !slices.Equal(r.PostForm["resource"], []string{"hepy-api"}) {
				t.Error("device requested an audience other than hepy-api")
			}

			switch r.URL.Path {
			case "/oauth/device_authorization":
				events = append(events, "approve")

				return approvalsAuthReply(
					http.StatusOK,
					`{"device_code":"chat-secret-seat-code","user_code":"SEAT-1234",`+
						`"verification_uri":"`+chatIssuer+`/approve","interval":1,"expires_in":600}`,
				), nil
			case "/oauth/token":
				return approvalsAuthReply(http.StatusOK, `{"access_token":"chat-secret-seat-access",`+
					`"refresh_token":"chat-secret-seat-refresh","token_type":"Bearer","expires_in":300}`), nil
			case "/oauth/revoke":
				if r.PostForm.Get("token") != "chat-secret-seat-refresh" {
					t.Error("revocation used another client's token")
				}

				events = append(events, "Accounts revoke")

				if accountsOffline {
					return nil, errors.New("chat-secret-transport")
				}

				return approvalsAuthReply(http.StatusOK, `{}`), nil
			}
		default:
			return f.transport(r)
		}

		t.Error("unexpected Chat device request")

		return nil, errors.New("unexpected device request")
	})

	join := []string{"device", "join", "--name", label}
	f.run(exit.Usage, "", join...)
	f.selected(exit.Usage, "", "device", "join", "--name", "/private/session.jsonl")
	f.selected(exit.Auth, "", "device", "status")

	if len(events) != 0 {
		t.Fatal("unenrolled or invalid command contacted device services")
	}

	wrongConsent = true

	f.selected(exit.Auth, "", join...)

	wrongConsent, wrongReceipt = false, true

	f.selected(exit.Auth, "", join...)
	f.selected(exit.Auth, "", "device", "status")

	if want := []string{
		"approve",
		"POST /v1/devices",
		"Accounts revoke",
		"approve",
		"POST /v1/devices",
		"Accounts revoke",
	}; !slices.Equal(
		events,
		want,
	) {
		t.Fatalf("mismatched workspace events = %v; want %v", events, want)
	}

	wrongReceipt = false

	out := f.selected(exit.OK, "", join...)
	if !strings.Contains(out, "select workspace "+chatWorkspace) || !strings.Contains(out, seatID) ||
		!strings.Contains(out, label) {
		t.Fatal("join did not report the selected workspace and confirmed seat")
	}

	f.selected(exit.OK, "", "device", "status")

	revoked = true // A Workspace admin can revoke the seat before this terminal disconnects.

	f.selected(exit.NotFound, "", "device", "status")

	events = nil

	f.run(exit.Auth, "", "device", "status", "--workspace", otherWork)
	f.run(exit.Auth, "", "device", "disconnect", "--workspace", otherWork)
	f.selected(exit.Conflict, "", join...)

	if len(events) != 0 {
		t.Fatalf("a workspace mismatch or second join contacted Chat or Accounts: %v", events)
	}

	chatOffline = true

	if out := f.run(exit.Failure, "", "device", "disconnect"); !strings.Contains(out, "disconnect incomplete") {
		t.Fatal("offline disconnect did not give a retry instruction")
	}

	chatOffline, accountsOffline = false, true

	f.run(exit.Failure, "", "device", "disconnect")
	f.selected(exit.Auth, "", "device", "status")

	accountsOffline = false

	f.run(exit.OK, "", "device", "disconnect")
	f.selected(exit.Auth, "", "device", "status")

	if want := []string{
		"DELETE /v1/devices/" + seatID,
		"DELETE /v1/devices/" + seatID,
		"Accounts revoke",
		"Accounts revoke",
	}; !slices.Equal(
		events,
		want,
	) {
		t.Fatalf("disconnect events = %v; want %v", events, want)
	}

	if person == "" || f.secrets[credentials.Service+"/session-chat-qa"] != person ||
		f.secrets[credentials.Service+"/session-qa"] != "preserve-aggregate" ||
		f.secrets[credentials.Service+"/session-chat-bff-qa"] != "preserve-bff" {
		t.Fatal("device operations altered a different credential namespace")
	}

	f.selected(exit.OK, "", "status")
}
