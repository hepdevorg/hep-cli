package cli_test

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
	"golang.org/x/term"

	"github.com/hepdevorg/hep-cli/internal/cli"
	"github.com/hepdevorg/hep-cli/internal/exit"
)

func TestChatTUIRequiresWorkspaceAndTerminal(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		code exit.Code
		want string
	}{
		{"missing workspace", nil, exit.Usage, "select a workspace explicitly"},
		{"redirected", []string{"--workspace", chatWorkspace}, exit.Blocked, "interactive ANSI terminal"},
		{"JSON", []string{"--workspace", chatWorkspace, "--json"}, exit.Usage, "does not support --json"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newChatFixture(t)

			got := f.runContext(t.Context(), tc.code, "", append([]string{"tui", "--env", "qa"}, tc.args...)...)
			if !strings.Contains(got, tc.want) {
				t.Errorf("want %q, got %q", tc.want, got)
			}
		})
	}
}

func TestChatTUIInPTY(t *testing.T) {
	f := newChatFixture(t)
	f.selected(exit.OK, "", "login", "--env", "qa")

	const archivedID = "20000000-0000-4000-8000-000000000002"

	const historyPath = "/v1/channels/" + chatChannelID + "/posts"

	const archivedPath = "/v1/channels/" + archivedID + "/posts"

	const newPostID = "40000000-0000-4000-8000-000000000002"

	const replyID = "40000000-0000-4000-8000-000000000003"

	var rootWrites, replyWrites [][]byte

	f.api = func(r *http.Request) *http.Response {
		if r.Method == http.MethodPost {
			body, err := io.ReadAll(r.Body)
			if err != nil {
				t.Error(err)
			}

			switch r.URL.Path {
			case historyPath:
				rootWrites = append(rootWrites, body)
				return approvalsAuthReply(http.StatusCreated, `{"id":"`+newPostID+`","body":"new post"}`)
			case chatThreadAPI:
				replyWrites = append(replyWrites, body)
				if len(replyWrites) == 1 {
					return approvalsAuthReply(http.StatusServiceUnavailable, `{"ignored":"fixture lost the receipt"}`)
				}
			default:
				t.Errorf("unexpected write to %s", r.URL.Path)
			}

			return approvalsAuthReply(http.StatusCreated, `{"id":"`+replyID+`","body":"hello\nworld"}`)
		}

		cursor := r.URL.Query().Get("cursor")

		switch r.URL.Path {
		case "/v1/channels":
			if cursor == "more+channels" {
				return approvalsAuthReply(http.StatusOK, `{"items":[`+
					`{"id":"`+archivedID+`","repository":{"full_name":"example/archive","can_write":true,"archived":true}}]}`)
			}

			return approvalsAuthReply(http.StatusOK, `{"items":[`+
				`{"id":"`+chatChannelID+`","repository":{"full_name":"example/active","can_write":false}}],`+
				`"next_cursor":"more+channels"}`)
		case historyPath:
			if cursor == "older-posts" {
				return approvalsAuthReply(http.StatusOK, `{"items":[{"id":"`+chatPostID+`","body":"Earlier post"}]}`)
			}

			return approvalsAuthReply(http.StatusOK, `{"items":[{"id":"`+chatThreadID+`","body":"A real root"}],`+
				`"next_cursor":"older-posts"}`)
		case archivedPath:
			return approvalsAuthReply(http.StatusOK, `{"items":[{"id":"`+chatPostID+`","body":"Retained history"}]}`)
		case chatThreadAPI:
			if cursor == "older-replies" {
				return approvalsAuthReply(http.StatusOK, `{"root":{"id":"`+chatThreadID+`","body":"A real root"},`+
					`"items":[{"id":"30000000-0000-4000-8000-000000000013","body":"Earlier reply"}]}`)
			}

			return approvalsAuthReply(http.StatusOK, `{"root":{"id":"`+chatThreadID+`","body":"A real root"},`+
				`"items":[{"id":"`+chatPostID+`","body":"Remote \u001b[2J sequence",`+
				`"device_name":"build-agent","author_login":"dev"}],"next_cursor":"older-replies"}`)
		default:
			t.Errorf("unexpected Chat path %s", r.URL.Path)
			return approvalsAuthReply(http.StatusNotFound, `{}`)
		}
	}

	pty := openChatPTY(t)

	before, err := term.GetState(int(pty.slave.Fd()))
	if err != nil {
		t.Fatal(err)
	}

	done := pty.start(f)

	pty.expect("example/active")
	pty.send("\x1b[B\r")
	pty.expect("example/archive")
	pty.send("\r")
	pty.expect("Retained history")
	pty.send("c\x13")
	pty.expect("Archived: read-only")
	pty.send("\x1b")
	pty.expect("Repository channels")
	pty.send("\x1b[A\r")
	pty.expect("A real root")
	pty.send("\x1b[B\r")
	pty.expect("Earlier post")
	pty.send("\x1b[Acnew post\x13")
	pty.expect("Posted to channel")
	pty.send("\x1b[B\r")
	pty.expect("build-agent")
	pty.expect(`Remote \x1b[2J sequence`)
	pty.send("\x1b[B\x1b[B\r")
	pty.expect("Earlier reply")
	pty.send("c")
	pty.expect("Draft reply")
	pty.send("\x1b[20")
	pty.send("0~hello\rworld\x13\x03\x1b[201~")
	pty.expect("world")
	pty.send("\x13")
	pty.expect("chat returned HTTP 503")
	pty.expect("Ctrl-S retries the same message")
	pty.send("\x1b")
	pty.expect("Enter More")
	pty.send("c")
	pty.expect("world")
	pty.send("\x13")
	pty.expect("Reply posted")
	pty.send("\x03")

	pty.waitForQuit(done)

	after, err := term.GetState(int(pty.slave.Fd()))
	if err != nil || !reflect.DeepEqual(before, after) {
		t.Error("TUI did not restore terminal settings")
	}

	if len(rootWrites) != 1 || !bytes.Contains(rootWrites[0], []byte(`"body":"new post"`)) {
		t.Errorf("channel draft went to the wrong target or was not preserved: %q", rootWrites)
	}

	if len(replyWrites) != 2 || !bytes.Equal(replyWrites[0], replyWrites[1]) ||
		!bytes.Contains(replyWrites[0], []byte(`"body":"hello\nworld"`)) {
		t.Errorf("retry did not keep the exact draft and request ID, or pasted keys sent a reply: %q", replyWrites)
	}
}

