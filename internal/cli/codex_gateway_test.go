package cli_test

import (
	"context"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bytedance/sonic"

	"github.com/hepdevorg/hep-cli/internal/config"
	"github.com/hepdevorg/hep-cli/internal/exit"
)

const (
	codexConfig  = ".codex/config.toml"
	codexProfile = ".codex/hep-qa-infra.config.toml"
	codexDevice  = "device_authorization_url"
)

var installCodex = []string{"install", "--yes", "--harness", "codex"}

func newCodexFixture(t *testing.T) *fixture {
	t.Helper()

	f := newFixture(t)
	f.codexVersion = "codex-cli 0.179.0"

	return f
}

// codexProblems and codexNotes are what status says of the one Codex install.
func (f *fixture) codexProblems() []string {
	f.t.Helper()

	problems, _ := f.codexStatus()

	return problems
}

func (f *fixture) codexNotes() []string {
	f.t.Helper()

	_, notes := f.codexStatus()

	return notes
}

func (f *fixture) codexStatus() (problems, notes []string) {
	f.t.Helper()

	var status struct {
		Gateway struct {
			Installs []struct {
				Problems []string `json:"problems"`
				Notes    []string `json:"notes"`
			} `json:"installs"`
		} `json:"gateway"`
	}

	if err := sonic.Unmarshal([]byte(f.mustRun("", "status", "--json")), &status); err != nil {
		f.t.Fatal(err)
	}

	if len(status.Gateway.Installs) != 1 {
		f.t.Fatalf("installs = %+v", status.Gateway.Installs)
	}

	return status.Gateway.Installs[0].Problems, status.Gateway.Installs[0].Notes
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

		out := f.mustRun("", append(slices.Clone(installCodex), "--json")...)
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

	const (
		personal  = "model = \"gpt-5.6-codex\"\n"
		workspace = "hep's workspace Acme QA (" + issuerWorkspace + ")"
	)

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

	// Codex may be in another workspace than hep: whose list it was is said,
	// and nothing is called a problem.
	said := func(where string, texts []string, want string) {
		t.Helper()

		want = "Codex starts on claude-opus-5.5, set in " + f.path(codexProfile) + ", which " + workspace + want +
			". Codex picks its own workspace"
		if len(texts) != 1 || !strings.Contains(texts[0], want) || strings.Contains(texts[0], "warning") {
			t.Fatalf("%s says %q, not %q", where, texts, want)
		}
	}

	_, stderr, _ := f.run("", installCodex...)

	profile("claude-opus-5.5")
	said("install", []string{stderr}, " lists")
	said("status", f.codexNotes(), " lists")

	f.codexModels = `{"models":[{"slug":"gpt-5.5"}]}`

	said("status", f.codexNotes(), " does not list")

	if problems := f.codexProblems(); len(problems) != 0 {
		t.Fatalf("a model is called a problem: %q", problems)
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

	if status := f.mustRun("", "status"); strings.Contains(status, "modified") ||
		strings.Contains(status, "Codex starts on") {
		t.Fatalf("status comments on a model picked from Codex's own list:\n%s", status)
	}

	f.mustRun("", "uninstall", "--yes")

	if got := f.read(codexProfile); got != "model = \"local/qwen\"\n" {
		t.Fatalf("uninstall left the profile as %q", got)
	}

	if got := f.read(codexConfig); got != personal {
		t.Fatalf("uninstall left config.toml as %q", got)
	}
}

// TestCodexChoosesWithoutAnUnlistedModel: without a model in config.toml, or
// with one hepos has, hep's profile names none, so Codex starts on what its
// own workspace lists. A model hep wrote before goes.
func TestCodexChoosesWithoutAnUnlistedModel(t *testing.T) {
	t.Parallel()

	const unlisted = "model = \"gpt-5.6-codex\"\n"

	for name, personal := range map[string]string{"none": "", "listed": "model = \"gpt-5.5\"\n"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newCodexFixture(t)
			f.write(codexConfig, personal)
			f.login()

			without := func() {
				t.Helper()
				f.mustRun("", installCodex...)

				if got := f.read(codexProfile); strings.Contains(got, "model =") {
					t.Fatalf("hep chose a model for Codex:\n%s", got)
				}
			}

			without()

			installed := f.read(codexConfig)
			f.write(codexConfig, unlisted+strings.TrimPrefix(installed, personal))
			f.mustRun("", installCodex...)

			if got := f.read(codexProfile); !strings.Contains(got, "model = \"claude-opus-5.5\"") {
				t.Fatalf("the profile inherits a model hepos lacks:\n%s", got)
			}

			f.write(codexConfig, installed)
			without()
		})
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
		{name: "signed out", says: "hep has not compared it with your workspace's models"},
		{
			name: "the person's own default", login: true, args: []string{"--make-default"},
			says: "which hep's workspace Acme QA (" + issuerWorkspace + ") does not list. Codex picks its own workspace",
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

			if code != 0 || strings.Count(stderr, start) != 1 || !strings.Contains(stderr, tc.says) ||
				strings.Contains(stderr, "warning: "+start) {
				t.Fatalf("install = %d, %q", code, stderr)
			}

			if !strings.Contains(f.read(codexConfig), "model = \"gpt-5.6-codex\"\n") {
				t.Fatal("hep changed the person's model")
			}

			problems, notes := f.codexStatus()
			if len(problems) != 0 || len(notes) != 1 || !strings.Contains(notes[0], start) ||
				!strings.Contains(notes[0], tc.says) {
				t.Fatalf("status = %q, %q", problems, notes)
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
		!strings.Contains(problems[0], "`hep install --harness codex --env qa`") {
		t.Fatalf("status = %q", problems)
	}

	if row := f.codexSelection(); row.State != "failed" || row.Reason != "default_without_settings" {
		t.Fatalf("doctor = %+v", row)
	}

	f.terminal = true

	broken := f.read(codexConfig)

	_, stderr, _ := f.run("n\n", "install", "--harness", "codex")
	if !strings.Contains(stderr, "Codex itself made hepos Gateway (QA) its provider in "+f.path(codexConfig)) ||
		!strings.Contains(stderr, "Continue?") || f.read(codexConfig) != broken {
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

	// Codex goes back to OpenAI: its web search is the person's again once
	// they run what status offers.
	f.write(codexConfig, strings.Replace(f.read(codexConfig), "hep-qa-infra", "openai", 1))

	if problems := f.codexProblems(); len(problems) != 1 || !strings.Contains(problems[0], "is still off") ||
		!strings.Contains(problems[0], "`hep install --harness codex --env qa` to restore yours") {
		t.Fatalf("status with web search left off = %q", problems)
	}

	f.mustRun("", installCodex...)

	if problems := f.codexProblems(); len(problems) != 0 {
		t.Fatalf("status with web search back = %q", problems)
	}

	if got := f.read(codexConfig); !strings.Contains(got, live) || strings.Contains(got, off) {
		t.Fatalf("hepos is not the default, yet hep left:\n%s", got)
	}

	f.write(codexConfig, strings.Replace(f.read(codexConfig), "\"openai\"", "\"hep-qa-infra\"", 1))
	f.mustRun("", installCodex...)
	f.mustRun("", "uninstall", "--yes")

	if got := f.read(codexConfig); got != live {
		t.Fatalf("uninstall left %q", got)
	}
}

// TestCodexOwnDefaultInKeyMode: the repair also points Codex at the models
// hep listed, and leaves the person's model.
func TestCodexOwnDefaultInKeyMode(t *testing.T) {
	t.Parallel()

	install := []string{"install", "--yes", "--auth", "key", "--harness", "codex"}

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
// own, so --make-default=false takes all of it back.
func TestCodexLeavingMakeDefault(t *testing.T) {
	t.Parallel()

	f := newCodexFixture(t)
	f.mustRun("", append(slices.Clone(installCodex), "--make-default")...)
	f.mustRun("", append(slices.Clone(installCodex), "--make-default=false")...)

	if got := f.read(codexConfig); strings.Contains(got, "model_provider =") || strings.Contains(got, "web_search") {
		t.Fatalf("hep left its default:\n%s", got)
	}
}

// TestCodexConfigWithTwoNames: a profile that is another name of config.toml,
// also hep's own, is planned once. Two plans for the file would undo each
// other and leave Codex a provider it does not have.
func TestCodexConfigWithTwoNames(t *testing.T) {
	t.Parallel()

	const original = "sandbox_mode = \"read-only\"\n"

	for _, alias := range []string{".codex/work.config.toml", ".codex/a.config.toml", codexProfile} {
		t.Run(alias, func(t *testing.T) {
			t.Parallel()

			f := newCodexFixture(t)
			f.write(codexConfig, "model_provider = \"hep-qa-infra\"\n"+original)

			if err := os.Symlink("config.toml", f.path(alias)); err != nil {
				t.Fatal(err)
			}

			for range 3 {
				f.mustRun("", installCodex...)

				got := f.read(codexConfig)
				if strings.Count(got, "[model_providers.hep-qa-infra]") != 1 ||
					strings.Count(got, "web_search = \"disabled\"") != 1 {
					t.Fatalf("install left:\n%s", got)
				}
			}

			f.mustRun("", "uninstall", "--yes")

			if got := f.read(codexConfig); got != original {
				t.Fatalf("uninstall left %q", got)
			}

			if info, err := os.Lstat(f.path(alias)); err != nil || info.Mode()&os.ModeSymlink == 0 {
				t.Fatalf("the link is gone: %v", err)
			}
		})
	}
}

// TestCodexLeavesItsOldHome: an install with another CODEX_HOME takes the
// provider out of the old one, so the selection there goes too.
func TestCodexLeavesItsOldHome(t *testing.T) {
	t.Parallel()

	const work = ".codex/work.config.toml"

	f := newCodexFixture(t)
	f.write(codexConfig, "sandbox_mode = \"read-only\"\n")
	// The plugin of the old home is Codex's: only the models move.
	install := append(slices.Clone(installCodex), "--no-plugin")
	f.mustRun("", install...)
	f.saveCodexDefault(codexConfig, "hep-qa-infra")
	f.write(work, "model_provider = \"hep-qa-infra\"\nmodel = \"gpt-5.5\"\n")

	const elsewhere = "elsewhere/config.toml"

	f.write(elsewhere, "model_provider = \"hep-qa-infra\"\n")
	f.env = config.Source{"CODEX_HOME": f.path("elsewhere")}
	f.mustRun("", install...)

	if got := f.read(codexConfig); got != "sandbox_mode = \"read-only\"\n" {
		t.Fatalf("the old config.toml is %q", got)
	}

	if got := f.read(work); got != "model = \"gpt-5.5\"\n" {
		t.Fatalf("the old profile is %q", got)
	}

	if got := f.read(elsewhere); !strings.Contains(got, "model_provider = \"hep-qa-infra\"") ||
		!strings.Contains(got, "[model_providers.hep-qa-infra]") {
		t.Fatalf("the new config.toml lost its selection:\n%s", got)
	}
}

// TestCodexDefaultMovesBetweenEnvironments: QA turned web search off in
// config.toml, then the person made production Codex's default. Both need the
// same setting there, so installing production does not wait for QA to go.
func TestCodexDefaultMovesBetweenEnvironments(t *testing.T) {
	t.Parallel()

	prod := append(slices.Clone(installCodex), "--env", "prod")

	f := newCodexFixture(t)
	f.write(codexConfig, "web_search = \"live\"\n")
	f.mustRun("", installCodex...)
	f.saveCodexDefault(codexConfig, "hep-qa-infra")
	f.mustRun("", installCodex...)
	f.write(codexConfig, strings.Replace(f.read(codexConfig), "\"hep-qa-infra\"", "\"hep\"", 1))

	f.mustRun("", prod...)

	if problems := f.codexProblems(); len(problems) != 0 {
		t.Fatalf("QA's status asks to bring back a web search production needs off: %q", problems)
	}

	f.mustRun("", "uninstall", "--yes", "--env", "qa")
	f.mustRun("", prod...)

	if got := f.read(codexConfig); !strings.Contains(got, "web_search = \"disabled\"") {
		t.Fatalf("production's default has web search on:\n%s", got)
	}

	f.mustRun("", "uninstall", "--yes", "--env", "prod")

	if got := f.read(codexConfig); got != "web_search = \"live\"\n" {
		t.Fatalf("uninstalling both left %q", got)
	}
}

// TestCodexChecksShareOneBudget: the two questions about Codex go out at
// once, and one budget ends both when nothing answers; the install goes on.
func TestCodexChecksShareOneBudget(t *testing.T) {
	t.Parallel()

	t.Run("at once", func(t *testing.T) {
		t.Parallel()

		f := newCodexFixture(t)
		f.login()

		// Each request is answered only once the other has arrived.
		arrived := map[string]chan struct{}{
			"/v1/codex/models": make(chan struct{}), "/oauth/device_authorization": make(chan struct{}),
		}
		f.onCodexCheck = func(r *http.Request) {
			for path, here := range arrived {
				if path == r.URL.Path {
					close(here)
				}
			}

			for path, other := range arrived {
				if path == r.URL.Path {
					continue
				}

				select {
				case <-other:
				case <-r.Context().Done():
				}
			}
		}

		_, stderr, code := f.run("", installCodex...)
		if code != 0 || strings.Contains(stderr, "could not read") ||
			!strings.Contains(f.read(codexConfig), codexDevice) {
			t.Fatalf("install = %d, %q", code, stderr)
		}
	})

	t.Run("no answer", func(t *testing.T) {
		t.Parallel()

		f := newCodexFixture(t)
		f.login()

		f.codexChecks = 100 * time.Millisecond
		f.onCodexCheck = func(r *http.Request) { <-r.Context().Done() }

		// Far below the 20 and 30 seconds each request had on its own.
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()

		f.ctx = ctx

		_, stderr, code := f.run("", installCodex...)
		if code != 0 || !strings.Contains(stderr, "could not read the models Codex can use") ||
			strings.Contains(f.read(codexConfig), codexDevice) {
			t.Fatalf("install = %d, %q", code, stderr)
		}
	})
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

			diff := f.mustRun("", "uninstall", "--yes", "--dry-run")
			if strings.Count(diff, "-model_provider = \"hep-qa-infra\"") < 2 {
				t.Fatalf("the dry run does not show every deselection:\n%s", diff)
			}

			_, stderr, code := f.run("", "uninstall", "--yes")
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

			if again := f.mustRun("", "uninstall", "--yes"); !strings.Contains(again, "Nothing installed") {
				t.Fatalf("a second uninstall = %q", again)
			}
		})
	}
}

// TestCodexMadeDefaultLosesWebSearchOff: QA turned web search off in
// config.toml, so production's --make-default left the setting to it. Once
// QA takes it back, production's status and doctor say that its default has
// web search on, and the command they lead to keeps the default.
func TestCodexMadeDefaultLosesWebSearchOff(t *testing.T) {
	t.Parallel()

	const live = "web_search = \"live\"\n"

	prod := append(slices.Clone(installCodex), "--env", "prod", "--make-default")

	f := newCodexFixture(t)
	f.write(codexConfig, live)
	f.mustRun("", installCodex...)
	f.saveCodexDefault(codexConfig, "hep-qa-infra")
	f.mustRun("", installCodex...)
	f.write(codexConfig, strings.Replace(f.read(codexConfig), "model_provider = \"hep-qa-infra\"\n", "", 1))
	f.mustRun("", prod...)

	if status := f.mustRun("", "status", "--env", "prod"); strings.Contains(status, "problem:") {
		t.Fatalf("production's fresh default has a problem:\n%s", status)
	}

	f.mustRun("", installCodex...)

	if got := f.read(codexConfig); !strings.Contains(got, live) {
		t.Fatalf("QA did not take its setting back:\n%s", got)
	}

	const fix = "`hep install --harness codex --env prod`"

	if status := f.mustRun("", "status", "--env", "prod"); !strings.Contains(status, "with its web search on") ||
		!strings.Contains(status, fix) {
		t.Fatalf("production's status does not offer %s:\n%s", fix, status)
	}

	doctor := f.mustRun("", "doctor", "--harness", "codex", "--env", "prod")
	if !strings.Contains(doctor, "default without settings") || !strings.Contains(doctor, "`hep status --env prod`") {
		t.Fatalf("doctor = %s", doctor)
	}

	f.mustRun("", append(slices.Clone(installCodex), "--env", "prod")...)

	if got := f.read(codexConfig); !strings.Contains(got, "model_provider = \"hep\"\n") ||
		!strings.Contains(got, "web_search = \"disabled\"\n") {
		t.Fatalf("the offered command left:\n%s", got)
	}

	if status := f.mustRun("", "status", "--env", "prod"); strings.Contains(status, "problem:") {
		t.Fatalf("the problem stays:\n%s", status)
	}
}

// TestCodexLinkedProfileIsTheDefault: hep's profile is another name of
// config.toml, so installing into it changes all of Codex, and the output
// says so before and after instead of naming the profile.
func TestCodexLinkedProfileIsTheDefault(t *testing.T) {
	t.Parallel()

	f := newCodexFixture(t)
	f.write(codexConfig, "sandbox_mode = \"read-only\"\n")

	out, stderr, _ := f.run("", installCodex...)
	if !strings.Contains(out, "`codex --profile hep-qa-infra`") ||
		strings.Contains(out+stderr, "default for all") {
		t.Fatalf("a plain install says %q, %q", out, stderr)
	}

	f.mustRun("", "uninstall", "--yes")

	if err := os.Symlink("config.toml", f.path(codexProfile)); err != nil {
		t.Fatal(err)
	}

	out, stderr, code := f.run("", installCodex...)
	if code != 0 || !strings.Contains(stderr, f.path(codexProfile)+" is a link to "+f.path(codexConfig)+
		", so this makes hepos Gateway (QA) the default for all of Codex") {
		t.Fatalf("install = %d, %q", code, stderr)
	}

	if !strings.Contains(out, "Codex uses hepos by default") || strings.Contains(out, "--profile") {
		t.Fatalf("the output names the profile:\n%s", out)
	}
}
