package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/bytedance/sonic"

	"github.com/hepdevorg/hep-cli/internal/cli"
	"github.com/hepdevorg/hep-cli/internal/config"
	"github.com/hepdevorg/hep-cli/internal/credentials"
	"github.com/hepdevorg/hep-cli/internal/exit"
	"github.com/hepdevorg/hep-cli/internal/gateway"
)

const (
	renewalHomeEnv   = "HEP_TEST_RENEWAL_HOME"
	renewalWorkspace = "60000000-0000-4000-8000-000000000001"
)

// serviceURLs are every HEP_<SERVICE>_URL variable; startRenewal checks that
// none is missing.
var serviceURLs = strings.Fields(`HEP_ISSUER_URL HEP_ACCOUNTS_API_URL HEP_ACCOUNTS_CONSOLE_URL HEP_GATEWAY_URL
	HEP_GATEWAY_CONTROL_URL HEP_GATEWAY_CONSOLE_URL HEP_TODO_API_URL HEP_TODO_CONSOLE_URL HEP_APPROVALS_API_URL
	HEP_APPROVALS_CONSOLE_URL HEP_PUBLISH_API_URL HEP_FLOWS_API_URL HEP_FLOWS_CONSOLE_URL HEP_FLOWS_HOOKS_URL
	HEP_MCP_URL HEP_MCP_CONSOLE_URL HEP_REGISTRY_API_URL HEP_REGISTRY_GIT_URL HEP_REGISTRY_CONSOLE_URL HEP_CHAT_API_URL
	HEP_CHAT_CONSOLE_URL HEP_ARENA_URL HEP_BRAIN_API_URL HEP_BRAIN_CONSOLE_URL`)

// noKeyring stands in for the OS credential store, which these processes must
// never reach.
type noKeyring struct{}

var errNoKeyring = errors.New("no OS credential store in this test")

func (noKeyring) Get(string, string) (string, error) { return "", errNoKeyring }
func (noKeyring) Set(string, string, string) error   { return errNoKeyring }
func (noKeyring) Delete(string, string) error        { return errNoKeyring }

// renewingProcess is hep as main runs it, but for its credential stores: the
// OS store is noKeyring, and the account home, which HOME does not move, is
// the test's. It runs a command that needs a new token, and answers each
// SIGWINCH with a line, so a test knows that the signals before it arrived.
func renewingProcess() {
	home := os.Getenv(renewalHomeEnv) //nolint:forbidigo // the helper's own setting.
	if !filepath.IsAbs(home) {
		os.Exit(1)
	}

	asked := make(chan os.Signal, 1)
	signal.Notify(asked, syscall.SIGWINCH)

	go func() {
		for range asked {
			_, err := os.Stdout.WriteString("here\n") //nolint:forbidigo // the helper's own stdout.
			if err != nil {
				os.Exit(1)
			}
		}
	}()

	os.Exit(run(&cli.Env{
		Stdin: strings.NewReader(""),
		//nolint:forbidigo // stdout is for the answers above.
		Stdout: os.Stderr, Stderr: os.Stderr,
		Source: config.FromEnviron(), Keyring: noKeyring{}, AccountHome: home,
	}, []string{"todo", "ready", "--env", "qa"}))
}

// renewal is a hep process that is renewing its sign-in at a local issuer,
// which has the request and answers once release is closed.
type renewal struct {
	t        *testing.T
	command  *exec.Cmd
	answers  *bufio.Reader
	stderr   *bytes.Buffer
	done     chan struct{}
	result   error
	asked    chan struct{}
	release  chan struct{}
	renewals atomic.Int64
	store    credentials.Store
	name     string
	// file is where store keeps the sign-in.
	file string
}

