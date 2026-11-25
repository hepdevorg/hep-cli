package cli_test

import (
	"strings"
	"testing"

	"github.com/bytedance/sonic"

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

	stdout, stderr, code := f.run(testKey, "install", "--yes", "--auth", "key", "--key-stdin", "--harness", "omp")
	if code != 0 {
		t.Fatalf("install = %d, %q, %q", code, stdout, stderr)
	}

	if !strings.Contains(f.read(".omp/agent/models.yml"), "hep-qa") || !f.keyStored() {
		t.Fatal("hepos Gateway was not installed into omp")
	}

	_, summary, found := strings.Cut(stdout, "\nInstalled:\n")
	if !found || !strings.Contains(summary, "omp") || !strings.Contains(summary, "19.1.1") {
		t.Fatalf("install printed no status rows:\n%s", stdout)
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
// nothing is written, and no status of it is shown (or checked online).
func TestInstallDeclinedProductIsNotSummarized(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.terminal = true
	before := f.snapshot()

	stdout, stderr, code := f.run("\nn\n", "install", "--harness", "omp")
	if code != 0 || !strings.Contains(stderr, "cancelled") || strings.Contains(stdout, "Installed:") {
		t.Fatalf("declined install = %d, %q, %q", code, stdout, stderr)
	}

	assertSame(t, before, f.snapshot(), "declined install")
}

// TestInstallKeyStdinAfterPicker: the key on stdin is read through the
// picker's buffer, which already holds it when both arrive together.
func TestInstallKeyStdinAfterPicker(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.terminal = true

	// The picker takes the first line; the key follows; the confirmation then
	// finds no answer and declines.
	_, stderr, code := f.run("\n"+testKey+"\n", "install", "--auth", "key", "--key-stdin", "--harness", "omp")
	if code != 0 || !strings.Contains(stderr, "Write these changes?") || !strings.Contains(stderr, "cancelled") {
		t.Fatalf("install = %d, %q", code, stderr)
	}
}

// TestInstallPicksProductsInATerminal: in a terminal hep install asks for the
// products, then the product's own questions read the following answers.
func TestInstallPicksProductsInATerminal(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.terminal = true

	// Untick and re-tick Gateway, accept, then confirm the Gateway changes.
	stdout, stderr, code := f.run("1\n1\n\ny\n", "install", "--harness", "omp")
	if code != 0 {
		t.Fatalf("install = %d, %q, %q", code, stdout, stderr)
	}

	if !strings.Contains(stderr, "1. [ ] hepos Gateway") || !strings.Contains(stderr, "1. [x] hepos Gateway") ||
		!strings.Contains(stderr, "Write these changes?") {
		t.Fatalf("prompts:\n%s", stderr)
	}

	if !f.exists(".omp/agent/extensions/hepos-gateway-hep-qa/index.ts") {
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

// TestInstallGatewayIsGatewayInstall: hep install gateway and hep uninstall
// gateway are hep gateway install and uninstall, flags included.
func TestInstallGatewayIsGatewayInstall(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	before := f.snapshot()

	_, stderr, code := f.run(testKey, "install", "gateway", "--auth", "key", "--key-stdin", "--yes", "--harness", "pi")
	if code != 0 || !strings.Contains(f.read(".pi/agent/models.json"), "hep-qa") {
		t.Fatalf("install gateway = %d, %q", code, stderr)
	}

	stdout, _, code := f.run("", "gateway", "install", "--auth", "key", "--yes", "--harness", "pi")
	if code != 0 || !strings.Contains(stdout, "up to date") {
		t.Fatalf("gateway install after install gateway = %d, %q", code, stdout)
	}

	if _, stderr, code = f.run("", "uninstall", "gateway", "--yes"); code != 0 {
		t.Fatalf("uninstall gateway = %d, %q", code, stderr)
	}

	after := f.snapshot()

	delete(before, ".config/hep/gateway/manifest.json")
	delete(after, ".config/hep/gateway/manifest.json")
	assertSame(t, before, after, "uninstall gateway")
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
