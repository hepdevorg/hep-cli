package cli_test

import (
	"errors"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/bytedance/sonic"

	"github.com/hepdevorg/hep-cli/internal/cli"
	"github.com/hepdevorg/hep-cli/internal/exit"
)

const (
	agentDMID        = "70000000-0000-4000-8000-000000000001"
	agentDMCurrent   = "/v1/agent-dms/current"
	agentDMMessages  = "/v1/agent-dms/" + agentDMID + "/messages"
	agentDMReceipt   = `{"id":"` + agentDMID + `","device_id":"` + chooserSeat + `","workspace_id":"` + chatWorkspace + `"}`
	agentDMTimestamp = "2026-12-05T01:02:03.123456Z"
)

func agentDMArgs(workspace, owner, device, verb string, opts ...string) []string {
	return append([]string{
		"--env", "qa", "--workspace", workspace, "device", "dm", verb,
		"--omp-session", owner, "--device-id", device,
	}, opts...)
}

func newAgentDMFixture(t *testing.T, handler func(*http.Request) (*http.Response, error)) *chatChooserFixture {
	t.Helper()
	f := newChatChooserFixture(t)
	f.run(exit.OK, "", "device", "join", "--omp-session", ompJoinOwner)
	f.env.Chat.HTTP.Transport = todoRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		if strings.HasPrefix(r.URL.Path, "/v1/agent-dms/") {
			if r.URL.Scheme != "https" || r.URL.Host != "api.chat.qa.hepinfra.dev" ||
				r.Header.Get("Authorization") != "Bearer "+f.access {
				t.Fatal("DM transport escaped its original environment or dedicated credential")
			}

			f.calls = append(f.calls, r.Method+" "+r.URL.Path)

			return handler(r)
		}

		return f.chooserTransport(r)
	})
	f.calls = nil

	return f
}

func TestChatDeviceDMReadsOnePageAndPreservesOpaqueCursor(t *testing.T) {
	const (
		cursor       = "opaque+/?&=cursor"
		ownerMessage = `{"id":"` + chatPostID + `","body":"literal \\n and \u001b control","sender":"owner","created_at":"` + agentDMTimestamp + `"}`
	)

	var queries []string

	f := newAgentDMFixture(t, func(r *http.Request) (*http.Response, error) {
		if r.Method != http.MethodGet {
			t.Fatal("read created or modified the DM")
		}

		switch r.URL.Path {
		case agentDMCurrent:
			return approvalsAuthReply(http.StatusOK, agentDMReceipt), nil
		case agentDMMessages:
			q := r.URL.Query()
			if q.Get("limit") != "1" || len(q) > 2 {
				t.Fatalf("unbounded or escaped query: %v", q)
			}

			queries = append(queries, q.Get("cursor"))
			if len(queries) == 1 {
				return approvalsAuthReply(http.StatusOK, `{"items":[`+ownerMessage+`],"next_cursor":"`+cursor+`"}`), nil
			}

			return approvalsAuthReply(http.StatusOK, `{"items":[]}`), nil
		default:
			t.Fatalf("unexpected DM path: %s", r.URL.Path)
			return nil, errors.New("unexpected DM path")
		}
	})
	read := agentDMArgs(chatWorkspace, ompJoinOwner, chooserSeat, "read", "--limit", "1")
	out := f.run(exit.OK, "ignored stdin", read...)

	var page struct {
		Items      []struct{ Body, Sender string }
		NextCursor string `json:"next_cursor"`
	}
	if err := sonic.ConfigStd.Unmarshal([]byte(out), &page); err != nil || len(page.Items) != 1 ||
		page.Items[0].Body != "literal \\n and \x1b control" || page.Items[0].Sender != "owner" || page.NextCursor != cursor {
		t.Fatalf("unexpected first DM page: %q (%v)", out, err)
	}

	f.run(exit.OK, "", append(read, "--cursor", page.NextCursor)...)

	if !slices.Equal(queries, []string{"", cursor}) {
		t.Fatalf("cursor was changed or pages were fetched automatically: %v", queries)
	}
}

