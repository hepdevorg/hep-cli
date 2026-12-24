package cli_test

import (
	"maps"
	"strings"
	"testing"
)

// identified is an approved skill bundle whose version carries identity.
func identified(identity map[string]any) nativeFixtureBundle {
	bundle := nativeSkillBundle()
	bundle.version = func(version map[string]any) { version["identity"] = identity }

	return bundle
}

func TestNativeRegistryShowsWhoPublishedIt(t *testing.T) {
	check := func(code, flag string, more map[string]any) map[string]any {
		out := map[string]any{"code": code, "flag": flag}
		maps.Copy(out, more)

		return out
	}
	days := func(n int) map[string]any { return map[string]any{"age_days": n} }

	cases := []struct {
		name     string
		identity map[string]any
		want     string
	}{
		{
			"a verified author",
			map[string]any{
				"author": map[string]any{
					"name":   "Vercel",
					"domain": "vercel.com",
					"status": "verified",
				},
				"flag":   "none",
				"checks": []any{},
			},
			"✓ Verified author: Vercel (vercel.com), from github.com/acme/approved\n",
		},
		{
			"one not verified is no flag, whatever name it gives itself",
			map[string]any{
				"author": map[string]any{
					"name":   "Vercel",
					"domain": "vercel.com",
					"status": "unverified",
				},
				"flag":   "none",
				"checks": []any{},
			},
			"Author not verified, from github.com/acme/approved\n",
		},
		{
			"checks not finished are not passed off as none",
			map[string]any{"author": nil, "checks": []any{}},
			"From github.com/acme/approved\nNote: hepos Registry has not finished checking it.\n",
		},
		{
			"every check, and codes newer than hep",
			map[string]any{"author": nil, "flag": "red", "checks": []any{
				check("lookalike_publisher", "red", map[string]any{
					"publisher": map[string]any{"name": "Paperclip", "domain": "paperclip.ing", "owner": "paperclipai"},
				}),
				check("repository_replaced", "red", nil),
				check("rejected_author", "red", nil),
				check("unmerged_source", "red", map[string]any{"ref": "refs/pull/7/head"}),
				check("disposable_source", "red", map[string]any{"host": "surge.sh"}),
				check("disposable_link", "red", map[string]any{"hosts": []string{"surge.sh"}}),
				check("new_repository", "red", days(1)),
				check("new_committers", "red", days(12)),
				check("new_owner", "yellow", days(90)),
				check("name_in_use", "yellow", map[string]any{"source_url": "https://github.com/mattpocock/skills"}),
				check("unusual_source", "yellow", map[string]any{"host": "git.example.org"}),
				check("site_link", "yellow", map[string]any{"hosts": []string{"a.app", "b.app", "c.app", "d.app"}}),
				check("moon_phase\x1b[2J", "notice", nil),
			}},
			"From github.com/acme/approved\n" +
				"RED FLAG: the owner is acme, but Paperclip (paperclip.ing) publishes as paperclipai.\n" +
				"RED FLAG: this address now leads to a different repository than the one your workspace approved before.\n" +
				"RED FLAG: according to hepos's administrators, the owner's account isn't who it says.\n" +
				"RED FLAG: it comes from a pull request, not from a branch of the repository: its owner may never have " +
				"accepted it.\n" +
				"RED FLAG: it is published on surge.sh, where anyone gets an address within minutes.\n" +
				"RED FLAG: its files link to surge.sh, where anyone gets an address within minutes.\n" +
				"RED FLAG: the repository was created yesterday.\n" +
				"RED FLAG: every account known to have changed it is new; the oldest was created 12 days ago.\n" +
				"Yellow flag: the owner's account was created 90 days ago.\n" +
				"Yellow flag: your workspace already uses the skill binary-skill from github.com/mattpocock/skills.\n" +
				"Yellow flag: it comes from git.example.org, not from a code host like GitHub or GitLab.\n" +
				"Yellow flag: its files link to a.app, b.app, c.app and others, where anyone can publish a site.\n" +
				"Note: hepos Registry noticed moon_phase",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := nativeBundleFixture(t, identified(c.identity))

			out, stderr, code := f.run("", "skills", "add", "acme/approved", "--skill", "binary-skill",
				"--agent", "claude-code", "-y")
			if code != 0 || !strings.HasPrefix(out, "Installed skill binary-skill") {
				t.Fatalf("exit %d, %q, %q", code, out, stderr)
			}

			if !strings.Contains(stderr, c.want) || strings.Contains(stderr, "\x1b") {
				t.Errorf("stderr %q; want %q and no escape", stderr, c.want)
			}
		})
	}
}

