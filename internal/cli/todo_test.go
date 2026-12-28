package cli_test

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/bytedance/sonic"

	"github.com/hepdevorg/hep-cli/internal/cli"
	"github.com/hepdevorg/hep-cli/internal/config"
	"github.com/hepdevorg/hep-cli/internal/exit"
)

func TestTodoCommands(t *testing.T) {
	t.Parallel()

	const (
		lean  = `{"id":"TODO-1","title":"Fix it","acceptance":"It works"}`
		claim = `{"id":"TODO-1","title":"Fix it","acceptance":"It works",` +
			`"lease":{"token":12,"expires_at":"2026-11-28T16:00:00Z"}}`
		full = `{"id":"TODO-1","title":"Fix it","acceptance":"It works","kind":"task",` +
			`"body":"Task body","status":"active","rev":8}`
		batch      = `[{"title":"First"},{"title":"Second","links":[{"type":"blocks","target":"#0","incoming":true}]}]`
		coverBatch = `[{"title":"Cover","parent":"TODO-9","covers":["AC-1","AC-2"]}]`
		boardBatch = `[{"kind":"board","title":"Team"},{"title":"Planned","parent":"TODO-9","board":"#0"},` +
			`{"title":"Loose","board":"TODO-10"}]`
		options = `"options":[` +
			`{"key":"approve","label":"Approve","tradeoff":"Work starts now.","recommended":true,"reason":"Complete"},` +
			`{"key":"revise","label":"Revise","tradeoff":"Delays the start."},` +
			`{"key":"drop","label":"Drop","tradeoff":"Loses the plan."}]`
		gate = `{"blocks":["TODO-9"],"decisions":[{"question":"Approve the plan?",` +
			`"approves":{"plan":"TODO-9","revision":3},` + options + `}]}`
		// The server names the revision a regate approves, so the fixture leaves approves out.
		regate   = `{"blocks":["TODO-9"],"decisions":[{"question":"Approve the plan?",` + options + `}]}`
		evidence = `[{"criterion":"AC-1","proof":"PR #1 merged"},{"criterion":"AC-2","proof":"Check passed"}]`
		planned  = `{"id":"TODO-1","title":"Fix it","acceptance":"It works",` +
			`"plan":{"id":"TODO-9","revision":3,"criteria":[{"id":"AC-1","text":"It ships"}]},` +
			`"lease":{"token":12,"expires_at":"2026-11-28T16:00:00Z"}}`
		prOne     = "https://github.com/hepdevorg/hep-cli/pull/151"
		prTwo     = "https://github.com/hepdevorg/hept/pull/143"
		prThree   = "https://github.com/hepdevorg/hept/pull/142"
		fullRef   = `{"url":"` + prOne + `","title":"Plan kind","added_by":"user:1","added_at":"2026-12-21T10:00:00Z"}`
		planBatch = `[{"kind":"plan","title":"Plan","acceptance":"- AC-1: It ships",` +
			`"refs":[{"url":"` + prOne + `","title":"Plan kind"}]}]`
		ask = `{"blocks":["TODO-1"],"decisions":[{"question":"Which queue?",` +
			`"options":[{"key":"a","label":"Alpha","tradeoff":"Shared","recommended":true,"reason":"Cheaper"},` +
			`{"key":"b","label":"Beta","tradeoff":"Dedicated"},{"key":"c","label":"Gamma","tradeoff":"Manual"}]}]}`
		// Leading and trailing blanks must survive; the JSON form is what the request holds.
		markdown     = "\n  # Spec\n\n\"Quoted\" <b> 'é' \\n\t\n\n"
		markdownJSON = `"\n  # Spec\n\n\"Quoted\" <b> 'é' \\n\t\n\n"`
		criteria     = "- AC-1: It ships\n"
		criteriaJSON = `"- AC-1: It ships\n"`
		onePlan      = `[{"kind":"plan","title":"Plan"}]`
		packet       = `{"kind":"task","board":"TODO-10","parent":"TODO-9","labels":["repo:R"],"priority":1,"rev":8,` +
			`"refs":[` + fullRef + `],"url":"https://app.todo.hep.dev/items/TODO-1","id":"TODO-1","title":"Fix it",` +
			`"acceptance":"It works","body":"Task body","answers":[{"decision":"TODO-4","question":"Which?","answer":"a",` +
			`"label":"Alpha","note":"Only in QA","by":"user:1","at":"2026-12-21T10:00:00Z"}],` +
			`"lease":{"token":12,"expires_at":"2026-12-21T16:00:00Z"},"previous":{"outcome":"released","by":"key:2",` +
			`"at":"2026-12-21T11:00:00Z","reason":"capacity","handoff":{"text":"Tests pass","by":"key:2",` +
			`"at":"2026-12-21T10:59:00Z"}}}`
		summary = `{"kind":"task","rev":1,"url":"https://app.todo.hep.dev/items/TODO-24","id":"TODO-24"}`
		row     = `{"id":"TODO-1","title":"Fix it","kind":"task","status":"Done","category":"closed","priority":1,` +
			`"parent":"TODO-9","plan_id":"TODO-9","board":"TODO-10","ready":false,"open_blockers":0,"children":{"total":0,"closed":0,"canceled":0,"blocked":0},` +
			`"updated_at":"2026-12-21T10:00:00Z","url":"https://app.todo.hep.dev/items/TODO-1",` +
			`"refs":[` + fullRef + `],"resolution":"Shipped"}`
		brief = `{"workspace":{"id":"w","key":"TODO"},"actor":{"principal":"key:2","credential":"automation_key"},` +
			`"claims":[{"id":"TODO-1","title":"Fix it","expires_at":"2026-12-21T16:00:00Z"}],"lost":[],"answered":[],` +
			`"ready":[{"id":"TODO-3","title":"Next"}],"loop":"Work only what you hold.","omitted":{"claims":2},` +
			`"more":true,"cursor":41}`
	)

	markdownFile := todoTestFile(t, "body.md", markdown)
	criteriaFile := todoTestFile(t, "acceptance.md", criteria)
	planFile := todoTestFile(t, "plan.json", onePlan)

	for _, test := range []struct {
		name, method, target string
		args                 []string
		input, body          string
		response, want       string
		wantAlso             string // a second substring stdout must hold
	}{
		{
			name: "ready", method: http.MethodGet,
			args: []string{
				"list", "--ready", "--board", "TODO-9", "--labels", "backend,urgent", "--skills", "go",
				"--assignee", "any", "--limit", "3", "--after", "6",
			},
			target:   "/v1/ready?after=6&assignee=any&board=TODO-9&labels=backend%2Curgent&limit=3&skills=go",
			response: `{"items":[` + lean + `],"next":9}`,
		},
		{
			name: "claim next", method: http.MethodPost, target: "/v1/claims",
			args: []string{"claim", "--next", "--board", "TODO-9", "--lease-seconds", "90"},
			body: `{"filter":{"board":"TODO-9"},"lease_seconds":90}`, response: claim,
		},
		{
			name: "claim by ID", method: http.MethodPost, target: "/v1/claims",
			args: []string{"claim", "TODO-1"}, body: `{"id":"TODO-1"}`, response: claim,
		},
		{
			name: "full claim", method: http.MethodPost, target: "/v1/claims",
			args: []string{"claim", "TODO-1", "--full"}, body: `{"id":"TODO-1","full":true}`,
			response: claim[:len(claim)-1] + `,"kind":"task","body":"Task body"}`,
			want:     `"body":"Task body"`,
		},
		{
			name: "no claim", method: http.MethodPost, target: "/v1/claims",
			args: []string{"claim"}, body: `{"filter":{}}`,
			response: `{"ready":"none","decisions":[{"id":"TODO-4","title":"Pick","kind":"decision","unblocks":2}]}`,
		},
		{
			name: "heartbeat", method: http.MethodPost, target: "/v1/claims/TODO-1/heartbeat",
			args: []string{"heartbeat", "TODO-1", "--lease", "12", "--lease-seconds", "90"},
			body: `{"lease":12,"lease_seconds":90}`, response: `{"expires_at":"2026-11-28T16:00:00Z"}`,
		},
		{
			name: "done discovers and claims in one request", method: http.MethodPost, target: "/v1/claims/TODO-1/complete",
			args:  []string{"done", "TODO-1", "--lease", "12", "--discovered", "-", "--next", "--board", "TODO-9"},
			input: batch, body: `{"lease":12,"discovered":` + batch + `,"claim_next":{"board":"TODO-9"}}`,
			response: `{"discovered":["TODO-5","TODO-6"],"next":` + claim + `}`,
		},
		{
			name: "release", method: http.MethodPost, target: "/v1/claims/TODO-1/release",
			args: []string{"release", "TODO-1", "--lease", "12", "--reason", "capacity"},
			body: `{"lease":12,"reason":"capacity"}`, response: `{"released":true,"discovered":[]}`,
			want: `"id":"TODO-1"`,
		},
		{
			name: "release files discovered work", method: http.MethodPost, target: "/v1/claims/TODO-1/release",
			args:  []string{"release", "TODO-1", "--lease", "12", "--discovered", "-"},
			input: batch, body: `{"lease":12,"discovered":` + batch + `}`,
			response: `{"released":true,"discovered":["TODO-5","TODO-6"]}`, want: `"discovered":["TODO-5","TODO-6"]`,
		},
		{
			name: "done a plan with evidence", method: http.MethodPost, target: "/v1/claims/TODO-9/complete",
			args:  []string{"done", "TODO-9", "--lease", "12", "--evidence", "-"},
			input: evidence, body: `{"lease":12,"evidence":` + evidence + `}`, response: `{"discovered":[]}`,
		},
		{
			name: "update regates a plan", method: http.MethodPatch, target: "/v1/items/TODO-9",
			args:  []string{"update", "TODO-9", "--acceptance", "- AC-1: It ships", "--regate", "-"},
			input: regate, body: `{"acceptance":"- AC-1: It ships","regate":` + regate + `}`,
			response: `{"rev":4,"gate":"TODO-13"}`,
		},
		{
			name: "show lean", method: http.MethodGet, target: "/v1/items/TODO-1",
			args: []string{"show", "TODO-1"}, response: lean,
		},
		{
			name: "show full", method: http.MethodGet, target: "/v1/items/TODO-1?full=true",
			args: []string{"show", "TODO-1", "--full"}, response: full, want: `"rev":8`,
		},
		{
			name: "show full decision link", method: http.MethodGet, target: "/v1/items/TODO-1?full=true",
			args:     []string{"show", "TODO-1", "--full", "--env", "qa"},
			response: strings.Replace(full, `"kind":"task"`, `"kind":"decision"`, 1),
			want:     `"inbox":"https://app.todo.qa.hep.dev/inbox?decision=TODO-1"`,
		},
		{
			name: "create", method: http.MethodPost, target: "/v1/items",
			args: []string{"create", "-"}, input: batch, body: `{"items":` + batch + `}`,
			response: `{"ids":["TODO-7","TODO-8"]}`,
		},
		{
			name: "update", method: http.MethodPatch, target: "/v1/items/TODO-1",
			args: []string{
				"update", "TODO-1", "--if-rev", "7", "--priority", "0", "--body=", "--labels=",
				"--defer-until", "2026-11-29T17:00:00Z",
			},
			body:     `{"if_rev":7,"priority":0,"body":"","labels":[],"defer_until":"2026-11-29T17:00:00Z"}`,
			response: `{"rev":8}`,
		},
		{
			name: "update covers", method: http.MethodPatch, target: "/v1/items/TODO-1",
			args: []string{"update", "TODO-1", "--covers", "AC-1,AC-3"}, body: `{"covers":["AC-1","AC-3"]}`,
			response: `{"rev":10}`,
		},
		{
			name: "update clears covers", method: http.MethodPatch, target: "/v1/items/TODO-1",
			args: []string{"update", "TODO-1", "--covers="}, body: `{"covers":[]}`, response: `{"rev":11}`,
		},
		{
			name: "create with coverage", method: http.MethodPost, target: "/v1/items",
			args: []string{"create", "-"}, input: coverBatch, body: `{"items":` + coverBatch + `}`,
			response: `{"ids":["TODO-12"]}`,
		},
		{
			name: "ask approves a plan", method: http.MethodPost, target: "/v1/decisions",
			args: []string{"ask", "-"}, input: gate, body: gate,
			response: `{"decisions":["TODO-13"],"inbox":"https://app.todo.hep.dev/inbox?decision=TODO-13"}`,
		},
		{
			name: "claim prints the plan", method: http.MethodPost, target: "/v1/claims",
			args: []string{"claim", "TODO-1"}, body: `{"id":"TODO-1"}`, response: planned,
		},
		{
			name: "show prints the plan", method: http.MethodGet, target: "/v1/items/TODO-1",
			args: []string{"show", "TODO-1"}, response: planned,
		},
		{
			name: "full show keeps coverage", method: http.MethodGet, target: "/v1/items/TODO-1?full=true",
			args:     []string{"show", "TODO-1", "--full"},
			response: strings.Replace(full, `"rev":8`, `"rev":8,"covers":["AC-1"],"plan_id":"TODO-9"`, 1),
			want:     `"covers":["AC-1"]`,
		},
		{
			name: "full show keeps the plan review", method: http.MethodGet, target: "/v1/items/TODO-9?full=true",
			args: []string{"show", "TODO-9", "--full"},
			response: strings.Replace(full, `"rev":8`, `"rev":8,"plan_review":{"gate":{"id":"TODO-13","state":"approved","revision":3},`+
				`"approved":{"gate":"TODO-13","revision":3,"by":"user:1","at":"2026-11-28T16:00:00Z","body":"Old"},`+
				`"removed":[{"id":"AC-2","text":"Gone","removed_in":3,"tasks":[{"id":"TODO-4","status":"done","outcome":"done"}]}]}`, 1),
			want: `"plan_review":{"gate":{"id":"TODO-13","state":"approved","revision":3},"approved":{"gate":"TODO-13",` +
				`"revision":3,"by":"user:1","at":"2026-11-28T16:00:00Z","body":"Old"},"removed":[{"id":"AC-2","text":"Gone",` +
				`"removed_in":3,"tasks":[{"id":"TODO-4","status":"done","outcome":"done"}]}]}`,
		},
		{
			name: "update priority name and references", method: http.MethodPatch, target: "/v1/items/TODO-1",
			args: []string{
				"update", "TODO-1", "--priority", "High", "--pr", prOne, "--pr", prTwo, "--remove-pr", prThree,
			},
			body:     `{"priority":1,"add_refs":[{"url":"` + prOne + `"},{"url":"` + prTwo + `"}],"remove_refs":["` + prThree + `"]}`,
			response: `{"rev":9}`,
		},
		{
			name: "update priority number", method: http.MethodPatch, target: "/v1/items/TODO-1",
			args: []string{"update", "TODO-1", "--priority", "4"}, body: `{"priority":4}`, response: `{"rev":9}`,
		},
		{
			name: "update priority name is case-insensitive", method: http.MethodPatch, target: "/v1/items/TODO-1",
			args: []string{"update", "TODO-1", "--priority", "uRgEnT"}, body: `{"priority":0}`, response: `{"rev":9}`,
		},
		{
			name: "done with pull request", method: http.MethodPost, target: "/v1/claims/TODO-1/complete",
			args: []string{"done", "TODO-1", "--lease", "12", "--pr", prOne},
			body: `{"lease":12,"refs":[{"url":"` + prOne + `"}]}`, response: `{"discovered":[]}`,
		},
		{
			name: "release with pull requests", method: http.MethodPost, target: "/v1/claims/TODO-1/release",
			args:     []string{"release", "TODO-1", "--lease", "12", "--pr", prOne, "--pr", prTwo},
			body:     `{"lease":12,"refs":[{"url":"` + prOne + `"},{"url":"` + prTwo + `"}]}`,
			response: `{"released":true,"discovered":[]}`, want: `"id":"TODO-1"`,
		},
		{
			name: "create a plan with references", method: http.MethodPost, target: "/v1/items",
			args: []string{"create", "-"}, input: planBatch, body: `{"items":` + planBatch + `}`,
			response: `{"ids":["TODO-20"]}`,
		},
		{
			name: "full show keeps references and priority number", method: http.MethodGet,
			target: "/v1/items/TODO-1?full=true", args: []string{"show", "TODO-1", "--full"},
			response: strings.Replace(full, `"rev":8`, `"rev":8,"priority":1,"plan_id":"TODO-9","refs":[`+fullRef+`]`, 1),
			want:     `"priority":1,"labels":null,"skills":null,"plan_id":"TODO-9","rev":8`,
			wantAlso: `"refs":[` + fullRef + `]`,
		},
		{
			name: "detach parent", method: http.MethodPatch, target: "/v1/items/TODO-1",
			args: []string{"update", "TODO-1", "--parent="}, body: `{"parent":"-"}`, response: `{"rev":9}`,
		},
		{
			name: "set or move the board", method: http.MethodPatch, target: "/v1/items/TODO-1",
			args: []string{"update", "TODO-1", "--board", "TODO-10"}, body: `{"board":"TODO-10"}`, response: `{"rev":9}`,
		},
		{
			name: "clear the board", method: http.MethodPatch, target: "/v1/items/TODO-1",
			args: []string{"update", "TODO-1", "--board", "-"}, body: `{"board":"-"}`, response: `{"rev":9}`,
		},
		{
			name: "an empty board clears it", method: http.MethodPatch, target: "/v1/items/TODO-1",
			args: []string{"update", "TODO-1", "--board="}, body: `{"board":"-"}`, response: `{"rev":9}`,
		},
		{
			name: "set the board and the plan", method: http.MethodPatch, target: "/v1/items/TODO-1",
			args: []string{"update", "TODO-1", "--board", "TODO-10", "--parent", "TODO-9"},
			body: `{"parent":"TODO-9","board":"TODO-10"}`, response: `{"rev":9}`,
		},
		{
			name: "create on a board", method: http.MethodPost, target: "/v1/items",
			args: []string{"create", "-"}, input: boardBatch, body: `{"items":` + boardBatch + `}`,
			response: `{"ids":["TODO-10","TODO-11","TODO-12"]}`,
		},
		{
			name: "release discovers work on a board", method: http.MethodPost, target: "/v1/claims/TODO-1/release",
			args:  []string{"release", "TODO-1", "--lease", "12", "--discovered", "-"},
			input: boardBatch, body: `{"lease":12,"discovered":` + boardBatch + `}`,
			response: `{"released":true,"discovered":["TODO-5"]}`, want: `"discovered":["TODO-5"]`,
		},
		{
			name: "list a plan on a board", method: http.MethodGet, target: "/v1/items?board=TODO-10&under=TODO-9&view=rows",
			args: []string{"list", "--board", "TODO-10", "--plan", "TODO-9"}, response: `{"items":[` + row + `]}`,
		},
		{
			name: "search a board", method: http.MethodGet, target: "/v1/items?board=TODO-10&query=Fix+it",
			args: []string{"list", "Fix it", "--board", "TODO-10"}, response: `{"items":[` + lean + `]}`,
		},
		{
			name: "search for boards", method: http.MethodGet, target: "/v1/items?kind=board",
			args: []string{"list", "--kind", "board"}, response: `{"items":[` + lean + `]}`,
		},
		{
			name: "search every kind", method: http.MethodGet, target: "/v1/items?assignee=any",
			args: []string{"list", "", "--assignee", "any"}, response: `{"items":[` + lean + `]}`,
		},
		{
			name: "search tasks by status", method: http.MethodGet, target: "/v1/items?kind=task&status=closed",
			args: []string{"list", "--kind", "task", "--status", "closed"}, response: `{"items":[` + lean + `]}`,
		},
		{
			name: "unlink", method: http.MethodDelete, target: "/v1/links?from=TODO-1&to=TODO-2&type=blocks",
			args: []string{"link", "TODO-1", "blocks", "TODO-2", "--remove"}, want: `"removed":true`,
		},
		{
			name: "link", method: http.MethodPost, target: "/v1/links",
			args: []string{"link", "TODO-1", "blocks", "TODO-2"},
			body: `{"from":"TODO-1","to":"TODO-2","type":"blocks"}`, want: `"type":"blocks"`,
		},
		{
			name: "comment", method: http.MethodPost, target: "/v1/items/TODO-1/comments",
			args: []string{"comment", "TODO-1", "I found more work"}, body: `{"body":"I found more work"}`,
			response: `{"id":183}`,
		},
		{
			name: "comment from a file", method: http.MethodPost, target: "/v1/items/TODO-1/comments",
			args: []string{"comment", "TODO-1", "--file", markdownFile}, input: "ignored",
			body: `{"body":` + markdownJSON + `}`, response: `{"id":184}`,
		},
		{
			name: "comment from stdin", method: http.MethodPost, target: "/v1/items/TODO-1/comments",
			args: []string{"comment", "TODO-1", "--file", "-"}, input: markdown,
			body: `{"body":` + markdownJSON + `}`, response: `{"id":185}`,
		},
		{
			name: "update body and acceptance from files", method: http.MethodPatch, target: "/v1/items/TODO-1",
			args:  []string{"update", "TODO-1", "--body-file", markdownFile, "--acceptance-file", criteriaFile},
			input: "ignored", body: `{"body":` + markdownJSON + `,"acceptance":` + criteriaJSON + `}`,
			response: `{"rev":12}`,
		},
		{
			name: "update body from stdin", method: http.MethodPatch, target: "/v1/items/TODO-1",
			args: []string{"update", "TODO-1", "--body-file", "-", "--acceptance", "Inline"}, input: markdown,
			body: `{"body":` + markdownJSON + `,"acceptance":"Inline"}`, response: `{"rev":13}`,
		},
		{
			name: "update acceptance from stdin", method: http.MethodPatch, target: "/v1/items/TODO-1",
			args: []string{"update", "TODO-1", "--acceptance-file", "-"}, input: criteria,
			body: `{"acceptance":` + criteriaJSON + `}`, response: `{"rev":14}`,
		},
		{
			name: "update clears the body from an empty stdin", method: http.MethodPatch, target: "/v1/items/TODO-1",
			args: []string{"update", "TODO-1", "--body-file", "-"}, body: `{"body":""}`, response: `{"rev":15}`,
		},
		{
			name: "create body and acceptance from files", method: http.MethodPost, target: "/v1/items",
			args:  []string{"create", "-", "--body-file", markdownFile, "--acceptance-file", criteriaFile},
			input: onePlan,
			body: `{"items":[{"kind":"plan","title":"Plan","body":` + markdownJSON +
				`,"acceptance":` + criteriaJSON + `}]}`,
			response: `{"ids":["TODO-21"]}`,
		},
		{
			name: "create body from stdin", method: http.MethodPost, target: "/v1/items",
			args: []string{"create", planFile, "--body-file", "-"}, input: markdown,
			body:     `{"items":[{"kind":"plan","title":"Plan","body":` + markdownJSON + `}]}`,
			response: `{"ids":["TODO-22"]}`,
		},
		{
			name: "create acceptance from stdin", method: http.MethodPost, target: "/v1/items",
			args: []string{"create", planFile, "--acceptance-file", "-"}, input: criteria,
			body:     `{"items":[{"kind":"plan","title":"Plan","acceptance":` + criteriaJSON + `}]}`,
			response: `{"ids":["TODO-23"]}`,
		},
		{
			name: "prime", method: http.MethodGet, target: "/v1/brief", args: []string{"prime"}, response: brief,
		},
		{
			name: "prime for a hook", method: http.MethodGet, target: "/v1/brief?hook=true",
			args: []string{"prime", "--hook"}, response: brief,
		},
		{
			name: "list a plan with refs and resolution", method: http.MethodGet,
			target:   "/v1/items?under=TODO-9&view=rows&with=refs%2Cresolution",
			args:     []string{"list", "--plan", "TODO-9", "--with", "refs,resolution"},
			response: `{"items":[` + row + `],"next":50}`,
		},
		{
			name: "list my open claims", method: http.MethodGet,
			target: "/v1/items?after=50&assignee=any&board=TODO-10&claimed_by=me&kind=task&labels=go&open=true&" +
				"skills=sql&view=rows",
			args: []string{
				"list", "--mine", "--open", "--kind", "task", "--board", "TODO-10", "--labels", "go", "--skills", "sql",
				"--assignee", "any", "--after", "50",
			},
			response: `{"items":[]}`,
		},
		{
			name: "list closed since", method: http.MethodGet,
			target: "/v1/items?closed_since=2026-12-20T00%3A00%3A00Z&view=rows",
			args:   []string{"list", "--closed-since", "2026-12-20T00:00:00Z"}, response: `{"items":[]}`,
		},
		{
			name: "create with a status", method: http.MethodPost, target: "/v1/items",
			args:     []string{"create", "-", "--status", "Needs triage"},
			input:    `[{"title":"One"},{"title":"Two"}]`,
			body:     `{"items":[{"title":"One","status":"Needs triage"},{"title":"Two","status":"Needs triage"}]}`,
			response: `{"ids":["TODO-24","TODO-25"]}`,
		},
		{
			name: "claim the packet of a plan", method: http.MethodPost, target: "/v1/claims",
			args: []string{"claim", "--next", "--plan", "TODO-9", "--labels", "repo:R", "--body"},
			body: `{"filter":{"under":"TODO-9","labels":["repo:R"]},"body":true}`, response: packet,
		},
		{
			name: "show body", method: http.MethodGet, target: "/v1/items/TODO-1?body=true",
			args: []string{"show", "TODO-1", "--body"}, response: packet,
		},
		{
			name: "ready under a plan", method: http.MethodGet, target: "/v1/ready?under=TODO-9",
			args: []string{"list", "--ready", "--plan", "TODO-9"}, response: `{"items":[` + lean + `]}`,
		},
		{
			name: "done claims next under a plan", method: http.MethodPost, target: "/v1/claims/TODO-1/complete",
			args:     []string{"done", "TODO-1", "--lease", "12", "--next", "--plan", "TODO-9", "--handoff", "Shipped"},
			body:     `{"lease":12,"handoff":"Shipped","claim_next":{"under":"TODO-9"}}`,
			response: `{"discovered":[],"next":` + packet + `,"item":` + summary + `}`,
		},
		{
			name: "done with a handoff file", method: http.MethodPost, target: "/v1/claims/TODO-1/complete",
			args: []string{"done", "TODO-1", "--lease", "12", "--handoff-file", markdownFile},
			body: `{"lease":12,"handoff":` + markdownJSON + `}`, response: `{"discovered":[]}`,
		},
		{
			name: "heartbeat with a handoff", method: http.MethodPost, target: "/v1/claims/TODO-1/heartbeat",
			args: []string{"heartbeat", "TODO-1", "--lease", "12", "--handoff", "Halfway"},
			body: `{"lease":12,"handoff":"Halfway"}`, response: `{"expires_at":"2026-12-21T16:00:00Z"}`,
		},
		{
			name: "heartbeat with a handoff from stdin", method: http.MethodPost, target: "/v1/claims/TODO-1/heartbeat",
			args: []string{"heartbeat", "TODO-1", "--lease", "12", "--handoff-file", "-"}, input: markdown,
			body: `{"lease":12,"handoff":` + markdownJSON + `}`, response: `{"expires_at":"2026-12-21T16:00:00Z"}`,
		},
		{
			name: "release with a handoff", method: http.MethodPost, target: "/v1/claims/TODO-1/release",
			args: []string{"release", "TODO-1", "--lease", "12", "--handoff", "Halfway"},
			body: `{"lease":12,"handoff":"Halfway"}`, response: `{"released":true,"discovered":[]}`,
			want: `"id":"TODO-1"`,
		},
		{
			name: "release with a handoff file", method: http.MethodPost, target: "/v1/claims/TODO-1/release",
			args: []string{"release", "TODO-1", "--lease", "12", "--handoff-file", markdownFile},
			body: `{"lease":12,"handoff":` + markdownJSON + `}`, response: `{"released":true,"discovered":[]}`,
			want: `"id":"TODO-1"`,
		},
		{
			name: "update the handoff", method: http.MethodPatch, target: "/v1/items/TODO-1",
			args: []string{"update", "TODO-1", "--lease", "12", "--handoff", "Halfway"},
			body: `{"handoff":"Halfway","lease":12}`, response: `{"rev":8,"item":` + summary + `}`,
		},
		{
			name: "update the handoff from stdin", method: http.MethodPatch, target: "/v1/items/TODO-1",
			args: []string{"update", "TODO-1", "--lease", "12", "--handoff-file", "-"}, input: markdown,
			body: `{"handoff":` + markdownJSON + `,"lease":12}`, response: `{"rev":8}`,
		},
		{
			name: "create answers links", method: http.MethodPost, target: "/v1/items",
			args: []string{"create", planFile}, body: `{"items":` + onePlan + `}`,
			response: `{"ids":["TODO-24"],"items":[` + summary + `]}`,
		},
		{
			name: "ask", method: http.MethodPost, target: "/v1/decisions",
			args: []string{"ask", "-"}, input: ask, body: ask,
			response: `{"decisions":["TODO-4"],"inbox":"https://app.todo.hep.dev/inbox?decision=TODO-4"}`,
		},
		{
			name: "wait", method: http.MethodGet, target: "/v1/wait?cursor=8&items=TODO-1%2CTODO-4&timeout=2",
			args:     []string{"wait", "TODO-1", "TODO-4", "--cursor", "8", "--timeout", "2s"},
			response: `{"events":[],"cursor":12}`,
		},
		{
			name: "search", method: http.MethodGet, target: "/v1/items?after=8&labels=backend&query=Fix+it",
			args: []string{"list", "Fix it", "--labels", "backend", "--after", "8"}, response: `{"items":[` + lean + `]}`,
		},
		{
			name: "search by kind and status", method: http.MethodGet, target: "/v1/items?kind=decision&status=Needs+info",
			args: []string{"list", "--kind", "decision", "--status", "Needs info"}, response: `{"items":[` + lean + `]}`,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			calls := 0

			stdout, stderr, code := runTodo(t, test.input, func(request *http.Request) (*http.Response, error) {
				calls++

				if request.Method != test.method || request.URL.RequestURI() != test.target {
					t.Errorf(
						"request = %s %s, want %s %s",
						request.Method,
						request.URL.RequestURI(),
						test.method,
						test.target,
					)
				}

				if request.Body != nil {
					body, err := io.ReadAll(request.Body)
					if err != nil || !todoEqualJSON(string(body), test.body) {
						t.Errorf("request body = %s (%v), want %s", body, err, test.body)
					}
				} else if test.body != "" {
					t.Errorf("missing request body, want %s", test.body)
				}

				return todoTestResponse(http.StatusOK, test.response), nil
			}, append([]string{"todo", "--json"}, test.args...)...)
			if calls != 1 || code != 0 || stderr != "" || strings.Count(stdout, "\n") != 1 {
				t.Fatalf("calls=%d, exit=%d, stdout=%q, stderr=%q", calls, code, stdout, stderr)
			}

			if test.want != "" {
				if !strings.Contains(stdout, test.want) || !strings.Contains(stdout, test.wantAlso) {
					t.Fatalf("stdout %q lacks %q", stdout, test.want)
				}
			} else if !todoEqualJSON(stdout, test.response) {
				t.Fatalf("stdout = %q, want %q", stdout, test.response)
			}
		})
	}
}