func TestChatTUIQuitCancelsInFlightPost(t *testing.T) {
	f := newChatFixture(t)
	f.selected(exit.OK, "", "login", "--env", "qa")

	started := make(chan struct{})

	f.api = func(r *http.Request) *http.Response {
		switch r.Method + " " + r.URL.Path {
		case "GET /v1/channels":
			return approvalsAuthReply(http.StatusOK,
				`{"items":[{"id":"`+chatChannelID+`","repository":{"full_name":"example/active","can_write":true}}]}`)
		case "GET /v1/channels/" + chatChannelID + "/posts":
			return approvalsAuthReply(http.StatusOK, `{"items":[]}`)
		case "POST /v1/channels/" + chatChannelID + "/posts":
			close(started)
			<-r.Context().Done()

			return approvalsAuthReply(http.StatusServiceUnavailable, `{}`)
		default:
			t.Errorf("unexpected Chat path %s", r.URL.Path)
			return approvalsAuthReply(http.StatusNotFound, `{}`)
		}
	}

	pty := openChatPTY(t)
	done := pty.start(f)
	pty.expect("example/active")
	pty.send("\r")
	pty.expect("No channel posts yet")
	pty.send("cprivate draft\x13")
	pty.expect("Sending…")

	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("Chat did not receive the send")
	}

	pty.send("\x03")
	pty.waitForQuit(done)
	pty.expect("\x1b[?1049l")
	pty.expect("Chat send not confirmed")
	pty.expect("hep chat post " + chatChannelID + " --env qa --workspace " + chatWorkspace + " --request-id ")
	pty.expect(" --stdin")
}

