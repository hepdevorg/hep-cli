package cli_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/bytedance/sonic"

	"github.com/hepdevorg/hep-cli/internal/cli"
	"github.com/hepdevorg/hep-cli/internal/config"
	"github.com/hepdevorg/hep-cli/internal/version"
)

// historyProgram is how this test binary behaves when it is run as hep: with a
// tiny model from a fake network. It is in a file of the test's home, because a
// background process gets nothing else.
type historyProgram struct {
	Data string `json:"data"`
	// Plain leaves the database readable.
	Plain bool `json:"plain"`
	// Wait is how long a search waits, in milliseconds.
	Wait int `json:"wait"`
	// Slow is how long each file of the model takes, in milliseconds, and Offline
	// a network that is not there.
	Slow    int  `json:"slow"`
	Offline bool `json:"offline"`
	// Wrong sends weights that are not the model's.
	Wrong bool `json:"wrong"`
	// Idle is how long the background process keeps what it has, in milliseconds.
	Idle int `json:"idle"`
	// Patience is how long a command waits for the background process, in
	// milliseconds beside Wait.
	Patience int `json:"patience"`
	// Hang is the lock of the database that the background process takes on SIGUSR1,
	// before it stops itself.
	Hang string `json:"hang"`
	// Version is the release it says it is.
	Version string `json:"version"`
	// Folding is a directory on a disk that ignores case.
	Folding string `json:"folding"`
}

const historyProgramFile = "hep-test.json"

func runHistoryProgram(args []string) int {
	lookInside()

	source := config.FromEnviron()
	home, err := source.Home()

	var program historyProgram

	if err == nil {
		var body []byte
		//nolint:gosec // G304: the test's own file.
		if body, err = os.ReadFile(filepath.Join(home, historyProgramFile)); err == nil {
			err = sonic.Unmarshal(body, &program)
		}
	}

	if err != nil {
		return 99
	}

	signals := []os.Signal{syscall.SIGTERM, os.Interrupt}
	if !signal.Ignored(syscall.SIGHUP) {
		signals = append(signals, syscall.SIGHUP)
	}

	ctx, stop := signal.NotifyContext(context.Background(), signals...)
	defer stop()

	if len(args) > 1 && args[1] == "background" {
		hang := make(chan os.Signal, 1)
		signal.Notify(hang, syscall.SIGUSR1)

		go func() {
			<-hang
			hangHolding(home)
		}()
	}

	hooks := &cli.HistoryHooks{
		Model: tinyModelIn(program.Data),
		Plain: program.Plain,
		Wait:  time.Duration(program.Wait) * time.Millisecond,
		Idle: time.Duration(
			program.Idle,
		) * time.Millisecond,
		Patience: time.Duration(program.Patience) * time.Millisecond,
		HTTP:     &http.Client{Transport: todoRoundTripFunc(program.network)},
	}
	if program.Folding != "" {
		hooks.Disk = foldingDisk{program.Folding, true}
	}

	return cli.Execute(ctx, &cli.Env{
		Stdin:       os.Stdin,  //nolint:forbidigo // a process of its own.
		Stdout:      os.Stdout, //nolint:forbidigo // as above.
		Stderr:      os.Stderr, //nolint:forbidigo // as above.
		Source:      source,
		AccountHome: home,
		Keyring:     brokenRing{},
		Terminal:    func(any) bool { return false },
		Executable:  os.Executable,
		Getwd:       os.Getwd,
		History:     hooks,
		Version: &cli.VersionHooks{Build: func() version.Info {
			return version.Info{Version: program.Version, Commit: program.Version}
		}},
	}, args)
}

func (p *historyProgram) network(r *http.Request) (*http.Response, error) {
	if p.Offline {
		return nil, errors.New("no such host")
	}

	select {
	case <-time.After(time.Duration(p.Slow) * time.Millisecond):
	case <-r.Context().Done():
		return nil, r.Context().Err()
	}

	name := map[string]string{"model.safetensors": "tiny.safetensors", "vocab.txt": "tiny-vocab.txt"}[filepath.Base(r.URL.Path)]

	body, err := os.ReadFile(filepath.Join(p.Data, name))
	if p.Wrong && len(body) > 0 {
		body[len(body)-1] ^= 1
	}

	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(body)), Request: r}, err
}

