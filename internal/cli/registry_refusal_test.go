package cli_test

import (
	"net/http"
	"strings"
	"testing"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

const (
	refusedSkillPath = "skills/engineering/pr/SKILL.md"
	reviewSentence   = "is waiting for review in hepos Registry. Ask a workspace owner or admin to review it " +
		"there, then run this command again."
	legacyContentSentence = "the Registry could not serve that approved artifact version"
)

type reasonFixture map[string]string

func headerReason() reasonFixture {
	return reasonFixture{
		"code": "frontmatter_invalid", "path": refusedSkillPath, "detail": "metadata must be a mapping",
	}
}

func refusalSkillBundle(version func(map[string]any)) nativeFixtureBundle {
	bundle := nativeSkillBundle()
	bundle.name, bundle.path, bundle.version = "pr", refusedSkillPath, version

	return bundle
}

// unasked fails the test when hep asks for content the Registry already said
// it does not serve.
func unasked(t *testing.T) http.HandlerFunc {
	t.Helper()

	return func(w http.ResponseWriter, _ *http.Request) {
		t.Error("asked for the content of a version that is not approved")
		w.WriteHeader(http.StatusNotFound)
	}
}

func problemContent(t *testing.T, contentType, body string) http.HandlerFunc {
	t.Helper()

	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", contentType)
		w.WriteHeader(http.StatusNotFound)

		if _, err := w.Write([]byte(body)); err != nil {
			t.Error(err)
		}
	}
}

// addRefused runs the install of bundle, which must change nothing.
func addRefused(t *testing.T, bundle nativeFixtureBundle, flags ...string) (stderr string, code int) {
	t.Helper()

	f := nativeBundleFixture(t, bundle)

	args := []string{"skills", "add", "acme/approved", "--skill", bundle.name, "--agent", "claude-code", "-y"}
	if bundle.kind == "agent" {
		args = []string{"subagent", "add", "acme/approved", "--agent", bundle.name, "--harness", "claude-code", "-y"}
	}

	out, stderr, code := f.run("", append(args, flags...)...)
	if out != "" || f.exists("project/.claude") || f.exists("project/.agents") ||
		f.exists("project/skills-lock.json") || f.exists("project/agnthub-lock.json") {
		t.Errorf("a refused install printed a result or wrote files: %q", out)
	}

	return stderr, code
}