func newRenewal(t *testing.T) (r *renewal, environ []string) {
	t.Helper()

	r = &renewal{
		t: t, asked: make(chan struct{}, 8), release: make(chan struct{}), done: make(chan struct{}),
		stderr: &bytes.Buffer{},
	}
	server := httptest.NewUnstartedServer(nil)
	origin := "http://" + server.Listener.Addr().String()
	server.Config.Handler = r.services(origin)
	server.Start()
	t.Cleanup(server.Close)

	home := t.TempDir()
	source := config.Source{helperEnv: "renewal", renewalHomeEnv: home, "HOME": home, "PATH": home, "TMPDIR": home}

	for _, name := range serviceURLs {
		source[name] = origin
	}

	profile, err := gateway.LookupProfile("qa")
	if err != nil {
		t.Fatal(err)
	}

	if profile, _, err = profile.Override(source); err != nil {
		t.Fatal(err)
	}

	for field, value := range reflect.ValueOf(profile).Fields() {
		if value.Kind() == reflect.String && strings.HasPrefix(value.String(), "https://") {
			t.Fatalf("the test's hep would reach the real %s", field.Name)
		}
	}

	dir := filepath.Join(home, ".local", "state", "hep", "session", "credentials")
	r.name = profile.SessionName()
	r.store, r.file = credentials.New(noKeyring{}, dir), filepath.Join(dir, r.name+".secret")

	body, err := sonic.Marshal(gateway.Session{
		Version: 1, ID: "sign-in", Issuer: origin, ClientID: gateway.HepClient, RefreshToken: "rt-1",
		Subject: "user", Workspace: renewalWorkspace,
	})
	if err != nil {
		t.Fatal(err)
	}

	if _, err = r.store.SaveFile(r.name, body); err != nil {
		t.Fatal(err)
	}

	return r, source.Environ()
}

// services are the issuer and Todo.
func (r *renewal) services(origin string) http.Handler {
	mux := http.NewServeMux()
	reply := func(w http.ResponseWriter, value any) {
		body, err := sonic.Marshal(value)
		if err != nil {
			r.t.Error(err)
		}

		w.Header().Set("Content-Type", "application/json")
		w.Write(body) //nolint:errcheck,gosec // The process may be gone, which the test then sees.
	}

	mux.HandleFunc("GET /.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		reply(w, map[string]string{
			"issuer": origin, "token_endpoint": origin + "/token",
			"device_authorization_endpoint": origin + "/device", "revocation_endpoint": origin + "/revoke",
		})
	})
	mux.HandleFunc("POST /token", func(w http.ResponseWriter, request *http.Request) {
		if request.FormValue("refresh_token") != "rt-1" {
			r.t.Errorf("hep presented the refresh token %q", request.FormValue("refresh_token"))
		}

		r.renewals.Add(1)

		r.asked <- struct{}{}

		<-r.release

		claims := fmt.Sprintf(`{"wid":%q,"exp":%d}`, renewalWorkspace, time.Now().Add(time.Hour).Unix())
		reply(w, map[string]any{
			"access_token": "e30." + base64.RawURLEncoding.EncodeToString([]byte(claims)) + ".sig",
			"token_type":   "Bearer", "expires_in": 3600, "refresh_token": "rt-2",
		})
	})
	mux.HandleFunc("GET /v1/ready", func(w http.ResponseWriter, _ *http.Request) {
		reply(w, map[string]any{"items": []any{}})
	})

	return mux
}

// startRenewal starts hep and waits until the issuer has its request. With
// nohup, hep starts with SIGHUP ignored.
func startRenewal(t *testing.T, nohup bool) *renewal {
	t.Helper()

	r, environ := newRenewal(t)
	r.start(environ, nohup)

	select {
	case <-r.asked:
	case <-r.done:
		t.Fatalf("hep ended before it renewed the sign-in: %v\n%s", r.result, r.stderr)
	}

	return r
}