// machine is a home whose commands are processes, with a background one.
type machine struct {
	*chat

	program historyProgram
	extra   []string
}

func newMachine(t *testing.T) *machine {
	t.Helper()

	data, err := filepath.Abs(embedData)
	if err != nil {
		t.Fatal(err)
	}

	m := &machine{
		chat:    newChat(t),
		program: historyProgram{Data: data, Plain: true, Wait: 20000, Patience: 15000, Version: "v1.0.0"},
	}
	m.plain = true
	m.save()

	t.Cleanup(func() {
		m.hep("shutdown")

		if pid := m.pid(); pid != 0 {
			t.Errorf("the background process %d still runs", pid)
		}
	})

	return m
}

func (m *machine) save() {
	m.t.Helper()
	m.write(filepath.Join(m.home, historyProgramFile), jsonText(m.program))
}

// command is a hep history command of a program in omp's profile.
func (m *machine) command(args ...string) *exec.Cmd {
	m.t.Helper()

	//nolint:gosec,noctx // G204: this test binary; its own time limits end it.
	command := exec.Command(os.Args[0], append([]string{"history"}, args...)...)
	command.Dir = m.home

	for name, value := range m.source() {
		command.Env = append(command.Env, name+"="+value)
	}

	command.Env = append(command.Env, m.extra...)

	return command
}

func (m *machine) hep(args ...string) (stdout, stderr string, code int) {
	m.t.Helper()

	var out, errs bytes.Buffer

	command := m.command(args...)
	command.Stdout, command.Stderr = &out, &errs

	if err := command.Run(); err != nil && command.ProcessState == nil {
		m.t.Fatal(err)
	}

	return out.String(), errs.String(), command.ProcessState.ExitCode()
}

func (m *machine) find(question string) *foundJSON {
	m.t.Helper()

	stdout, stderr, code := m.hep("search", question, "--json")

	var found foundJSON
	if code != 0 || sonic.UnmarshalString(stdout, &found) != nil {
		m.t.Fatalf("search = %q, %q, %d", stdout, stderr, code)
	}

	return &found
}

func (m *machine) state() string { return filepath.Join(m.home, ".local", "state", "hep") }

// pid is the background process by its PID file; 0 for none.
func (m *machine) pid() int {
	body, err := os.ReadFile(filepath.Join(m.state(), "history.pid"))
	if err != nil {
		return 0
	}

	first, _, _ := strings.Cut(string(body), "\n")

	pid, err := strconv.Atoi(first)
	if err != nil || syscall.Kill(pid, 0) != nil {
		return 0
	}

	return pid
}

// Regression: a search starts no background process, or a second one; or what it
// answers differs from an answer without one.
func TestHistoryBackgroundAnswers(t *testing.T) {
	m := newMachine(t)
	m.transcript(
		"s1",
		header("s1", "/src/shop"),
		person("a1", "the kumquat ledger"),
		answered("a2", "We keep kumquats."),
	)

	if m.pid() != 0 {
		t.Fatal("a background process runs before the first search")
	}

	found := m.find("kumquat")
	if len(found.Hits) != 2 || m.pid() == 0 {
		t.Fatalf("the first search = %+v, pid %d", found, m.pid())
	}

	// Until the model is in, an answer says how far its download is.
	eventually(t, "everything is in", func() bool { return m.status().Complete })

	pid := m.pid()
	number := strconv.FormatInt(found.Hits[0].Number, 10)

	for _, args := range [][]string{
		{"search", "kumquat ledger"},
		{"search", "kumquat ledger", "--json"},
		{"show", number},
		{"show", number, "--json"},
		{"quote", number, "kumquat"},
		{"quote", number, "kumquat", "--json"},
		{"quote", number, "durian"},
		{"show", "99"},
	} {
		stdout, stderr, code := m.hep(args...)
		here, hereErr, hereCode := m.run("", args...)

		if stdout != here || code != hereCode || stderr != hereErr {
			t.Errorf(
				"history %v:\n background %q, %q, %d\n here       %q, %q, %d",
				args,
				stdout,
				stderr,
				code,
				here,
				hereErr,
				hereCode,
			)
		}
	}

	if m.pid() != pid {
		t.Errorf("another background process runs: %d, was %d", m.pid(), pid)
	}
}
