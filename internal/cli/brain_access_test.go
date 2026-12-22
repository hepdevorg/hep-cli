package cli_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/bytedance/sonic"
	"github.com/spf13/pflag"

	"github.com/hepdevorg/hep-cli/internal/cli"
	"github.com/hepdevorg/hep-cli/internal/exit"
	"github.com/hepdevorg/hep-cli/internal/gateway"
)

const (
	brainRulePrefix  = "mcp__plugin_hep-qa_hepm__"
	brainCommandRule = "Bash(hep brain recall --env qa *)"
)

var brainReadRules = []string{
	brainRulePrefix + "brain_recall", brainRulePrefix + "brain_search", brainRulePrefix + "brain_related",
	brainRulePrefix + "brain_get", brainCommandRule,
}

func (f *fixture) allowed(file string) []string {
	f.t.Helper()

	var settings struct {
		Permissions struct {
			Allow []string `json:"allow"`
		} `json:"permissions"`
	}
	if err := sonic.ConfigStd.Unmarshal([]byte(f.read(file)), &settings); err != nil {
		f.t.Fatal(err)
	}

	return settings.Permissions.Allow
}

func (f *fixture) brainAccessRow() doctorRow {
	f.t.Helper()

	return doctorRows(f.t, f.mustRun("", "doctor", "--harness", "claude-code", "--env", "qa", "--json"),
		"claude-code", "qa", "")["brain.access"]
}

// TestBrainAccessInstall: the four read tools, this environment's recall command
// and nothing else are allowed, only after the person saw them and agreed, in the settings CLAUDE_CONFIG_DIR
// selects; uninstall gives the file back byte for byte.
func TestBrainAccessInstall(t *testing.T) {
	t.Parallel()

	for name, dir := range map[string]string{"default": ".claude", "CLAUDE_CONFIG_DIR": "elsewhere"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newFixture(t)
			file := dir + "/settings.json"
			f.write(file, "{\n  \"permissions\": { \"allow\": [\"Bash(ls)\"] },\n  \"model\": \"opus\"\n}\n")

			if dir != ".claude" {
				f.env = map[string]string{"CLAUDE_CONFIG_DIR": f.path(dir)}
			}

			before := f.snapshot()

			if row := f.brainAccessRow(); row.State != "skipped" || row.Reason != "approval_required" {
				t.Errorf("doctor before = %+v", row)
			}

			stdout, stderr, code := f.run("", "install", "brain", "--harness", "claude-code", "--dry-run")
			for _, rule := range brainReadRules {
				if !strings.Contains(stderr, rule+": add") ||
					!strings.Contains(stdout, "+permissions.allow = \""+rule+`"`) {
					t.Errorf("--dry-run does not show %s: %d, %q, %q", rule, code, stdout, stderr)
				}
			}

			// Without a terminal it needs --yes; in one, a yes.
			if _, stderr, code = f.run("", "install", "brain", "--harness", "claude-code"); code != int(exit.Usage) ||
				!strings.Contains(stderr, "--yes") {
				t.Errorf("without --yes = %d, %q", code, stderr)
			}

			f.terminal = true
			if _, stderr, code = f.run("n\n", "install", "brain", "--harness", "claude-code"); code != 0 ||
				!strings.Contains(stderr, brainReadRules[0]) || !strings.Contains(stderr, "cancelled") {
				t.Errorf("declined = %d, %q", code, stderr)
			}

			assertSame(t, before, withoutManifest(f.snapshot()), "nothing agreed to")

			if _, stderr, code = f.run("y\n", "install", "brain", "--harness", "claude-code"); code != 0 {
				t.Fatalf("install = %d, %q", code, stderr)
			}

			f.terminal = false

			if got := f.allowed(file); !slices.Equal(got, append([]string{"Bash(ls)"}, brainReadRules...)) {
				t.Errorf("allowed = %q", got)
			}

			if row := f.brainAccessRow(); row.State != "ok" || row.Reason != "preapproved" {
				t.Errorf("doctor = %+v", row)
			}

			if status := f.mustRun("", "status"); !strings.Contains(status, "brain_recall allowed") ||
				!strings.Contains(status, "hep brain recall allowed") {
				t.Errorf("status:\n%s", status)
			}

			if out := f.mustRun(
				"",
				"install",
				"brain",
				"--harness",
				"claude-code",
			); !strings.Contains(
				out,
				"Nothing to change",
			) {
				t.Errorf("a second install: %s", out)
			}

			f.mustRun("", "uninstall", "brain", "--yes")
			assertSame(t, before, withoutManifest(f.snapshot()), "uninstall brain")
		})
	}
}