func TestNativeRegistryRefusalFromResolve(t *testing.T) {
	const refused = "hep: hepos Registry refused the skill pr: "

	cases := []struct {
		name, state string
		reasons     []reasonFixture
		want        string
		code        exit.Code
	}{
		{
			"floor",
			"rejected",
			[]reasonFixture{headerReason()},
			refused + "its header is not valid (metadata must be a mapping), in " + refusedSkillPath + ".",
			exit.Blocked,
		},
		{
			"policy",
			"rejected",
			[]reasonFixture{{"code": "policy_denied", "path": refusedSkillPath, "detail": "deny_match"}},
			refused + "a workspace policy does not allow it. Ask a workspace owner or admin if you need it.",
			exit.Blocked,
		},
		{
			"reviewer", "rejected",
			[]reasonFixture{{"code": "review_rejected"}},
			refused + "a reviewer rejected it. Ask a workspace owner or admin if you need it.", exit.Blocked,
		},
		{
			"revoked", "rejected",
			[]reasonFixture{{"code": "revoked"}},
			refused + "its approval was revoked. Ask a workspace owner or admin if you need it.", exit.Blocked,
		},
		{
			"unknown code", "rejected",
			[]reasonFixture{{"code": "moon_phase", "path": "a/b.md", "detail": "full moon"}},
			refused + "the reason is moon_phase (full moon), in a/b.md.", exit.Blocked,
		},
		{
			"no reasons", "rejected",
			[]reasonFixture{},
			"hep: hepos Registry refused the skill pr and gave no reason.", exit.Blocked,
		},
		{
			"revoked, no reasons", "revoked",
			[]reasonFixture{},
			"hep: hepos Registry refused the skill pr: its approval was revoked.", exit.Blocked,
		},
		{
			"refused dependency",
			"pending",
			[]reasonFixture{{"code": "dependency_refused", "detail": "skill lint"}},
			"hep: The skill pr is not approved yet in hepos Registry: something it depends on was refused (skill lint). " +
				"Ask a workspace owner or admin if you need it.",
			exit.Blocked,
		},
		{
			"held back by one in its folder",
			"pending",
			[]reasonFixture{{"code": "contains_pending", "path": "pr/lint/SKILL.md", "detail": "skill lint"}},
			"hep: The skill pr is not approved yet in hepos Registry: a skill or agent inside its folder is not approved " +
				"(skill lint), in pr/lint/SKILL.md. Ask a workspace owner or admin about that one, then run this command again.",
			exit.Blocked,
		},
		{
			"refused one in its folder",
			"pending",
			[]reasonFixture{{"code": "contains_refused", "path": "pr/lint/SKILL.md", "detail": "skill lint"}},
			"hep: The skill pr is not approved yet in hepos Registry: a skill or agent inside its folder was refused " +
				"(skill lint), in pr/lint/SKILL.md. Ask a workspace owner or admin if you need it.",
			exit.Blocked,
		},
		{
			"many reasons", "rejected",
			[]reasonFixture{
				{"code": "frontmatter_missing"},
				{"code": "binary_file", "path": "a"},
				{"code": "binary_file", "path": "a"},
				{"code": "submodule", "path": "b"},
				{"code": "symlink", "path": "c"},
				{"code": "archive_file", "path": "d"},
			},
			refused + "it has no header; it has a binary file, in a; it has a Git submodule, in b; " +
				"and 2 more (--json lists them).", exit.Blocked,
		},
		{
			"review", "pending",
			[]reasonFixture{{"code": "review_required", "path": refusedSkillPath, "detail": "review_match"}},
			"hep: The skill pr " + reviewSentence, exit.Waiting,
		},
		{
			"scan", "pending",
			[]reasonFixture{{"code": "scan_pending", "path": refusedSkillPath}},
			"hep: The skill pr is not approved yet in hepos Registry: its security scan has not finished. " +
				"Run this command again when the scan has finished.", exit.Blocked,
		},
		{
			"serious",
			"pending",
			[]reasonFixture{{"code": "serious_concern", "path": refusedSkillPath, "detail": "hides_from_user"}},
			"hep: The skill pr is waiting for review in hepos Registry; AI models found that it tells the agent to hide " +
				"something from you. Ask a workspace owner or admin to review it there, then run this command again.",
			exit.Waiting,
		},
		{
			"serious in a way newer than hep", "pending",
			[]reasonFixture{{"code": "serious_concern"}},
			"hep: The skill pr is waiting for review in hepos Registry; AI models found something serious in it. " +
				"Ask a workspace owner or admin to review it there, then run this command again.",
			exit.Waiting,
		},
		{
			"not read in time",
			"pending",
			[]reasonFixture{{"code": "advice_unavailable", "path": refusedSkillPath}},
			"hep: The skill pr is waiting for review in hepos Registry; the AI models that read skills could not read it " +
				"in time. Ask a workspace owner or admin to review it there, then run this command again.",
			exit.Waiting,
		},
		{
			"too large to read", "pending",
			[]reasonFixture{{"code": "too_large_to_read", "path": refusedSkillPath}},
			"hep: The skill pr is waiting for review in hepos Registry; it is too large for AI models to read. " +
				"Ask a workspace owner or admin to review it there, then run this command again.",
			exit.Waiting,
		},
		{
			"pending without reasons", "pending",
			[]reasonFixture{},
			"hep: The skill pr is not approved yet in hepos Registry. Run this command again once it is approved.",
			exit.Blocked,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			bundle := refusalSkillBundle(func(version map[string]any) {
				version["state"], version["reasons"] = c.state, c.reasons
			})
			bundle.content = unasked(t)

			stderr, code := addRefused(t, bundle)
			if stderr != c.want+"\n" || code != int(c.code) {
				t.Errorf("exit %d, %q; want %d, %q", code, stderr, c.code, c.want)
			}
		})
	}
}

