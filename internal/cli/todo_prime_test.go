package cli_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/hepdevorg/hep-cli/internal/cli"
	"github.com/hepdevorg/hep-cli/internal/exit"
)

type brokenWriter struct{}

func (brokenWriter) Write([]byte) (int, error) { return 0, errors.New("closed") }

// todoBriefs answers each brief with the next cursor and records the queries.
func todoBriefs(queries *[]string) todoRoundTripFunc {
	return func(request *http.Request) (*http.Response, error) {
		*queries = append(*queries, request.URL.RawQuery)

		return todoTestResponse(http.StatusOK, `{"loop":"Work.","cursor":`+strconv.Itoa(40+len(*queries))+`}`), nil
	}
}

func todoCursorFiles(t *testing.T, env *cli.Env) []string {
	t.Helper()

	files, err := filepath.Glob(filepath.Join(env.Source["HOME"], ".local", "state", "hep", "todo", "*.json"))
	if err != nil {
		t.Fatal(err)
	}

	return files
}

func TestTodoPrimeSendsTheStoredCursor(t *testing.T) {
	t.Parallel()

	var queries []string

	env := todoTestEnv(t, todoBriefs(&queries))
	prime := func(want string, args ...string) {
		t.Helper()

		stdout, stderr, code := runTodoEnv(env, "", append([]string{"todo", "prime"}, args...)...)
		if got := queries[len(queries)-1]; code != 0 || stdout == "" || stderr != "" || got != want {
			t.Fatalf("exit=%d, stdout=%q, stderr=%q, query=%q, want %q", code, stdout, stderr, got, want)
		}
	}

	prime("")
	prime("cursor=41", "--json")
	prime("cursor=42&hook=true", "--hook")

	// Output that could not be written is told again.
	broken := *env
	broken.Stdout, broken.Stderr = brokenWriter{}, brokenWriter{}

	if code := cli.Execute(
		context.Background(),
		&broken,
		[]string{"--qa", "todo", "prime"},
	); code != int(
		exit.Failure,
	) {
		t.Fatalf("an unwritten brief exited %d", code)
	}

	if code := cli.Execute(context.Background(), &broken, []string{"--qa", "todo", "prime", "--hook"}); code != 0 {
		t.Fatalf("an unwritten hook brief exited %d", code)
	}

	prime("cursor=43")

	// Another environment and another key have their own news.
	prime("", "--env", "prod")

	env.Source["HEP_TODO_API_KEY"] = scopedKey("b")

	prime("")

	files := todoCursorFiles(t, env)
	if len(files) != 3 {
		t.Fatalf("cursor files = %v, want 3", files)
	}

	for path, want := range map[string]fs.FileMode{files[0]: 0o600, filepath.Dir(files[0]): 0o700 | fs.ModeDir} {
		if info, err := os.Lstat(path); err != nil || info.Mode() != want {
			t.Errorf("%s: %v (%v), want mode %v", path, info, err, want)
		}
	}

	for _, file := range files {
		if strings.Contains(file, scopedKey("a")[4:20]) || strings.Contains(file, scopedKey("b")[4:20]) {
			t.Error("a cursor file's name holds the key")
		}
	}
}

func TestTodoPrimeStartsOverFromAnUnreadableCursor(t *testing.T) {
	t.Parallel()

	var queries []string

	env := todoTestEnv(t, todoBriefs(&queries))
	if _, _, code := runTodoEnv(env, "", "todo", "prime"); code != 0 {
		t.Fatalf("prime exited %d", code)
	}

	if err := os.WriteFile(todoCursorFiles(t, env)[0], []byte("not JSON"), 0o600); err != nil {
		t.Fatal(err)
	}

	stdout, stderr, code := runTodoEnv(env, "", "todo", "prime")
	if code != 0 || stdout == "" || !strings.Contains(stderr, "tells no news") || queries[1] != "" {
		t.Fatalf("exit=%d, stdout=%q, stderr=%q, queries=%q", code, stdout, stderr, queries)
	}

	if _, stderr, code = runTodoEnv(env, "", "todo", "prime"); code != 0 || stderr != "" || queries[2] != "cursor=42" {
		t.Fatalf("exit=%d, stderr=%q, queries=%q", code, stderr, queries)
	}
}

