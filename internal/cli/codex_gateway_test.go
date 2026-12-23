package cli_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/bytedance/sonic"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

const (
	codexConfig  = ".codex/config.toml"
	codexProfile = ".codex/hep-qa-infra.config.toml"
	codexDevice  = "device_authorization_url"
)

var installCodex = []string{"install", "gateway", "--yes", "--harness", "codex"}

func newCodexFixture(t *testing.T) *fixture {
	t.Helper()

	f := newFixture(t)
	f.codexVersion = "codex-cli 0.179.0"

	return f
}

// codexProblems are status's problems with the one Codex install.
func (f *fixture) codexProblems() []string {
	f.t.Helper()

	var status struct {
		Gateway struct {
			Installs []struct {
				Problems []string `json:"problems"`
			} `json:"installs"`
		} `json:"gateway"`
	}

	if err := sonic.Unmarshal([]byte(f.mustRun("", "status", "--json")), &status); err != nil {
		f.t.Fatal(err)
	}

	if len(status.Gateway.Installs) != 1 {
		f.t.Fatalf("installs = %+v", status.Gateway.Installs)
	}

	return status.Gateway.Installs[0].Problems
}

func (f *fixture) codexSelection() doctorRow {
	f.t.Helper()

	out := f.mustRun("", "doctor", "--harness", "codex", "--env", "qa", "--json")

	return doctorRows(f.t, out, "codex", "qa", "")["gateway.selection"]
}

// TestCodexDeviceSignIn: Codex gets the device endpoint only while the issuer
// lets its client use it, since Codex exits at startup over SSH when refused;
// an issuer that does not answer changes nothing, and asking starts no
// sign-in.
func TestCodexDeviceSignIn(t *testing.T) {
	t.Parallel()

	const code = "a link and a code"

	f := newCodexFixture(t)
	answer := func(how string) { f.issuer.codexDevice.Store(&how) }
	check := func(when string, want bool) {
		t.Helper()

		out := f.mustRun("", installCodex...)
		if !strings.Contains(out, "opens a browser tab") {
			t.Fatalf("%s: the install does not say a browser tab opens:\n%s", when, out)
		}

		status := f.mustRun("", "status")
		config := f.read(codexConfig)

		if strings.Contains(config, codexDevice+` = "`+f.gateway.URL+`/oauth/device_authorization"`) != want ||
			strings.Contains(out, code) != want || strings.Contains(status, code) != want {
			t.Fatalf("%s: device sign-in is not %t:\n%s\n%s\n%s", when, want, config, out, status)
		}
	}

	answer("down")
	check("no answer", false)
	answer("refused")
	check("without the grant", false)
	answer("")
	check("with the grant", true)
	answer("down")
	check("no answer once set up", true)
	answer("refused")
	check("grant withdrawn", false)
	answer("")

	f.codexVersion = "codex-cli 0.168.0"

	check("a Codex that refuses the setting", false)

	if started := f.issuer.codexDeviceStarts.Load(); started != 0 {
		t.Fatalf("asking about the grant started %d sign-ins", started)
	}
}

// TestCodexProfileStartsOnListedModel: Codex keeps the model of its last
// OpenAI session in config.toml, which hep's profile would inherit and hepos
// refuse. Signed in, hep starts the profile on a listed one; a model the
// person picks there, and theirs in config.toml, stay.
func TestCodexProfileStartsOnListedModel(t *testing.T) {
	t.Parallel()

	const personal = "model = \"gpt-5.6-codex\"\n"

	f := newCodexFixture(t)
	f.write(codexConfig, personal)
	f.login()

	profile := func(want string) {
		t.Helper()

		if got := f.read(codexProfile); !strings.Contains(got, "\nmodel = \""+want+"\"\n") {
			t.Fatalf("the profile does not start on %s:\n%s", want, got)
		}

		if got := f.read(codexConfig); !strings.HasPrefix(got, personal) {
			t.Fatalf("hep changed the person's model:\n%s", got)
		}
	}

	f.mustRun("", installCodex...)
	profile("claude-opus-5.5")

	if problems := f.codexProblems(); len(problems) != 0 {
		t.Fatalf("a listed model is a problem: %q", problems)
	}

	f.codexModels = `{"models":[{"slug":"gpt-5.5"}]}`

	if problems := f.codexProblems(); len(problems) != 1 ||
		!strings.Contains(
			problems[0],
			"claude-opus-5.5, set in "+f.path(codexProfile)+", which your workspace does not",
		) {
		t.Fatalf("status does not say the model is gone: %q", problems)
	}

	f.mustRun("", installCodex...)
	profile("gpt-5.5")

	// Without hep's sign-in the model stays rather than going back to the
	// one in config.toml.
	f.mustRun("", "logout")
	f.mustRun("", installCodex...)
	profile("gpt-5.5")

	// /model in Codex.
	f.login()
	f.write(codexProfile, strings.Replace(f.read(codexProfile), "gpt-5.5", "local/qwen", 1))
	f.codexModels = ""
	f.mustRun("", installCodex...)
	profile("local/qwen")

	if drift := f.mustRun("", "status"); strings.Contains(drift, "modified") {
		t.Fatalf("picking a model is reported as damage:\n%s", drift)
	}

	f.mustRun("", "uninstall", "gateway", "--yes")

	if got := f.read(codexProfile); got != "model = \"local/qwen\"\n" {
		t.Fatalf("uninstall left the profile as %q", got)
	}

	if got := f.read(codexConfig); got != personal {
		t.Fatalf("uninstall left config.toml as %q", got)
	}
}

