package cli_test

import (
	"context"
	"io"
	"strings"
	"testing"

	"github.com/bytedance/sonic"

	"github.com/hepdevorg/hep-cli/internal/cli"
	"github.com/hepdevorg/hep-cli/internal/credentials"
	"github.com/hepdevorg/hep-cli/internal/exit"
)

// TestInstallNeedsAProductChoice: without a terminal, a product or --yes,
// hep install changes nothing and says how to choose.
func TestInstallNeedsAProductChoice(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	before := f.snapshot()

	_, stderr, code := f.run("", "install")
	if code != int(exit.Usage) || !strings.Contains(stderr, "hep install gateway") {
		t.Fatalf("install = %d, %q", code, stderr)
	}

	assertSame(t, before, f.snapshot(), "install without a choice")
}

// TestInstallYesSetsUpEveryProduct: --yes sets up every product and ends with
// the status of what it installed.
func TestInstallYesSetsUpEveryProduct(t *testing.T) {
	t.Parallel()

	f := newFixture(t)

	// One key per line, one per product in picker order.
	stdout, stderr, code := f.run(testKey+"\n"+testKey2+"\n", "install", "--yes", "--auth", "key", "--key-stdin",
		"--harness", "omp")
	if code != 0 {
		t.Fatalf("install = %d, %q, %q", code, stdout, stderr)
	}

	if !strings.Contains(f.read(".omp/agent/models.yml"), "hep-qa-infra") || !f.keyStored() {
		t.Fatal("hepos Gateway was not installed into omp")
	}

	// Each product stored the key of its own line.
	if !strings.Contains(f.read(".omp/agent/mcp.json"), `"hepm-qa"`) ||
		f.ring.secrets[credentials.Service+"/gateway-qa.hepinfra.dev"] != testKey ||
		f.ring.secrets[credentials.Service+"/hepm-qa.hepinfra.dev"] != testKey2 {
		t.Fatal("hepos MCP Gateway was not installed into omp with its own key")
	}

	_, summary, found := strings.Cut(stdout, "\nInstalled:\n")
	if !found || !strings.Contains(summary, "omp") || !strings.Contains(summary, "19.1.1") {
		t.Fatalf("install printed no status rows:\n%s", stdout)
	}

	// The Registry never installs the whole catalogue: --yes skips it.
	if !strings.Contains(stderr, "hep: hepos Registry: skipped") || f.exists(".config/agnthub/config.yaml") {
		t.Fatalf("the Registry was not skipped:\n%s", stderr)
	}
}

// TestInstallRefusesBeforeAsking: --json on the bare command and bad flags
// are refused before the picker asks anything.
func TestInstallRefusesBeforeAsking(t *testing.T) {
	t.Parallel()

	for _, args := range [][]string{
		{"install", "--json"},
		{"install", "--env", "nope"},
		{"install", "--auth", "other"},
		{"install", "--key-stdin"},
		{"install", "--harness", "typo"},
	} {
		f := newFixture(t)
		f.terminal = true

		_, stderr, code := f.run("\n", args...)
		if code != int(exit.Usage) || strings.Contains(stderr, "Set up these") {
			t.Fatalf("%v = %d, %q", args, code, stderr)
		}
	}
}

// TestInstallDeclinedProductIsNotSummarized: a declined product is reported,
// nothing is written, and no status of it is shown or checked online.
func TestInstallDeclinedProductIsNotSummarized(t *testing.T) {
	t.Parallel()

	f := newFixture(t)

	// Stored keys: a status would list the gateway's models with its key;
	// hepm has its own.
	f.ring.secrets[credentials.Service+"/hepm-qa.hepinfra.dev"] = testKey2

	if _, stderr, code := f.run(testKey, "install", "gateway", "--auth", "key", "--key-stdin", "--yes",
		"--harness", "pi"); code != 0 {
		t.Fatalf("install = %d, %q", code, stderr)
	}

	f.terminal = true
	before, requests := f.snapshot(), f.requests.Load()

	// The Registry (3) is unticked; the Gateway's changes are declined.
	stdout, stderr, code := f.run("3\n\nn\n", "install", "--auth", "key", "--harness", "omp")
	if code != 0 || !strings.Contains(stderr, "cancelled") || strings.Contains(stdout, "Installed:") {
		t.Fatalf("declined install = %d, %q, %q", code, stdout, stderr)
	}

	assertSame(t, before, f.snapshot(), "declined install")

	// One listing to plan the install, none for a status.
	if got := f.requests.Load() - requests; got != 1 {
		t.Fatalf("the declined install made %d gateway requests, want 1", got)
	}
}