func TestTodoCanceledCompletionText(t *testing.T) {
	t.Parallel()

	stdout, stderr, code := runTodo(t, "", func(_ *http.Request) (*http.Response, error) {
		return todoTestResponse(http.StatusOK, `{"discovered":["TODO-7"]}`), nil
	}, "todo", "done", "TODO-1", "--lease", "12", "--outcome", "canceled")
	if code != 0 || stderr != "" || stdout != "Canceled.\nDiscovered: TODO-7\n" {
		t.Fatalf("exit=%d, stdout=%q, stderr=%q", code, stdout, stderr)
	}
}

func TestTodoReadsBatchFile(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "batch.json")
	if err := os.WriteFile(path, []byte(`[{"title":"First batch item"}]`), 0o600); err != nil {
		t.Fatal(err)
	}

	stdout, stderr, code := runTodo(t, "ignored", func(request *http.Request) (*http.Response, error) {
		if request.Body == nil {
			t.Fatal("missing create body")
		}

		body, err := io.ReadAll(request.Body)
		if err != nil || !todoEqualJSON(string(body), `{"items":[{"title":"First batch item"}]}`) {
			t.Errorf("body = %q, error = %v", body, err)
		}

		return todoTestResponse(http.StatusCreated, `{"ids":["TODO-1"]}`), nil
	}, "todo", "create", path)
	if code != 0 || stderr != "" || stdout != "Created: TODO-1\n" {
		t.Fatalf("exit=%d, stdout=%q, stderr=%q", code, stdout, stderr)
	}
}

