package cli_test

import (
	"net/http"
	"strings"
	"testing"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

func TestArenaDeploymentStartPrintsTheIDAlone(t *testing.T) {
	t.Parallel()

	f := newArenaFixture(t)
	f.answer = `{"id":"d1","room":"ship","url":"https://` + arenaHost + `/s/w/channel/1"}`

	output := f.run(exit.OK, "alpha", "arena", "deployment", "start", "--room", "ship", "--title", "Shop", "--to", "QA",
		"--version", "v2", "--url", "https://qa.shop.example", "--changes", "https://github.com/kestrel/shop/pull/7",
		"--step", "Building")
	if output != "d1\n" {
		t.Fatalf("a script did not get the ID alone: %q", output)
	}

	want := `POST /api/hep/deployments {"room":"ship","title":"Shop","environment":"QA","version":"v2",` +
		`"url":"https://qa.shop.example","changesUrl":"https://github.com/kestrel/shop/pull/7","step":"Building"}`
	if len(f.calls) != 1 || f.calls[0] != want {
		t.Fatalf("sent %q", f.calls)
	}

	output = f.run(exit.OK, "alpha", "arena", "deployment", "start", "--title", "Shop", "--to", "QA", "--version", "v2",
		"--json")
	for _, part := range []string{`"id":"d1"`, `"room":"ship"`, `"url":"https://` + arenaHost} {
		if !strings.Contains(strings.ReplaceAll(output, `": "`, `":"`), part) {
			t.Errorf("no %s in %s", part, output)
		}
	}
}

func TestArenaDeploymentThatWaitsNamesTheOtherOne(t *testing.T) {
	t.Parallel()

	f := newArenaFixture(t)
	f.answer = `{"id":"d1","room":"ship"}`
	start := []string{"alpha", "arena", "deployment", "start", "--title", "Shop", "--to", "QA", "--version", "v2"}

	f.run(exit.OK, append(start, "--waiting-for", "Checkout")...)

	want := `POST /api/hep/deployments {"title":"Shop","environment":"QA","version":"v2","state":"waiting",` +
		`"step":"Waiting for Checkout"}`
	if len(f.calls) != 1 || f.calls[0] != want {
		t.Fatalf("sent %q", f.calls)
	}

	f.run(exit.Usage, append(start, "--waiting-for", "Checkout", "--step", "Building")...)
	f.run(exit.Usage, append(start, "--waiting-for", " ")...)

	if len(f.calls) != 1 {
		t.Fatalf("Arena was asked for a card that waits for nothing, or waits and runs: %q", f.calls)
	}
}

func TestArenaDeploymentUpdate(t *testing.T) {
	t.Parallel()

	f := newArenaFixture(t)
	f.status, f.answer = http.StatusOK, `{"ok":true}`

	for _, test := range []struct {
		sent string
		args []string
	}{
		{`{"step":"Restarting"}`, []string{"--step", "Restarting"}},
		{`{"state":"live"}`, []string{"--state", "live"}},
		{`{"state":"rolled_back","step":"Back on v1"}`, []string{"--state", "rolled-back", "--step", "Back on v1"}},
	} {
		f.calls = nil
		f.run(exit.OK, append([]string{"alpha", "arena", "deployment", "update", "d1"}, test.args...)...)

		if len(f.calls) != 1 || f.calls[0] != "PATCH /api/hep/deployments/d1 "+test.sent {
			t.Errorf("%v sent %q", test.args, f.calls)
		}
	}

	f.status, f.answer = http.StatusNotFound, `{"error":"you have no deployment with this ID in this workspace"}`
	if output := f.run(
		exit.NotFound,
		"alpha",
		"arena",
		"deployment",
		"update",
		"d2",
		"--state",
		"live",
	); !strings.Contains(
		output,
		"no deployment with this ID",
	) {
		t.Fatalf("refusal: %s", output)
	}
}

func TestArenaDeploymentRefusesWhatSaysNothing(t *testing.T) {
	t.Parallel()

	f := newArenaFixture(t)

	for _, args := range [][]string{
		{"start", "--to", "QA", "--version", "v2"},
		{"start", "--title", "Shop", "--to", " ", "--version", "v2"},
		{"update", "d1"},
		{"update", "--state", "live"},
		{"update", "", "--state", "live"},
		{"update", "d1", "--state", "running"},
	} {
		f.run(exit.Usage, append([]string{"alpha", "arena", "deployment"}, args...)...)
	}

	if len(f.calls) != 0 {
		t.Fatalf("Arena was asked anyway: %q", f.calls)
	}
}
