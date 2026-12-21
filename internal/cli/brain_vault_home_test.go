package cli_test

import (
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/bytedance/sonic"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

const (
	vaultItemA = "00000000-0000-7000-8000-00000000000a"
	vaultItemB = "00000000-0000-7000-8000-00000000000b"
	vaultItemC = "00000000-0000-7000-8000-00000000000c"
)

// Catches: --all-scopes silently widened or narrowed by a project or scope the server would refuse.
func TestBrainSearchAllScopesRefusesProjectBeforeRequest(t *testing.T) {
	env := brainFixture(t, func(http.ResponseWriter, *http.Request) { t.Error("refused search reached network") })

	brainExecute(t, env, "", exit.Usage, "search", "refunds", "--all-scopes", "--project", "accounts")
	brainExecute(t, env, "", exit.Usage, "search", "refunds", "--all-scopes", "--scope", "/company")
}

// Catches: --keyword still charging an embedding, --all-scopes not reaching the server, and default
// searches changing today's hybrid chain behaviour.
func TestBrainSearchKeywordAllScopesRequest(t *testing.T) {
	var bodies []map[string]any

	env := brainFixture(t, func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := sonic.ConfigDefault.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}

		bodies = append(bodies, body)

		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"text":"","items":[],"resolution_etag":"e","estimated_tokens":0,"trace":[]}`)
	})

	brainExecute(t, env, "", exit.OK, "search", "refunds", "--keyword", "--all-scopes")
	brainExecute(t, env, "", exit.OK, "search", "refunds")

	if bodies[0]["match"] != "keyword" || bodies[0]["within"] != "readable" || bodies[0]["project"] != nil ||
		bodies[0]["scopes"] != nil {
		t.Errorf("keyword readable search sent %v", bodies[0])
	}

	if _, ok := bodies[1]["match"]; ok {
		t.Errorf("default search sent match: %v", bodies[1])
	}

	if _, ok := bodies[1]["within"]; ok {
		t.Errorf("default search sent within: %v", bodies[1])
	}
}

// Catches: a suspended hit read as followable guidance, its body shown, or states shown as raw codes.
func TestBrainSearchRendersOverlayStates(t *testing.T) {
	env := brainFixture(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"text":"","resolution_etag":"e","estimated_tokens":0,"trace":[],"items":[
			%s,%s,%s]}`,
			searchHit(vaultItemA, "suspended", "Never refund in cash"),
			searchHit(vaultItemB, "contested", "Refund within 30 days"),
			searchHit(vaultItemC, "provisional", "Refunds need a ticket"))
	})

	out, _ := brainExecute(t, env, "", exit.OK, "search", "refunds", "--keyword")

	for _, want := range []string{
		"title: Never refund in cash", "Suspended. STOP: do not follow this entry.",
		"title: Refund within 30 days", "Contested: under dispute.",
		"title: Refunds need a ticket", "Provisional: not yet accepted.",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in %q", want, out)
		}
	}

	if strings.Contains(out, "secret body") {
		t.Errorf("suspended body shown: %q", out)
	}
}

func searchHit(id, state, title string) string {
	return fmt.Sprintf(`{"id":%q,"revision":2,"kind":"decision","path":"/company/decisions/x.md",
		"state":%q,"title":%q,"body":"secret body","origin":"human","enforcement":"default",
		"effective":true,"reason":"in_chain","supersedes":[],"overrides":[],"valid_from":"2026-05-01T00:00:00Z",
		"score":{"rrf":0.1}}`, id, state, title)
}

// Catches: new filters refused, composition dropped, or a suspended item shown without its STOP warning.
func TestBrainHealthOverlayFiltersAndComposition(t *testing.T) {
	const body = `{"counts":{"never_used":0,"stale":0,"pending_retirement":0,"mandatory_flagged":0,
		"quarantined":1,"suspended":1,"contested":0,"provisional":2},
		"composition":[{"level":"company","kind":"decision","state":"accepted","count":12},
		{"level":"team","kind":"learning","enforcement":"mandatory","state":"suspended","count":1}],
		"items":[{"id":"` + vaultItemA + `","kind":"learning","revision":3,"state":"suspended","title":"Rotate keys"},
		{"id":"` + vaultItemB + `","kind":"decision","revision":1,"state":"accepted"}]}`

	env := brainFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("filter") != "suspended" {
			t.Errorf("unexpected health request: %s", r.URL)
		}

		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, body)
	})

	out, _ := brainExecute(t, env, "", exit.OK, "health", "--filter", "suspended")

	for _, want := range []string{
		"suspended: 1\n", "provisional: 2\n", "contested: 0\n",
		"company  decision  Accepted: 12\n", "team  learning  mandatory  Suspended: 1\n",
		vaultItemA + "  learning  revision 3  Suspended. STOP: do not follow this entry.\n  title: Rotate keys\n",
		vaultItemB + "  decision  revision 1  Accepted\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in %q", want, out)
		}
	}

	out, _ = brainExecute(t, env, "", exit.OK, "health", "--filter", "suspended", "--json")

	var printed, api any
	if sonic.UnmarshalString(out, &printed) != nil || sonic.UnmarshalString(body, &api) != nil ||
		!reflect.DeepEqual(printed, api) {
		t.Errorf("--json does not mirror the API: %q", out)
	}

	brainExecute(t, env, "", exit.Usage, "health", "--filter", "overdue")
}