// TestBrainAccessKeepsThePersonsRules: a rule the person has stays theirs, and
// their deny or ask rule, however broad, wins and is named.
func TestBrainAccessKeepsThePersonsRules(t *testing.T) {
	t.Parallel()

	for name, tt := range map[string]struct {
		settings string
		says     string
		added    []string
		left     []string
		reason   string
	}{
		"own rule": {
			`{"permissions": {"allow": ["` + brainReadRules[0] + `"]}}`, "already allowed by your rule",
			brainReadRules, brainReadRules[:1], "preapproved",
		},
		"own rule for the server": {
			`{"permissions": {"allow": ["mcp__plugin_hep-qa_hepm__*"]}}`, "already allowed by your rule",
			[]string{"mcp__plugin_hep-qa_hepm__*", brainCommandRule},
			[]string{"mcp__plugin_hep-qa_hepm__*"},
			"preapproved",
		},
		"ignored allow glob": {
			`{"permissions": {"allow": ["mcp__*"]}}`, brainReadRules[0] + ": add",
			append([]string{"mcp__*"}, brainReadRules...),
			[]string{"mcp__*"},
			"preapproved",
		},
		"denied tool": {
			`{"permissions": {"deny": ["` + brainReadRules[3] + `"]}}`, "your deny rule " + brainReadRules[3] + " wins",
			append(slices.Clone(brainReadRules[:3]), brainCommandRule), nil, "restricted_by_rule",
		},
		"asked for by glob": {
			`{"permissions": {"ask": ["mcp__*__brain_*"]}}`, "your ask rule mcp__*__brain_* wins",
			[]string{brainCommandRule},
			nil, "restricted_by_rule",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newFixture(t)
			f.write(claudeSettingsFile, tt.settings)

			_, stderr, code := f.run("", "install", "brain", "--harness", "claude-code", "--yes")
			if code != 0 || !strings.Contains(stderr, tt.says) {
				t.Fatalf("install = %d, %q; want %q", code, stderr, tt.says)
			}

			if got := f.allowed(claudeSettingsFile); !slices.Equal(got, tt.added) {
				t.Errorf("allowed = %q, want %q", got, tt.added)
			}

			if row := f.brainAccessRow(); row.Reason != tt.reason {
				t.Errorf("doctor = %+v, want %s", row, tt.reason)
			}

			// An edit since keeps uninstall from restoring the backup whole.
			f.write(claudeSettingsFile, strings.Replace(f.read(claudeSettingsFile), "{", `{"mine": true, `, 1))
			f.mustRun("", "uninstall", "brain", "--yes")

			if got := f.allowed(claudeSettingsFile); !slices.Equal(got, tt.left) {
				t.Errorf("allowed after uninstall = %q, want %q", got, tt.left)
			}

			if !strings.Contains(f.read(claudeSettingsFile), `"mine": true`) {
				t.Error("uninstall lost the person's edit")
			}
		})
	}
}

// TestBrainAccessDrift: a rule the person removed is reported and comes back
// only with --force; one they since deny is withdrawn; uninstall takes the rest.
func TestBrainAccessDrift(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.mustRun("", "install", "brain", "--harness", "claude-code", "--yes")

	installed := f.read(claudeSettingsFile)
	f.write(claudeSettingsFile, strings.Replace(installed, `"`+brainReadRules[0]+`",`, "", 1))

	if row := f.brainAccessRow(); row.State != "failed" || row.Reason != "configuration_changed" {
		t.Errorf("doctor = %+v", row)
	}

	if status := f.mustRun("", "status"); !strings.Contains(status, "modified: ") {
		t.Errorf("status:\n%s", status)
	}

	if _, stderr, code := f.run(
		"",
		"install",
		"brain",
		"--harness",
		"claude-code",
		"--yes",
	); code != int(
		exit.Conflict,
	) ||
		!strings.Contains(stderr, brainReadRules[0]) {
		t.Errorf("re-install = %d, %q", code, stderr)
	}

	f.mustRun("", "install", "brain", "--harness", "claude-code", "--yes", "--force")

	if got := f.allowed(claudeSettingsFile); len(got) != 5 || !slices.Contains(got, brainReadRules[0]) {
		t.Errorf("--force = %q", got)
	}

	f.write(claudeSettingsFile, strings.Replace(f.read(claudeSettingsFile), `"allow"`,
		`"deny": ["`+brainReadRules[1]+`"], "allow"`, 1))
	f.mustRun("", "install", "brain", "--harness", "claude-code", "--yes")

	if got := f.allowed(claudeSettingsFile); len(got) != 4 || slices.Contains(got, brainReadRules[1]) {
		t.Errorf("with a deny rule = %q", got)
	}

	f.mustRun("", "uninstall", "brain", "--yes")

	if body := f.read(claudeSettingsFile); strings.Contains(body, `"allow"`) || !strings.Contains(body, `"deny"`) {
		t.Errorf("after uninstall:\n%s", body)
	}
}

