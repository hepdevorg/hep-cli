package cli_test

import (
	"strings"
	"testing"
)

const paperclipLookalike = "Note: The owner is acme. Paperclip (paperclip.ing) publishes as paperclipai.\n"

// identified is an approved skill bundle whose version carries identity.
func identified(identity map[string]any) nativeFixtureBundle {
	bundle := nativeSkillBundle()
	bundle.version = func(version map[string]any) { version["identity"] = identity }

	return bundle
}

func TestNativeRegistryShowsWhoPublishedIt(t *testing.T) {
	paperclip := map[string]any{"name": "Paperclip", "domain": "paperclip.ing", "owner": "paperclipai"}

	cases := []struct {
		name     string
		identity map[string]any
		want     string
	}{
		{
			"a known publisher",
			map[string]any{"publisher": map[string]any{"name": "Vercel", "domain": "vercel.com"}, "checks": []any{}},
			"Published by Vercel (vercel.com), from github.com/acme/approved\n",
		},
		{
			"an unknown one is no warning",
			map[string]any{"publisher": nil, "checks": []any{}},
			"From github.com/acme/approved\n",
		},
		{
			"everything the Registry noticed, and codes newer than hep",
			map[string]any{"publisher": nil, "checks": []any{
				map[string]any{"code": "lookalike_publisher", "publisher": paperclip},
				map[string]any{"code": "repository_replaced"},
				map[string]any{"code": "new_repository", "age_days": 1},
				map[string]any{"code": "name_in_use", "source_url": "https://github.com/mattpocock/skills"},
				map[string]any{"code": "moon_phase\x1b[2J"},
			}},
			"From github.com/acme/approved\n" + paperclipLookalike +
				"Note: This address now leads to a different repository than the one your workspace approved before.\n" +
				"Note: The repository was created yesterday.\n" +
				"Note: Your workspace already uses the skill binary-skill from github.com/mattpocock/skills.\n",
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
	f := nativeBundleFixture(t, identified(map[string]any{"publisher": nil, "checks": []any{
		map[string]any{"code": "new_repository", "age_days": 2},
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

	note := strings.Index(stderr, "Note: The repository was created 2 days ago.")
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
			"hep: The skill pr is waiting for review in hepos Registry; its owner's name looks like a known " +
				"publisher's, but it is not that publisher (Paperclip, paperclip.ing). Ask a workspace owner or admin to " +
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