// TestEnvReuseReadsTheNewStdin: an Env executed again with another Stdin
// reads that one, not what the last execution buffered.
func TestEnvReuseReadsTheNewStdin(t *testing.T) {
	t.Parallel()

	f := newFixture(t)

	var stderr strings.Builder

	env := &cli.Env{
		Stdin: strings.NewReader("q\n"), Stdout: io.Discard, Stderr: &stderr, Source: f.source(),
		Keyring: f.ring, Terminal: func(any) bool { return true }, AccountHome: f.home,
	}

	if code := cli.Execute(context.Background(), env, []string{"install"}); code != int(exit.Usage) {
		t.Fatalf("first install = %d", code)
	}

	stderr.Reset()

	env.Stdin = strings.NewReader("1\nq\n")

	if code := cli.Execute(context.Background(), env, []string{"install"}); code != int(exit.Usage) ||
		!strings.Contains(stderr.String(), "1. [ ] hepos Gateway") {
		t.Fatalf("second install = %d, %q", code, stderr.String())
	}
}

// TestKeyStdinRefusesATerminal: --key-stdin with a terminal on stdin is
// refused before anything is asked or read: a typed key would echo, and
// prompt answers would share its lines.
func TestKeyStdinRefusesATerminal(t *testing.T) {
	t.Parallel()

	for _, args := range [][]string{
		{"install", "--auth", "key", "--key-stdin", "--harness", "omp"},
		{"install", "gateway", "--auth", "key", "--key-stdin", "--yes", "--harness", "omp"},
		{"install", "hepm", "--auth", "key", "--key-stdin", "--yes", "--harness", "omp"},
		{"install", "registry", "--auth", "key", "--key-stdin", "--yes", "--agent", "reviewer", "--harness", "omp"},
	} {
		f := newFixture(t)
		f.terminal = true
		before := f.snapshot()

		_, stderr, code := f.run(testKey+"\n", args...)
		if code != int(exit.Usage) || !strings.Contains(stderr, "no-echo prompt") ||
			strings.Contains(stderr, "Set up these") || f.keyStored() {
			t.Fatalf("%v = %d, %q", args, code, stderr)
		}

		assertSame(t, before, f.snapshot(), "--key-stdin from a terminal")
	}
}

// TestInstallKeyStdinBindsEachProduct: every product's key line is read
// before any product runs, so the Gateway failing before it needs its key
// (OpenCode without --opencode-key-file) leaves hepm its own line, never the
// Gateway's.
func TestInstallKeyStdinBindsEachProduct(t *testing.T) {
	t.Parallel()

	f := newFixture(t)

	_, stderr, code := f.run(testKey+"\n"+testKey2+"\n", "install", "--yes", "--auth", "key", "--key-stdin",
		"--harness", "opencode")
	if code == 0 || !strings.Contains(stderr, "--opencode-key-file") {
		t.Fatalf("install = %d, %q", code, stderr)
	}

	if got := f.ring.secrets[credentials.Service+"/hepm-qa.hepinfra.dev"]; got != testKey2 {
		t.Fatalf("hepm stored %q, want its own key", got)
	}

	if _, ok := f.ring.secrets[credentials.Service+"/gateway-qa.hepinfra.dev"]; ok {
		t.Fatal("the Gateway stored a key although it failed")
	}
}

// TestInstallKeyStdinChecksEveryLineFirst: a missing or invalid key line is
// refused before any product changes anything.
func TestInstallKeyStdinChecksEveryLineFirst(t *testing.T) {
	t.Parallel()

	for _, stdin := range []string{testKey + "\n", testKey + "\nnot-a-key\n"} {
		f := newFixture(t)
		before := f.snapshot()

		_, stderr, code := f.run(stdin, "install", "--yes", "--auth", "key", "--key-stdin", "--harness", "omp")
		if code != int(exit.Usage) || f.keyStored() {
			t.Fatalf("install with %d key lines = %d, %q", strings.Count(stdin, "\n"), code, stderr)
		}

		assertSame(t, before, f.snapshot(), "install with a bad key line")
	}
}

// TestInstallPicksProductsInATerminal: in a terminal hep install asks for the
// products, then the product's own questions read the following answers.
func TestInstallPicksProductsInATerminal(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.terminal = true

	// Untick and re-tick Gateway, untick hepm, the Registry and the Suite MCP,
	// accept, then confirm the Gateway changes.
	stdout, stderr, code := f.run("1\n1\n2 3 4\n\ny\n", "install", "--harness", "omp")
	if code != 0 {
		t.Fatalf("install = %d, %q, %q", code, stdout, stderr)
	}

	if !strings.Contains(stderr, "1. [ ] hepos Gateway") || !strings.Contains(stderr, "1. [x] hepos Gateway") ||
		!strings.Contains(stderr, "2. [ ] hepos MCP Gateway") || !strings.Contains(stderr, "Write these changes?") {
		t.Fatalf("prompts:\n%s", stderr)
	}

	if f.exists(".omp/agent/mcp.json") {
		t.Fatal("the unticked hepm was installed")
	}

	if !f.exists(".omp/agent/extensions/hepos-gateway-hep-qa-infra/index.ts") {
		t.Fatal("the omp extension was not installed")
	}
}