func TestTodoTextPlan(t *testing.T) {
	t.Parallel()

	const body = `{"id":"TODO-1","title":"Fix it","acceptance":"It works",` +
		`"plan":{"id":"TODO-9","revision":3,"criteria":[` +
		`{"id":"AC-1","text":"It ships\u001b[2J","tasks":[{"id":"TODO-2","status":"done","outcome":"done"}]},` +
		`{"id":"AC-2","text":"It scales"}],"tasks_omitted":4}}`

	for _, args := range [][]string{{"todo", "claim", "TODO-1"}, {"todo", "show", "TODO-1"}} {
		stdout, stderr, code := runTodo(t, "", func(_ *http.Request) (*http.Response, error) {
			return todoTestResponse(http.StatusOK, body), nil
		}, args...)

		want := "Plan: TODO-9 revision 3\n  AC-1: It ships\\x1b[2J\n    covered by TODO-2 (done, done)\n" +
			"  AC-2: It scales\n  4 more covering tasks omitted\n"
		if code != 0 || stderr != "" || !strings.Contains(stdout, want) || strings.Contains(stdout, "\x1b") {
			t.Fatalf("%v: exit=%d, stdout=%q, stderr=%q", args, code, stdout, stderr)
		}
	}
}

func TestTodoTextPacket(t *testing.T) {
	t.Parallel()

	const (
		link   = "https://app.todo.hep.dev/items/TODO-1"
		packet = `{"kind":"task","board":"TODO-10","parent":"TODO-9","labels":["repo:R","go"],"priority":0,"rev":8,` +
			`"refs":[{"url":"https://example.test/pull/1","added_by":"key:2","added_at":"2026-12-21T09:00:00Z"}],` +
			`"url":"` + link + `","id":"TODO-1","title":"Fix it","acceptance":"It works","body":"Body\u001b[2J",` +
			`"answers":[{"decision":"TODO-4","question":"Which?","answer":"other","label":"Use both\u001b[2J",` +
			`"note":"Only QA\u001b[2J"}],` +
			`"previous":{"outcome":"released","by":"key:2","at":"2026-12-21T11:00:00Z","reason":"capacity\u001b[2J",` +
			`"handoff":{"text":"Tests\npass\u001b[2J","by":"key:3","at":"2026-12-21T10:59:00Z"}}}`
		wantPacket = "TODO-1  Fix it\nKind: task  Priority: Urgent  Revision: 8\nBoard: TODO-10\nParent: TODO-9\n" +
			"Labels: repo:R, go\nURL: " + link + "\n" +
			"Ref: https://example.test/pull/1 added by key:2 at 2026-12-21T09:00:00Z\n" +
			"Acceptance: It works\nBody: Body\\x1b[2J\nAnswer TODO-4: Which? — other (Use both\\x1b[2J)\n" +
			"  Note: Only QA\\x1b[2J\n" +
			"Previous: released, held by key:2, at 2026-12-21T11:00:00Z: capacity\\x1b[2J\n" +
			"Handoff by key:3 at 2026-12-21T10:59:00Z: Tests\\npass\\x1b[2J\n"
		gate = `{"id":"TODO-4","title":"Approve?","kind":"decision","status":"Open","url":"` + link + `",` +
			`"decision":{"options":[{"key":"approve","label":"Go\u001b[2J","effect":"Approves plan TODO-9"},` +
			`{"key":"drop","label":"Drop","effect":"Keeps the plan held"}],"other_effect":"Keeps it held too",` +
			`"answerers":"people","people":[{"id":"1","name":"Ana\u001b[2J"},{"id":"2","name":""}]}}`
	)

	for _, test := range []struct {
		name, response, want string
		args                 []string
	}{
		{"claim", packet, wantPacket, []string{"claim", "--body"}},
		{"show", packet, wantPacket, []string{"show", "TODO-1", "--body"}},
		{
			"done next", `{"discovered":[],"item":{"id":"TODO-2","url":"` + link + `"},"next":` + packet + `}`,
			"Completed.\nURL: " + link + "\nNext claim:\n" + wantPacket,
			[]string{"done", "TODO-2", "--lease", "1", "--next"},
		},
		{
			"full item", `{"id":"TODO-1","title":"Fix it","kind":"task","url":"` + link + `",` +
				`"handoff":{"text":"Halfway","by":"key:3","at":"2026-12-21T10:59:00Z"}}`,
			"URL: " + link + "\nHandoff by key:3 at 2026-12-21T10:59:00Z: Halfway\n",
			[]string{"show", "TODO-1", "--full"},
		},
		{
			"gate", gate, "Option approve (Go\\x1b[2J): Approves plan TODO-9\nOption drop (Drop): Keeps the plan held\n" +
				"Any other answer: Keeps it held too\nMay answer: people: Ana\\x1b[2J, 2\nDecision: {",
			[]string{"show", "TODO-4", "--full"},
		},
		{
			"list", `{"items":[{"id":"TODO-1","title":"Fix\u001b[2J","kind":"task","status":"Done","priority":1,` +
				`"board":"TODO-10\u001b[2J","plan_id":"TODO-9","url":"` + link + `","resolution":"Shipped\u001b[2J","refs":[{"url":"https://example.test/1"},` +
				`{"url":"https://example.test/2"}]},{"id":"TODO-2","title":"Next","kind":"task","status":"Doing",` +
				`"priority":2,"claimed_by":"key:2"}],"next":50}`,
			"TODO-1  Fix\\x1b[2J  (task, Done, High)  Board: TODO-10\\x1b[2J  " + link + "  Resolution: Shipped\\x1b[2J  " +
				"Refs: https://example.test/1, https://example.test/2\n" +
				"TODO-2  Next  (task, Doing, Medium)  Claimed by: key:2\nNext page: --after 50\n",
			[]string{"list", "--with", "refs", "--with", "resolution"},
		},
		{"empty list", `{"items":[]}`, "No matching items.\n", []string{"list", "--mine"}},
		{
			"create", `{"ids":["TODO-1","TODO-2"],"items":[{"id":"TODO-1","url":"` + link + `"},{"id":"TODO-2"}]}`,
			"Created: TODO-1  " + link + "\nCreated: TODO-2\n",
			[]string{"create", "-"},
		},
		{
			"update", `{"rev":9,"item":{"id":"TODO-1","url":"` + link + `"}}`,
			"Updated to revision 9\nURL: " + link + "\n",
			[]string{"update", "TODO-1", "--title", "x"},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			stdout, stderr, code := runTodo(t, `[{"title":"One"},{"title":"Two"}]`,
				func(_ *http.Request) (*http.Response, error) {
					return todoTestResponse(http.StatusOK, test.response), nil
				}, append([]string{"todo"}, test.args...)...)
			if code != 0 || stderr != "" || !strings.Contains(stdout, test.want) || strings.Contains(stdout, "\x1b") {
				t.Fatalf("exit=%d, stdout=%q, stderr=%q, want %q", code, stdout, stderr, test.want)
			}
		})
	}
}