// TestBrainAccessIsOnlyByName: a plain install never widens a permission, and
// other harnesses are refused.
func TestBrainAccessIsOnlyByName(t *testing.T) {
	t.Parallel()

	f := newFixture(t)

	if _, stderr, code := f.run(
		"",
		"install",
		"brain",
		"--harness",
		"claude-code,codex",
		"--yes",
	); code != int(
		exit.Blocked,
	) ||
		!strings.Contains(stderr, "only in Claude Code") {
		t.Errorf("--harness codex = %d, %q", code, stderr)
	}

	if _, _, code := f.run("", "install", "brain", "--yes"); code != int(exit.Usage) {
		t.Errorf("no --harness = %d", code)
	}

	if _, stderr, code := f.run(testKey, "install", "gateway", "--auth", "key", "--key-stdin", "--yes",
		"--harness", "claude-code"); code != 0 {
		t.Fatalf("install gateway = %d, %q", code, stderr)
	}

	gateway := f.read(claudeSettingsFile)
	if strings.Contains(gateway, "permissions") {
		t.Errorf("the Gateway install changed permissions:\n%s", gateway)
	}

	// Both installs share the file; each removes its own.
	f.mustRun("", "install", "brain", "--harness", "claude-code", "--yes")
	f.mustRun("", "uninstall", "gateway", "--yes")

	if got := f.allowed(claudeSettingsFile); !slices.Equal(got, brainReadRules) {
		t.Errorf("after the Gateway went = %q", got)
	}

	f.mustRun("", "uninstall", "brain", "--yes")

	if f.exists(claudeSettingsFile) && strings.Contains(f.read(claudeSettingsFile), "mcp__") {
		t.Errorf("left:\n%s", f.read(claudeSettingsFile))
	}
}

// TestBrainAccessShowsRulesBeforeAsking: also with --json, whose document alone
// is on stdout.
func TestBrainAccessShowsRulesBeforeAsking(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.terminal = true

	stdout, stderr, code := f.run("y\n", "install", "brain", "--harness", "claude-code", "--json")
	question := strings.Index(stderr, "Change these permissions?")

	if code != 0 || question < 0 || !sonic.ConfigStd.Valid([]byte(stdout)) {
		t.Fatalf("install --json = %d, %q, %q", code, stdout, stderr)
	}

	for _, rule := range brainReadRules {
		if at := strings.Index(stderr, rule); at < 0 || at > question {
			t.Errorf("asked before showing %s: %q", rule, stderr)
		}
	}
}

