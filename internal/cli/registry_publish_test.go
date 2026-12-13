package cli_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/bytedance/sonic"

	"github.com/hepdevorg/hep-cli/internal/credentials"
	"github.com/hepdevorg/hep-cli/internal/exit"
)

const (
	publishSnapshot = `{"repository":"team-skills","version":"v1.0.0","files":[` +
		`{"path":"SKILL.md","content":"IyBUZWFtCg==","executable":true}]}` + "\n"
	publishGitURL  = "https://git.registry.qa.hepinfra.dev/registry.local/acme/team-skills.git"
	publishReceipt = `{"source":{"id":"source-1"},"commit":{"state":"pending","reasons":[]},` +
		`"publisher_id":"user-1","version":"v1.0.0","git_url":"` + publishGitURL + `"}`
	publishKey = "hep_registry-key-must-not-be-read"
)

func publishEndpoint(t *testing.T, f *fixture, check func(http.ResponseWriter, *http.Request)) *atomic.Int64 {
	t.Helper()

	var requests atomic.Int64

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)

		check(w, r)
	}))
	t.Cleanup(server.Close)
	f.registryURL = server.URL
	f.ring.secrets[credentials.Service+"/registry-qa.hepinfra.dev"] = publishKey
	f.onRingGet = func(name string) {
		if name == "registry-qa.hepinfra.dev" {
			t.Error("publication read the legacy Registry key")
		}
	}

	return &requests
}

func assertPublishRequest(t *testing.T, f *fixture, r *http.Request, snapshot string) {
	t.Helper()

	if r.Method != http.MethodPost || r.URL.RequestURI() != "/v1/sources/publish" {
		t.Errorf("unexpected Registry request: %s %s", r.Method, r.URL.RequestURI())
	}

	if !f.issuer.validAccess(r.Header.Get("Authorization"), registryAudience) {
		t.Error("Registry write lacked a person OAuth token for heps-api")
	}

	if r.Header.Get("Content-Type") != "application/json" || r.Header.Get("Accept") != "application/json" {
		t.Error("Registry write did not use JSON")
	}

	body, err := io.ReadAll(r.Body)
	if err != nil || string(body) != snapshot {
		t.Error("Registry write did not contain exactly the supplied snapshot")
	}
}

func TestRegistryPublishSnapshot(t *testing.T) {
	t.Parallel()

	for _, useStdin := range []bool{false, true} {
		name := "file"
		if useStdin {
			name = "stdin-json"
		}

		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newFixture(t)
			f.login()
			f.noTerminal()

			input := publishSnapshot
			if useStdin {
				// The full API limit, including valid JSON trailing whitespace, is accepted.
				input += strings.Repeat(" ", (1<<20)-len(input))
			}

			requests := publishEndpoint(t, f, func(w http.ResponseWriter, r *http.Request) {
				assertPublishRequest(t, f, r, input)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusCreated)

				if _, err := io.WriteString(w, publishReceipt); err != nil {
					t.Error(err)
				}
			})
			f.write("snapshot.json", input)
			f.write("project/SKILL.md", "ambient bytes must not be included")

			args := []string{"registry", "publish", "--env", "qa", "--file"}
			if useStdin {
				args = append(args, "-", "--json")
			} else {
				args = append(args, f.path("snapshot.json"))
			}

			out := f.mustRun(input, args...)
			if requests.Load() != 1 || strings.Contains(out, "IyBUZWFtCg==") || strings.Contains(out, ".sig") {
				t.Fatal("expected exactly one Registry write and no snapshot bytes or token in output")
			}

			if useStdin {
				var receipt struct {
					Source struct {
						ID string `json:"id"`
					} `json:"source"`
					Commit struct {
						State string `json:"state"`
					} `json:"commit"`
					PublisherID string `json:"publisher_id"`
					Version     string `json:"version"`
					GitURL      string `json:"git_url"`
				}
				if err := sonic.Unmarshal([]byte(out), &receipt); err != nil ||
					receipt.Source.ID != "source-1" || receipt.Commit.State != "pending" || receipt.PublisherID != "user-1" ||
					receipt.Version != "v1.0.0" || receipt.GitURL != publishGitURL {
					t.Fatalf("unexpected JSON publication receipt: %s", out)
				}
			} else if !strings.Contains(out, "v1.0.0 (state: pending)") || !strings.Contains(out, publishGitURL) {
				t.Fatalf("publication receipt did not name the version, state and Git URL: %s", out)
			}
		})
	}
}

func TestRegistryPublishDoesNotRetry(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		status int
		code   exit.Code
	}{
		{"unauthorized", http.StatusUnauthorized, exit.Auth},
		{"role-denied", http.StatusForbidden, exit.Auth},
		{"conflict", http.StatusConflict, exit.Conflict},
		{"bad-snapshot", http.StatusUnprocessableEntity, exit.Usage},
		{"unavailable", http.StatusServiceUnavailable, exit.Failure},
		{"redirect", http.StatusSeeOther, exit.Failure},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			f := newFixture(t)
			f.login()
			f.noTerminal()

			var refreshesAtWrite atomic.Int64

			requests := publishEndpoint(t, f, func(w http.ResponseWriter, r *http.Request) {
				refreshesAtWrite.Store(f.issuer.refreshes.Load())

				assertPublishRequest(t, f, r, publishSnapshot)
				w.Header().Set("Location", "/not-the-publish-endpoint")
				w.Header().Set("Retry-After", "0")
				w.WriteHeader(tc.status)

				if _, err := io.WriteString(w, `{"detail":"do-not-print-this-body"}`); err != nil {
					t.Error(err)
				}
			})

			out, stderr, code := f.run(publishSnapshot, "registry", "publish", "--file", "-", "--json")
			if code != int(tc.code) || out != "" || requests.Load() != 1 ||
				f.issuer.refreshes.Load() != refreshesAtWrite.Load() {
				t.Fatalf("publish: code %d, %d Registry requests, %d refreshes after the write", code,
					requests.Load(), f.issuer.refreshes.Load()-refreshesAtWrite.Load())
			}

			if !strings.Contains(stderr, tc.code.Name()) || strings.Contains(stderr, "do-not-print-this-body") ||
				strings.Contains(stderr, "IyBUZWFtCg==") || strings.Contains(stderr, publishKey) ||
				strings.Contains(stderr, ".sig") {
				t.Fatal("publication failure did not return a sanitized CLI error")
			}
		})
	}
}

func TestRegistryPublishRefusesWithoutWrite(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.noTerminal()

	requests := publishEndpoint(t, f, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	})

	args := []string{"registry", "publish", "--env", "qa", "--file", "-"}
	if _, stderr, code := f.run(publishSnapshot, args...); code != int(exit.Auth) ||
		!strings.Contains(stderr, "hep login --env qa") {
		t.Fatalf("signed-out publication: code %d, %s", code, stderr)
	}

	if _, stderr, code := f.run(strings.Repeat(" ", (1<<20)+1), args...); code != int(exit.Usage) ||
		!strings.Contains(stderr, "exceeds 1 MiB") {
		t.Fatalf("oversized publication: code %d, %s", code, stderr)
	}

	f.terminal = true
	if _, stderr, code := f.run(publishSnapshot, args...); code != int(exit.Usage) ||
		!strings.Contains(stderr, "not a terminal") {
		t.Fatalf("terminal publication: code %d, %s", code, stderr)
	}

	if requests.Load() != 0 {
		t.Fatalf("refused publication sent %d Registry requests", requests.Load())
	}
}