// Catches: a readable feed sent without a bounded window, involvement or duration since dropped.
func TestBrainActivityReadableRequest(t *testing.T) {
	var got struct {
		Since       string `json:"since"`
		Involvement string `json:"involvement"`
		Limit       int    `json:"limit"`
		Cursor      string `json:"cursor"`
	}

	env := brainFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/activity" || sonic.ConfigDefault.NewDecoder(r.Body).Decode(&got) != nil {
			t.Errorf("unexpected activity request: %s", r.URL)
		}

		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"items":[]}`)
	})

	before := time.Now()

	brainExecute(t, env, "", exit.OK, "activity", "--involvement", "readable", "--since", "7d",
		"--limit", "40", "--cursor", "c+/=")

	since, err := time.Parse(time.RFC3339, got.Since)
	if err != nil || got.Involvement != "readable" || got.Limit != 40 || got.Cursor != "c+/=" ||
		since.Before(before.Add(-7*24*time.Hour-time.Minute)) || since.After(time.Now().Add(-7*24*time.Hour)) {
		t.Errorf("unexpected readable activity body: %+v", got)
	}

	brainExecute(t, env, "", exit.OK, "activity", "--involvement", "readable")

	since, err = time.Parse(time.RFC3339, got.Since)
	if err != nil || since.After(time.Now().Add(-30*24*time.Hour)) {
		t.Errorf("readable activity without --since must default to 30 days: %+v", got)
	}

	got.Involvement = ""

	brainExecute(t, env, "", exit.OK, "activity", "--since", "2026-01-01T00:00:00Z")

	if got.Involvement != "" || got.Since != "2026-01-01T00:00:00Z" {
		t.Errorf("default activity changed: %+v", got)
	}
}

// Catches: out-of-range readable windows and unknown involvement reaching the server.
func TestBrainActivityRefusesBeforeRequest(t *testing.T) {
	env := brainFixture(t, func(http.ResponseWriter, *http.Request) { t.Error("refused activity reached network") })

	brainExecute(t, env, "", exit.Usage, "activity", "--involvement", "readable", "--since", "91d")
	// The server measures 90 days after hep sends since, so the exact boundary always fails there.
	brainExecute(t, env, "", exit.Usage, "activity", "--involvement", "readable", "--since", "90d")
	brainExecute(t, env, "", exit.Usage, "activity", "--involvement", "readable", "--since",
		time.Now().Add(-90*24*time.Hour+30*time.Second).UTC().Format(time.RFC3339))
	brainExecute(t, env, "", exit.Usage, "activity", "--involvement", "everyone")
	brainExecute(t, env, "", exit.Usage, "activity", "--since", "soon")
}

// Catches: activity rows losing state words, STOP, origin, involvement or relative and exact times,
// and --json re-shaping the API response.
func TestBrainActivityRendering(t *testing.T) {
	at := time.Now().Add(-2 * time.Hour).UTC().Truncate(time.Second).Format(time.RFC3339)
	body := fmt.Sprintf(`{"items":[
		{"id":%[1]q,"item_id":%[1]q,"revision":4,"event":"revised","at":%[4]q,"title":"Rotate keys",
		"state":"suspended","scope":"/company","kind":"learning","origin":"agent","involvement":"none"},
		{"id":%[2]q,"item_id":%[2]q,"revision":1,"event":"created","at":%[4]q,"title":"Ship Fridays",
		"state":"provisional","scope":"/teams/web","kind":"decision","origin":"human","involvement":"authored"},
		{"id":%[3]q,"item_id":%[3]q,"revision":2,"event":"objection","at":%[4]q,"title":"Pin deps",
		"state":"contested","scope":"/company","kind":"decision","involvement":"evaluated","note":"too strict"},
		{"id":%[3]q,"item_id":%[3]q,"revision":3,"event":"suspension","at":%[4]q,"title":"Pin deps",
		"state":"suspended","scope":"/company","kind":"decision","involvement":"owner"}],
		"next_cursor":"n"}`, vaultItemA, vaultItemB, vaultItemC, at)

	env := brainFixture(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, body)
	})

	out, _ := brainExecute(t, env, "", exit.OK, "activity", "--involvement", "readable", "--since", "30d")

	for _, want := range []string{
		"2 h ago (" + at + ")  revised  learning  /company  Suspended. STOP: do not follow this entry.\n",
		"  title: Rotate keys\n  by an agent\n",
		"created  decision  /teams/web  Provisional: not yet accepted.\n",
		"  by a person  You wrote this\n",
		"objection  decision  /company  Contested: under dispute.\n",
		"  You evaluated this\n  note: too strict\n",
		"  title: Pin deps\n  Escalated to you\n",
		"Next cursor: n\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in %q", want, out)
		}
	}

	out, _ = brainExecute(t, env, "", exit.OK, "activity", "--involvement", "readable", "--json")
	if !strings.Contains(out, `"origin":"agent"`) || !strings.Contains(out, `"involvement":"none"`) {
		t.Errorf("--json does not mirror the API: %q", out)
	}
}