func TestTodoTextFullItem(t *testing.T) {
	t.Parallel()

	const body = `{"id":"TODO-1","title":"Fix it","acceptance":"","kind":"task","body":"","status":"active",` +
		`"priority":1,"rev":8,"board":"TODO-10","parent":"TODO-9","plan_id":"TODO-9","refs":[` +
		`{"url":"https://github.com/hepdevorg/hep-cli/pull/151","title":"Plan kind\u001b[2J",` +
		`"added_by":"user:1","added_at":"2026-12-21T10:00:00Z"},` +
		`{"url":"https://example.test/doc","added_by":"key:2","added_at":"2026-12-21T11:00:00Z"}]}`

	stdout, stderr, code := runTodo(t, "", func(_ *http.Request) (*http.Response, error) {
		return todoTestResponse(http.StatusOK, body), nil
	}, "todo", "show", "TODO-1", "--full")

	for _, want := range []string{
		"Kind: task  Status: active  Priority: High  Revision: 8\n",
		"Board: TODO-10\nPlan: TODO-9\nParent: TODO-9\n",
		"Ref: https://github.com/hepdevorg/hep-cli/pull/151 (Plan kind\\x1b[2J) added by user:1 at 2026-12-21T10:00:00Z\n",
		"Ref: https://example.test/doc added by key:2 at 2026-12-21T11:00:00Z\n",
	} {
		if !strings.Contains(stdout, want) {
			t.Errorf("stdout %q lacks %q", stdout, want)
		}
	}

	if code != 0 || stderr != "" || strings.Contains(stdout, "\x1b") {
		t.Fatalf("exit=%d, stdout=%q, stderr=%q", code, stdout, stderr)
	}
}