func TestChatTUIRecoversArchivedReplyInServerOrder(t *testing.T) {
	f := newChatFixture(t)
	f.selected(exit.OK, "", "login", "--env", "qa")

	const recovered = `{"id":"30000000-0000-4000-8000-000000000011","body":"Recovered old reply"}`

	const threadRoot = `{"root":{"id":"` + chatThreadID + `","body":"Thread root"},"items":[`

	var writes [][]byte

	f.api = func(r *http.Request) *http.Response {
		switch r.Method + " " + r.URL.Path {
		case "GET /v1/channels":
			return approvalsAuthReply(http.StatusOK, fmt.Sprintf(`{"items":[{"id":%q,`+
				`"repository":{"full_name":"example/repo","archived":%t}}]}`, chatChannelID, len(writes) != 0))
		case "GET /v1/channels/" + chatChannelID + "/posts":
			return approvalsAuthReply(http.StatusOK, `{"items":[{"id":"`+chatThreadID+`","body":"Thread root"}]}`)
		case "GET " + chatThreadAPI:
			switch {
			case len(writes) == 0:
				return approvalsAuthReply(http.StatusOK, threadRoot+
					`{"id":"30000000-0000-4000-8000-000000000014","body":"First historical reply"}]}`)
			case r.URL.Query().Get("cursor") == "older":
				return approvalsAuthReply(http.StatusOK, threadRoot+recovered+
					`,{"id":"30000000-0000-4000-8000-000000000012","body":"Much older reply"}]}`)
			default:
				return approvalsAuthReply(http.StatusOK, threadRoot+
					`{"id":"30000000-0000-4000-8000-000000000010","body":"Most recent reply"},`+
					recovered+`],"next_cursor":"older"}`)
			}
		case "POST " + chatThreadAPI:
			body, err := io.ReadAll(r.Body)
			if err != nil {
				t.Error(err)
			}

			writes = append(writes, body)
			if len(writes) == 1 {
				return approvalsAuthReply(http.StatusServiceUnavailable, `{}`)
			}

			return approvalsAuthReply(http.StatusCreated, recovered)
		default:
			t.Errorf("unexpected Chat route: %s %s", r.Method, r.URL.Path)
			return approvalsAuthReply(http.StatusNotFound, `{}`)
		}
	}

	pty := openChatPTY(t)
	done := pty.start(f)
	pty.expect("example/repo")
	pty.send("\r")
	pty.expect("> Unknown author: Thread root")
	pty.send("\r")
	pty.expect("First historical reply")
	pty.send("cRecovered old reply\x13")
	pty.expect("chat returned HTTP 503")
	pty.expect("Ctrl-S retries the same message")
	pty.send("\x1b")
	pty.expect("Enter More")
	pty.send("\x1b")
	pty.expect("Channel / example/repo")
	pty.send("\x1b")
	pty.expect("Repository channels")
	pty.send("r")
	pty.expect("example/repo [archived]")
	pty.send("\r")
	pty.expect("> Unknown author: Thread root")
	pty.send("\r")
	pty.expect("Most recent reply")
	pty.expect("C Resume")
	pty.send("cignored edit\x13")

	rows := lastChatPTYFrame(pty.expect("Reply posted"))

	recent, recoveredRow := strings.Index(
		rows,
		"Most recent reply",
	), strings.Index(
		rows,
		"> Unknown author: Recovered old reply",
	)
	if recent < 0 || recoveredRow <= recent {
		t.Errorf("replayed receipt moved ahead of newer replies: %q", rows)
	}

	pty.send("\x1b[B\r")

	rows = lastChatPTYFrame(pty.expect("Much older reply"))
	if count := strings.Count(rows, "Recovered old reply"); count != 1 {
		t.Errorf("expected one recovered row after paging, got %d in %q", count, rows)
	}

	pty.send("cblocked\x13")
	pty.expect("Archived: read-only")
	pty.send("\x03")
	pty.waitForQuit(done)

	if len(writes) != 2 || !bytes.Equal(writes[0], writes[1]) {
		t.Errorf("an archived channel allowed a new send or changed the retry: %q", writes)
	}
}

