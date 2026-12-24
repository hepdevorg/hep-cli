package cli_test

import (
	"net/http"
	"strings"
	"testing"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

const designSystem = `{"slug":"design-system","name":"Design system","aliases":["hepos-design-system"],` +
	`"repositories":["github.com/hepdevorg/hep-design-system"],"created_at":"2026-12-01T10:00:00Z",` +
	`"updated_at":"2026-12-02T10:00:00Z"}`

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
		"none": {projects: `[]`, want: []string{"the workspace has none", "hep approvals projects create"}},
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
		`"aliases":[],"repositories":[],"created_at":"2026-12-01T10:00:00Z","updated_at":"2026-12-01T10:00:00Z"}]}`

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

	if len(listed.Projects) != 2 || listed.Projects[0].Slug != "design-system" ||
		len(listed.Projects[0].Aliases) != 1 {
		t.Errorf("--json: %s", stdout)
	}

	f.answers["GET /v1/projects"] = `{"projects":[]}`

	if stdout, _, _ = f.run("approvals", "projects", "--json"); strings.TrimSpace(stdout) != `{"projects":[]}` {
		t.Errorf("empty --json: %s; want an empty array, not null", stdout)
	}
}

func TestApprovalsProjectsWrites(t *testing.T) {
	t.Parallel()

	for name, test := range map[string]struct {
		args         []string
		route        string
		body, output string
	}{
		"create": {
			args: []string{
				"create", "--name", "Design system", "--slug", "design-system", "--repo",
				"github.com/hepdevorg/hep-design-system", "--repo", "github.com/hepdevorg/hep-icons",
			},
			route: "POST /v1/projects",
			body: `{"name":"Design system","slug":"design-system","repositories":` +
				`["github.com/hepdevorg/hep-design-system","github.com/hepdevorg/hep-icons"]}`,
			output: "Created project Design system (design-system)",
		},
		"create with a derived slug": {
			args: []string{"create", "--name", "Design system"}, route: "POST /v1/projects",
			body: `{"name":"Design system"}`, output: "Created project",
		},
		"rename": {
			args:  []string{"update", "hepos-design-system", "--name", "Design system"},
			route: "PATCH /v1/projects/hepos-design-system", body: `{"name":"Design system"}`,
			output: "Updated project Design system (design-system)",
		},
		"replace repositories": {
			args:  []string{"update", "design-system", "--slug", "ds", "--repo", "github.com/a/b"},
			route: "PATCH /v1/projects/design-system", body: `{"slug":"ds","repositories":["github.com/a/b"]}`,
			output: "Updated project",
		},
		"clear repositories": {
			args:  []string{"update", "design-system", "--no-repos"},
			route: "PATCH /v1/projects/design-system", body: `{"repositories":[]}`, output: "Updated project",
		},
		"merge": {
			args:  []string{"merge", "hepos-ds", "--into", "design-system"},
			route: "POST /v1/projects/hepos-ds/merge", body: `{"into":"design-system"}`,
			output: "Merged hepos-ds into project Design system (design-system)",
		},
	} {
		f := newApprovalsFixture(t)
		f.answers[test.route] = designSystem

		stdout, stderr, code := f.run(append([]string{"approvals", "projects"}, test.args...)...)
		if code != 0 || !strings.Contains(stdout, test.output) {
			t.Errorf("%s: exit %d, stdout %q, stderr %q; want %q", name, code, stdout, stderr, test.output)
		}

		call := oneCall(t, f)
		if call.method+" "+call.path != test.route || string(call.body) != test.body ||
			call.media != "application/json" {
			t.Errorf("%s: sent %s %s %s %s; want %s %s", name, call.method, call.path, call.media, call.body,
				test.route, test.body)
		}

		stdout, _, _ = f.run(append([]string{"approvals", "projects", "--json"}, test.args...)...)
		if decodeJSON(t, stdout)["slug"] != "design-system" {
			t.Errorf("%s --json: %s", name, stdout)
		}
	}
}

func TestApprovalsProjectsRefuseBadFlagsBeforeAnyRequest(t *testing.T) {
	t.Parallel()

	for name, args := range map[string][]string{
		"create without a name":     {"create"},
		"update without a change":   {"update", "design-system"},
		"update without a slug":     {"update", "--name", "x"},
		"repos and no repos":        {"update", "design-system", "--repo", "github.com/a/b", "--no-repos"},
		"merge without a target":    {"merge", "design-system"},
		"delete without a slug":     {"delete", "--yes"},
		"list with a stray operand": {"list", "x"},
	} {
		f := newApprovalsFixture(t)

		if _, stderr, code := f.run(append([]string{"approvals", "projects"}, args...)...); code != int(exit.Usage) ||
			len(f.received()) != 0 {
			t.Errorf("%s: exit %d (%s); want a usage error before any request", name, code, stderr)
		}
	}
}