// The question comes after what the Registry noticed: asked before, a person
// would agree to something they were not told.
func TestNativeRegistryAsksAfterShowingThePublisher(t *testing.T) {
	f := nativeBundleFixture(t, identified(map[string]any{"author": nil, "checks": []any{
		map[string]any{"code": "new_repository", "flag": "red", "age_days": 2},
	}}))
	f.stdin, f.terminal = strings.NewReader("n\n"), true

	out, stderr, code := f.run(
		"",
		"skills",
		"add",
		"acme/approved",
		"--skill",
		"binary-skill",
		"--agent",
		"claude-code",
	)

	note := strings.Index(stderr, "RED FLAG: the repository was created 2 days ago.")
	question := strings.Index(stderr, "Install this skill into the working directory?")

	if note < 0 || question < note {
		t.Errorf("the note must come before the question: %q", stderr)
	}

	if code != 0 || out != "" || f.exists("project/.agents") || f.exists("project/skills-lock.json") {
		t.Errorf("declining installed something: exit %d, %q", code, out)
	}
}

func TestNativeRegistryHeldForItsPublisher(t *testing.T) {
	cases := []struct {
		code, detail, want string
		exit               int
	}{
		{
			"publisher_lookalike", "Paperclip, paperclip.ing",
			"hep: The skill pr is waiting for review in hepos Registry; its owner's name looks like a " +
				"verified author's, but it is not that author (Paperclip, paperclip.ing). Ask a workspace owner or admin to " +
				"review it there, then run this command again.\n",
			7,
		},
		{
			"repository_replaced", "",
			"hep: The skill pr is waiting for review in hepos Registry; its address now leads to a different " +
				"repository than the one approved before. Ask a workspace owner or admin to review it there, then run this " +
				"command again.\n",
			7,
		},
		{
			"disposable_source", "surge.sh",
			"hep: The skill pr is waiting for review in hepos Registry; it is published where anyone gets an address " +
				"within minutes (surge.sh). Ask a workspace owner or admin to review it there, then run this command again.\n",
			7,
		},
		{
			"rejected_author",
			"",
			"hep: The skill pr is waiting for review in hepos Registry; hepos's administrators found that its owner's " +
				"account isn't who it says. Ask a workspace owner or admin to review it there, then run this command again.\n",
			7,
		},
		{
			"unmerged_source",
			"refs/pull/7/head",
			"hep: The skill pr is waiting for review in hepos Registry; it comes from a pull request, not from a branch " +
				"of the repository (refs/pull/7/head). Ask a workspace owner or admin to review it there, then run this " +
				"command again.\n",
			7,
		},
		{
			"repository_unreadable",
			"",
			"hep: The skill pr is waiting for review in hepos Registry; GitHub could not say whose repository it is. Ask " +
				"a workspace owner or admin to review it there, then run this command again.\n",
			7,
		},
		{
			"repository_unverified", "",
			"hep: The skill pr is not approved yet in hepos Registry: hepos Registry could not check its repository " +
				"yet. Run this command again in a few minutes.\n",
			6,
		},
	}
	for _, c := range cases {
		t.Run(c.code, func(t *testing.T) {
			bundle := refusalSkillBundle(func(version map[string]any) {
				version["state"] = "pending"
				version["reasons"] = []reasonFixture{{"code": c.code, "path": refusedSkillPath, "detail": c.detail}}
			})
			bundle.content = unasked(t)

			if stderr, code := addRefused(t, bundle); stderr != c.want || code != c.exit {
				t.Errorf("exit %d, %q; want %d, %q", code, stderr, c.exit, c.want)
			}
		})
	}
}