func TestTodoTextPlanOutcomes(t *testing.T) {
	t.Parallel()

	run := func(args []string, response, want string) {
		t.Helper()

		stdout, stderr, code := runTodo(t, "", func(_ *http.Request) (*http.Response, error) {
			return todoTestResponse(http.StatusOK, response), nil
		}, args...)
		if code != 0 || stderr != "" || !strings.Contains(stdout, want) {
			t.Fatalf("%v: exit=%d, stdout=%q, stderr=%q", args, code, stdout, stderr)
		}
	}

	run([]string{"todo", "show", "TODO-9"}, `{"id":"TODO-9","title":"Plan","acceptance":"",`+
		`"plan":{"id":"TODO-9","revision":3,"criteria":[{"id":"AC-1","text":"It ships","evidence":"PR #1\u001b[2J"}]}}`,
		"  AC-1: It ships\n    evidence: PR #1\\x1b[2J\n")
	run([]string{"todo", "update", "TODO-9", "--body", "x"}, `{"rev":4,"gate":"TODO-13"}`,
		"Updated to revision 4\nGate: TODO-13\n")
	run([]string{"todo", "release", "TODO-1", "--lease", "12"}, `{"released":true,"discovered":["TODO-5"]}`,
		"Released TODO-1\nDiscovered: TODO-5\n")
}

