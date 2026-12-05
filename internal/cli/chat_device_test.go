package cli_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bytedance/sonic"

	"github.com/hepdevorg/hep-cli/internal/cli"
	"github.com/hepdevorg/hep-cli/internal/credentials"
	"github.com/hepdevorg/hep-cli/internal/exit"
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
		t.Fatalf("helper path = %q; want unquoted canonical path %q", got, target)
	}

	f.env.Source["TMPDIR"] = dir

	got := f.runContext(t.Context(), exit.Blocked, "", "device", "helper-path")
	if !strings.Contains(got, "temporary directory") {
		t.Fatalf("helper-path did not explain the rejected executable: %q", got)
	}
}

func TestChatDeviceSeatLifecycle(t *testing.T) {
	const (
		seatID = "50000000-0000-4000-8000-000000000001"
		label  = "Fixture workstation"
		seat   = `{"id":"` + seatID + `","name":"` + label + `","workspace_id":"` + chatWorkspace + `"}`
	)

	repoPrefix := strings.Repeat("o", 39) + "/" + strings.Repeat("r", 98)
	cursor := strings.Repeat("x", 128)

	var pageBody strings.Builder
	pageBody.WriteString(`{"items":[`)

	for i := 1; i <= 50; i++ {
		if i > 1 {
			pageBody.WriteByte(',')
		}

		fmt.Fprintf(&pageBody, `{"id":"50000000-0000-7000-8000-%012x","can_manage":false,"repository":{`+
			`"installation_id":"1234567890123456789","repository_id":"12345678901234567%02d",`+
			`"full_name":"%s%02d","can_write":true,"archived":false}}`, i, i, repoPrefix, i)
	}

	fmt.Fprintf(&pageBody, `],"next_cursor":%q}`, cursor)
	inventoryBody := pageBody.String()

	f := newChatFixture(t)
	f.secrets[credentials.Service+"/session-chat-bff-qa"] = "preserve-bff"
	f.selected(exit.OK, "", "login")
	person := f.secrets[credentials.Service+"/session-chat-qa"]

	var (
		events                         []string
		wrongConsent, wrongReceipt     bool
		chatOffline, accountsOffline   bool
		revoked                        bool
		cursorExpired                  bool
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

				if r.URL.Query().Get("limit") != "50" || r.URL.Query().Get("cursor") != "first-page" {
					t.Errorf("device inventory lost pagination: %s", r.URL.RawQuery)
				}

				if cursorExpired {
					return approvalsAuthReply(http.StatusBadRequest, `{"error":"invalid_cursor"}`), nil
				}

				return approvalsAuthReply(http.StatusOK, inventoryBody), nil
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

	out := f.selected(exit.Auth, "", append(slices.Clone(join), "--device-code-json")...)
	if !strings.Contains(
		out,
		`{"event":"chat_device_code","verification_uri":"`+chatIssuer+`/approve","user_code":"SEAT-1234"}`,
	) ||
		strings.Contains(out, "chat-secret-seat-code") {
		t.Fatal("the device-code event must contain only the Accounts URL and user code")
	}

	wrongConsent, wrongReceipt, chatOffline = false, true, true

	out = f.selected(exit.Auth, "", join...)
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

	list := []string{"device", "channels", "--limit", "50", "--cursor", "first-page"}
	inventory := f.selected(exit.OK, "", list...)

	var page struct {
		Items []struct {
			ID         string `json:"id"`
			Repository struct {
				FullName string `json:"full_name"`
			} `json:"repository"`
		} `json:"items"`
		NextCursor string `json:"next_cursor"`
	}
	if err := sonic.Unmarshal([]byte(inventory), &page); err != nil {
		t.Fatalf("inventory JSON: %v", err)
	}

	if len(page.Items) != 50 || page.NextCursor != cursor {
		t.Fatalf("inventory returned %d channels and cursor %q", len(page.Items), page.NextCursor)
	}

	for i, item := range page.Items {
		if item.ID != fmt.Sprintf("50000000-0000-7000-8000-%012x", i+1) ||
			item.Repository.FullName != fmt.Sprintf("%s%02d", repoPrefix, i+1) {
			t.Fatalf("inventory lost channel or repository at position %d", i)
		}
	}

	cursorExpired = true

	out = f.selected(exit.Usage, "", list...)
	if !strings.Contains(out, "inventory cursor; restart pagination without --cursor") {
		t.Fatalf("expired device inventory cursor did not explain how to restart: %q", out)
	}

	cursorExpired = false

	inventoryBody += strings.Repeat(" ", 32<<10)

	f.selected(exit.Failure, "", list...)

	revoked = true // A Workspace admin can revoke the seat before this terminal disconnects.

	f.selected(exit.NotFound, "", list...)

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
	f.selected(
		exit.Auth,
		"",
		"device",
		"attach",
		chatChannelID,
		chatPostID,
		"--attachment",
		chatRequestID,
		"--device-id",
		seatID,
	)
	f.selected(exit.Auth, "", "device", "detach", chatChannelID, chatPostID, "--attachment", chatRequestID)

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

func TestChatDeviceAttachment(t *testing.T) {
	const (
		seatID            = "50000000-0000-4000-8000-000000000001"
		nilID             = "00000000-0000-0000-0000-000000000000"
		attachmentID      = "60000000-0000-4000-8000-00000000000a"
		childAttachmentID = "60000000-0000-4000-8000-00000000000b"
		childThreadID     = "40000000-0000-4000-8000-000000000002"
		routePrefix       = "/v1/devices/channels/" + chatChannelID + "/threads/"
		rootRoute         = routePrefix + chatPostID + "/attachments/" + attachmentID
		childRoute        = routePrefix + childThreadID + "/attachments/" + childAttachmentID
		receipt           = `{"workspace_id":"` + chatWorkspace + `","channel_id":"` + chatChannelID +
			`","thread_id":"` + chatPostID + `","attachment_id":"` + attachmentID + "\"}\n"
	)

	f := newChatFixture(t)
	f.selected(exit.OK, "", "login")

	var (
		enrolling                       = true
		wantMethod, wantRoute, wantBody string
		requests, status                int
	)

	f.env.Chat.HTTP.Transport = todoRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		if enrolling {
			switch r.Method + " " + r.URL.String() {
			case "GET " + chatIssuer + "/.well-known/openid-configuration":
				return f.transport(r)
			case "POST " + chatIssuer + "/oauth/device_authorization", "POST " + chatIssuer + "/oauth/token":
				if err := r.ParseForm(); err != nil {
					return nil, err
				}

				if r.PostForm.Get("client_id") != "hepy-device" {
					t.Error("enrollment did not use the device client")
				}

				if r.URL.Path == "/oauth/device_authorization" {
					return approvalsAuthReply(http.StatusOK, `{"device_code":"chat-secret-seat-code",`+
						`"user_code":"SEAT-1234","verification_uri":"`+chatIssuer+`/approve","interval":1,"expires_in":600}`), nil
				}

				return approvalsAuthReply(http.StatusOK, `{"access_token":"chat-secret-seat-access",`+
					`"refresh_token":"chat-secret-seat-refresh","token_type":"Bearer","expires_in":300}`), nil
			case "POST " + chatAPI + "/v1/devices":
				return approvalsAuthReply(http.StatusOK, `{"id":"`+seatID+`","name":"Fixture",`+
					`"workspace_id":"`+chatWorkspace+`"}`), nil
			}
		}

		requests++

		if r.Method != wantMethod || r.URL.String() != chatAPI+wantRoute {
			t.Errorf("unexpected attachment request: %s %s", r.Method, r.URL)
			return nil, errors.New("unexpected attachment request")
		}

		if r.Header.Get("Authorization") != "Bearer chat-secret-seat-access" {
			t.Error("attachment request did not use the enrolled device bearer")
		}

		switch {
		case wantBody == "":
			if r.Body != nil && r.Body != http.NoBody || r.Header.Get("Content-Type") != "" {
				t.Error("detach sent a request body")
			}
		case r.Body == nil:
			t.Error("attach sent no request body")
		default:
			body, err := io.ReadAll(r.Body)
			if err != nil || string(body) != wantBody || r.Header.Get("Content-Type") != "application/json" {
				t.Error("attach did not send exactly the explicit parent, if any")
			}
		}

		if status == http.StatusNoContent {
			return approvalsAuthReply(status, ""), nil
		}

		return approvalsAuthReply(status, `{"detail":"chat-secret-server-body"}`), nil
	})

	attach := []string{
		"device",
		"attach",
		chatChannelID,
		chatPostID,
		"--attachment",
		strings.ToUpper(attachmentID),
		"--device-id",
		seatID,
	}
	detach := []string{"device", "detach", chatChannelID, chatPostID, "--attachment", attachmentID}

	// A human Chat sign-in must not substitute for device enrollment.
	f.selected(exit.Auth, "", attach...)
	f.selected(exit.Auth, "", detach...)
	f.selected(
		exit.Auth,
		"note",
		"device",
		"progress",
		chatChannelID,
		chatPostID,
		"--attachment",
		attachmentID,
		"--request-id",
		chatRequestID,
	)
	f.selected(exit.OK, "", "device", "join", "--name", "Fixture")

	enrolling = false

	for _, args := range [][]string{
		{"device", "attach", "/private/session", chatPostID, "--attachment", attachmentID},
		{"device", "attach", chatChannelID, "/private/session", "--attachment", attachmentID},
		{"device", "attach", chatChannelID, chatPostID},
		attach[:len(attach)-2], // Missing confirmed device ID.
		append(slices.Clone(attach[:len(attach)-1]), nilID),
		append(slices.Clone(attach[:len(attach)-1]), "/private/session"),
		{"device", "detach", chatChannelID, chatPostID, "--attachment", "/private/session"},
		append(slices.Clone(attach), "--parent", "/private/session"),
		append(slices.Clone(attach), "--parent="),
		append(slices.Clone(detach), "--parent", attachmentID),
		append(slices.Clone(attach), "--parent", nilID),
		append(slices.Clone(detach), "/private/session"),
	} {
		if got := f.selected(exit.Usage, "", args...); strings.Contains(got, "/private/session") {
			t.Fatal("validation echoed local data")
		}
	}

	f.run(exit.Usage, "", attach...)
	f.run(exit.Auth, "", append([]string{"--workspace", otherWork}, attach...)...)

	mismatchedDevice := append(slices.Clone(attach[:len(attach)-1]), childThreadID)
	if out := f.selected(exit.Auth, "", mismatchedDevice...); !strings.Contains(out, "enrollment changed") {
		t.Fatalf("mismatched confirmed device did not explain the refusal: %q", out)
	}

	for _, command := range []string{"attach", "detach"} {
		f.selected(exit.Usage, "", "device", command, nilID, chatPostID, "--attachment", attachmentID)
		f.selected(exit.Usage, "", "device", command, chatChannelID, nilID, "--attachment", attachmentID)
		f.selected(exit.Usage, "", "device", command, chatChannelID, chatPostID, "--attachment", nilID)
		f.run(
			exit.Usage,
			"",
			"--workspace",
			nilID,
			"device",
			command,
			chatChannelID,
			chatPostID,
			"--attachment",
			attachmentID,
		)
	}

	if requests != 0 {
		t.Fatal("invalid, unselected or unenrolled attachment command contacted a service")
	}

	wantMethod, wantRoute, wantBody, status = http.MethodPut, rootRoute, `{}`, http.StatusNoContent

	if got := f.selected(exit.OK, "", attach...); got != receipt {
		t.Errorf("attach JSON receipt = %q; want %q", got, receipt)
	}

	wantRoute, wantBody = childRoute, `{"parent_attachment_id":"`+attachmentID+`"}`

	withParent := []string{
		"device", "attach", chatChannelID, childThreadID, "--attachment", childAttachmentID, "--parent", attachmentID,
		"--device-id", seatID,
	}
	wantAttach := "Attached " + childAttachmentID + " to Chat thread " + childThreadID +
		" in channel " + chatChannelID + " (workspace " + chatWorkspace + ").\n"
	text := func(args ...string) string {
		t.Helper()
		return f.runContext(t.Context(), exit.OK, "", append([]string{"--workspace", chatWorkspace}, args...)...)
	}

	if got := text(withParent...); got != wantAttach {
		t.Errorf("unexpected attach text receipt: %q", got)
	}

	wantMethod, wantRoute, wantBody = http.MethodDelete, rootRoute, ""

	if got := f.selected(exit.OK, "", detach...); got != receipt {
		t.Errorf("detach JSON receipt = %q; want %q", got, receipt)
	}

	wantDetach := "Detached " + attachmentID + " from Chat thread " + chatPostID +
		" in channel " + chatChannelID + " (workspace " + chatWorkspace + ").\n"
	if got := text(detach...); got != wantDetach {
		t.Errorf("unexpected detach text receipt: %q", got)
	}

	// Detaching twice is safe, but a retired handle cannot be attached again.
	wantMethod, wantBody, status = http.MethodPut, `{}`, http.StatusConflict

	f.selected(exit.Conflict, "", attach...)

	// A revoked seat is unavailable; neither mutation can switch to the human client.
	wantMethod, wantBody, status = http.MethodDelete, "", http.StatusNotFound

	f.selected(exit.NotFound, "", detach...)

	wantMethod, wantBody = http.MethodPut, `{}`

	f.selected(exit.NotFound, "", attach...)

	if requests != 7 {
		t.Errorf("sent %d attachment requests; want 7 explicit mutations", requests)
	}

	t.Run("progress", func(t *testing.T) {
		f := *f
		f.t = t
		testChatDeviceProgress(&f, rootRoute, attachmentID)
	})
}