// TestBrainAccessLetsGo: once the person's own rules replace hep's, a re-install
// forgets hep's, so nothing is reported and uninstall leaves theirs.
func TestBrainAccessLetsGo(t *testing.T) {
	t.Parallel()

	own := `{"permissions": {"allow": ["` + brainReadRules[0] + `"]}}`

	for name, settings := range map[string]string{
		"denied":          `{"permissions": {"deny": ["mcp__*", "Bash(hep *)"]}}`,
		"allowed broadly": `{"permissions": {"allow": ["mcp__plugin_hep-qa_hepm__*", "Bash(hep:*)"]}}`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newFixture(t)
			f.mustRun("", "install", "brain", "--harness", "claude-code", "--yes")
			f.write(claudeSettingsFile, settings)
			f.mustRun("", "install", "brain", "--harness", "claude-code", "--yes")

			if f.read(claudeSettingsFile) != settings {
				t.Errorf("settings:\n%s", f.read(claudeSettingsFile))
			}

			if status := f.mustRun("", "status"); strings.Contains(status, "modified") {
				t.Errorf("status:\n%s", status)
			}

			if row := f.brainAccessRow(); row.State == "failed" || row.State == "unavailable" {
				t.Errorf("doctor = %+v", row)
			}

			f.write(claudeSettingsFile, own)
			f.mustRun("", "uninstall", "brain", "--yes")

			if f.read(claudeSettingsFile) != own {
				t.Errorf("uninstall took the person's rule:\n%s", f.read(claudeSettingsFile))
			}
		})
	}

	// One rule moved to deny: hep keeps the others.
	f := newFixture(t)
	f.mustRun("", "install", "brain", "--harness", "claude-code", "--yes")
	f.write(claudeSettingsFile, `{"permissions": {"deny": ["`+brainReadRules[0]+`"], "allow": ["`+
		strings.Join(brainReadRules[1:], `", "`)+`"]}}`)
	f.mustRun("", "install", "brain", "--harness", "claude-code", "--yes")

	if status := f.mustRun("", "status"); strings.Contains(status, "modified") {
		t.Errorf("status:\n%s", status)
	}

	f.mustRun("", "uninstall", "brain", "--yes")

	if body := f.read(claudeSettingsFile); strings.Contains(body, brainReadRules[1]) ||
		!strings.Contains(body, brainReadRules[0]) {
		t.Errorf("after uninstall:\n%s", body)
	}
}

// TestBrainAccessMovesConfiguration: installing for another CLAUDE_CONFIG_DIR
// says, before it asks, which file loses hep's rules.
func TestBrainAccessMovesConfiguration(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.mustRun("", "install", "brain", "--harness", "claude-code", "--yes")

	f.env = map[string]string{"CLAUDE_CONFIG_DIR": f.path("work")}
	f.terminal = true

	const leaves = "removes its own from ~/" + claudeSettingsFile

	_, stderr, code := f.run("n\n", "install", "brain", "--harness", "claude-code")
	if at := strings.Index(stderr, leaves); code != 0 || at < 0 || at > strings.Index(stderr, "Change these") {
		t.Errorf("declined = %d, %q", code, stderr)
	}

	if len(f.allowed(claudeSettingsFile)) != 5 {
		t.Error("declining changed the first configuration")
	}

	stdout := f.mustRun("", "install", "brain", "--harness", "claude-code", "--yes", "--json")
	if !strings.Contains(stdout, `"removed_from"`) || !strings.Contains(stdout, f.path(claudeSettingsFile)) {
		t.Errorf("--json does not name the file: %s", stdout)
	}

	if f.exists(claudeSettingsFile) || len(f.allowed("work/settings.json")) != 5 {
		t.Error("the rules did not move")
	}
}

// TestBrainAccessHintNamesEnvironment: following status's hint sets up the
// environment status was about.
func TestBrainAccessHintNamesEnvironment(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	if status := f.mustRun("", "status"); !strings.Contains(status,
		"`hep install brain --harness claude-code --env qa`") {
		t.Errorf("status:\n%s", status)
	}
}

// TestBrainAccessCommandRule: which of the person's Bash rules stand in for the
// command's, as Claude Code 2.1.353 reads them: any that covers it whatever its
// arguments, and no narrower one.
func TestBrainAccessCommandRule(t *testing.T) {
	t.Parallel()

	const (
		add     = brainCommandRule + ": add"
		allowed = brainCommandRule + ": already allowed by your rule "
		denied  = brainCommandRule + ": not added; your deny rule "
		asks    = brainCommandRule + ": not added; your ask rule "
	)

	for _, tt := range []struct{ list, rule, says string }{
		{"allow", brainCommandRule, allowed},
		{"allow", "Bash", allowed},
		{"allow", "Bash(*)", allowed},
		{"allow", "Bash(hep:*)", allowed},
		{"allow", "Bash(hep brain recall *)", allowed},
		{"allow", "Bash(hep brain recall --env qa:*)", allowed},
		{"allow", "Bash(hep brain recall --env prod *)", add},
		{"allow", "Bash(hep brain recall --env qa)", add},
		{"allow", "Bash(hep brain recall --env qa --json *)", add},
		{"allow", "Bash(hep * --env qa *)", add},
		{"allow", "Bash(hep.brain *)", add},
		{"allow", "Bash(hep * recall:*)", add},
		{"allow", "Bash(hep *:*)", add},
		{"allow", "Bash(hep brain recall *:*)", add},
		{"allow", "Bash(hep brain rec:*)", add},
		{"allow", "B*", add},
		{"deny", "Bash", denied},
		{"deny", "Bash(hep brain *)", denied},
		{"deny", "*", denied},
		{"deny", "Bash(hep brain capture *)", add},
		{"deny", "Bash(hep brain recall --env qa --json *)", add},
		{"ask", "Bash(hep *)", asks},
		{"ask", "B*", asks},
		{"ask", "Bash(git *)", add},
		{"ask", "Bash(hep brain recall:*)", asks},
		{"deny", "Bash(hep * recall:*)", add},
	} {
		t.Run(tt.list+" "+tt.rule, func(t *testing.T) {
			t.Parallel()

			f := newFixture(t)
			f.write(claudeSettingsFile, `{"permissions": {"`+tt.list+`": ["`+tt.rule+`"]}}`)

			_, stderr, code := f.run("", "install", "brain", "--harness", "claude-code", "--dry-run")
			if code != 0 || !strings.Contains(stderr, tt.says) {
				t.Errorf("--dry-run = %d, %q; want %q", code, stderr, tt.says)
			}
		})
	}
}