// TestInstallPickerCancels: q, or no answer at all, changes nothing.
func TestInstallPickerCancels(t *testing.T) {
	t.Parallel()

	for _, answer := range []string{"q\n", ""} {
		f := newFixture(t)
		f.terminal = true
		before := f.snapshot()

		_, stderr, code := f.run(answer, "install", "--harness", "omp")
		if code != int(exit.Usage) || !strings.Contains(stderr, "cancelled") {
			t.Fatalf("cancel %q = %d, %q", answer, code, stderr)
		}

		assertSame(t, before, f.snapshot(), "cancelled install")
	}
}

// TestInstallGatewayRoundTrip: hep install gateway re-runs as up to date and
// hep uninstall gateway restores every file.
func TestInstallGatewayRoundTrip(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	before := f.snapshot()

	_, stderr, code := f.run(testKey, "install", "gateway", "--auth", "key", "--key-stdin", "--yes", "--harness", "pi")
	if code != 0 || !strings.Contains(f.read(".pi/agent/models.json"), "hep-qa-infra") {
		t.Fatalf("install gateway = %d, %q", code, stderr)
	}

	stdout, _, code := f.run("", "install", "gateway", "--auth", "key", "--yes", "--harness", "pi")
	if code != 0 || !strings.Contains(stdout, "up to date") {
		t.Fatalf("install gateway again = %d, %q", code, stdout)
	}

	if _, stderr, code = f.run("", "uninstall", "gateway", "--yes"); code != 0 {
		t.Fatalf("uninstall gateway = %d, %q", code, stderr)
	}

	after := f.snapshot()

	delete(before, ".config/hep/gateway/manifest.json")
	delete(after, ".config/hep/gateway/manifest.json")
	assertSame(t, before, after, "uninstall gateway")
}

// TestGatewayHasNoInstallCommands: hep install, uninstall and status are the
// only way to install, remove and show hepos Gateway.
func TestGatewayHasNoInstallCommands(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	before := f.snapshot()

	for _, sub := range []string{"install", "uninstall", "status"} {
		_, stderr, code := f.run(testKey, "gateway", sub, "--yes", "--harness", "pi")
		if code != int(exit.Usage) {
			t.Fatalf("hep gateway %s = %d, %q", sub, code, stderr)
		}
	}

	assertSame(t, before, f.snapshot(), "removed gateway subcommands")
}

// TestOldManifestWarnsOnce: a manifest of an earlier version that held
// installs is set aside with one warning per command, however many times
// the command reads it.
func TestOldManifestWarnsOnce(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.write(".config/hep/gateway/install.json", `{"version":2,"installs":{"gateway/qa/omp":{"product":"gateway",`+
		`"harness":"omp","env":"qa","files":{}}}}`)

	_, stderr, code := f.run("", "status")
	if code != 0 || strings.Count(stderr, "hep: warning:") != 1 ||
		!strings.Contains(stderr, "earlier installs are no longer managed by hep") {
		t.Fatalf("status = %d, %q", code, stderr)
	}

	f.write(".config/hep/gateway/install.json", `{"version":2,"installs":{}}`)

	if _, stderr, code = f.run("", "status"); code != 0 || strings.Contains(stderr, "warning") {
		t.Fatalf("status over an empty old manifest = %d, %q", code, stderr)
	}
}

// TestStatusJSONIsOneDocument: hep status --json is one document keyed by
// product.
func TestStatusJSONIsOneDocument(t *testing.T) {
	t.Parallel()

	f := newFixture(t)

	if _, stderr, code := f.run(testKey, "install", "gateway", "--auth", "key", "--key-stdin", "--yes",
		"--harness", "omp"); code != 0 {
		t.Fatalf("install = %d, %q", code, stderr)
	}

	stdout, stderr, code := f.run("", "status", "--json")
	if code != 0 {
		t.Fatalf("status = %d, %q", code, stderr)
	}

	var report map[string]struct {
		Installs []struct {
			Harness string `json:"harness"`
		} `json:"installs"`
	}

	if err := sonic.ConfigStd.UnmarshalFromString(stdout, &report); err != nil {
		t.Fatalf("status --json is not one document: %v\n%s", err, stdout)
	}

	if len(report["gateway"].Installs) != 1 || report["gateway"].Installs[0].Harness != "omp" {
		t.Fatalf("status --json = %s", stdout)
	}

	text, _, code := f.run("", "status")
	if code != 0 || !strings.Contains(text, "omp") {
		t.Fatalf("status = %d, %q", code, text)
	}
}