func testChatDeviceProgress(f *chatFixture, attachmentRoute, attachmentID string) {
	t := f.t

	const (
		requestID = "30000000-0000-4000-8000-0000000000ab"
		postID    = "40000000-0000-4000-8000-000000000003"
	)
	// Include exact whitespace and enough multibyte text to exercise bounded
	// UTF-8 input and a response larger than ordinary device receipts.
	note := "  update\t\n" + strings.Repeat("📝", 989) + "\n"
	suppliedID := strings.ToUpper(requestID)
	args := []string{
		"device",
		"progress",
		chatChannelID,
		chatPostID,
		"--attachment",
		attachmentID,
		"--request-id",
		suppliedID,
	}
	route := chatAPI + attachmentRoute + "/progress"
	requests := 0
	f.env.Chat.HTTP.Transport = todoRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		requests++

		if r.Method != http.MethodPost || r.URL.String() != route {
			t.Errorf("unexpected progress request: %s %s", r.Method, r.URL)
			return nil, errors.New("unexpected request")
		}

		if r.Header.Get("Authorization") != "Bearer chat-secret-seat-access" ||
			r.Header.Get("Content-Type") != "application/json" {
			t.Error("progress did not use the enrolled device JSON route")
		}

		data, err := io.ReadAll(r.Body)

		var payload map[string]string
		if err != nil || sonic.Unmarshal(data, &payload) != nil || len(payload) != 2 ||
			payload["body"] != note || payload["request_id"] != requestID {
			t.Error("progress did not send exactly the unchanged stdin note and request UUID")
		}

		switch requests {
		case 1:
			return nil, &url.Error{Op: "Post", URL: route, Err: errors.New("chat-secret-transport")}
		case 2:
			return approvalsAuthReply(http.StatusCreated, `{"id":"`+postID+`","device_name":"Fixture"}`), nil
		case 3, 4:
			data, err := sonic.Marshal(map[string]string{
				"id": postID, "body": note, "device_name": "Current Device Label",
				"author_login": "fixture-user", "created_at": "2026-01-01T10:00:00Z",
			})

			return approvalsAuthReply(http.StatusCreated, string(data)), err
		default:
			return approvalsAuthReply(http.StatusConflict, `{"detail":"chat-secret-server-body"}`), nil
		}
	})
	run := func(code exit.Code, stdin, workspace string, args ...string) (string, string) {
		t.Helper()

		var out, stderr bytes.Buffer

		env := f.env

		env.Stdin, env.Stdout, env.Stderr = strings.NewReader(stdin), &out, &stderr
		if got := cli.Execute(
			t.Context(),
			&env,
			append([]string{"chat", "--env", "qa", "--workspace", workspace}, args...),
		); got != int(
			code,
		) {
			t.Fatalf("progress exit = %d, want %d: %s", got, code, stderr.String())
		}

		if strings.Contains(stderr.String(), "chat-secret") || strings.Contains(stderr.String(), "/private/session") {
			t.Fatal("progress disclosed local data")
		}

		return out.String(), stderr.String()
	}

	for _, stdin := range []string{"", " \n\t", "\xff", "line\r\n", "bad\x1btext", "bad\u0085text", strings.Repeat("📝", 1001)} {
		out, _ := run(exit.Usage, stdin, chatWorkspace, args...)
		if out != "" {
			t.Fatal("invalid note printed a receipt")
		}
	}

	for _, bad := range [][]string{
		append(slices.Clone(args), "/private/session"),
		append(slices.Clone(args), "--file", "/private/session"),
		{"device", "progress", "/private/session", chatPostID, "--attachment", attachmentID, "--request-id", suppliedID},
		{"device", "progress", chatChannelID, "/private/session", "--attachment", attachmentID, "--request-id", suppliedID},
		{"device", "progress", chatChannelID, chatPostID, "--attachment", "/private/session", "--request-id", suppliedID},
		{"device", "progress", chatChannelID, chatPostID, "--attachment", attachmentID},
		{"device", "progress", chatChannelID, chatPostID, "--attachment", attachmentID, "--request-id", "00000000-0000-0000-0000-000000000000"},
	} {
		run(exit.Usage, note, chatWorkspace, bad...)
	}

	run(exit.Usage, note, "/private/session", args...)
	run(exit.Auth, note, otherWork, args...)

	if requests != 0 {
		t.Fatal("invalid or out-of-workspace progress contacted a service")
	}

	for range 2 {
		out, stderr := run(exit.Failure, note, chatWorkspace, args...)
		if out != "" || !strings.Contains(stderr, "--request-id "+suppliedID) {
			t.Fatal("ambiguous progress did not direct replay of the same request")
		}
	}

	out, stderr := run(exit.OK, note, chatWorkspace, args...)
	if out != "Shared progress "+postID+" as Current Device Label (request "+requestID+").\n" ||
		!strings.Contains(stderr, "will be shared in the attached Chat thread") {
		t.Fatal("successful progress omitted the sharing notice or used an unverified receipt")
	}

	out, stderr = run(exit.OK, note, chatWorkspace, append([]string{"--json"}, args...)...)

	var receipt map[string]string
	if stderr != "" || sonic.Unmarshal([]byte(out), &receipt) != nil || receipt["id"] != postID ||
		receipt["request_id"] != requestID || receipt["device_name"] != "Current Device Label" {
		t.Fatal("progress did not print a clean JSON receipt")
	}

	out, _ = run(exit.Conflict, note, chatWorkspace, args...)
	if out != "" || requests != 5 {
		t.Fatal("progress printed a false receipt or automatically replayed an ambiguous request")
	}
}