func (r *renewal) start(environ []string, nohup bool) {
	r.t.Helper()

	self, err := os.Executable()
	if err != nil {
		r.t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	r.t.Cleanup(cancel)

	command := []string{self, "-test.run=^$"}
	if nohup {
		command = append([]string{"/bin/sh", "-c", `trap "" HUP; exec "$0" "$@"`}, command...)
	} else {
		// A child starts with the default for a signal its parent handles, also
		// when these tests run under nohup.
		handled := make(chan os.Signal, 1)

		signal.Notify(handled, syscall.SIGHUP)
		r.t.Cleanup(func() { signal.Stop(handled) })
	}

	read, write, err := os.Pipe()
	if err != nil {
		r.t.Fatal(err)
	}

	r.command = exec.CommandContext(ctx, command[0], command[1:]...) //nolint:gosec // G204: the test binary itself.
	r.command.Env, r.command.Stdout, r.command.Stderr = environ, write, r.stderr
	r.answers = bufio.NewReader(read)
	r.t.Cleanup(func() { read.Close() }) //nolint:errcheck,gosec // Only read from.

	if err = errors.Join(r.command.Start(), write.Close()); err != nil {
		r.t.Fatal(err)
	}

	go func() {
		r.result = r.command.Wait()
		close(r.done)
	}()
}

// send sends each signal once the one before has arrived.
func (r *renewal) send(signals ...syscall.Signal) {
	r.t.Helper()

	for _, s := range signals {
		// Of two pending signals the lower number arrives first, on Linux and
		// macOS: SIGWINCH is above every signal sent here.
		for _, next := range []syscall.Signal{s, syscall.SIGWINCH} {
			if err := r.command.Process.Signal(next); err != nil && !errors.Is(err, os.ErrProcessDone) {
				r.t.Fatal(err)
			}
		}

		if _, err := r.answers.ReadString('\n'); err != nil && !errors.Is(err, io.EOF) {
			r.t.Fatal(err)
		}
	}
}

// stored is the refresh token of the stored sign-in.
func (r *renewal) stored() string {
	r.t.Helper()

	body, _, err := r.store.Load(r.name)
	if err != nil {
		r.t.Fatal(err)
	}

	var session gateway.Session
	if err = sonic.Unmarshal(body, &session); err != nil {
		r.t.Fatal(err)
	}

	return session.RefreshToken
}

// TestHangupKeepsTheRenewedSignIn: a program that quits, or a terminal that
// closes, can send SIGHUP with SIGTERM or twice. hep still stores the token
// the issuer gives it: the old one is spent, so losing the new one would sign
// the person out.
func TestHangupKeepsTheRenewedSignIn(t *testing.T) {
	t.Parallel()

	for name, signals := range map[string][]syscall.Signal{
		"SIGHUP":              {syscall.SIGHUP},
		"SIGHUP twice":        {syscall.SIGHUP, syscall.SIGHUP},
		"SIGTERM then SIGHUP": {syscall.SIGTERM, syscall.SIGHUP},
		"SIGHUP then SIGTERM": {syscall.SIGHUP, syscall.SIGTERM},
		"SIGINT then SIGHUP":  {syscall.SIGINT, syscall.SIGHUP},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			r := startRenewal(t, false)
			r.send(signals...)
			close(r.release)
			<-r.done

			if !interrupted(r.result) {
				t.Errorf("hep ended with %v, want exit %d\n%s", r.result, exit.Interrupted, r.stderr)
			}

			if stored := r.stored(); stored != "rt-2" || r.renewals.Load() != 1 {
				t.Errorf("after %d renewals the stored token is %s, want the renewed one", r.renewals.Load(), stored)
			}
		})
	}
}

// TestRepeatedStopEndsHepAtOnce: asking twice still ends hep while the issuer
// has not answered. A SIGHUP is not one of the two.
func TestRepeatedStopEndsHepAtOnce(t *testing.T) {
	t.Parallel()

	for name, signals := range map[string][]syscall.Signal{
		"SIGINT twice":              {syscall.SIGINT, syscall.SIGINT},
		"SIGTERM twice":             {syscall.SIGTERM, syscall.SIGTERM},
		"SIGHUP then SIGTERM twice": {syscall.SIGHUP, syscall.SIGTERM, syscall.SIGTERM},
		"SIGTERM around SIGHUP":     {syscall.SIGTERM, syscall.SIGHUP, syscall.SIGTERM},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			r := startRenewal(t, false)
			defer close(r.release)

			r.send(signals...)

			// hep gives up on this issuer after 10 seconds by itself.
			select {
			case <-r.done:
			case <-time.After(8 * time.Second):
				t.Fatal("hep still waits for the issuer")
			}

			if !interrupted(r.result) {
				t.Errorf("hep ended with %v, want exit %d\n%s", r.result, exit.Interrupted, r.stderr)
			}
		})
	}
}

// TestNohupIgnoresHangup: with SIGHUP ignored from the start, as under nohup,
// it does not stop the command.
func TestNohupIgnoresHangup(t *testing.T) {
	t.Parallel()

	r := startRenewal(t, true)
	r.send(syscall.SIGHUP, syscall.SIGHUP)
	close(r.release)
	<-r.done

	if r.result != nil || r.stored() != "rt-2" {
		t.Errorf("hep under nohup ended with %v, stored %s\n%s", r.result, r.stored(), r.stderr)
	}
}

// TestRenewalHasNoOtherSignIn: without the test's own sign-in the same process
// is signed out and asks nobody. It has no other store to read one from.
func TestRenewalHasNoOtherSignIn(t *testing.T) {
	t.Parallel()

	r, environ := newRenewal(t)
	close(r.release)

	if err := os.Remove(r.file); err != nil {
		t.Fatal(err)
	}

	r.start(environ, false)
	<-r.done

	exitErr, ok := errors.AsType[*exec.ExitError](r.result)
	if !ok || exitErr.ExitCode() != int(exit.Auth) || r.renewals.Load() != 0 {
		t.Errorf("hep without a sign-in ended with %v after %d renewals\n%s", r.result, r.renewals.Load(), r.stderr)
	}
}