// TestCodexModelHepCannotFix: where hep does not choose the model, it says
// which one Codex starts on, at install, in status and in doctor.
func TestCodexModelHepCannotFix(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name, says string
		login      bool
		args       []string
	}{
		{name: "signed out", says: "could not check that your workspace lists it"},
		{
			name: "the person's own default", says: "which your workspace does not list", login: true,
			args: []string{"--make-default"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			f := newCodexFixture(t)
			f.write(codexConfig, "model = \"gpt-5.6-codex\"\n")

			if tc.login {
				f.login()
			}

			_, stderr, code := f.run("", append(slices.Clone(installCodex), tc.args...)...)
			start := "Codex starts on gpt-5.6-codex, set in " + f.path(codexConfig)

			if code != 0 || strings.Count(stderr, start) != 1 || !strings.Contains(stderr, tc.says) {
				t.Fatalf("install = %d, %q", code, stderr)
			}

			if !strings.Contains(f.read(codexConfig), "model = \"gpt-5.6-codex\"\n") {
				t.Fatal("hep changed the person's model")
			}

			problems := f.codexProblems()
			if len(problems) != 1 || !strings.Contains(problems[0], start) || !strings.Contains(problems[0], tc.says) {
				t.Fatalf("status = %q", problems)
			}

			if row := f.codexSelection(); row.Reason != "model_not_checked" || row.State != "unknown" {
				t.Fatalf("doctor = %+v", row)
			}
		})
	}
}

// saveCodexDefault does what Codex's "Use a custom provider or gateway" and
// provider settings do: they write model_provider alone.
func (f *fixture) saveCodexDefault(path, provider string) {
	f.write(path, "model_provider = \""+provider+"\"\n"+f.read(path))
}

// TestCodexOwnDefaultIsRepaired: Codex saved hepos as its default without
// turning off its web search. status and doctor say so, install asks and
// fixes it, and the person's own web search comes back once hepos is not the
// default or is uninstalled.
func TestCodexOwnDefaultIsRepaired(t *testing.T) {
	t.Parallel()

	const (
		live = "web_search = \"live\"\n"
		off  = "web_search = \"disabled\"\n"
	)

	f := newCodexFixture(t)
	f.write(codexConfig, live)
	f.mustRun("", installCodex...)

	if row := f.codexSelection(); row.Reason != "requires_running_harness" {
		t.Fatalf("doctor on a plain install = %+v", row)
	}

	f.saveCodexDefault(codexConfig, "hep-qa-infra")

	if problems := f.codexProblems(); len(problems) != 1 || !strings.Contains(problems[0], f.path(codexConfig)) ||
		!strings.Contains(problems[0], "`hep install gateway --harness codex --env qa`") {
		t.Fatalf("status = %q", problems)
	}

	if row := f.codexSelection(); row.State != "failed" || row.Reason != "default_without_settings" {
		t.Fatalf("doctor = %+v", row)
	}

	f.terminal = true

	broken := f.read(codexConfig)

	_, stderr, _ := f.run("n\n", "install", "gateway", "--harness", "codex")
	if !strings.Contains(stderr, "Codex itself made hepos Gateway (QA) its provider in "+f.path(codexConfig)) ||
		!strings.Contains(stderr, "Write these changes?") || f.read(codexConfig) != broken {
		t.Fatalf("a declined repair said %q and left:\n%s", stderr, f.read(codexConfig))
	}

	f.terminal = false
	f.mustRun("", installCodex...)

	if got := f.read(codexConfig); !strings.Contains(got, off) || strings.Contains(got, live) {
		t.Fatalf("the repair left:\n%s", got)
	}

	if problems := f.codexProblems(); len(problems) != 0 {
		t.Fatalf("status after the repair = %q", problems)
	}

	out, stderr, _ := f.run("", installCodex...)
	if !strings.Contains(out, "up to date") || strings.Contains(stderr, "Codex itself") {
		t.Fatalf("a second run = %q, %q", out, stderr)
	}

	// Codex goes back to OpenAI: its web search is the person's again.
	f.write(codexConfig, strings.Replace(f.read(codexConfig), "hep-qa-infra", "openai", 1))
	f.mustRun("", installCodex...)

	if got := f.read(codexConfig); !strings.Contains(got, live) || strings.Contains(got, off) {
		t.Fatalf("hepos is not the default, yet hep left:\n%s", got)
	}

	f.write(codexConfig, strings.Replace(f.read(codexConfig), "\"openai\"", "\"hep-qa-infra\"", 1))
	f.mustRun("", installCodex...)
	f.mustRun("", "uninstall", "gateway", "--yes")

	if got := f.read(codexConfig); got != live {
		t.Fatalf("uninstall left %q", got)
	}
}

