package arena

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/bytedance/sonic"
)

type attachmentTransport func(*http.Request) (*http.Response, error)

func (roundTrip attachmentTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	defer r.Body.Close() //nolint:errcheck // It is only read by the test transport.

	return roundTrip(r)
}

func attachmentReply(body string) *http.Response {
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}
}

func attachmentArgs(t *testing.T, size int64) json.RawMessage {
	t.Helper()

	path := filepath.Join(t.TempDir(), "notes.txt")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	if err := os.Truncate(path, size); err != nil {
		t.Fatal(err)
	}

	args, err := sonic.ConfigStd.Marshal(map[string]any{"target": "#all", "files": []string{path}})
	if err != nil {
		t.Fatal(err)
	}

	return args
}

func TestSendFilesSizeBoundary(t *testing.T) {
	t.Parallel()

	const limit = 25 << 20

	var uploaded, sent bool

	transport := attachmentTransport(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/agent-api/attachment/upload":
			uploaded = true

			reader, err := r.MultipartReader()
			if err != nil {
				return nil, err
			}

			for {
				part, err := reader.NextPart()
				if err != nil {
					return nil, err
				}

				if part.FormName() == "files" {
					size, err := io.Copy(io.Discard, part)
					if err != nil || size != limit {
						t.Fatalf("uploaded %d bytes, error %v", size, err)
					}

					return attachmentReply(`{"attachments":[{"attachmentId":"a1"}]}`), nil
				}
			}
		case "/agent-api/message/send":
			sent = true

			return attachmentReply(`{}`), nil
		default:
			t.Fatalf("unexpected request %s", r.URL.Path)

			return nil, nil
		}
	})
	bridge := &Bridge{Client: Client{Origin: "https://arena.example", HTTP: &http.Client{Transport: transport}}}
	token := "agent-token"
	bridge.token.Store(&token)

	if _, err := bridge.sendFiles(t.Context(), attachmentArgs(t, limit)); err != nil || !uploaded || !sent {
		t.Fatalf("25 MiB file: uploaded=%t, sent=%t, error=%v", uploaded, sent, err)
	}

	uploaded, sent = false, false
	_, err := bridge.sendFiles(t.Context(), attachmentArgs(t, limit+1))

	var refused *APIError
	if !errors.As(err, &refused) || refused.Code != "ATTACHMENT_INPUT" || uploaded || sent {
		t.Fatalf("25 MiB + 1 byte: uploaded=%t, sent=%t, error=%v", uploaded, sent, err)
	}
}

func TestSendFilesDeadline(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name        string
		upload      time.Duration
		send        time.Duration
		cancel      time.Duration
		wantElapsed time.Duration
		wantErr     error
	}{
		{name: "legal batch at one MiB per second", upload: 250 * time.Second, wantElapsed: 250 * time.Second},
		{
			name: "normal send keeps its deadline", send: time.Minute,
			wantElapsed: 30 * time.Second, wantErr: context.DeadlineExceeded,
		},
		{
			name: "stalled upload has a deadline", upload: 10 * time.Minute,
			wantElapsed: 5 * time.Minute, wantErr: context.DeadlineExceeded,
		},
		{
			name: "caller cancellation interrupts upload", upload: time.Minute, cancel: time.Second,
			wantElapsed: time.Second, wantErr: context.Canceled,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := attachmentArgs(t, 1)

			synctest.Test(t, func(t *testing.T) {
				transport := attachmentTransport(func(r *http.Request) (*http.Response, error) {
					wait, body := tc.upload, `{"attachments":[{"attachmentId":"a1"}]}`
					if r.URL.Path == "/agent-api/message/send" {
						wait, body = tc.send, `{}`
					}

					if wait > 0 {
						select {
						case <-time.After(wait):
						case <-r.Context().Done():
							return nil, r.Context().Err()
						}
					}

					return attachmentReply(body), nil
				})
				client := &http.Client{Transport: transport, Timeout: 30 * time.Second}
				bridge := &Bridge{Client: Client{Origin: "https://arena.example", HTTP: client}}
				token := "agent-token"
				bridge.token.Store(&token)

				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()

				if tc.cancel > 0 {
					defer time.AfterFunc(tc.cancel, cancel).Stop()
				}

				start := time.Now()
				_, err := bridge.sendFiles(ctx, args)

				if elapsed := time.Since(start); !errors.Is(err, tc.wantErr) || elapsed != tc.wantElapsed {
					t.Fatalf("send-files took %v, error %v; want %v, %v", elapsed, err, tc.wantElapsed, tc.wantErr)
				}
			})
		})
	}
}
