package cli

import (
	"context"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hepdevorg/hep-cli/internal/config"
	"github.com/hepdevorg/hep-cli/internal/credentials"
	"github.com/hepdevorg/hep-cli/internal/exit"
	"github.com/hepdevorg/hep-cli/internal/gateway"
)

const (
	listenedSession = "01a2b298-8185-72cf-b4f5-a3b7fac096c6"
	listenedAnswer  = "019514be-1200-7000-8000-000000000001"
)

// listenerProbe follows one product's listener: it stops at each sleep until
// the test takes its step.
type listenerProbe struct {
	steps chan struct{}
	done  chan exit.Code
	// answered makes the product answer from now on.
	answered atomic.Bool
	// asks counts the times the product was asked.
	asks  atomic.Int64
	clock atomic.Int64
	// claim is the file the hepos plugin removes to end the listener.
	claim string
}

func newListenerProbe(claim string) *listenerProbe {
	p := &listenerProbe{steps: make(chan struct{}), done: make(chan exit.Code, 1), claim: claim}
	p.clock.Store(time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC).UnixNano())

	return p
}

func (p *listenerProbe) now() time.Time { return time.Unix(0, p.clock.Load()) }

func (p *listenerProbe) sleep(ctx context.Context, pause time.Duration) error {
	select {
	case p.steps <- struct{}{}:
		p.clock.Add(int64(pause))

		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// listens fails unless the listener keeps asking its product for the next two
// minutes of its clock, and holds its claim.
func (p *listenerProbe) listens(t *testing.T) {
	t.Helper()

	before := p.asks.Load()

	for range 24 {
		select {
		case <-p.steps:
		case code := <-p.done:
			t.Fatalf("the listener of %s ended: exit %d", p.claim, code)
		}
	}

	if p.asks.Load() == before {
		t.Errorf("the listener of %s asks nothing", p.claim)
	}

	if _, err := os.Lstat(p.claim); err != nil {
		t.Errorf("the listener lost its claim: %v", err)
	}
}

// ends fails unless the listener ends with want, within a few minutes of its
// clock.
func (p *listenerProbe) ends(t *testing.T, want exit.Code) {
	t.Helper()

	for range 100 {
		select {
		case <-p.steps:
		case code := <-p.done:
			if code != want {
				t.Errorf("the listener of %s ended with exit %d, want %d", p.claim, code, want)
			}

			return
		}
	}

	t.Fatalf("the listener of %s goes on", p.claim)
}

// listenedHarness is a process with a session that `hep approvals answers
// --wait` and `hep todo feedback --wait` listen for.
type listenedHarness struct {
	approvals, todo *listenerProbe
	// end ends the harness's process.
	end func()
}

func listenForTwoProducts(t *testing.T) listenedHarness {
	t.Helper()

	harness := exec.CommandContext(t.Context(), "cat")

	input, err := harness.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}

	if err = harness.Start(); err != nil {
		t.Fatal(err)
	}

	profile, err := gateway.LookupProfile("qa")
	if err != nil {
		t.Fatal(err)
	}

	process := harness.Process.Pid
	source := config.Source{"HOME": t.TempDir(), "HEP_APPROVALS_API_KEY": "hep_" + strings.Repeat("a", 88)}
	state := filepath.Join(source["HOME"], ".local", "state", "hep")
	claim := "process-" + strconv.Itoa(process) + "-qa.hep.dev"
	two := listenedHarness{
		approvals: newListenerProbe(filepath.Join(state, "approvals", "sessions", claim)),
		todo:      newListenerProbe(filepath.Join(state, "todo", "sessions", claim)),
		end: func() {
			if err := input.Close(); err != nil {
				t.Error(err)
			}

			if err := harness.Wait(); err != nil {
				t.Error(err)
			}
		},
	}

	listenToApprovals(t, two.approvals, source, profile, process)
	listenToTodo(t, two.todo, source, profile, process)

	return two
}

// listenToApprovals runs `hep approvals answers --wait` on a session that
// proposed.
func listenToApprovals(
	t *testing.T, p *listenerProbe, source config.Source, profile gateway.Profile, process int,
) {
	t.Helper()

	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		p.asks.Add(1)

		answers := ""
		if p.answered.Load() {
			answers = `{"id":"` + listenedAnswer + `","proposal_id":"checkout","title":"Checkout","revision":"r1",` +
				`"current":true,"kind":"comment","by":"Ana","body":"Hello?","at":"2026-12-26T12:00:00Z"}`
		}

		w.Header().Set("Content-Type", "application/json")

		if _, err := io.WriteString(w, `{"answers":[`+answers+`],"now":"2026-12-26T12:01:00Z"}`); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(api.Close)

	profile.ApprovalsAPI = api.URL
	record := filepath.Join(filepath.Dir(p.claim), "qa.hep.dev-"+listenedSession+".json")

	if err := credentials.WritePrivateFile(record, []byte(`{"proposals":[{"at":"2026-12-26T11:59:00Z",`+
		`"revisions":{"r1":"0001-01-01T00:00:00Z"},"id":"checkout"}]}`)); err != nil {
		t.Fatal(err)
	}

	env := &Env{
		Stdout: io.Discard, Stderr: io.Discard, Source: source, AccountHome: source["HOME"],
		Terminal:  func(any) bool { return false },
		Gateway:   &GatewayHooks{Profile: func(string) (gateway.Profile, error) { return profile, nil }},
		Approvals: &ApprovalsHooks{HTTP: api.Client(), Now: p.now, Sleep: p.sleep},
	}
	ctx := t.Context()

	go func() {
		p.done <- exit.Code(Execute(ctx, env, []string{
			"approvals", "answers", "--wait", "--session", listenedSession, "--while", strconv.Itoa(process),
			"--env", "qa",
		}))
	}()
}

// listenToTodo runs `hep todo feedback --wait` on a session that published a
// plan.
func listenToTodo(t *testing.T, p *listenerProbe, source config.Source, profile gateway.Profile, process int) {
	t.Helper()

	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.asks.Add(1)

		body := `{"events":[],"cursor":1}`
		comment := `{"id":12,"body":"Hello?","actor":"user:1","actor_name":"Ana","author":"person"}`

		if !p.answered.Load() {
			comment = ""
		}

		switch {
		case strings.HasSuffix(r.URL.Path, "/comments"):
			body = `{"comments":[` + comment + `],"revision":1}`
		case strings.HasSuffix(r.URL.Path, "/answers"):
			body = `{"answers":[]}`
		case strings.HasPrefix(r.URL.Path, "/v1/items/"):
			body = `{"id":"TODO-9","title":"Plan","kind":"plan","rev":1}`
		case p.answered.Load() && r.URL.Query().Get("cursor") != "2":
			body = `{"events":[{"seq":2,"item":"TODO-9","type":"commented"}],"cursor":2}`
		}

		w.Header().Set("Content-Type", "application/json")

		if _, err := io.WriteString(w, body); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(api.Close)

	profile.TodoAPI = api.URL
	auth := todoAuth{holder: source["HEP_APPROVALS_API_KEY"]}
	record := filepath.Join(filepath.Dir(p.claim), "qa.hep.dev-"+listenedSession+".json")

	if err := credentials.WritePrivateFile(
		record,
		[]byte(
			`{"plans":[{"at":"2026-12-26T11:59:00Z","id":"TODO-9","workspace":"`+auth.workspace()+`"}]}`,
		),
	); err != nil {
		t.Fatal(err)
	}

	source = maps.Clone(source)
	source["HEP_TODO_API_KEY"] = auth.holder

	env := &Env{
		Stdout: io.Discard, Stderr: io.Discard, Source: source, AccountHome: source["HOME"],
		Terminal: func(any) bool { return false },
		Gateway:  &GatewayHooks{Profile: func(string) (gateway.Profile, error) { return profile, nil }},
		Todo:     &TodoHooks{HTTP: api.Client(), Now: p.now, Sleep: p.sleep},
	}
	ctx := t.Context()

	go func() {
		p.done <- exit.Code(Execute(ctx, env, []string{
			"todo", "feedback", "--wait", "--session", listenedSession, "--while", strconv.Itoa(process), "--env", "qa",
		}))
	}()
}

// Catches a lost network asked about too often, or for too long after it is
// back.
func TestListenerPausesLongerWhileAProductIsLost(t *testing.T) {
	t.Parallel()

	profile, err := gateway.LookupProfile("qa")
	if err != nil {
		t.Fatal(err)
	}

	clock := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	last := clock
	l := newListener(filepath.Join(t.TempDir(), "sessions", "record.json"), profile, 0,
		func() time.Time { return clock })
	l.sleep = func(_ context.Context, pause time.Duration) error {
		clock = clock.Add(pause)

		return nil
	}

	lost := asked{lost: errors.New("no network")}
	answers := []asked{lost, lost, lost, lost, lost, lost, {pause: 15 * time.Second}, {}, lost, {told: true}}

	var waited []time.Duration

	if err = l.listen(t.Context(), func(context.Context) (asked, error) {
		waited = append(waited, clock.Sub(last))
		last = clock

		return answers[len(waited)-1], nil
	}); err != nil {
		t.Fatal(err)
	}

	want := []time.Duration{
		0, 30 * time.Second, time.Minute, 2 * time.Minute, 4 * time.Minute, 5 * time.Minute, 5 * time.Minute,
		15 * time.Second, 0, 30 * time.Second,
	}
	if !slices.Equal(waited, want) {
		t.Errorf("waited %v, want %v", waited, want)
	}
}

// Catches the listener of one product keeping another product's from
// starting, or one that outlives the harness both listen for.
func TestListenersOfTwoProductsEndWithTheHarness(t *testing.T) {
	t.Parallel()

	two := listenForTwoProducts(t)
	two.approvals.listens(t)
	two.todo.listens(t)
	two.approvals.listens(t)

	two.end()
	two.approvals.ends(t, exit.NotFound)
	two.todo.ends(t, exit.NotFound)
}

// Catches the listener of one product ending another product's when its
// session is told something, or when its harness moves to another session.
func TestListenersOfTwoProductsEndApart(t *testing.T) {
	t.Parallel()

	approvals := func(two listenedHarness) (first, second *listenerProbe) { return two.approvals, two.todo }
	todo := func(two listenedHarness) (first, second *listenerProbe) { return two.todo, two.approvals }

	for _, test := range []struct {
		name  string
		order func(listenedHarness) (first, second *listenerProbe)
		told  bool
	}{
		{"approvals told", approvals, true},
		{"approvals left", approvals, false},
		{"todo told", todo, true},
		{"todo left", todo, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			two := listenForTwoProducts(t)
			first, second := test.order(two)

			first.listens(t)
			second.listens(t)

			want := exit.NotFound
			if test.told {
				want = exit.OK

				first.answered.Store(true)
			} else if err := os.Remove(first.claim); err != nil {
				t.Fatal(err)
			}

			first.ends(t, want)
			second.listens(t)

			if err := os.Remove(second.claim); err != nil {
				t.Fatal(err)
			}

			second.ends(t, exit.NotFound)
			two.end()
		})
	}
}