// TestCodexOwnDefaultInKeyMode: the repair also points Codex at the models
// hep listed, and leaves the person's model.
func TestCodexOwnDefaultInKeyMode(t *testing.T) {
	t.Parallel()

	install := []string{"install", "gateway", "--yes", "--auth", "key", "--harness", "codex"}

	f := newCodexFixture(t)
	f.write(codexConfig, "model = \"gpt-5.5\"\n")
	f.mustRun(testKey, append(slices.Clone(install), "--key-stdin")...)
	f.saveCodexDefault(codexConfig, "hep-qa-infra")
	f.mustRun("", install...)

	got := f.read(codexConfig)
	for _, want := range []string{
		"web_search = \"disabled\"\n", "model = \"gpt-5.5\"\n",
		"model_catalog_json = \"" + f.path(".codex/hep-qa-infra.models.json") + "\"\n",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("the repair lacks %q:\n%s", want, got)
		}
	}
}

// TestCodexLeavingMakeDefault: the default hep itself wrote is not Codex's
// own, so an install without --make-default takes all of it back.
func TestCodexLeavingMakeDefault(t *testing.T) {
	t.Parallel()

	f := newCodexFixture(t)
	f.mustRun("", append(slices.Clone(installCodex), "--make-default")...)
	f.mustRun("", installCodex...)

	if got := f.read(codexConfig); strings.Contains(got, "model_provider =") || strings.Contains(got, "web_search") {
		t.Fatalf("hep left its default:\n%s", got)
	}
}

// TestCodexStartsAfterUninstall: Codex refuses to start while model_provider
// names a provider it does not have, so uninstall deselects hepos in every
// configuration file, also where Codex or the person selected it, and leaves
// everything else.
func TestCodexStartsAfterUninstall(t *testing.T) {
	t.Parallel()

	const (
		work  = ".codex/work.config.toml"
		other = ".codex/other.config.toml"
	)

	for _, tc := range []struct {
		name string
		args []string
		// before is config.toml before hep's first install.
		before string
	}{
		{name: "saved by Codex", before: "sandbox_mode = \"read-only\"\n"},
		{name: "left by an earlier uninstall", before: "model_provider = \"hep-qa-infra\"\nsandbox_mode = \"read-only\"\n"},
		{
			name: "made default by hep over it", args: []string{"--make-default"},
			before: "model_provider = \"hep-qa-infra\"\nsandbox_mode = \"read-only\"\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			f := newCodexFixture(t)
			f.write(codexConfig, tc.before)
			f.mustRun("", append(slices.Clone(installCodex), tc.args...)...)

			if !strings.Contains(f.read(codexConfig), "model_provider = \"hep-qa-infra\"") {
				f.saveCodexDefault(codexConfig, "hep-qa-infra")
			}

			f.write(work, "model_provider = \"hep-qa-infra\"\nmodel = \"gpt-5.5\"\n")
			f.write(other, "model_provider = \"openai\"\n")
			f.write(".codex/broken.config.toml", "not toml\n")

			diff := f.mustRun("", "uninstall", "gateway", "--dry-run")
			if strings.Count(diff, "-model_provider = \"hep-qa-infra\"") < 2 {
				t.Fatalf("the dry run does not show every deselection:\n%s", diff)
			}

			_, stderr, code := f.run("", "uninstall", "gateway", "--yes")
			if code != int(exit.OK) || !strings.Contains(stderr, "kept the backup") {
				t.Fatalf("uninstall = %d, %q", code, stderr)
			}

			for path, want := range map[string]string{
				codexConfig: "sandbox_mode = \"read-only\"\n",
				work:        "model = \"gpt-5.5\"\n",
				other:       "model_provider = \"openai\"\n",
			} {
				if got := f.read(path); got != want {
					t.Fatalf("uninstall left %s as %q", path, got)
				}
			}

			if f.exists(codexProfile) {
				t.Fatal("uninstall left hep's profile")
			}

			if again := f.mustRun("", "uninstall", "gateway", "--yes"); !strings.Contains(again, "Nothing installed") {
				t.Fatalf("a second uninstall = %q", again)
			}
		})
	}
}