const (
	chooserLabel    = "hep Chat device"
	chooserSession  = "60000000-0000-4000-8000-000000000001"
	chooserPerson   = "60000000-0000-4000-8000-000000000002"
	chooserSeat     = "60000000-0000-4000-8000-000000000003"
	ompJoinOwner    = "01980000-0000-7000-8000-000000000001"
	ompOtherSession = "01980000-0000-7000-8000-000000000002"
	chooserCode     = "BCDF-GHJK"
	chooserURL      = chatIssuer + "/device?user_code=" + chooserCode
)

func TestChatDeviceChooserBindsVerifiedSeatToOriginalOMPSession(t *testing.T) {
	f := newChatFixture(t)
	f.selected(exit.OK, "", "login")
	person := f.secrets[credentials.Service+"/session-chat-qa"]

	var (
		calls          []string
		cancelSeatRead context.CancelFunc
		grantEnded     bool
	)

	// The token payload is deliberately untrusted and disagrees with the
	// service's verified workspace, session, and person.
	claims := `{"wid":"` + otherWork + `","sid":"` + ompOtherSession + `","sub":"unverified"}`
	access := "e30." + base64.RawURLEncoding.EncodeToString([]byte(claims)) + ".signature"
	receipt := `{"workspace_id":"` + chatWorkspace + `","session_id":"` + chooserSession + `","user_id":"` + chooserPerson + `"}`
	seat := `{"id":"` + chooserSeat + `","name":"` + chooserLabel + `","workspace_id":"` + chatWorkspace + `"}`
	current := strings.Replace(seat, chooserSeat, ompOtherSession, 1)
	f.env.Chat.HTTP.Transport = todoRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "id.qa.hep.dev" && r.Method == http.MethodGet {
			return f.transport(r)
		}

		calls = append(calls, r.Method+" "+r.URL.Path)
		if r.URL.Host == "id.qa.hep.dev" {
			switch r.URL.Path {
			case "/oauth/device_authorization":
				return chooserAuthorization(t, r, chooserURL)
			case "/oauth/token":
				if r.ParseForm() != nil {
					t.Error("could not read the chooser grant")
				}

				if r.PostForm.Get("grant_type") == "refresh_token" {
					if !grantEnded || r.PostForm.Get("refresh_token") != "chat-secret-chooser-refresh" {
						t.Error("unexpected refresh of a chooser grant")
					}

					return approvalsAuthReply(http.StatusBadRequest, `{"error":"invalid_grant"}`), nil
				}

				return approvalsAuthReply(http.StatusOK, `{"access_token":"`+access+
					`","refresh_token":"chat-secret-chooser-refresh","token_type":"Bearer","expires_in":300}`), nil
			case "/oauth/revoke":
				if r.ParseForm() != nil || r.PostForm.Get("token") != "chat-secret-chooser-refresh" {
					t.Error("revocation did not receive the exact chooser grant")
				}

				return approvalsAuthReply(http.StatusOK, `{}`), nil
			}
		}

		if r.URL.Path == "/v1/session" {
			return f.transport(r)
		}

		if grantEnded && r.Method == http.MethodDelete && r.URL.Path == "/v1/devices/"+chooserSeat {
			if r.Header.Get("Authorization") != "Bearer chat-secret-access-1" {
				t.Error("the exact seat must be revoked by the verified person after the issuer grant ends")
			}

			return approvalsAuthReply(http.StatusNoContent, ""), nil
		}

		query := ""
		if r.URL.Path == "/v1/devices/channels" {
			query = "limit=20"
		}

		if r.URL.Host != "api.chat.qa.hep.dev" || r.Header.Get("Authorization") != "Bearer "+access ||
			r.URL.RawQuery != query {
			t.Error("Chat did not receive only the dedicated bearer at the expected API")
		}

		switch r.Method + " " + r.URL.Path {
		case "GET /v1/devices/session":
			if grantEnded {
				return approvalsAuthReply(http.StatusUnauthorized, `{}`), nil
			}

			return approvalsAuthReply(http.StatusOK, receipt), nil
		case "POST /v1/devices":
			body, err := io.ReadAll(r.Body)
			if err != nil || string(body) != `{"name":"`+chooserLabel+`","workspace_id":"`+chatWorkspace+`"}` {
				t.Error("the enrollment body did not match the verified workspace and generic label")
			}

			return approvalsAuthReply(http.StatusOK, seat), nil
		case "GET /v1/devices/current":
			if cancelSeatRead != nil {
				cancelSeatRead()

				return nil, r.Context().Err()
			}

			return approvalsAuthReply(http.StatusOK, current), nil
		case "GET /v1/devices/channels":
			return approvalsAuthReply(http.StatusOK, `{"items":[]}`), nil
		case "DELETE /v1/devices/" + chooserSeat:
			return approvalsAuthReply(http.StatusNoContent, ""), nil
		}

		return nil, errors.New("unexpected chooser request")
	})

	join := []string{"device", "join", "--omp-session", ompJoinOwner}

	out := f.run(exit.Auth, "", append(slices.Clone(join), "--device-code-json")...)
	if f.opened != chooserURL || !strings.Contains(out, `"browser_opened":true`) ||
		strings.Contains(
			out,
			access,
		) || strings.Contains(out, ompJoinOwner) || !strings.Contains(out, "join is pending") {
		t.Fatalf("join did not open the exact Accounts URL or exposed the pending scope: %s", out)
	}

	want := []string{
		"POST /oauth/device_authorization", "POST /oauth/token", "GET /v1/devices/session",
		"POST /v1/devices", "GET /v1/devices/current",
	}
	if !slices.Equal(calls, want) {
		t.Fatalf("joined without reconciling the active seat: got %v; want %v", calls, want)
	}

	calls = nil

	f.run(exit.Conflict, "", "device", "join", "--omp-session", ompOtherSession)
	f.run(exit.Auth, "", "device", "status")

	if len(calls) != 0 {
		t.Fatalf("an unconfirmed or differently owned seat reached the server: %v", calls)
	}

	verified := receipt

	for _, pair := range [][2]string{{chooserSession, ompOtherSession}, {chooserPerson, ompOtherSession}, {chatWorkspace, otherWork}} {
		calls = nil
		receipt = strings.Replace(verified, pair[0], pair[1], 1)

		f.run(exit.Auth, "", join...)

		if !slices.Equal(calls, []string{"GET /v1/devices/session"}) {
			t.Fatalf("retry did not refuse a different Accounts session, person, or workspace: %v", calls)
		}
	}

	calls = nil
	receipt = verified
	current = seat

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	cancelSeatRead = cancel

	f.runContext(ctx, exit.Interrupted, "", join...)
	f.run(exit.Auth, "", "device", "status")

	calls = nil
	cancelSeatRead = nil
	f.opened = ""

	if out = f.run(exit.OK, "", join...); !strings.Contains(out, seat) ||
		strings.Contains(out, access) || strings.Contains(out, ompJoinOwner) {
		t.Fatalf("join did not return only the verified seat: %s", out)
	}

	if f.opened != "" || !slices.Equal(calls, []string{"GET /v1/devices/session", "GET /v1/devices/current"}) {
		t.Fatalf("retry did not reuse the exact pending Accounts grant: %v", calls)
	}

	calls = nil

	f.run(exit.Auth, "", "device", "status", "--omp-session", ompOtherSession)
	f.run(exit.Conflict, "", "device", "join")
	f.selected(exit.Auth, "", "device", "channels")
	f.selected(exit.Auth, "", "device", "channels", "--omp-session", ompOtherSession)
	f.run(exit.Usage, "", "device", "disconnect", "--omp-session", ompOtherSession)
	f.run(exit.OK, "", "device", "status")

	if !slices.Equal(calls, []string{"GET /v1/devices/session", "GET /v1/devices/current"}) ||
		f.secrets[credentials.Service+"/session-chat-qa"] != person {
		t.Fatalf("status retargeted or join replaced the previous person sign-in: %v", calls)
	}

	f.selected(exit.OK, "", "device", "channels", "--omp-session", ompJoinOwner)
	f.run(exit.OK, "", "device", "disconnect")
	f.run(exit.Auth, "", "device", "status")

	calls = nil
	receipt = strings.Replace(verified, chooserSession, "00000000-0000-0000-0000-000000000000", 1)

	f.run(exit.Auth, "", "device", "join")
	f.run(exit.Auth, "", "device", "status")

	if !slices.Equal(calls, []string{
		"POST /oauth/device_authorization", "POST /oauth/token", "GET /v1/devices/session",
		"POST /oauth/revoke",
	}) || f.secrets[credentials.Service+"/session-chat-qa"] != person {
		t.Fatalf("an invalid chooser receipt was persisted or its grant was not revoked: %v", calls)
	}

	receipt = verified
	calls = nil

	ctx, cancel = context.WithCancel(t.Context())
	defer cancel()

	cancelSeatRead = cancel

	f.runContext(ctx, exit.Interrupted, "", join...)
	f.run(exit.Auth, "", "device", "status")

	if !slices.Equal(calls, want) {
		t.Fatalf("a successful POST without active confirmation was treated as joined: %v", calls)
	}

	calls, cancelSeatRead, grantEnded = nil, nil, true

	f.run(exit.OK, "", "device", "disconnect")
	f.run(exit.Auth, "", "device", "status")

	if !slices.Equal(calls, []string{
		"GET /v1/devices/session",
		"POST /oauth/token",
		"GET /v1/session",
		"DELETE /v1/devices/" + chooserSeat,
		"POST /oauth/revoke",
	}) {
		t.Fatalf("disconnect did not recover the exact unconfirmed POST receipt through the verified person: %v", calls)
	}

	grantEnded = false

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

	calls = nil

	f.run(exit.Auth, "", "device", "status", "--omp-session", ompJoinOwner)
	f.selected(exit.Auth, "", "device", "channels", "--omp-session", ompJoinOwner)

	if len(calls) != 0 {
		t.Fatalf("an omp session used a standalone enrollment: %v", calls)
	}

	f.selected(exit.OK, "", "device", "channels")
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
	f := newChatFixture(t)

	var requests int

	f.env.Chat.HTTP.Transport = todoRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		requests++

		if r.URL.Path == "/oauth/device_authorization" {
			return chooserAuthorization(t, r, chooserURL)
		}

		return f.transport(r)
	})
	f.env.Keyring = nil
	f.run(exit.Blocked, "", "device", "join")

	if requests != 0 || f.opened != "" {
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
	if requests != 2 || !strings.Contains(out, chooserURL) || !strings.Contains(out, "Could not open the browser") {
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