func TestChatDeviceDMSendRetriesAmbiguousReceiptWithExactIntent(t *testing.T) {
	const intended = "  literal $() 🦋\nsecond line\n"

	var attempts []string

	f := newAgentDMFixture(t, func(r *http.Request) (*http.Response, error) {
		if r.Method != http.MethodPost {
			t.Fatalf("unexpected DM operation: %s", r.Method)
		}

		if r.URL.Path == agentDMCurrent {
			if r.Body != nil && r.Body != http.NoBody {
				t.Fatal("opening the current DM leaked request data")
			}

			return approvalsAuthReply(http.StatusOK, agentDMReceipt), nil
		}

		if r.URL.Path != agentDMMessages {
			t.Fatalf("unexpected message path: %s", r.URL.Path)
		}

		wire, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatal(err)
		}

		attempts = append(attempts, string(wire))

		var request struct {
			Body      string `json:"body"`
			RequestID string `json:"request_id"`
		}
		if err = sonic.ConfigStd.Unmarshal(
			wire,
			&request,
		); err != nil || request.Body != intended ||
			request.RequestID != chatRequestID {
			t.Fatal("send changed the explicit text or intent ID")
		}

		if len(attempts) == 1 {
			return nil, errors.New("response lost after commit")
		}

		encoded, err := sonic.ConfigStd.Marshal(intended)
		if err != nil {
			t.Fatal(err)
		}

		return approvalsAuthReply(http.StatusCreated, `{"id":"`+chatPostID+`","body":`+string(encoded)+
			`,"sender":"agent","created_at":"`+agentDMTimestamp+`"}`), nil
	})

	out := f.run(exit.OK, intended,
		agentDMArgs(chatWorkspace, ompJoinOwner, chooserSeat, "send", "--request-id", chatRequestID)...)
	if len(attempts) != 2 || attempts[0] != attempts[1] || !strings.Contains(out, chatPostID) ||
		!strings.Contains(out, chatRequestID) {
		t.Fatal("the same send was not retried exactly once with a durable receipt")
	}
}

