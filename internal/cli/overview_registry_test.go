package cli_test

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"testing"
)

const registryRowID = "70000000-0000-4000-8000-0000000000"

// registryRow is a skill or agent as the Registry lists it: state is its latest
// version's.
func registryRow(name, state string, versions int) string {
	return fmt.Sprintf(`{"id":%q,"name":%q,"source":{"url":"https://github.com/acme/tools"},"versions":%d,`+
		`"latest":{"state":%q,"commit":%q}}`, registryRowID+"01", name, versions, state, skillCommit)
}

// registryDetail is the read of one skill or agent, which tells its newest
// approved version.
func registryDetail(kind string, id int) string {
	return "GET /v1/" + kind + "/" + registryRowID + fmt.Sprintf("%02d", id)
}

func registryRowAt(id int, name, state string, versions int) string {
	return strings.Replace(
		registryRow(name, state, versions),
		registryRowID+"01",
		registryRowID+fmt.Sprintf("%02d", id),
		1,
	)
}

// allow lets the overview send request to the Registry.
func (f *overviewFixture) allow(request, answer string) {
	f.extra[request] = registryAudience
	f.answers[request] = answer
}

// TestOverviewRegistryCountsWhatInstallLists: hep counts by the newest approved
// version, and asks about an entry by itself only when the listing cannot
// tell.
func TestOverviewRegistryCountsWhatInstallLists(t *testing.T) {
	t.Parallel()

	const approved = `{"current":{"state":"approved","commit":"` + skillCommit + `"}}`

	f := newOverviewFixture(t)
	f.answers[skillsRead] = `{"skills":[` + strings.Join([]string{
		registryRowAt(1, "ready", "approved", 2),
		// The same one, from another spelling of the address.
		strings.Replace(registryRowAt(8, "ready", "approved", 1), "acme/tools", "Acme/Tools.git", 1),
		registryRowAt(2, "updating", "pending", 2),
		registryRowAt(3, "refused-twice", "rejected", 2),
		registryRowAt(4, "new", "pending", 1),
		registryRowAt(5, "--option", "approved", 1),
		strings.Replace(registryRowAt(6, "elsewhere", "approved", 1), "https://", "file://", 1),
		strings.Replace(
			registryRowAt(7, "hepos-brain", "approved", 1),
			"github.com/acme/tools",
			"github.com/hepdevorg/skills",
			1,
		),
	}, ",") + `]}`
	f.allow(registryDetail("skills", 2), approved)
	f.allow(registryDetail("skills", 3), `{"current":null}`)

	registry := f.overview()["registry"]
	if registry["skills"] != 2.0 || registry["subagents"] != 1.0 || registry["more"] != false {
		t.Errorf("registry = %v", registry)
	}

	// Either refusal decides the section.
	f.status[agentsRead] = http.StatusForbidden
	onlyState(t, "registry", f.overview()["registry"], "signed_out")

	// An earlier version that cannot be read is not guessed.
	delete(f.status, agentsRead)
	f.status[registryDetail("skills", 2)] = http.StatusInternalServerError
	onlyState(t, "registry", f.overview()["registry"], "unavailable")
}

func TestOverviewRegistryPagesAndBounds(t *testing.T) {
	t.Parallel()

	f := newOverviewFixture(t)

	// Two pages are read to the end.
	f.answers[skillsRead] = `{"skills":[` + registryRow("a", "approved", 1) + `],"next":"p1"}`
	f.allow("GET /v1/skills?before=p1&limit=200", `{"skills":[`+registryRow("b", "approved", 1)+`]}`)

	if registry := f.overview()["registry"]; registry["skills"] != 2.0 || registry["more"] != false {
		t.Errorf("two pages = %v", registry)
	}

	// More than five are not: what was read is a lower bound.
	for page := range 6 {
		request := skillsRead
		if page > 0 {
			request = "GET /v1/skills?before=p" + strconv.Itoa(page) + "&limit=200"
		}

		answer := `{"skills":[` + registryRow(
			"a"+strconv.Itoa(page),
			"approved",
			1,
		) + `],"next":"p` + strconv.Itoa(
			page+1,
		) + `"}`
		if page < 5 {
			f.allow(request, answer)
		}
	}

	if registry := f.overview()["registry"]; registry["skills"] != 5.0 || registry["more"] != true {
		t.Errorf("more than five pages = %v", registry)
	}

	if out := f.mustRun("", "overview"); !strings.Contains(out, "at least 5 skills and 1 subagent approved\n") {
		t.Errorf("text:\n%s", out)
	}

	// At most ten entries are asked about by themselves.
	rows := make([]string, 0, 12)
	for id := range 12 {
		rows = append(rows, registryRowAt(id, "s"+strconv.Itoa(id), "pending", 2))

		if id < 10 {
			f.allow(registryDetail("skills", id), `{"current":null}`)
		}
	}

	f.answers[skillsRead] = `{"skills":[` + strings.Join(rows, ",") + `]}`

	if registry := f.overview()["registry"]; registry["skills"] != 0.0 || registry["more"] != true {
		t.Errorf("many undecided entries = %v", registry)
	}
}

func TestOverviewRegistryNothingApproved(t *testing.T) {
	t.Parallel()

	f := newOverviewFixture(t)
	f.answers[skillsRead], f.answers[agentsRead] = `{"skills":[]}`, `{"agents":[]}`

	if out := f.mustRun("", "overview"); !strings.Contains(out, "Registry   no approved skills or subagents\n") {
		t.Errorf("text:\n%s", out)
	}
}
