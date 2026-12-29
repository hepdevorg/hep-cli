package cli_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/bytedance/sonic"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

const consoleProject = `{"id":"70000000-0000-4000-8000-000000000001","name":"Console","slug":"console",` +
	`"aliases":["hep-app"],"repositories":["github.com/acme/console","github.com/acme/docs"],"revision":7,` +
	`"created_at":"2026-12-28T10:00:00Z","updated_at":"2026-12-28T10:00:00Z"}`

// projectsAPI is Accounts' project routes for a workspace with one project.
type projectsAPI struct {
	// status and code, when set, refuse a change; a status without a code is
	// a route that does not exist.
	status int
	code   string
	// stale is how many sign-in tokens to refuse first.
	stale int
	// changes are "METHOD path body" of every change that arrived.
	changes []string
}

func newProjectsAPI(t *testing.T, f *fixture) *projectsAPI {
	t.Helper()

	api := &projectsAPI{}
	list := "/v1/workspaces/" + acmeWorkspace + "/projects"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}

		status, answer := http.StatusOK, consoleProject

		switch {
		case !f.issuer.validAccess(r.Header.Get("Authorization"), accountsAudience) || api.stale > 0:
			api.stale--
			status, answer = http.StatusUnauthorized, `{"code":"invalid_token"}`
		case api.status != 0 && (r.Method != http.MethodGet || api.code == ""):
			status, answer = api.status, `{"code":"`+api.code+`"}`
		case r.Method == http.MethodGet && r.URL.Path == list:
			answer = `{"projects":[` + consoleProject + `]}`
		default:
			api.changes = append(api.changes, r.Method+" "+strings.TrimPrefix(r.URL.Path, list)+" "+string(body))
		}

		w.WriteHeader(status)

		if _, err := io.WriteString(w, answer); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(server.Close)

	f.accountsURL = server.URL

	return api
}

func newProjectsFixture(t *testing.T) (*fixture, *projectsAPI) {
	t.Helper()

	f := newWorkspacesFixture(t)

	return f, newProjectsAPI(t, f)
}

func TestProjectsListShowsTheSelectedWorkspacesProjects(t *testing.T) {
	f, api := newProjectsFixture(t)
	api.stale = 1

	out := f.mustRun("", "projects", "list", "--env", "qa")
	for _, want := range []string{"Console", "console", "github.com/acme/console, github.com/acme/docs"} {
		if !strings.Contains(out, want) {
			t.Fatalf("the list lacks %q after a refused token: %s", want, out)
		}
	}

	var answer struct {
		WorkspaceID string           `json:"workspace_id"`
		Projects    []map[string]any `json:"projects"`
	}
	if err := sonic.UnmarshalString(f.mustRun("", "projects", "list", "--env", "qa", "--json"), &answer); err != nil ||
		answer.WorkspaceID != acmeWorkspace || len(answer.Projects) != 1 || answer.Projects[0]["slug"] != "console" {
		t.Fatalf("--json lost the workspace or its project: %v %+v", err, answer)
	}
}

func TestProjectChangesSendOnlyWhatWasAsked(t *testing.T) {
	for _, test := range []struct {
		name string
		args []string
		want string
	}{
		{
			"create",
			[]string{"create", "--name", "Docs", "--repo", "Acme/Docs", "--repo", "github.com/acme/site"},
			`POST  {"name":"Docs","repositories":["github.com/acme/docs","github.com/acme/site"]}`,
		},
		{
			"rename by an earlier slug",
			[]string{"update", "HEP-app", "--name", "Web"},
			`PATCH /70000000-0000-4000-8000-000000000001 {"revision":7,"name":"Web"}`,
		},
		{
			"add one repository and keep the others",
			[]string{"update", "console", "--add-repo", "acme/site"},
			`PATCH /70000000-0000-4000-8000-000000000001 {"revision":7,"repositories":` +
				`["github.com/acme/console","github.com/acme/docs","github.com/acme/site"]}`,
		},
		{
			"replace the main repository",
			[]string{
				"update", "console", "--remove-repo", "acme/console", "--add-repo", "acme/docs",
			},
			`PATCH /70000000-0000-4000-8000-000000000001 {"revision":7,"repositories":["github.com/acme/docs"]}`,
		},
		{
			"remove the last repositories",
			[]string{
				"update", "console", "--remove-repo", "acme/console", "--remove-repo", "acme/docs",
			},
			`PATCH /70000000-0000-4000-8000-000000000001 {"revision":7,"repositories":[]}`,
		},
		{
			"set all repositories",
			[]string{"update", "console", "--repo", "acme/site"},
			`PATCH /70000000-0000-4000-8000-000000000001 {"revision":7,"repositories":["github.com/acme/site"]}`,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			f, api := newProjectsFixture(t)
			f.mustRun("", append([]string{"projects", "--env", "qa"}, test.args...)...)

			if !slices.Equal(api.changes, []string{test.want}) {
				t.Fatalf("sent %q; want %q", api.changes, test.want)
			}
		})
	}
}

func TestProjectChangesThatCannotBeMadeSendNothing(t *testing.T) {
	for _, test := range []struct {
		args []string
		want exit.Code
	}{
		{[]string{"update", "console"}, exit.Usage},
		{[]string{"create"}, exit.Usage},
		{[]string{"update", "console", "--repo", "acme/a", "--add-repo", "acme/b"}, exit.Usage},
		{[]string{"update", "unknown", "--name", "Web"}, exit.NotFound},
		{[]string{"update", "console", "--remove-repo", "acme/other"}, exit.NotFound},
	} {
		f, api := newProjectsFixture(t)

		out, stderr, code := f.run("", append([]string{"projects", "--env", "qa"}, test.args...)...)
		if code != int(test.want) || len(api.changes) != 0 {
			t.Errorf("%q = %d, sent %q; want exit %d: %s%s", test.args, code, api.changes, test.want, out, stderr)
		}
	}
}

func TestProjectRefusalsSayWhatToDo(t *testing.T) {
	for _, test := range []struct {
		status int
		code   string
		exit   exit.Code
		want   string
	}{
		{http.StatusForbidden, "workspace_role_required", exit.Auth, "owner or admin"},
		{http.StatusConflict, "project_changed", exit.Conflict, "Run the command again"},
		{http.StatusConflict, "repository_assigned", exit.Conflict, "hep projects list"},
		{http.StatusConflict, "workspace_archived", exit.Blocked, "archived"},
		{http.StatusNotFound, "", exit.Blocked, "no projects yet"},
	} {
		f, api := newProjectsFixture(t)
		api.status, api.code = test.status, test.code

		out, stderr, code := f.run("", "projects", "update", "console", "--name", "Web", "--env", "qa")
		if code != int(test.exit) || !strings.Contains(stderr, test.want) {
			t.Errorf("%d %s = %d %s%s; want exit %d with %q", test.status, test.code, code, out, stderr, test.exit,
				test.want)
		}
	}
}