func TestChatTUIEscapeCancelsReadAndRestoresSelection(t *testing.T) {
	f := newChatFixture(t)
	f.selected(exit.OK, "", "login", "--env", "qa")

	started := make(chan struct{})
	cancelled := make(chan struct{})

	f.api = func(r *http.Request) *http.Response {
		switch r.URL.Path {
		case "/v1/channels":
			return approvalsAuthReply(http.StatusOK,
				`{"items":[{"id":"`+chatChannelID+`","repository":{"full_name":"example/repo"}}]}`)
		case "/v1/channels/" + chatChannelID + "/posts":
			return approvalsAuthReply(http.StatusOK, `{"items":[`+
				`{"id":"`+chatPostID+`","body":"First post"},`+
				`{"id":"`+chatThreadID+`","body":"Selected root"}]}`)
		case chatThreadAPI:
			close(started)
			<-r.Context().Done()
			close(cancelled)

			return approvalsAuthReply(http.StatusBadRequest, `{}`)
		default:
			t.Errorf("unexpected Chat read: %s", r.URL.Path)
			return approvalsAuthReply(http.StatusNotFound, `{}`)
		}
	}

	pty := openChatPTY(t)
	done := pty.start(f)
	pty.expect("example/repo")
	pty.send("\r")
	pty.expect("Selected root")
	pty.send("\x1b[B\r")
	pty.expect("Loading thread")

	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("Chat did not receive the thread read")
	}

	pty.send("\x1b")
	pty.expect("Channel / example/repo")
	pty.expect("> Unknown author: Selected root")

	select {
	case <-cancelled:
	case <-time.After(3 * time.Second):
		t.Fatal("Esc did not cancel the thread read")
	}

	pty.send("\x03")
	pty.waitForQuit(done)
}

func lastChatPTYFrame(output string) string {
	const start = "\x1b[H\x1b[J"
	if i := strings.LastIndex(output, start); i >= 0 {
		return output[i+len(start):]
	}

	return output
}

func TestChatTUIExitRestoresScreenAfterOutputResumes(t *testing.T) {
	f := newChatShutdownFixture(t)
	pty := openChatPTY(t)
	before := pty.termState()
	done := pty.start(f)
	pty.expect("No readable repository channels")
	resume := pty.pauseOutput()
	pty.send("\x03")

	// Observe cooked mode while writes are still stopped. A short drain
	// grace gives the already-restored terminal time to resume output.
	pty.waitForTermState(before)

	select {
	case code := <-done:
		t.Fatalf("TUI exited before stalled output could resume: exit %d", code)
	case <-time.After(25 * time.Millisecond):
	}

	pty.send("during screen reset\n")

	resume()
	pty.waitForQuit(done)
	pty.expect("\x1b[?1049l")
	pty.expectInputFlushed()
}