func TestTodoPlanProblemsPrintHintNotDetail(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		status  int
		problem string
		want    exit.Code
		hint    string
	}{
		{http.StatusUnprocessableEntity, "invalid_coverage", exit.Usage, "criteria its parent plan has"},
		{http.StatusConflict, "plan_approved", exit.Conflict, "update --regate FILE"},
		{http.StatusUnprocessableEntity, "covered_criteria", exit.Usage, "an open task covers"},
		{http.StatusUnprocessableEntity, "missing_evidence", exit.Usage, "--evidence FILE"},
	} {
		t.Run(test.problem, func(t *testing.T) {
			t.Parallel()

			stdout, stderr, code := runTodo(t, "", func(_ *http.Request) (*http.Response, error) {
				return todoTestResponse(
					test.status,
					`{"code":"`+test.problem+`","detail":"not criteria of the parent plan: private-marker\u001b[2J"}`,
				), nil
			}, "todo", "claim")

			want := "Todo: " + test.problem + ": "
			if code != int(test.want) || stdout != "" || !strings.Contains(stderr, want) ||
				!strings.Contains(stderr, test.hint) || strings.Contains(stderr, "private-marker") ||
				strings.Contains(stderr, "\x1b") {
				t.Fatalf("exit=%d, stdout=%q, stderr=%q", code, stdout, stderr)
			}
		})
	}
}