func TestNativeRegistryAgentRefusal(t *testing.T) {
	cases := []struct {
		state   string
		reasons []reasonFixture
		want    string
		code    exit.Code
	}{
		{
			"pending",
			[]reasonFixture{{"code": "dependencies_pending", "detail": "skill lint"}},
			"hep: The agent reviewer is not approved yet in hepos Registry: something it depends on is not approved " +
				"(skill lint). Ask a workspace owner or admin about that dependency, then run this command again.",
			exit.Blocked,
		},
		{
			"pending",
			[]reasonFixture{{"code": "dependency_pending"}, {"code": "review_required"}},
			"hep: The agent reviewer is waiting for review in hepos Registry; something it depends on is not approved. " +
				"Ask a workspace owner or admin to review it there, then run this command again.",
			exit.Waiting,
		},
		{
			"rejected",
			[]reasonFixture{{"code": "closure_invalid"}},
			"hep: hepos Registry refused the agent reviewer: what it depends on cannot be installed.",
			exit.Blocked,
		},
		{
			"rejected",
			[]reasonFixture{{"code": "dependency_revoked"}},
			"hep: hepos Registry refused the agent reviewer: something it depends on was revoked. " +
				"Ask a workspace owner or admin if you need it.",
			exit.Blocked,
		},
	}
	for _, c := range cases {
		t.Run(c.reasons[0]["code"], func(t *testing.T) {
			bundle := nativeAgentBundle()
			bundle.content = unasked(t)
			bundle.version = func(version map[string]any) {
				version["state"], version["reasons"] = c.state, c.reasons
			}

			stderr, code := addRefused(t, bundle)
			if stderr != c.want+"\n" || code != int(c.code) {
				t.Errorf("exit %d, %q; want %d, %q", code, stderr, c.code, c.want)
			}
		})
	}
}

// A Registry can refuse the content after it resolved the version as approved,
// for example when a person revoked it in between.
func TestNativeRegistryRefusalFromContent(t *testing.T) {
	const problem = "application/problem+json"

	approved := func(version map[string]any) {
		version["state"], version["reasons"] = "approved", []reasonFixture{}
	}

	cases := []struct {
		name, contentType, body, want string
		code                          exit.Code
	}{
		{
			"reasons", problem,
			`{"status":404,"code":"not_approved","state":"rejected","name":"pr","detail":"The skill pr was revoked.",` +
				`"reasons":[{"code":"revoked"}]}`,
			"hepos Registry refused the skill pr: its approval was revoked. " +
				"Ask a workspace owner or admin if you need it.", exit.Blocked,
		},
		{
			"review", problem,
			`{"status":404,"state":"pending","name":"pr","reasons":[{"code":"review_required"}]}`,
			"The skill pr " + reviewSentence, exit.Waiting,
		},
		{
			"detail only", problem,
			`{"status":404,"state":"rejected","name":"pr","detail":"The skill pr is\u001b[2J gone.","reasons":[]}`,
			"hepos Registry refused the skill pr. Its answer: The skill pr is [2J gone.", exit.Blocked,
		},
		{
			"older Registry", problem,
			`{"status":404,"code":"not_approved","detail":"No approved version matches in hepos Registry."}`,
			legacyContentSentence, exit.NotFound,
		},
		{"not JSON", "text/html", "<h1>\x1b[2JNot found</h1>", legacyContentSentence, exit.NotFound},
		{"empty", "text/plain", "", legacyContentSentence, exit.NotFound},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			bundle := refusalSkillBundle(approved)
			bundle.content = problemContent(t, c.contentType, c.body)

			stderr, code := addRefused(t, bundle)
			if stderr != "hep: "+c.want+"\n" || code != int(c.code) {
				t.Errorf("exit %d, %q; want %d, %q", code, stderr, c.code, c.want)
			}
		})
	}
}