func TestApprovalsProjectsExplainRefusals(t *testing.T) {
	t.Parallel()

	for name, test := range map[string]struct {
		status int
		body   string
		code   exit.Code
		want   string
	}{
		"exists": {
			status: http.StatusConflict, body: `{"code":"project_exists"}`, code: exit.Conflict,
			want: "already a project's slug or alias",
		},
		"repository": {
			status: http.StatusConflict,
			body:   `{"code":"repository_assigned","project":"checkout","detail":"Remove it there first."}`,
			code:   exit.Conflict, want: "belongs to project checkout",
		},
		"invalid": {
			status: http.StatusUnprocessableEntity,
			body: `{"code":"project_invalid","field":"repositories",` +
				`"detail":"A project has at most 100 repositories, each github.com/<owner>/<name>."}`,
			code: exit.Usage, want: "--repo is invalid: A project has at most 100 repositories",
		},
		"stale sign-in": {
			status: http.StatusForbidden, body: `{"code":"recent_sign_in_required","detail":"sign in again"}`,
			code: exit.Auth, want: "a `hep login --env qa` session cannot change projects",
		},
		"role": {
			status: http.StatusForbidden, body: `{"code":"role_required"}`, code: exit.Auth,
			want: "only workspace owners and admins",
		},
	} {
		f := newApprovalsFixture(t)
		f.answers["POST /v1/projects"], f.status["POST /v1/projects"] = test.body, test.status

		_, stderr, code := f.run("approvals", "projects", "create", "--name", "Design system")
		if code != int(test.code) || !strings.Contains(stderr, test.want) {
			t.Errorf("%s: exit %d, %q; want %d and %q", name, code, stderr, test.code, test.want)
		}

		if strings.Count(strings.ToLower(stderr), "remove it there first") > 1 {
			t.Errorf("%s: advice repeated: %q", name, stderr)
		}
	}

	f := newApprovalsFixture(t)
	f.answers["POST /v1/projects/a/merge"] = `{"code":"project_merge_self"}`
	f.status["POST /v1/projects/a/merge"] = http.StatusUnprocessableEntity

	if _, stderr, code := f.run("approvals", "projects", "merge", "a", "--into", "a"); code != int(exit.Usage) ||
		!strings.Contains(stderr, "merged into itself") {
		t.Errorf("merge self: exit %d, %q", code, stderr)
	}

	f.answers["DELETE /v1/projects/gone"] = `{"code":"project_not_found"}`
	f.status["DELETE /v1/projects/gone"] = http.StatusNotFound

	if _, stderr, code := f.run("approvals", "projects", "delete", "gone", "--yes"); code != int(exit.NotFound) ||
		!strings.Contains(stderr, "no project of this workspace") {
		t.Errorf("not found: exit %d, %q", code, stderr)
	}
}

func TestApprovalsProjectsDeleteConfirms(t *testing.T) {
	t.Parallel()

	for name, test := range map[string]struct {
		args     []string
		terminal bool
		stdin    string
		code     exit.Code
		deleted  bool
	}{
		"--yes":                    {args: []string{"--yes"}, code: exit.OK, deleted: true},
		"confirmed":                {terminal: true, stdin: "y\n", code: exit.OK, deleted: true},
		"declined":                 {terminal: true, stdin: "n\n", code: exit.OK},
		"no answer":                {terminal: true, code: exit.OK},
		"no terminal and no --yes": {stdin: "y\n", code: exit.Usage},
	} {
		f := newApprovalsFixture(t)
		f.terminal, f.stdin = test.terminal, test.stdin
		f.answers["DELETE /v1/projects/design-system"], f.status["DELETE /v1/projects/design-system"] = "",
			http.StatusNoContent

		stdout, stderr, code := f.run(append([]string{"approvals", "projects", "delete", "design-system"},
			test.args...)...)
		if code != int(test.code) {
			t.Errorf("%s: exit %d (%s); want %d", name, code, stderr, test.code)
		}

		calls := f.received()
		if deleted := len(calls) == 1 && calls[0].method == http.MethodDelete &&
			calls[0].path == "/v1/projects/design-system"; deleted != test.deleted || len(calls) > 1 {
			t.Errorf("%s: requests %+v; want deleted %v", name, calls, test.deleted)
		}

		if test.deleted != strings.Contains(stdout, "Deleted project design-system") {
			t.Errorf("%s: stdout %q", name, stdout)
		}

		if test.terminal && !strings.Contains(stderr, "Delete project design-system?") {
			t.Errorf("%s: no prompt on stderr: %q", name, stderr)
		}
	}
}