func TestChatDeviceDMRejectsRevokedAndReplacedBindings(t *testing.T) {
	current := agentDMReceipt
	f := newAgentDMFixture(t, func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != agentDMCurrent {
			t.Fatal("unverified enrollment reached DM messages")
		}

		return approvalsAuthReply(http.StatusOK, current), nil
	})
	read := agentDMArgs(chatWorkspace, ompJoinOwner, chooserSeat, "read")
	f.run(exit.Auth, "", agentDMArgs(otherWork, ompJoinOwner, chooserSeat, "read")...)
	f.run(
		exit.Auth,
		"explicit text",
		agentDMArgs(otherWork, ompJoinOwner, chooserSeat, "send", "--request-id", chatRequestID)...)
	f.run(exit.Auth, "", agentDMArgs(chatWorkspace, ompOtherSession, chooserSeat, "read")...)
	f.run(exit.Auth, "", agentDMArgs(chatWorkspace, ompJoinOwner, ompOtherSession, "read")...)

	wrongProfile := slices.Clone(read)
	wrongProfile[1] = "prod"
	f.run(exit.Auth, "", wrongProfile...)

	if len(f.calls) != 0 {
		t.Fatalf("a local binding mismatch contacted the service: %v", f.calls)
	}

	for _, identity := range []string{
		strings.Replace(chooserIdentity, chatWorkspace, otherWork, 1),
		strings.Replace(chooserIdentity, chooserSession, ompOtherSession, 1),
		strings.Replace(chooserIdentity, chooserPerson, ompOtherSession, 1),
	} {
		f.identity, f.calls = identity, nil
		f.run(exit.Auth, "", read...)

		if !slices.Equal(f.calls, []string{"GET /v1/devices/session"}) {
			t.Fatalf("a different Accounts identity was accepted: %v", f.calls)
		}
	}

	f.identity = chooserIdentity
	f.currentSeat = strings.Replace(chooserSeatJSON, chooserSeat, ompOtherSession, 1)
	f.run(exit.Auth, "", read...)
	f.currentSeat = chooserSeatJSON
	current = strings.Replace(agentDMReceipt, chatWorkspace, otherWork, 1)

	f.run(exit.Auth, "", read...)

	transport := f.env.Chat.HTTP.Transport
	f.env.Chat.HTTP.Transport = todoRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodGet && r.URL.Path == "/v1/devices/current" {
			return approvalsAuthReply(http.StatusNotFound, "{}"), nil
		}

		return transport.RoundTrip(r)
	})
	f.calls = nil
	f.run(exit.NotFound, "", read...)

	if !slices.Equal(f.calls, []string{"GET /v1/devices/session"}) {
		t.Fatalf("a remotely revoked device reached the DM: %v", f.calls)
	}

	f.env.Chat.HTTP.Transport = transport

	// Revocation and a replacement enrollment in the same omp session must
	// not allow the original caller to follow the replacement device.
	f.run(exit.OK, "", "device", "disconnect")
	f.calls = nil
	f.run(exit.Auth, "", read...)
	f.env.Chat.HTTP.Transport = todoRoundTripFunc(f.chooserTransport)
	f.currentSeat = strings.Replace(chooserSeatJSON, chooserSeat, ompOtherSession, 1)
	f.identity = strings.Replace(chooserIdentity, chooserSession, ompOtherSession, 1)
	// Use the replacement ID in both the enrollment receipt and active seat.
	original := f.env.Chat.HTTP.Transport
	f.env.Chat.HTTP.Transport = todoRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		res, err := original.RoundTrip(r)
		if err == nil && r.Method == http.MethodPost && r.URL.Path == "/v1/devices" {
			if closeErr := res.Body.Close(); closeErr != nil {
				return nil, closeErr
			}

			return approvalsAuthReply(http.StatusOK, f.currentSeat), nil
		}

		return res, err
	})
	f.run(exit.OK, "", "device", "join", "--omp-session", ompJoinOwner)
	f.calls = nil
	f.run(exit.Auth, "", read...)

	if len(f.calls) != 0 {
		t.Fatalf("the old device tried to follow its replacement: %v", f.calls)
	}
}

func TestChatDeviceDMRechecksAccountsIdentityAfterRefresh(t *testing.T) {
	const refreshed = "chat-secret-rotated-device"

	var reads int

	f := newAgentDMFixture(t, func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == agentDMCurrent {
			return approvalsAuthReply(http.StatusOK, agentDMReceipt), nil
		}

		reads++

		return approvalsAuthReply(http.StatusUnauthorized, "{}"), nil
	})
	transport := f.env.Chat.HTTP.Transport
	f.env.Chat.HTTP.Transport = todoRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "id.qa.hepinfra.dev" && r.URL.Path == "/oauth/token" && r.ParseForm() == nil &&
			r.PostForm.Get("grant_type") == "refresh_token" {
			if r.PostForm.Get("client_id") != "hepy-device" ||
				r.PostForm.Get("refresh_token") != "chat-secret-chooser-refresh" {
				t.Fatal("retry tried to refresh a different credential")
			}

			f.access = refreshed
			f.identity = strings.Replace(chooserIdentity, chooserPerson, ompOtherSession, 1)

			return approvalsAuthReply(http.StatusOK, `{"access_token":"`+refreshed+`",`+
				`"refresh_token":"chat-secret-new-refresh","token_type":"Bearer","expires_in":300}`), nil
		}

		return transport.RoundTrip(r)
	})

	f.run(exit.Auth, "", agentDMArgs(chatWorkspace, ompJoinOwner, chooserSeat, "read")...)

	if reads != 1 || !slices.Equal(f.calls, []string{
		"GET /v1/devices/session", "GET /v1/devices/current", "GET " + agentDMCurrent, "GET " + agentDMMessages,
		"GET /v1/devices/session",
	}) {
		t.Fatalf("refresh did not stop at the changed Accounts subject: %v", f.calls)
	}
}