func TestTodoDoneWithoutReferenceNamesIt(t *testing.T) {
	t.Parallel()

	stdout, stderr, code := runTodo(t, "", func(_ *http.Request) (*http.Response, error) {
		return todoTestResponse(http.StatusUnprocessableEntity, `{"code":"missing_evidence","detail":"a task of this `+
			`board is done only with a reference, such as its pull request: add it in refs private-marker"}`), nil
	}, "todo", "done", "TODO-1", "--lease", "12")
	if code != int(exit.Usage) || stdout != "" || !strings.Contains(stderr, "Todo: missing_evidence: ") ||
		!strings.Contains(stderr, "its board requires one") || !strings.Contains(stderr, "--pr URL") ||
		strings.Contains(stderr, "--evidence") || strings.Contains(stderr, "private-marker") {
		t.Fatalf("exit=%d, stdout=%q, stderr=%q", code, stdout, stderr)
	}
}

// A plan's refusal names what the caller sent, so a criterion called refs must not pick the task's hint.
func TestTodoPlanWithoutProofsKeepsItsHint(t *testing.T) {
	t.Parallel()

	_, stderr, code := runTodo(t, "", func(_ *http.Request) (*http.Response, error) {
		return todoTestResponse(http.StatusUnprocessableEntity,
			`{"code":"missing_evidence","detail":"no proof for: AC-1; not criteria of the plan: refs"}`), nil
	}, "todo", "done", "TODO-9", "--lease", "12")
	if code != int(exit.Usage) || !strings.Contains(stderr, "--evidence FILE") || strings.Contains(stderr, "--pr") {
		t.Fatalf("exit=%d, stderr=%q", code, stderr)
	}
}

func TestTodoTakesNoProject(t *testing.T) {
	t.Parallel()

	for _, args := range [][]string{
		{"claim"}, {"list"}, {"list", "--ready"}, {"done", "TODO-1", "--lease", "12", "--next"}, {"update", "TODO-1"},
	} {
		_, stderr, code := runTodo(t, "", func(_ *http.Request) (*http.Response, error) {
			t.Error("an unknown flag sent a request")

			return todoTestResponse(http.StatusOK, `{}`), nil
		}, append([]string{"todo"}, append(args, "--project", "TODO-10")...)...)
		if code != int(exit.Usage) || !strings.Contains(stderr, "unknown flag") {
			t.Errorf("%v: exit=%d, stderr=%q", args, code, stderr)
		}
	}

	_, stderr, code := runTodo(t, "", func(_ *http.Request) (*http.Response, error) {
		t.Error("an unknown kind sent a request")

		return todoTestResponse(http.StatusOK, `{}`), nil
	}, "todo", "list", "--kind", "project")
	if code != int(exit.Usage) || !strings.Contains(stderr, "--kind must be board") {
		t.Errorf("exit=%d, stderr=%q", code, stderr)
	}
}

func TestTodoErrorExitsAndRedaction(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		status  int
		problem string
		want    exit.Code
	}{
		{http.StatusForbidden, "read_only", exit.Auth},
		{http.StatusNotFound, "not_found", exit.NotFound},
		{http.StatusConflict, "lease_lost", exit.Conflict},
		{http.StatusConflict, "revision_conflict", exit.Conflict},
		{http.StatusBadRequest, "invalid", exit.Usage},
		{http.StatusTooManyRequests, "rate_limited", exit.Failure},
	} {
		t.Run(test.problem, func(t *testing.T) {
			t.Parallel()

			stdout, stderr, code := runTodo(t, "", func(_ *http.Request) (*http.Response, error) {
				return todoTestResponse(test.status, `{"code":"`+test.problem+`","detail":"private-marker"}`), nil
			}, "todo", "claim", "--json")
			if code != int(test.want) || stdout != "" || !strings.Contains(stderr, test.problem) ||
				strings.Contains(stderr, "private-marker") {
				t.Fatalf("exit=%d, stdout=%q, stderr=%q", code, stdout, stderr)
			}
		})
	}
}

func TestTodoInvalidUsageDoesNotSendRequests(t *testing.T) {
	t.Parallel()

	for _, args := range [][]string{
		{"claim", "TODO-1", "--next"},
		{"claim", "TODO-1", "--plan", "TODO-9"},
		{"claim", "TODO-1", "--board", "TODO-10"},
		{"done", "TODO-1", "--lease", "12", "--board", "TODO-10"},
		{"done", "TODO-1", "--lease", "12", "--plan", "TODO-9"},
		{"heartbeat", "TODO-1", "--handoff", "private-marker"},
		{"heartbeat", "TODO-1", "--lease", "12", "--handoff="},
		{"release", "TODO-1", "--lease", "12", "--handoff", strings.Repeat("a", 4097)},
		{"update", "TODO-1", "--handoff", "private-marker"},
		{"update", "TODO-1", "--lease", "12", "--title", "private-marker"},
		{"done", "TODO-1"},
		{"create", "-"},
		{"ask", "-"},
		{"update", "TODO-9", "--regate", "-"},
		{"done", "TODO-9", "--lease", "12", "--evidence", "-"},
		{"release", "TODO-1", "--lease", "12", "--discovered", "-"},
		{"update", "TODO-1", "--priority", "private-marker"},
		{"update", "TODO-1", "--priority", "5"},
		{"update", "TODO-1", "--priority", ""},
		{"update", "TODO-1", "--pr", "http://github.com/hepdevorg/hep-cli/pull/1"},
		{"update", "TODO-1", "--pr", "private-marker"},
		{"update", "TODO-1", "--pr", "https://"},
		{"update", "TODO-1", "--remove-pr", "private-marker"},
		{"done", "TODO-1", "--lease", "12", "--pr", "private-marker"},
		{"release", "TODO-1", "--lease", "12", "--pr", "ftp://private-marker/pull/1"},
		{"update", "TODO-1", "--defer-until", "private-marker"},
		{"wait", "--timeout", "900ms"},
		{"list", "--kind", "private-marker"},
		{"list", "--with", "private-marker"},
		{"list", "--closed-since", "private-marker"},
		{"list", "--open", "--closed-since", "2026-12-20T00:00:00Z"},
		{"list", "--after", "-1"},
		{"list", "words", "--kind", "private-marker"},
		// A flag the answer asked for doesn't take is refused, not left out.
		{"list", "words", "--mine"},
		{"list", "words", "--open"},
		{"list", "--status", "open", "--closed-since", "2026-12-20T00:00:00Z"},
		{"list", "--kind", "board", "--with", "refs"},
		{"list", "words", "--limit", "5"},
		{"list", "--limit", "5"},
		{"list", "--ready", "--limit", "51"},
		{"list", "--ready", "words"},
		{"list", "--ready", "--status", "open"},
		{"list", "--ready", "--kind", "task"},
		{"list", "--ready", "--mine"},
		{"answer", "private-marker"},
	} {
		stdout, stderr, code := runTodo(t, "not JSON", func(_ *http.Request) (*http.Response, error) {
			t.Fatal("invalid usage sent a request")

			return nil, nil
		}, append([]string{"todo", "--json"}, args...)...)
		if code != int(exit.Usage) || stdout != "" || strings.Contains(stderr, "private-marker") {
			t.Fatalf("exit=%d, stdout=%q, stderr=%q", code, stdout, stderr)
		}
	}
}