// Sessions starting together take turns: a prime waits for the cursor, a hook
// prints at once and leaves it alone.
func TestTodoPrimeTakesTurns(t *testing.T) {
	t.Parallel()

	var queries []string

	env := todoTestEnv(t, todoBriefs(&queries))
	if _, _, code := runTodoEnv(env, "", "todo", "prime"); code != 0 {
		t.Fatalf("prime exited %d", code)
	}

	path := todoCursorFiles(t, env)[0]

	lock, err := os.OpenFile(path+".lock", os.O_RDWR|os.O_CREATE, 0o600) //nolint:gosec // G304: a fixture home.
	if err != nil {
		t.Fatal(err)
	}

	defer func() {
		if err := lock.Close(); err != nil {
			t.Error(err)
		}
	}()

	if err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}

	stdout, stderr, code := runTodoEnv(env, "", "todo", "prime", "--hook")
	if code != 0 || stdout == "" || stderr != "" || queries[1] != "cursor=41&hook=true" {
		t.Fatalf("exit=%d, stdout=%q, stderr=%q, queries=%q", code, stdout, stderr, queries)
	}

	stored := func(want string) {
		t.Helper()

		body, err := os.ReadFile(path) //nolint:gosec // G304: a fixture home.
		if err != nil || string(body) != want {
			t.Fatalf("the stored cursor is %s (%v), want %s", body, err, want)
		}
	}

	stored(`{"cursor":41}`)

	waited := make(chan int, 1)

	go func() {
		_, _, code := runTodoEnv(env, "", "todo", "prime")
		waited <- code
	}()

	select {
	case code = <-waited:
		t.Fatalf("prime did not wait for the cursor (exit %d)", code)
	case <-time.After(100 * time.Millisecond):
	}

	if err = os.WriteFile(path, []byte(`{"cursor":60}`), 0o600); err != nil {
		t.Fatal(err)
	}

	if err = syscall.Flock(int(lock.Fd()), syscall.LOCK_UN); err != nil {
		t.Fatal(err)
	}

	if code = <-waited; code != 0 || queries[2] != "cursor=60" {
		t.Fatalf("exit=%d, queries=%q", code, queries)
	}

	// That brief answered 43: a cursor never moves back.
	stored(`{"cursor":60}`)
}

func TestTodoPrimeHookKeepsTheOverrideNotice(t *testing.T) {
	t.Parallel()

	const notice = "hep: HEP_TODO_API_URL overrides hepos Todo API with https://api.todo.custom.example\n"

	var queries []string

	env := todoTestEnv(t, todoBriefs(&queries))
	env.Source["HEP_TODO_API_URL"] = "https://api.todo.custom.example"

	stdout, stderr, code := runTodoEnv(env, "", "todo", "prime", "--hook")
	if code != 0 || stdout == "" || stderr != notice {
		t.Fatalf("exit=%d, stdout=%q, stderr=%q, want %q", code, stdout, stderr, notice)
	}

	env = todoTestEnv(t, func(*http.Request) (*http.Response, error) { return nil, errors.New("offline") })
	env.Source["HEP_TODO_API_URL"] = "https://api.todo.custom.example"

	if stdout, stderr, code = runTodoEnv(
		env,
		"",
		"todo",
		"prime",
		"--hook",
	); code != 0 || stdout != "" ||
		stderr != "" {
		t.Fatalf("exit=%d, stdout=%q, stderr=%q", code, stdout, stderr)
	}
}

// stuckWriter blocks until release, as a pipe nobody reads does.
type stuckWriter struct{ release <-chan struct{} }

func (w stuckWriter) Write([]byte) (int, error) {
	<-w.release

	return 0, errors.New("closed")
}

func TestTodoPrimeHookEndsWhateverIsStuck(t *testing.T) {
	t.Parallel()

	ends := func(t *testing.T, env *cli.Env, out io.Writer) {
		t.Helper()

		var errs bytes.Buffer

		run := *env
		run.Stdin, run.Stdout, run.Stderr = strings.NewReader(""), out, &errs
		ended := make(chan int, 1)

		go func() { ended <- cli.Execute(context.Background(), &run, []string{"--qa", "todo", "prime", "--hook"}) }()

		select {
		case code := <-ended:
			if code != 0 || errs.Len() != 0 {
				t.Fatalf("exit=%d, stderr=%q", code, errs.String())
			}
		case <-time.After(5 * time.Second):
			t.Fatal("the hook did not end")
		}
	}

	t.Run("refresh", func(t *testing.T) {
		t.Parallel()

		release := make(chan struct{})
		defer close(release)

		// The transport ignores its context, as an OS credential store does.
		env := todoSignedInEnv(t, memRing{secrets: map[string]string{}}, func() (*http.Response, error) {
			<-release

			return nil, errors.New("closed")
		})
		env.Todo.HookTimeout, env.Todo.HookLimit = 50*time.Millisecond, 200*time.Millisecond

		var out bytes.Buffer

		ends(t, env, &out)

		if out.Len() != 0 {
			t.Fatalf("stdout=%q", out.String())
		}
	})

	t.Run("output", func(t *testing.T) {
		t.Parallel()

		release := make(chan struct{})
		defer close(release)

		var queries []string

		env := todoTestEnv(t, todoBriefs(&queries))
		env.Todo.HookLimit = 200 * time.Millisecond
		ends(t, env, stuckWriter{release})
	})
}