func TestChatDeviceDMSendPreservesAllowlistedProblemsWithoutRetry(t *testing.T) {
	for _, tc := range []struct {
		name, problem, retryAfter, wantMessage string
		status, seconds                        int
		code                                   exit.Code
	}{
		{"rate limit", "dm_rate_limit", "60", "rate limited", http.StatusTooManyRequests, 60, exit.Failure},
		{"append busy", "dm_append_busy", "1", "append is busy", http.StatusServiceUnavailable, 1, exit.Failure},
		{"unbounded delay", "dm_append_busy", "99999", "retry later", http.StatusServiceUnavailable, 0, exit.Failure},
		{"nonnumeric delay", "dm_rate_limit", "+60", "retry later", http.StatusTooManyRequests, 0, exit.Failure},
		{"storage", "dm_storage_limit", "60", "storage limit", http.StatusConflict, 0, exit.Conflict},
		{"request ID", "dm_message_intent_conflict", "", "different Chat DM message", http.StatusConflict, 0, exit.Conflict},
		{"wrong status", "dm_rate_limit", "60", "could not apply", http.StatusConflict, 0, exit.Conflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var attempts int

			f := newAgentDMFixture(t, func(r *http.Request) (*http.Response, error) {
				if r.URL.Path == agentDMCurrent {
					return approvalsAuthReply(http.StatusOK, agentDMReceipt), nil
				}

				attempts++
				res := approvalsAuthReply(
					tc.status,
					`{"code":"`+tc.problem+`","detail":"private upstream description"}`,
				)
				res.Header = http.Header{"Retry-After": {tc.retryAfter}}

				return res, nil
			})
			out := f.run(tc.code, "explicit message",
				agentDMArgs(chatWorkspace, ompJoinOwner, chooserSeat, "send", "--request-id", chatRequestID)...)

			var failure struct {
				Error struct {
					Problem, Message  string
					RetryAfterSeconds int `json:"retry_after_seconds"`
				}
			}

			wantProblem := tc.problem
			if tc.name == "wrong status" {
				wantProblem = ""
			}

			if err := sonic.ConfigStd.Unmarshal([]byte(out), &failure); err != nil ||
				failure.Error.Problem != wantProblem || failure.Error.RetryAfterSeconds != tc.seconds ||
				!strings.Contains(
					failure.Error.Message,
					tc.wantMessage,
				) || strings.Contains(out, "private upstream description") ||
				attempts != 1 {
				t.Fatalf("unexpected failure after %d writes: %s (%v)", attempts, out, err)
			}
		})
	}
}

func TestChatDeviceDMSendReportsReceiptOnBrokenStdoutPipe(t *testing.T) {
	const child = "HEP_TEST_CHAT_DM_BROKEN_STDOUT"
	//nolint:forbidigo // The test binary's own re-exec switch.
	if os.Getenv(child) == "1" {
		f := newAgentDMFixture(t, func(r *http.Request) (*http.Response, error) {
			if r.URL.Path == agentDMCurrent {
				return approvalsAuthReply(http.StatusOK, agentDMReceipt), nil
			}

			return approvalsAuthReply(http.StatusCreated, `{"id":"`+chatPostID+
				`","body":"committed","sender":"agent","created_at":"`+agentDMTimestamp+`"}`), nil
		})
		f.env.Stdin = strings.NewReader("committed")
		//nolint:forbidigo // Exercise the real broken fd 1.
		f.env.Stdout, f.env.Stderr = os.Stdout, os.Stderr

		args := append([]string{"chat", "--json"},
			agentDMArgs(chatWorkspace, ompJoinOwner, chooserSeat, "send", "--request-id", chatRequestID)...)
		os.Exit(cli.Execute(t.Context(), &f.env, args))
	}

	stderr := runChatWithBrokenStdout(t, child)
	if !strings.Contains(stderr, "Chat DM was committed") || !strings.Contains(stderr, "--request-id "+chatRequestID) {
		t.Fatalf("broken pipe lost the DM request ID: %s", stderr)
	}
}
