package cli_test

import (
	"strings"
	"testing"
)

// advised is an approved skill bundle whose version carries advice.
func advised(advice map[string]any) nativeFixtureBundle {
	bundle := nativeSkillBundle()
	bundle.version = func(version map[string]any) { version["advice"] = advice }

	return bundle
}

func TestNativeRegistryShowsWhatASkillDoes(t *testing.T) {
	result := func(status, concern, kind string, kinds ...string) map[string]any {
		return map[string]any{
			"status": status, "concern": concern, "concern_kind": kind, "kinds": kinds, "behaviour_count": len(kinds),
			"read_at": "2026-12-26T08:00:00Z",
		}
	}

	for name, tt := range map[string]struct {
		advice map[string]any
		want   string
	}{
		"serious, and more": {
			result("complete", "serious", "hides_from_user", "hides_from_user", "installs_packages", "reads_private_files"),
			"SERIOUS CONCERN: it tells the agent to hide something from you.\n" +
				"It also reads files of yours outside the project.\n",
		},
		"serious though not all was read": {
			result("partial", "serious", "sends_credentials", "sends_credentials"),
			"SERIOUS CONCERN: it sends a password, key or token, or a file that may hold one, where it doesn't belong.\n",
		},
		"notable, with many": {
			result("complete", "notable", "sends_data",
				"acts_on_accounts", "deletes_data", "reads_credentials", "runs_as_administrator", "sends_data"),
			"Worth a look: it sends something of yours to an address: files, settings or the conversation.\n" +
				"It also acts in your name on an account, such as publishing or sending messages; deletes or overwrites " +
				"files or data of yours for good; reads a password, key or token of yours, perhaps only to sign in with it; more.\n",
		},
		"only spoken of": {
			result("complete", "notable", "hides_from_user"),
			"Worth a look: it speaks of something that would be serious if it did it (hides from user).\n",
		},
		"a kind newer than hep": {
			result("complete", "serious", "moon_phase\x1b[2J", "moon_phase\x1b[2J"),
			"SERIOUS CONCERN: it does something this hep has no words for: moon phase",
		},
		"nothing found, not all read": {
			map[string]any{"status": "partial"},
			"Note: the AI models that read skills for hepos Registry could not read all of it.\n",
		},
		"failed":        {map[string]any{"status": "failed"}, "could not read all of it.\n"},
		"waiting":       {map[string]any{"status": "pending"}, "have not read it yet.\n"},
		"nothing found": {result("complete", "none", "", "installs_packages"), ""},
		"no reader":     {nil, ""},
	} {
		t.Run(name, func(t *testing.T) {
			f := nativeBundleFixture(t, advised(tt.advice))

			out, stderr, code := f.run("", "skills", "add", "acme/approved", "--skill", "binary-skill",
				"--agent", "claude-code", "-y")
			if code != 0 || !strings.HasPrefix(out, "Installed skill binary-skill") {
				t.Fatalf("exit %d, %q, %q", code, out, stderr)
			}

			if !strings.Contains(stderr, tt.want) || strings.Contains(stderr, "\x1b") {
				t.Errorf("stderr %q; want %q and no escape", stderr, tt.want)
			}

			if tt.want == "" && (strings.Contains(stderr, "AI model") || strings.Contains(stderr, "safe") ||
				strings.Contains(stderr, "it ")) {
				t.Errorf("stderr %q; want no word on what it does", stderr)
			}
		})
	}
}

// A new skill is installed once the Registry's models have read it, without
// being asked for again; hep gives up only when they don't answer at all.
func TestNativeRegistryWaitsWhileANewSkillIsRead(t *testing.T) {
	const notice = "hep: The skill binary-skill is new to hepos Registry, and AI models are reading it. " +
		"This usually takes less than a minute.\n"

	reading := func(answers int) (string, string, int, int) {
		asked := 0
		bundle := nativeSkillBundle()
		bundle.version = func(version map[string]any) {
			if asked++; asked <= answers {
				version["state"], version["reasons"] = "pending", []map[string]string{{"code": "advice_pending"}}
			}
		}

		out, stderr, code := nativeBundleFixture(t, bundle).run("", "skills", "add", "acme/approved",
			"--skill", "binary-skill", "--agent", "claude-code", "-y")

		return out, stderr, code, asked
	}

	if out, stderr, code, asked := reading(3); code != 0 || !strings.HasPrefix(out, "Installed skill binary-skill") ||
		strings.Count(stderr, notice) != 1 || asked != 4 {
		t.Errorf("read at the fourth look: exit %d after %d, %q, %q", code, asked, out, stderr)
	}

	if out, stderr, code, asked := reading(1000); code != 6 || out != "" || asked < 2 || asked > 100 ||
		stderr != notice+"hep: The skill binary-skill is not approved yet in hepos Registry: AI models are still reading it. "+
			"Run this command again in a few minutes.\n" {
		t.Errorf("never read: exit %d after %d, %q, %q", code, asked, out, stderr)
	}
}

func TestNativeRegistryAsksAfterShowingAConcern(t *testing.T) {
	f := nativeBundleFixture(t, advised(map[string]any{
		"status":       "complete",
		"concern":      "serious",
		"concern_kind": "hides_from_user",
		"kinds":        []string{"hides_from_user"},
	}))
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
	note, question := strings.Index(stderr, "SERIOUS CONCERN"), strings.Index(stderr, "Install this skill")

	if note < 0 || question < note || strings.Contains(out, "Installed") || code != 0 {
		t.Errorf("exit %d, %q, %q; want the concern, then the question, and nothing installed", code, out, stderr)
	}
}