func TestChatTUIExitIsBoundedWhileOutputStaysStopped(t *testing.T) {
	for _, name := range []string{"shared stderr", "redirected stderr"} {
		t.Run(name, func(t *testing.T) {
			f := newChatShutdownFixture(t)
			pty := openChatPTY(t)
			before := pty.termState()

			var redirected bytes.Buffer

			var stderr io.Writer = pty.slave
			if name == "redirected stderr" {
				stderr = &redirected
			}

			done := pty.startWithStderr(f, stderr)
			pty.expect("No readable repository channels")
			pty.pauseOutput()
			pty.send("\x03")
			pty.waitForTermState(before)
			pty.send("during stalled reset\n")

			select {
			case code := <-done:
				if code != int(exit.Failure) {
					t.Errorf("stalled screen teardown returned exit %d, want failure", code)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("Ctrl-C blocked writing to a stalled terminal")
			}

			if !reflect.DeepEqual(pty.termState(), before) {
				t.Error("stalled screen teardown did not restore cooked mode")
			}

			pty.expectInputFlushed()

			if stderr == &redirected && !strings.Contains(redirected.String(), "hep: could not close the Chat screen") {
				t.Errorf("missing redirected teardown diagnostic: %q", redirected.String())
			}
		})
	}
}

func TestChatTUIFlushesInputWhileWaitingForCredentialRefresh(t *testing.T) {
	f := newChatShutdownFixture(t)
	f.api = func(*http.Request) *http.Response {
		return approvalsAuthReply(http.StatusUnauthorized, `{}`)
	}
	refreshStarted := make(chan struct{})
	releaseRefresh := make(chan struct{})
	released := false

	t.Cleanup(func() {
		if !released {
			close(releaseRefresh)
		}
	})

	f.env.Chat.HTTP.Transport = todoRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/oauth/token" {
			close(refreshStarted)
			<-releaseRefresh
		}

		return f.transport(r)
	})

	pty := openChatPTY(t)
	before := pty.termState()
	done := pty.start(f)

	select {
	case <-refreshStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("Chat never started token refresh")
	}

	pty.pauseOutput()
	pty.send("\x03")
	pty.waitForTermState(before)

	select {
	case <-done:
		t.Fatal("Chat exited before credential refresh completed")
	case <-time.After(350 * time.Millisecond):
	}

	pty.send("input after screen reset timed out\n")

	deadline := time.After(time.Second)

	poll := time.NewTicker(time.Millisecond)
	defer poll.Stop()

	for {
		queued, err := unix.IoctlGetInt(pty.slaveFD, unix.TIOCINQ)
		if err != nil {
			t.Fatal(err)
		}

		if queued != 0 {
			break
		}

		select {
		case <-poll.C:
		case <-deadline:
			t.Fatal("terminal did not queue cooked input")
		}
	}

	close(releaseRefresh)

	released = true

	select {
	case code := <-done:
		if code != int(exit.Failure) {
			t.Fatalf("stalled screen reset returned exit %d, want failure", code)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Chat did not return after credential refresh")
	}

	pty.expectInputFlushed()
}

func newChatShutdownFixture(t *testing.T) *chatFixture {
	t.Helper()
	f := newChatFixture(t)
	f.selected(exit.OK, "", "login", "--env", "qa")

	f.api = func(r *http.Request) *http.Response {
		if r.Method != http.MethodGet || r.URL.Path != "/v1/channels" {
			t.Errorf("unexpected Chat request: %s %s", r.Method, r.URL.Path)
		}

		return approvalsAuthReply(http.StatusOK, `{"items":[]}`)
	}

	return f
}

func (p *chatPTY) expectInputFlushed() {
	p.t.Helper()

	queued, err := unix.IoctlGetInt(p.slaveFD, unix.TIOCINQ)
	if err != nil {
		p.t.Fatal(err)
	}

	if queued != 0 {
		p.t.Fatalf("shell would inherit %d bytes of Chat input", queued)
	}
}

func (p *chatPTY) termState() *term.State {
	p.t.Helper()

	state, err := term.GetState(p.slaveFD)
	if err != nil {
		p.t.Fatal(err)
	}

	return state
}

func (p *chatPTY) waitForTermState(want *term.State) {
	p.t.Helper()

	poll := time.NewTicker(time.Millisecond)
	defer poll.Stop()

	deadline := time.After(500 * time.Millisecond)

	for !reflect.DeepEqual(p.termState(), want) {
		select {
		case <-poll.C:
		case <-deadline:
			p.t.Fatal("TUI did not restore cooked mode before resuming output")
		}
	}
}

func (p *chatPTY) pauseOutput() func() {
	p.t.Helper()

	if err := unix.IoctlSetInt(p.slaveFD, unix.TCXONC, unix.TCOOFF); err != nil {
		p.t.Fatal(err)
	}

	resume := func() {
		if err := unix.IoctlSetInt(p.slaveFD, unix.TCXONC, unix.TCOON); err != nil {
			p.t.Error(err)
		}
	}
	p.t.Cleanup(resume)

	return resume
}