// A Registry that decides whole commits has a state and a floor, but no
// reasons of the version's own.
func TestNativeRegistryRefusalOlderRegistry(t *testing.T) {
	t.Run("floor reasons", func(t *testing.T) {
		bundle := refusalSkillBundle(func(version map[string]any) {
			version["state"] = "blocked"
			version["floor"] = map[string]any{"passed": false, "reasons": []reasonFixture{headerReason()}}
		})
		bundle.content = unasked(t)

		stderr, code := addRefused(t, bundle)
		if code != int(exit.Blocked) || !strings.Contains(stderr, "refused the skill pr: its header is not valid") {
			t.Errorf("exit %d, %q", code, stderr)
		}
	})

	t.Run("floor without reasons", func(t *testing.T) {
		bundle := refusalSkillBundle(func(version map[string]any) {
			version["state"], version["floor"] = "blocked", map[string]any{"passed": false}
		})
		bundle.content = unasked(t)

		stderr, code := addRefused(t, bundle)
		if code != int(exit.NotFound) || !strings.Contains(stderr, "did not resolve an eligible artifact") {
			t.Errorf("exit %d, %q", code, stderr)
		}
	})

	for _, state := range []string{"pending", "blocked", "revoked"} {
		t.Run(state, func(t *testing.T) {
			bundle := refusalSkillBundle(func(version map[string]any) { version["state"] = state })
			bundle.content = problemContent(t, "application/problem+json", `{"status":404,"code":"not_approved"}`)

			stderr, code := addRefused(t, bundle)
			if code != int(exit.NotFound) || stderr != "hep: "+legacyContentSentence+"\n" {
				t.Errorf("exit %d, %q", code, stderr)
			}
		})
	}
}

// A skill whose header could not be read has no name; its folder names it.
func TestNativeRegistryRefusalWithoutName(t *testing.T) {
	bundle := refusalSkillBundle(func(version map[string]any) {
		delete(version, "name")

		reasons := []reasonFixture{{"code": "frontmatter_missing", "path": refusedSkillPath}}
		version["state"], version["reasons"] = "rejected", reasons
		version["floor"] = map[string]any{"passed": false, "reasons": reasons}
	})
	bundle.content = unasked(t)

	stderr, code := addRefused(t, bundle)
	if code != int(exit.Blocked) ||
		stderr != "hep: hepos Registry refused the skill pr: it has no header, in "+refusedSkillPath+".\n" {
		t.Errorf("exit %d, %q", code, stderr)
	}
}

func TestNativeRegistryRefusalJSON(t *testing.T) {
	bundle := refusalSkillBundle(func(version map[string]any) {
		version["state"], version["reasons"] = "rejected", []reasonFixture{headerReason()}
	})
	bundle.content = unasked(t)

	stderr, code := addRefused(t, bundle, "--json")
	want := `{"error":{"code":"blocked","message":"hepos Registry refused the skill pr: its header is not valid ` +
		`(metadata must be a mapping), in ` + refusedSkillPath + `.","state":"rejected","reasons":[{` +
		`"code":"frontmatter_invalid","path":"` + refusedSkillPath + `","detail":"metadata must be a mapping"}]}}` + "\n"

	if stderr != want || code != int(exit.Blocked) {
		t.Errorf("exit %d, %s; want %s", code, stderr, want)
	}
}

// What the Registry answers holds text from a stranger's repository.
func TestNativeRegistryRefusalHostileText(t *testing.T) {
	hostile := func(version map[string]any) {
		version["state"], version["reasons"] = "rejected", []reasonFixture{{
			"code":   "evil\x1b]0;title\x07",
			"path":   "skills/\u202egnp.\u009b31m\r\nhep: installed",
			"detail": "\x1b[2J" + strings.Repeat("x", 100_000),
		}}
	}

	for _, flags := range [][]string{nil, {"--json"}} {
		bundle := refusalSkillBundle(hostile)
		bundle.content = unasked(t)

		stderr, code := addRefused(t, bundle, flags...)
		if code != int(exit.Blocked) || !strings.Contains(stderr, "the reason is evil ]0;title") {
			t.Errorf("%v: exit %d, %.400q", flags, code, stderr)
		}

		if strings.ContainsAny(stderr, "\x1b\x07\r\u009b\u202e") || strings.Count(stderr, "\n") != 1 ||
			strings.Contains(stderr, `\u`) || len(stderr) > 2000 {
			t.Errorf("%v: untrusted text reached the terminal: %.400q", flags, stderr)
		}
	}
}