func TestTodoFileInputRefusalsDoNotSendRequests(t *testing.T) {
	t.Parallel()

	const stdinTwice = "only one input can read standard input"

	missing := filepath.Join(t.TempDir(), "private-marker")
	text := todoTestFile(t, "text.md", "Text")
	binary := todoTestFile(t, "binary", "\xff\xfe")
	bare := todoTestFile(t, "bare.json", `[{"title":"One"}]`)
	filled := todoTestFile(t, "filled.json", `[{"title":"One","body":"Inline","acceptance":"Inline"}]`)
	batch := todoTestFile(t, "batch.json", `[{"title":"One"},{"title":"Two"}]`)
	triage := todoTestFile(t, "triage.json", `[{"title":"One","status":"Needs triage"}]`)

	for _, test := range []struct {
		name, want string
		args       []string
	}{
		{"create missing body", "cannot open --body-file", []string{"create", bare, "--body-file", missing}},
		{
			"create missing acceptance", "cannot open --acceptance-file",
			[]string{"create", bare, "--acceptance-file", missing},
		},
		{"update missing body", "cannot open --body-file", []string{"update", "TODO-1", "--body-file", missing}},
		{
			"update missing acceptance", "cannot open --acceptance-file",
			[]string{"update", "TODO-1", "--acceptance-file", missing},
		},
		{"comment missing file", "cannot open --file", []string{"comment", "TODO-1", "--file", missing}},
		{"unreadable file", "cannot read --file", []string{"comment", "TODO-1", "--file", t.TempDir()}},
		{"not text", "--file must be UTF-8 text", []string{"comment", "TODO-1", "--file", binary}},
		{"create body twice", "--body-file cannot be combined", []string{"create", filled, "--body-file", text}},
		{
			"create acceptance twice", "--acceptance-file cannot be combined",
			[]string{"create", filled, "--acceptance-file", text},
		},
		{"create batch", "exactly one item", []string{"create", batch, "--body-file", text}},
		{"create empty status", "--status must name a status", []string{"create", bare, "--status="}},
		{"create status twice", "--status cannot be combined", []string{"create", triage, "--status", "Open"}},
		{
			"update body twice", "--body-file cannot be combined",
			[]string{"update", "TODO-1", "--body=", "--body-file", text},
		},
		{
			"update acceptance twice", "--acceptance-file cannot be combined",
			[]string{"update", "TODO-1", "--acceptance", "Inline", "--acceptance-file", text},
		},
		{"comment twice", "usage: hep todo comment", []string{"comment", "TODO-1", "Inline", "--file", text}},
		{"comment without text", "usage: hep todo comment", []string{"comment", "TODO-1"}},
		{"create stdin twice", stdinTwice, []string{"create", "-", "--body-file", "-"}},
		{
			"update stdin twice", stdinTwice,
			[]string{"update", "TODO-1", "--body-file", "-", "--acceptance-file", "-"},
		},
		{
			"update stdin twice with regate", stdinTwice,
			[]string{"update", "TODO-1", "--acceptance-file", "-", "--regate", "-"},
		},
		{
			"update stdin twice with handoff", stdinTwice,
			[]string{"update", "TODO-1", "--body-file", "-", "--lease", "12", "--handoff-file", "-"},
		},
		{
			"done stdin twice", stdinTwice,
			[]string{"done", "TODO-1", "--lease", "12", "--discovered", "-", "--handoff-file", "-"},
		},
		{
			"release stdin twice", stdinTwice,
			[]string{"release", "TODO-1", "--lease", "12", "--discovered", "-", "--handoff-file", "-"},
		},
		{
			"handoff twice", "--handoff-file cannot be combined",
			[]string{"heartbeat", "TODO-1", "--lease", "12", "--handoff", "Inline", "--handoff-file", text},
		},
		{
			"missing handoff", "cannot open --handoff-file",
			[]string{"release", "TODO-1", "--lease", "12", "--handoff-file", missing},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			stdout, stderr, code := runTodo(t, "input", func(_ *http.Request) (*http.Response, error) {
				t.Error("refused input sent a request")

				return todoTestResponse(http.StatusOK, `{}`), nil
			}, append([]string{"todo", "--json"}, test.args...)...)
			if code != int(exit.Usage) || stdout != "" || !strings.Contains(stderr, test.want) ||
				strings.Contains(stderr, "private-marker") {
				t.Fatalf("exit=%d, stdout=%q, stderr=%q, want %q", code, stdout, stderr, test.want)
			}
		})
	}
}

func TestTodoHelp(t *testing.T) {
	t.Parallel()

	for _, args := range [][]string{{"todo"}, {"todo", "--help"}} {
		stdout, stderr, code := runTodo(t, "", func(_ *http.Request) (*http.Response, error) {
			t.Fatal("help sent a request")

			return nil, nil
		}, args...)
		if code != 0 || stderr != "" || !strings.Contains(stdout, "Available Commands:") {
			t.Fatalf("exit=%d, stdout=%q, stderr=%q", code, stdout, stderr)
		}
	}
}

func TestTodoTextClaim(t *testing.T) {
	t.Parallel()

	stdout, stderr, code := runTodo(t, "", func(_ *http.Request) (*http.Response, error) {
		return todoTestResponse(http.StatusOK, `{"id":"TODO-1","title":"Fix it",`+
			`"acceptance":"Ship\u001b[2Jtests","lease":{"token":12,"expires_at":"2026-11-28T16:00:00Z"}}`), nil
	}, "todo", "claim")
	if code != 0 || stderr != "" || !strings.Contains(stdout, "Lease: 12") ||
		!strings.Contains(stdout, "Acceptance: Ship") || strings.Contains(stdout, "\x1b") {
		t.Fatalf("exit=%d, stdout=%q, stderr=%q", code, stdout, stderr)
	}
}

type todoRoundTripFunc func(*http.Request) (*http.Response, error)

func (f todoRoundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return f(request)
}

func runTodo(
	t *testing.T, input string, handler todoRoundTripFunc, args ...string,
) (stdout, stderr string, code int) {
	t.Helper()

	return runTodoEnv(todoTestEnv(t, handler), input, args...)
}

func runTodoEnv(env *cli.Env, input string, args ...string) (stdout, stderr string, code int) {
	var out, errs bytes.Buffer

	run := *env
	run.Stdin, run.Stdout, run.Stderr = strings.NewReader(input), &out, &errs
	code = cli.Execute(context.Background(), &run, qaTestArgs(args))

	return out.String(), errs.String(), code
}

// todoTestEnv is a new home with a Todo key whose API is handler.
func todoTestEnv(t *testing.T, handler todoRoundTripFunc) *cli.Env {
	t.Helper()

	home := t.TempDir()
	source := config.Source{"HOME": home, "HEP_TODO_API_KEY": scopedKey("a")}

	return &cli.Env{
		Source:      source,
		AccountHome: home,
		Todo: &cli.TodoHooks{
			APIURL: "https://todo.example.test",
			HTTP: &http.Client{Transport: todoRoundTripFunc(func(request *http.Request) (*http.Response, error) {
				if request.Body != nil {
					defer func() {
						if err := request.Body.Close(); err != nil {
							t.Errorf("close request body: %v", err)
						}
					}()
				}

				if request.Header.Get("Authorization") != "Bearer "+source["HEP_TODO_API_KEY"] ||
					request.URL.Host != "todo.example.test" {
					t.Error("request did not use the injected host and Todo credential")
				}

				return handler(request)
			})},
		},
	}
}

func todoTestFile(t *testing.T, name, content string) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	return path
}

func todoTestResponse(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}
}

func todoEqualJSON(got, want string) bool {
	var a, b any

	return sonic.UnmarshalString(got, &a) == nil && sonic.UnmarshalString(want, &b) == nil && reflect.DeepEqual(a, b)
}
