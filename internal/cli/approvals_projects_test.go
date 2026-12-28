package cli_test

import (
	"net/http"
	"strings"
	"testing"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

const designSystem = `{"slug":"design-system","name":"Design system","aliases":["hepos-design-system"],` +
	`"repositories":["github.com/hepdevorg/hep-design-system"]}`

// oneCall is the only request the fake api received.
func oneCall(t *testing.T, f *approvalsFixture) apiCall {
	t.Helper()

	calls := f.received()
	if len(calls) != 1 {
		t.Fatalf("%d requests; want 1: %+v", len(calls), calls)
	}

	return calls[0]
}

func TestApprovalsProposeSendsTheProjectAsGiven(t *testing.T) {
	t.Parallel()

	for name, test := range map[string]struct {
		args []string
		want string
		sent bool
	}{
		"a name":   {args: []string{"--project", " Design  System "}, want: " Design  System ", sent: true},
		"an alias": {args: []string{"--project", "hepos-design-system"}, want: "hepos-design-system", sent: true},
		"cleared":  {args: []string{"--project", ""}, want: "", sent: true},
		"absent":   {},
		"long":     {args: []string{"--project", strings.Repeat("a", 65)}, want: strings.Repeat("a", 65), sent: true},
	} {
		f := newApprovalsFixture(t)

		if _, stderr, code := f.run(append([]string{"approvals", "propose", f.bundle}, test.args...)...); code != 0 {
			t.Fatalf("%s: propose exit %d: %s", name, code, stderr)
		}

		for _, call := range f.received() {
			if call.method != http.MethodPut || !strings.Contains(call.path, "/revisions/") {
				continue
			}

			var body map[string]any

			decodeInto(t, string(call.body), &body)

			if project, sent := body["project"]; sent != test.sent || (sent && project != test.want) {
				t.Errorf("%s: project %v (sent %v); want %q (sent %v)", name, project, sent, test.want, test.sent)
			}
		}
	}
}

func TestApprovalsProposeListsProjectsForAnUnknownProject(t *testing.T) {
	t.Parallel()

	for name, test := range map[string]struct {
		projects string
		want     []string
	}{
		"listed": {
			projects: `[{"slug":"design-system","name":"Design system"},{"slug":"checkout","name":"Checkout\u001b[31m"}]`,
			want:     []string{"Design system (design-system)", "Checkout[31m (checkout)"},
		},
		"none": {projects: `[]`, want: []string{"the workspace has none", "hep projects create"}},
	} {
		f := newApprovalsFixture(t)
		f.blobs.Store(int64(len(fixtureArtifacts)))
		route := "PUT /v1/proposals/" + proposalID + "/revisions/" + f.revision()
		f.answers[route] = `{"code":"project_unknown","detail":"no such project","projects":` + test.projects + `}`
		f.status[route] = http.StatusUnprocessableEntity

		stdout, stderr, code := f.run("approvals", "propose", f.bundle, "--project", "Desing")
		if code != int(exit.Usage) || stdout != "" {
			t.Errorf("%s: exit %d, stdout %q; want %d and nothing on stdout", name, code, stdout, exit.Usage)
		}

		for _, want := range test.want {
			if !strings.Contains(stderr, want) {
				t.Errorf("%s: stderr lacks %q:\n%s", name, want, stderr)
			}
		}

		if strings.Contains(stderr, "\x1b") {
			t.Errorf("%s: a server name reached the terminal with an escape:\n%q", name, stderr)
		}
	}
}

func TestApprovalsProjectsList(t *testing.T) {
	t.Parallel()

	f := newApprovalsFixture(t)
	f.answers["GET /v1/projects"] = `{"projects":[` + designSystem + `,{"slug":"checkout","name":"Checkout",` +
		`"aliases":[],"repositories":[]}]}`

	for _, args := range [][]string{{"approvals", "projects"}, {"approvals", "projects", "list"}} {
		stdout, stderr, code := f.run(args...)
		if code != 0 {
			t.Fatalf("%v: exit %d: %s", args, code, stderr)
		}

		if call := oneCall(t, f); call.method != http.MethodGet || call.path != "/v1/projects" {
			t.Errorf("%v: %s %s; want GET /v1/projects", args, call.method, call.path)
		}

		lines := strings.Split(strings.TrimSpace(stdout), "\n")
		if len(lines) != 3 || !strings.HasPrefix(lines[0], "NAME") ||
			!strings.Contains(lines[1], "Design system") || !strings.Contains(lines[1], "hepos-design-system") ||
			!strings.Contains(lines[1], "github.com/hepdevorg/hep-design-system") ||
			!strings.Contains(lines[2], "checkout") {
			t.Errorf("%v: table:\n%s", args, stdout)
		}
	}

	stdout, stderr, code := f.run("approvals", "projects", "--json")
	if code != 0 {
		t.Fatalf("--json: exit %d: %s", code, stderr)
	}

	var listed struct {
		Projects []struct {
			Slug    string   `json:"slug"`
			Aliases []string `json:"aliases"`
		} `json:"projects"`
	}

	decodeInto(t, stdout, &listed)

	if strings.Contains(stdout, "created_at") {
		t.Errorf("--json shows times that Approvals no longer sends: %s", stdout)
	}

	if len(listed.Projects) != 2 || listed.Projects[0].Slug != "design-system" ||
		len(listed.Projects[0].Aliases) != 1 {
		t.Errorf("--json: %s", stdout)
	}

	f.answers["GET /v1/projects"] = `{"projects":[]}`

	if stdout, _, _ = f.run("approvals", "projects", "--json"); strings.TrimSpace(stdout) != `{"projects":[]}` {
		t.Errorf("empty --json: %s; want an empty array, not null", stdout)
	}
}

// Whoever still types a command that changes projects here learns where to do
// it now, and nothing is sent.
func TestApprovalsProjectsLeadToHepProjects(t *testing.T) {
	t.Parallel()

	for _, args := range [][]string{
		{"create", "--name", "Design system"},
		{"update", "design-system", "--slug", "ds"},
		{"merge", "a", "--into", "b"},
		{"delete", "design-system"},
	} {
		f := newApprovalsFixture(t)

		_, stderr, code := f.run(append([]string{"approvals", "projects"}, args...)...)
		if code != int(exit.Usage) || !strings.Contains(stderr, "add or change them with `hep projects`") {
			t.Errorf("%v: exit %d, stderr %q", args, code, stderr)
		}

		if calls := f.received(); len(calls) != 0 {
			t.Errorf("%v: sent %+v", args, calls)
		}
	}
}
