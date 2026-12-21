package cli_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/bytedance/sonic"

	"github.com/hepdevorg/hep-cli/internal/config"
	"github.com/hepdevorg/hep-cli/internal/exit"
)

func TestBrainDreamPolicyReviewAndRunPreserveExplicitChoices(t *testing.T) {
	const (
		policy = `{"scope":"/company","expected_version":0,"enabled":false,"paused":true,"model":"virtual",` +
			`"schedule":{"frequency":"weekly","weekday":0,"time":"02:30","zone":"America/New_York"},` +
			`"limits":{"budget_micros":40000,"changes":1},"roots":["https://example.org/docs"],"actions":["merge"]}`
		run    = `{"scope":"/company","operation_id":"` + brainOperation + `"}`
		review = `{"scope":"/company","run_id":"` + searchID + `","suggestion":0,"verdict":"unsafe","rehearsed":false}`
		result = `{"scope":"/company","version":1,"enabled":false,"paused":true,"next_run":"2027-01-01T01:00:00Z",` +
			`"gates":{"merge":{"enabled":false,"unsafe":1}}}`
	)

	f := newFixture(t)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !f.issuer.validAccess(r.Header.Get("Authorization"), brainAudience) {
			t.Error("dream actions did not use the shared Brain sign-in")
		}

		switch r.URL.Path {
		case "/v1/dream-policy":
			body := brainMemoryRequest(t, w, r, "dream-policy")
			if string(body) != policy && string(body) != `{"scope":"/company"}` {
				t.Error("changed schedule, bounds or enabled state")
			}

			fmt.Fprint(w, result)
		case "/v1/dream-run":
			if string(brainMemoryRequest(t, w, r, "dream-run")) != run {
				t.Error("lost stable dream operation ID")
			}

			fmt.Fprint(w, `{"queued":false}`)
		case "/v1/dream-review":
			if string(brainMemoryRequest(t, w, r, "dream-review")) != review {
				t.Error("lost review verdict or index zero")
			}

			fmt.Fprint(w, result)
		default:
			t.Error("unexpected dream operation")
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	f.env = config.Source{"HEP_BRAIN_API_URL": server.URL}
	f.mustRun("", "--qa", "login")

	for _, tc := range []struct{ operation, body string }{{"dream-policy", policy}, {"dream-review", review}} {
		out := f.mustRun(tc.body, "--qa", "brain", tc.operation, "--stdin", "--json")
		if !strings.Contains(out, `"unsafe":1`) || !strings.Contains(out, `"enabled":false`) {
			t.Fatal("dream command hid review or safety state")
		}
	}

	out := f.mustRun("", "--qa", "brain", "dream-policy", "--scope", "/company")
	if !strings.Contains(out, "2027-01-01T01:00:00Z") {
		t.Fatal("policy omitted the next scheduled run")
	}

	out = f.mustRun(run, "--qa", "brain", "dream-run", "--stdin", "--json")
	if !strings.Contains(out, `"queued":false`) {
		t.Fatal("an unqueued run was reported as scheduled")
	}
}

func TestBrainDreamHistoryPreservesPagingAndUnknownCost(t *testing.T) {
	env := brainFixture(t, func(w http.ResponseWriter, r *http.Request) {
		body := brainMemoryRequest(t, w, r, "dream-history")

		var query struct {
			Scope  string `json:"scope"`
			Before string `json:"before"`
			Limit  int    `json:"limit"`
		}
		if sonic.Unmarshal(body, &query) != nil || query.Scope != "/projects/payments" ||
			query.Before != searchID || query.Limit != 3 {
			t.Error("lost dream history scope or page boundary")
		}

		fmt.Fprintf(w, `{"runs":[{"run_id":%q,"status":"stale","uncovered":2,"applied":[],`+
			`"result":{"usage":{"cost_micros":null}}}],"next":%q}`, brainSessionID, brainOperation)
	})
	out, _ := brainExecute(t, env, "", exit.OK, "dream-history", "--scope", "/projects/payments", "--limit", "3",
		"--before", searchID, "--json")

	if !strings.Contains(out, `"cost_micros":null`) || !strings.Contains(out, `"uncovered":2`) ||
		!strings.Contains(out, brainOperation) {
		t.Fatal("history lost unknown costs, uncovered subjects or cursor")
	}
}

func TestBrainDreamRejectsAmbiguousOrUnversionedActions(t *testing.T) {
	env := brainFixture(t, func(http.ResponseWriter, *http.Request) {
		t.Error("invalid dream request reached Brain")
	})

	for _, tc := range []struct{ operation, body string }{
		{"dream-policy", `{"scope":"/company","enabled":false}`},
		{"dream-policy", `{"scope":"/company","paused":true,"expected_version":-1}`},
		{"dream-policy", `{"scope":"/me"}`},
		{"dream-history", `{"scope":"/projects/accounts","limit":51}`},
		{"dream-review", `{"scope":"/company","run_id":"` + searchID + `","verdict":"appropriate"}`},
		{"dream-run", `{"scope":"/company"}`},
		{"dream-run", `{"scope":"/company","operation_id":"` + searchID + `","credential":"secret"}`},
	} {
		brainExecute(t, env, tc.body, exit.Usage, tc.operation, "--stdin")
	}

	brainExecute(t, env, "{}", exit.Usage, "dream-history", "--stdin", "--before", searchID)
	brainExecute(t, env, "", exit.Usage, "dream-policy", "--scope", "/teams/payments")

	// A configured key takes precedence; never fall back to a live login
	// for a human management action.
	brainExecute(t, env, "", exit.Auth, "dream-policy", "--scope", "/company")
	brainExecute(t, env, `{"scope":"/company","operation_id":"`+brainOperation+`"}`, exit.Auth, "dream-run", "--stdin")
}