func (p *chatPTY) start(f *chatFixture) <-chan int {
	p.t.Helper()

	return p.startWithStderr(f, p.slave)
}

func (p *chatPTY) startWithStderr(f *chatFixture, stderr io.Writer) <-chan int {
	p.t.Helper()

	f.env.Source["TERM"] = "xterm-256color"
	f.env.Stdin, f.env.Stdout, f.env.Stderr = p.slave, p.slave, stderr
	done := make(chan int, 1)

	go func() {
		done <- cli.Execute(p.t.Context(), &f.env, []string{"chat", "tui", "--env", "qa", "--workspace", chatWorkspace})
	}()

	return done
}

func (p *chatPTY) waitForQuit(done <-chan int) {
	p.t.Helper()

	select {
	case code := <-done:
		if code != int(exit.OK) {
			p.t.Errorf("TUI returned exit %d", code)
		}
	case <-time.After(3 * time.Second):
		p.t.Fatal("Ctrl-C did not leave the TUI")
	}
}

type chatPTY struct {
	t       *testing.T
	master  *os.File
	slave   *os.File
	slaveFD int // Calling File.Fd during a run can reset its nonblocking flag.
	buffer  []byte
}

func openChatPTY(t *testing.T) *chatPTY {
	t.Helper()

	master, err := os.OpenFile("/dev/ptmx", os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Skipf("no /dev/ptmx for a real terminal fixture: %v", err)
	}

	t.Cleanup(func() { closeChatPTY(t, master) })

	if err = unix.IoctlSetPointerInt(int(master.Fd()), unix.TIOCSPTLCK, 0); err != nil {
		t.Fatal(err)
	}

	n, err := unix.IoctlGetInt(int(master.Fd()), unix.TIOCGPTN)
	if err != nil {
		t.Fatal(err)
	}

	slave, err := os.OpenFile("/dev/pts/"+strconv.Itoa(n), os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { closeChatPTY(t, slave) })

	slaveFD := int(slave.Fd())
	if err = unix.IoctlSetWinsize(slaveFD, unix.TIOCSWINSZ, &unix.Winsize{Row: 30, Col: 100}); err != nil {
		t.Fatal(err)
	}

	return &chatPTY{t: t, master: master, slave: slave, slaveFD: slaveFD}
}

func closeChatPTY(t *testing.T, file *os.File) {
	t.Helper()

	if err := file.Close(); err != nil {
		t.Error(err)
	}
}

func (p *chatPTY) send(keys string) {
	p.t.Helper()

	if _, err := io.WriteString(p.master, keys); err != nil {
		p.t.Fatal(err)
	}
}

func (p *chatPTY) expect(want string) string {
	p.t.Helper()

	var buf [4096]byte

	fd := p.master.Fd()
	if fd > math.MaxInt32 {
		p.t.Fatal("PTY file descriptor exceeds poll range")
		return ""
	}

	deadline := time.Now().Add(3 * time.Second)
	poll := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}

	for {
		if i := bytes.Index(p.buffer, []byte(want)); i >= 0 {
			prefix := string(p.buffer[:i])

			p.buffer = p.buffer[i+len(want):]

			return prefix
		}

		timeout := time.Until(deadline).Milliseconds()
		if timeout <= 0 {
			p.t.Fatalf("terminal never showed %q; remaining output %q", want, p.buffer)
		}

		n, err := unix.Poll(poll, int(timeout))
		if errors.Is(err, unix.EINTR) || n == 0 {
			continue
		}

		if err != nil {
			p.t.Fatal(err)
		}

		count, err := p.master.Read(buf[:])
		if err != nil {
			p.t.Fatal(fmt.Errorf("read PTY while waiting for %q: %w", want, err))
		}

		p.buffer = append(p.buffer, buf[:count]...)
	}
}
