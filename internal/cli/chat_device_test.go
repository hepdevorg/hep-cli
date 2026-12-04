package cli_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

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
		events                         []string
		wrongConsent, wrongReceipt     bool
		chatOffline, accountsOffline   bool
		revoked                        bool
		deviceGrantEnded, personDenied bool
		competingGrant                 bool
	)

	f.env.Chat.HTTP.Transport = todoRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch {
		case strings.HasPrefix(r.URL.String(), chatAPI+"/v1/devices"):
			bearer := r.Header.Get("Authorization")

			//nolint:gosec // Nonproduction fixture bearer values.
			personDelete := r.Method == http.MethodDelete && bearer == "Bearer chat-secret-access-1"
			//nolint:gosec // Nonproduction fixture bearer values.
			if !personDelete && bearer != "Bearer chat-secret-seat-access" {
				t.Error("seat request used an unrelated credential")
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

				revoked = false

				if wrongReceipt {
					return approvalsAuthReply(http.StatusOK, strings.Replace(seat, chatWorkspace, otherWork, 1)), nil
				}

				return approvalsAuthReply(http.StatusOK, seat), nil
			case "GET /v1/devices/current":
				if chatOffline {
					return nil, errors.New("chat-secret-transport")
				}

				if revoked {
					return approvalsAuthReply(http.StatusNotFound, `{}`), nil
				}

				return approvalsAuthReply(http.StatusOK, seat), nil
			case "GET /v1/devices/channels":
				if revoked {
					return approvalsAuthReply(http.StatusNotFound, `{}`), nil
				}
				if r.URL.Query().Get("limit") != "1" || r.URL.Query().Get("cursor") != "first-page" {
					t.Errorf("device inventory lost pagination: %s", r.URL.RawQuery)
				}
				return approvalsAuthReply(http.StatusOK,
					`{"items":[{"id":"`+seatID+`","repository":{"full_name":"example/private-repo"}}],"next_cursor":"more-eligible"}`), nil
			case "DELETE /v1/devices/" + seatID:
				if personDelete {
					events = append(events, "person recovery")

					if personDenied {
						return approvalsAuthReply(http.StatusNotFound, `{}`), nil
					}
				} else if deviceGrantEnded {
					return approvalsAuthReply(http.StatusForbidden, `{}`), nil
				}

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
				if r.PostForm.Get("grant_type") == "refresh_token" {
					if !deviceGrantEnded || r.PostForm.Get("refresh_token") != "chat-secret-seat-refresh" {
						t.Error("unexpected device refresh")
					}

					events = append(events, "device refresh")

					return approvalsAuthReply(http.StatusBadRequest, `{"error":"invalid_grant"}`), nil
				}

				if competingGrant {
					return approvalsAuthReply(http.StatusOK, `{"access_token":"chat-secret-other-access",`+
						`"refresh_token":"chat-secret-other-refresh","token_type":"Bearer","expires_in":300}`), nil
				}

				return approvalsAuthReply(http.StatusOK, `{"access_token":"chat-secret-seat-access",`+
					`"refresh_token":"chat-secret-seat-refresh","token_type":"Bearer","expires_in":300}`), nil
			case "/oauth/revoke":
				if competingGrant {
					if r.PostForm.Get("token") != "chat-secret-other-refresh" {
						t.Error("competing join revoked the winning device grant")
					}

					events = append(events, "competing Accounts revoke")

					return approvalsAuthReply(http.StatusOK, `{}`), nil
				}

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
	f.selected(exit.Auth, "", "device", "channels")
	f.selected(exit.Usage, "", "device", "channels", "--limit", "0")

	if len(events) != 0 {
		t.Fatal("unenrolled or invalid command contacted device services")
	}

	wrongConsent = true

	f.selected(exit.Auth, "", join...)

	wrongConsent, wrongReceipt, chatOffline = false, true, true

	out := f.selected(exit.Auth, "", join...)
	if !strings.Contains(out, "select workspace "+chatWorkspace) || !strings.Contains(out, "join is pending") {
		t.Fatal("join did not report the original workspace or pending recovery")
	}

	f.selected(exit.Auth, "", "device", "status")

	if want := []string{
		"approve",
		"POST /v1/devices",
		"Accounts revoke",
		"approve",
		"POST /v1/devices",
		"GET /v1/devices/current",
	}; !slices.Equal(
		events,
		want,
	) {
		t.Fatalf("unconfirmed enrollment events = %v; want %v", events, want)
	}

	events = nil
	f.env.Source["XDG_CONFIG_HOME"] = t.TempDir()
	f.run(exit.Conflict, "", append([]string{"--workspace", otherWork}, join...)...)
	f.selected(exit.Conflict, "", "device", "join", "--name", "Other label")

	chatOffline = false
	out = f.selected(exit.OK, "", join...)
	delete(f.env.Source, "XDG_CONFIG_HOME")

	if !strings.Contains(out, seatID) || !strings.Contains(out, label) ||
		!slices.Equal(events, []string{"GET /v1/devices/current"}) {
		t.Fatalf("resume did not reconcile against the original grant: %v", events)
	}

	f.selected(exit.OK, "", "device", "status")
	inventory := f.selected(exit.OK, "", "device", "channels", "--limit", "1", "--cursor", "first-page", "--json")
	if !strings.Contains(inventory, "example/private-repo") || !strings.Contains(inventory, "more-eligible") {
		t.Fatal("device channel inventory lost visible repository or continuation cursor")
	}

	revoked = true // A Workspace admin can revoke the seat before this terminal disconnects.
	f.selected(exit.NotFound, "", "device", "channels", "--limit", "1", "--cursor", "first-page")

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

	// An ended device grant cannot delete its seat; a separately selected
	// person sign-in must confirm the exact stored ID before Accounts cleanup.
	wrongReceipt = false

	f.selected(exit.OK, "", join...)

	deviceGrantEnded, personDenied = true, true
	events = nil

	f.run(exit.NotFound, "", "device", "disconnect")

	if slices.Contains(events, "Accounts revoke") {
		t.Fatal("person recovery discarded a grant without an exact revocation receipt")
	}

	personDenied = false
	events = nil

	f.run(exit.OK, "", "device", "disconnect")

	if want := []string{
		"DELETE /v1/devices/" + seatID,
		"device refresh",
		"DELETE /v1/devices/" + seatID,
		"person recovery",
		"Accounts revoke",
	}; !slices.Equal(
		events,
		want,
	) {
		t.Fatalf("person recovery events = %v; want %v", events, want)
	}

	// The first process to persist wins even if another process started first.
	deviceGrantEnded = false
	events = nil
	sleep := f.env.Chat.Sleep
	f.env.Chat.Sleep = func(ctx context.Context, _ time.Duration) error {
		f.env.Chat.Sleep = sleep
		f.env.Source["XDG_CONFIG_HOME"] = t.TempDir()
		f.runContext(ctx, exit.OK, "", append([]string{"--workspace", chatWorkspace}, join...)...)
		delete(f.env.Source, "XDG_CONFIG_HOME")

		competingGrant = true

		return ctx.Err()
	}
	f.selected(exit.Conflict, "", join...)

	if want := []string{
		"approve",
		"approve",
		"POST /v1/devices",
		"competing Accounts revoke",
	}; !slices.Equal(
		events,
		want,
	) {
		t.Fatalf("competing join events = %v; want %v", events, want)
	}

	competingGrant = false

	f.selected(exit.OK, "", "device", "status")
	f.run(exit.OK, "", "device", "disconnect")

	if person == "" || f.secrets[credentials.Service+"/session-chat-qa"] != person ||
		f.secrets[credentials.Service+"/session-qa"] != "preserve-aggregate" ||
		f.secrets[credentials.Service+"/session-chat-bff-qa"] != "preserve-bff" {
		t.Fatal("device operations altered a different credential namespace")
	}

	f.selected(exit.OK, "", "status")
}