// TestBrainAccessGainsCommandByName: an install from a hep without the command's
// rule gets it only from another `hep install brain` the person agrees to.
func TestBrainAccessGainsCommandByName(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.mustRun("", "install", "brain", "--harness", "claude-code", "--yes")

	older := strings.Replace(f.read(claudeSettingsFile), ",\n      \""+brainCommandRule+`"`, "", 1)
	f.write(claudeSettingsFile, older)
	f.editManifest(func(manifest *gateway.Manifest) {
		record := manifest.Installs["brain/qa/claude-code"].Files[f.path(claudeSettingsFile)]
		record.Written = sha(older)
		record.Values = slices.DeleteFunc(record.Values, func(v gateway.ValueRecord) bool {
			return slices.Contains(v.Path, brainCommandRule)
		})
	})

	if got := f.allowed(claudeSettingsFile); !slices.Equal(got, brainReadRules[:4]) {
		t.Fatalf("the older install allows %q", got)
	}

	if status := f.mustRun("", "status"); strings.Contains(status, "modified") {
		t.Errorf("status:\n%s", status)
	}

	if row := f.brainAccessRow(); row.State != "skipped" || row.Reason != "approval_required" {
		t.Errorf("doctor = %+v", row)
	}

	if _, stderr, code := f.run(testKey, "install", "gateway", "--auth", "key", "--key-stdin", "--yes",
		"--harness", "claude-code"); code != 0 {
		t.Fatalf("install gateway = %d, %q", code, stderr)
	}

	if _, stderr, code := f.run("", "install", "brain", "--harness", "claude-code"); code != int(exit.Usage) ||
		!strings.Contains(stderr, brainCommandRule+": add") {
		t.Errorf("without --yes = %d, %q", code, stderr)
	}

	if got := f.allowed(claudeSettingsFile); !slices.Equal(got, brainReadRules[:4]) {
		t.Errorf("allowed without being asked for: %q", got)
	}

	f.mustRun("", "install", "brain", "--harness", "claude-code", "--yes")

	if got := f.allowed(claudeSettingsFile); !slices.Equal(got, brainReadRules) {
		t.Errorf("allowed = %q", got)
	}

	f.mustRun("", "uninstall", "gateway", "--yes")
	f.mustRun("", "uninstall", "brain", "--yes")

	if f.exists(claudeSettingsFile) {
		t.Errorf("left:\n%s", f.read(claudeSettingsFile))
	}
}

// TestBrainRecallStaysARead: `hep install brain` lets agents run recall with any
// flag without asking, a hidden one included. Before you add a flag here, make
// sure it cannot write a file, run a program, choose another server or change
// Brain.
func TestBrainRecallStaysARead(t *testing.T) {
	t.Parallel()

	recall, _, err := cli.New(&cli.Env{}).Find([]string{"brain", "recall"})
	if err != nil {
		t.Fatal(err)
	}

	var flags []string

	add := func(flag *pflag.Flag) { flags = append(flags, flag.Name) }
	recall.LocalFlags().VisitAll(add)
	recall.InheritedFlags().VisitAll(add)
	slices.Sort(flags)

	want := []string{"as-of", "budget", "env", "json", "kind", "language", "path", "project", "qa", "workspace"}
	if !slices.Equal(flags, want) {
		t.Errorf("recall takes %q, want %q", flags, want)
	}
}