func TestTodoPrimeHookLetsARefreshFinish(t *testing.T) {
	t.Parallel()

	ring := memRing{secrets: map[string]string{}}
	env := todoSignedInEnv(t, ring, func() (*http.Response, error) {
		<-time.After(1200 * time.Millisecond)

		return todoAuthReply(http.StatusOK, `{"access_token":"`+todoAccess+`","refresh_token":"`+todoRotated+
			`","token_type":"Bearer","expires_in":300}`), nil
	})
	// Long enough for the refresh to begin on a busy machine.
	env.Todo.HookTimeout = time.Second

	if code, output := runTodoAuthCLI(env, "todo", "prime", "--hook"); code != 0 || output != "" {
		t.Fatalf("exit=%d, output=%q", code, output)
	}

	for _, secret := range ring.secrets {
		if strings.Contains(secret, todoRotated) {
			return
		}
	}

	t.Fatal("the rotated sign-in was not stored")
}

// todoSignedInEnv is signed in; refresh answers its token refreshes and the
// API refuses every request.
func todoSignedInEnv(t *testing.T, ring memRing, refresh func() (*http.Response, error)) *cli.Env {
	t.Helper()

	env := todoAuthEnv(t, ring, func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "api.todo.test" {
			return nil, errors.New("offline")
		}

		if r.URL.Path != "/token" {
			return todoAuthFixtureReply(r), nil
		}

		if err := r.ParseForm(); err != nil {
			return nil, err
		}

		if r.Form.Get("grant_type") == "refresh_token" {
			return refresh()
		}

		return todoAuthReply(http.StatusOK, `{"access_token":"`+accountAccess+`","refresh_token":"`+initialRefresh+
			`","token_type":"Bearer","expires_in":300}`), nil
	})

	if code, output := runTodoAuthCLI(env, "login", "--json"); code != 0 {
		t.Fatalf("login: exit=%d, output=%q", code, output)
	}

	return env
}

func TestTodoPrimeFollowsTheSignIn(t *testing.T) {
	t.Parallel()

	var queries []string

	ring := memRing{secrets: map[string]string{}}
	env := todoAuthEnv(t, ring, func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "api.todo.test" {
			return todoBriefs(&queries)(r)
		}

		if r.URL.Path != "/token" {
			return todoAuthFixtureReply(r), nil
		}

		if err := r.ParseForm(); err != nil {
			return nil, err
		}

		access := accountAccess
		if r.Form.Get("grant_type") == "refresh_token" {
			access = todoAccess
		}

		return todoAuthReply(http.StatusOK, `{"access_token":"`+access+`","refresh_token":"`+initialRefresh+
			`","token_type":"Bearer","expires_in":300}`), nil
	})

	// Without a sign-in the hook asks nobody and says nothing.
	if code, output := runTodoAuthCLI(env, "todo", "prime", "--hook"); code != 0 || output != "" || len(queries) != 0 {
		t.Fatalf("signed out: exit=%d, output=%q, queries=%q", code, output, queries)
	}

	if code, output := runTodoAuthCLI(
		env,
		"todo",
		"prime",
	); code != int(exit.Auth) ||
		!strings.Contains(output, "hep login") {
		t.Fatalf("signed out: exit=%d, output=%q", code, output)
	}

	if code, output := runTodoAuthCLI(env, "login", "--json"); code != 0 {
		t.Fatalf("login: exit=%d, output=%q", code, output)
	}

	for _, args := range [][]string{{"todo", "prime", "--hook"}, {"todo", "prime"}} {
		if code, output := runTodoAuthCLI(env, args...); code != 0 || !strings.Contains(output, "Work loop: Work.") {
			t.Fatalf("%v: exit=%d, output=%q", args, code, output)
		}
	}

	if len(queries) != 2 || queries[0] != "hook=true" || queries[1] != "cursor=41" {
		t.Fatalf("queries = %q", queries)
	}
}

func TestTodoPrimeHookStaysSilent(t *testing.T) {
	t.Parallel()

	refuse := func(status int, body string) todoRoundTripFunc {
		return func(*http.Request) (*http.Response, error) { return todoTestResponse(status, body), nil }
	}

	for _, test := range []struct {
		name, key string
		handler   todoRoundTripFunc
	}{
		{"not active", "", refuse(http.StatusForbidden, `{"code":"product_inactive"}`)},
		{"key refused", "", refuse(http.StatusUnauthorized, `{"code":"authentication_required"}`)},
		{"API failure", "", refuse(http.StatusInternalServerError, `{}`)},
		{"not a brief", "", refuse(http.StatusOK, `<html>`)},
		{"no connection", "", func(*http.Request) (*http.Response, error) { return nil, errors.New("offline") }},
		{"slow API", "", func(request *http.Request) (*http.Response, error) {
			<-request.Context().Done()

			return nil, request.Context().Err()
		}},
		{"malformed key", "not-a-key", refuse(http.StatusOK, `{}`)},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			env := todoTestEnv(t, test.handler)
			if test.name == "slow API" {
				env.Todo.HookTimeout = 50 * time.Millisecond
			}

			if test.key != "" {
				env.Source["HEP_TODO_API_KEY"] = test.key
			}

			for _, args := range [][]string{{"todo", "prime", "--hook"}, {"todo", "prime", "--hook", "--json"}} {
				stdout, stderr, code := runTodoEnv(env, "", args...)
				if code != 0 || stdout != "" || stderr != "" {
					t.Fatalf("exit=%d, stdout=%q, stderr=%q", code, stdout, stderr)
				}
			}

			if files := todoCursorFiles(t, env); len(files) != 0 {
				t.Fatalf("a brief that was not printed kept a cursor: %v", files)
			}
		})
	}
}

// A credential store that hangs (a locked keychain) takes no context.
func TestTodoPrimeHookDoesNotWaitForTheCredentialStore(t *testing.T) {
	t.Parallel()

	release := make(chan struct{})
	defer close(release)

	env := todoTestEnv(t, func(*http.Request) (*http.Response, error) { return nil, errors.New("offline") })
	delete(env.Source, "HEP_TODO_API_KEY")

	env.Keyring = memRing{secrets: map[string]string{}, get: func(string) { <-release }}
	env.Todo.HookTimeout = 50 * time.Millisecond

	if stdout, stderr, code := runTodoEnv(
		env,
		"",
		"todo",
		"prime",
		"--hook",
	); code != 0 || stdout != "" ||
		stderr != "" {
		t.Fatalf("exit=%d, stdout=%q, stderr=%q", code, stdout, stderr)
	}
}

func TestTodoPrimeText(t *testing.T) {
	t.Parallel()

	const (
		body = `{"workspace":{"id":"w1","key":"TODO"},"actor":{"principal":"key:2","credential":"automation_key",` +
			`"role":"member","grants":["todo.read","todo.claim_tasks"]},` +
			`"claims":[{"id":"TODO-1","title":"Fix\u001b[2J","expires_at":"2026-12-21T16:00:00Z"}],` +
			`"lost":[{"id":"TODO-2","title":"Gone","reason":"reclaimed","at":"2026-12-21T09:00:00Z"}],` +
			`"answered":[{"decision":"TODO-4","question":"Which?","answer":"other","label":"Use both\u001b[2J",` +
			`"note":"Only QA"}],` +
			`"ready":[{"id":"TODO-3","title":"Next"}],"statuses":[{"name":"Open","category":"open"},` +
			`{"name":"Doing","category":"in_progress"}],"labels":["go","sql"],"loop":"Work only what you hold.",` +
			`"omitted":{"labels":3,"claims":1},"more":true,"cursor":41}`
		want = "hepos Todo workspace: TODO (w1)\nYou are: key:2 (automation_key)\nRole: member\n" +
			"Grants: todo.read, todo.claim_tasks\nYou hold: TODO-1  Fix\\x1b[2J (lease expires 2026-12-21T16:00:00Z)\n" +
			"You lost: TODO-2  Gone (reclaimed at 2026-12-21T09:00:00Z)\nAnswer TODO-4: Which? — other (Use both\\x1b[2J)\n" +
			"  Note: Only QA\n" +
			"Ready: TODO-3  Next\nStatuses: Open (open), Doing (in_progress)\nLabels: go, sql\n" +
			"Left out: 1 more claims\nLeft out: 3 more labels\nWork loop: Work only what you hold.\n" +
			"There is more news: run `hep todo prime --env qa` again.\n"
	)

	stdout, stderr, code := runTodo(t, "", func(*http.Request) (*http.Response, error) {
		return todoTestResponse(http.StatusOK, body), nil
	}, "todo", "prime")
	if code != 0 || stderr != "" || stdout != want {
		t.Fatalf("exit=%d, stderr=%q, stdout:\n%s\nwant:\n%s", code, stderr, stdout, want)
	}
}
