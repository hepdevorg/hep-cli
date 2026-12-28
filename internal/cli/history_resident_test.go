package cli_test

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/creack/pty"
	"golang.org/x/sys/unix"

	"github.com/hepdevorg/hep-cli/internal/daemon"
	"github.com/hepdevorg/hep-cli/internal/history"
)

// eventually waits for something another process does.
func eventually(t *testing.T, what string, done func() bool) {
	t.Helper()

	for end := time.Now().Add(time.Minute); !done(); {
		if time.Now().After(end) {
			t.Fatalf("it never came to this: %s", what)
		}

		<-time.After(10 * time.Millisecond)
	}
}

func (m *machine) messages(id string, from, n int) []string {
	lines := []string{header(id, "/src/shop")}
	for i := range n {
		lines = append(lines, person(fmt.Sprintf("a%d", from+i), fmt.Sprintf("kumquat number %d", from+i)))
	}

	return lines
}

// whole holds the history to be complete and undamaged.
func (m *machine) whole(messages int) {
	m.t.Helper()
	eventually(m.t, "everything is in", func() bool { return m.status().Complete })

	if check := m.sql("PRAGMA integrity_check"); !slices.Equal(check, []string{"ok"}) {
		m.t.Errorf("the database is damaged: %v", check)
	}

	m.sql("INSERT INTO word(word, rank) VALUES('integrity-check', 1)")

	if s := m.status(); s.Person != messages || s.Passages != messages || s.Pending != 0 || !s.Complete {
		m.t.Errorf("the history = %+v; want each of %d messages once, with its vector", s, messages)
	}
}

// Regression: closing the terminal, and with it the shell and its jobs, ends the
// reading that a command there began.
func TestHistoryBackgroundSurvivesTheTerminal(t *testing.T) {
	m := newMachine(t)
	m.program.Wait, m.program.Slow = 1, 1000
	m.save()
	m.transcript("s1", m.messages("s1", 0, 300)...)

	search := m.command("search", "kumquat")
	//nolint:gosec,noctx // G204: this test binary; its terminal's end ends it.
	shell := exec.Command("/bin/sh", "-c", `"$@"; sleep 60`, "sh", search.Path)
	shell.Args = append(shell.Args, search.Args[1:]...)
	shell.Env, shell.Dir = search.Env, search.Dir

	terminal, err := pty.Start(shell)
	if err != nil {
		t.Fatal(err)
	}

	eventually(
		t,
		"the background process works",
		func() bool { return m.pid() != 0 && strings.Contains(m.log(), "answered") },
	)

	if m.status().Complete {
		t.Fatal("everything is read already, so this shows nothing")
	}

	pid := m.pid()
	session, err := unix.Getsid(pid)

	if err != nil || session == shell.Process.Pid {
		t.Errorf("it is in the terminal's session: %d, %v", session, err)
	}

	if err = terminal.Close(); err != nil {
		t.Fatal(err)
	}

	if err = shell.Wait(); err == nil {
		t.Fatal("the shell outlived its terminal, so this shows nothing")
	}

	eventually(t, "everything is read", func() bool { return m.status().Complete })

	if m.pid() != pid {
		t.Errorf("the process %d is not the one that began, %d", m.pid(), pid)
	}

	m.whole(300)
}

// Regression: after a crash or a reboot no search works, or two processes run.
func TestHistoryBackgroundAfterAKill(t *testing.T) {
	m := newMachine(t)
	m.transcript("s1", m.messages("s1", 0, 5)...)

	if _, stderr, code := m.hep("search", "kumquat"); code != 0 || !strings.Contains(stderr, "from now on") {
		t.Fatalf("the first search = %q, %d; want what it reads", stderr, code)
	}

	for range 3 {
		before := m.pid()
		if err := syscall.Kill(before, syscall.SIGKILL); err != nil {
			t.Fatal(err)
		}

		if stdout, stderr, code := m.hep("search", "kumquat"); code != 0 || strings.Contains(stderr, "background") {
			t.Fatalf("a search after a kill = %q, %q, %d", stdout, stderr, code)
		}

		if m.pid() == 0 || m.pid() == before {
			t.Fatalf("after a kill of %d runs %d", before, m.pid())
		}
	}

	m.whole(5)
}

// Regression: commands that start at once start a process each.
func TestHistoryBackgroundStartsOnce(t *testing.T) {
	m := newMachine(t)
	m.transcript("s1", m.messages("s1", 0, 20)...)

	for round := range 3 {
		results := make(chan string)

		for range 16 {
			go func() {
				out, err := m.command("search", "kumquat").CombinedOutput()
				if err == nil && bytes.Contains(out, []byte("does the work itself")) {
					err = errors.New("not answered by the background process")
				}

				results <- fmt.Sprintf("%v %s", err, out)
			}()
		}

		for range 16 {
			if result := <-results; !strings.HasPrefix(result, "<nil>") {
				t.Errorf("round %d: %s", round, result)
			}
		}

		if started := strings.Count(m.log(), " runs, pid "); started != round+1 {
			t.Fatalf("round %d: %d processes started in all; want %d", round, started, round+1)
		}

		m.hep("shutdown")
	}

	m.whole(20)
}

func (m *machine) log() string {
	m.t.Helper()

	body, err := os.ReadFile(filepath.Join(m.state(), "history.log"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		m.t.Fatal(err)
	}

	return string(body)
}

// Regression: shutdown leaves half of a session, returns while the process still
// runs, or fails when none does.
func TestHistoryShutdown(t *testing.T) {
	m := newMachine(t)
	m.program.Wait = 1
	m.save()

	if stdout, stderr, code := m.hep("shutdown"); code != 0 || !strings.Contains(stdout, "No background process") {
		t.Fatalf("shutdown of nothing = %q, %q, %d", stdout, stderr, code)
	}

	m.transcript("s1", m.messages("s1", 0, 1000)...)

	for range 4 {
		m.find("kumquat")

		pid := m.pid()

		stdout, stderr, code := m.hep("shutdown")
		if code != 0 ||
			!strings.Contains(stdout, "(PID "+strconv.Itoa(pid)+") has ended. The next search starts it again.") ||
			syscall.Kill(pid, 0) == nil {
			t.Fatalf("shutdown = %q, %q, %d; process %d: %v", stdout, stderr, code, pid, syscall.Kill(pid, 0))
		}

		if left, err := filepath.Glob(filepath.Join(m.state(), "history.[ps]*")); err != nil || len(left) != 0 {
			t.Fatalf("shutdown left %v, %v", left, err)
		}

		if check := m.sql("PRAGMA integrity_check"); !slices.Equal(check, []string{"ok"}) {
			t.Fatalf("the database is damaged: %v", check)
		}
	}

	for _, args := range [][]string{{"status"}, {"--help"}, {"shutdown"}, {"search", "--help"}} {
		if m.hep(args...); m.pid() != 0 {
			t.Fatalf("history %v started the background process", args)
		}
	}

	m.program.Wait = 20000
	m.save()
	m.find("kumquat")
	eventually(t, "everything is in", func() bool { return m.status().Complete })
	m.whole(1000)
}

// Regression: a number in an old PID file, which went to another process, is
// signalled; or a leftover socket keeps the next one from starting.
func TestHistoryNeverSignalsAnotherProcess(t *testing.T) {
	m := newMachine(t)
	m.transcript("s1", m.messages("s1", 0, 1)...)

	other := exec.CommandContext(t.Context(), "sleep", "60")
	if err := other.Start(); err != nil {
		t.Fatal(err)
	}

	defer other.Wait()         //nolint:errcheck // It is killed below.
	defer other.Process.Kill() //nolint:errcheck // As above.

	socket := filepath.Join(m.state(), "history.sock")
	m.write(
		filepath.Join(m.state(), "history.pid"),
		fmt.Sprintf("%d\n%s\n2026-01-02T03:04:05Z\n", other.Process.Pid, socket),
	)
	m.write(socket, "")

	if stdout, _, code := m.hep("status"); code != 0 || !strings.Contains(stdout, "no background process runs") {
		t.Errorf("status = %q, %d", stdout, code)
	}

	if stdout, _, code := m.hep("shutdown"); code != 0 || !strings.Contains(stdout, "No background process") {
		t.Errorf("shutdown = %q, %d", stdout, code)
	}

	if err := other.Process.Signal(syscall.Signal(0)); err != nil {
		t.Fatalf("the other process is gone: %v", err)
	}

	m.write(socket, "")

	if found := m.find("kumquat"); len(found.Hits) != 1 || m.pid() == 0 {
		t.Errorf("a search beside the leftovers = %+v", found)
	}
}

// Regression: the process gets the caller's secrets, files or directory; or
// others can reach its socket and files.
func TestHistoryBackgroundIsApart(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("/proc tells it")
	}

	m := newMachine(t)
	m.extra = []string{
		"HEP_BRAIN_API_KEY=durian-secret",
		"OPENAI_API_KEY=durian-secret",
		"https_proxy=http://u:durian-secret@127.0.0.1:9",
	}
	m.transcript("s1", m.messages("s1", 0, 1)...)

	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}

	defer reader.Close() //nolint:errcheck // Only read.

	search := m.command("search", "kumquat")
	search.ExtraFiles = []*os.File{writer, writer, writer} // hep's own pipe takes the place of the first

	if out, err := search.CombinedOutput(); err != nil {
		t.Fatalf("search = %s, %v", out, err)
	}

	if err = writer.Close(); err != nil {
		t.Fatal(err)
	}

	proc := filepath.Join("/proc", strconv.Itoa(m.pid()))

	environment, err := os.ReadFile(filepath.Join(proc, "environ")) //nolint:gosec // G304: what the system tells.
	if err != nil || bytes.Contains(environment, []byte("durian")) || bytes.Contains(environment, []byte("OMP")) {
		t.Errorf("its environment = %q, %v", environment, err)
	}

	if cwd, err := os.Readlink(filepath.Join(proc, "cwd")); err != nil || cwd != "/" {
		t.Errorf("its working directory = %q, %v", cwd, err)
	}

	// Nobody holds the pipe any more, so reading it ends.
	if err = reader.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}

	if n, err := reader.Read(make([]byte, 1)); n != 0 || err == nil || errors.Is(err, os.ErrDeadlineExceeded) {
		t.Errorf("the process holds the caller's pipe: %d, %v", n, err)
	}

	for name, mode := range map[string]os.FileMode{"": 0o700, "history.pid": 0o600, "history.sock": 0o600, "history.log": 0o600} {
		if info, err := os.Stat(filepath.Join(m.state(), name)); err != nil || info.Mode().Perm() != mode {
			t.Errorf("%s = %v, %v; want %o", name, info, err, mode)
		}
	}
}

// Regression: the log keeps what was asked, said or where; or grows without end.
func TestHistoryLogHoldsNoText(t *testing.T) {
	m := newMachine(t)
	m.transcript("s1", header("s1", "/src/durianproject"), person("a1", "the kumquat ledger"))

	number := strconv.FormatInt(m.find("kumquat").Hits[0].Number, 10)
	m.hep("search", "papayaquestion")
	m.hep("quote", number, "papayaquote")
	m.hep("show", "99999")

	text := m.log()
	for _, word := range []string{"kumquat", "durian", "papaya", m.home, "s1"} {
		if strings.Contains(text, word) {
			t.Errorf("the log has %q: %s", word, text)
		}
	}

	if strings.Count(text, "answered in") != 4 || !strings.Contains(text, "not_found") {
		t.Errorf("the log = %s", text)
	}

	m.hep("shutdown")
	m.write(filepath.Join(m.state(), "history.log"), strings.Repeat("an old line\n", 11000))
	m.find("kumquat")
	m.hep("shutdown")

	if size := len(m.log()); size > 128<<10 {
		t.Errorf("the log has %d bytes", size)
	}
}

// Regression: after forget or off the process still has the text, or brings it
// back; or off does not last.
func TestHistoryForgetAndOffEndTheBackground(t *testing.T) {
	m := newMachine(t)
	m.transcript("s1", header("s1", "/src/client"), person("a1", "the kumquat ledger"))
	m.transcript("s2", header("s2", "/src/shop"), person("a2", "a papaya"))
	m.find("kumquat")

	pid := m.pid()

	if stdout, stderr, code := m.hep("forget", "--project", "/src/client", "--yes"); code != 0 {
		t.Fatalf("forget = %q, %q, %d", stdout, stderr, code)
	}

	if syscall.Kill(pid, 0) == nil {
		t.Error("the process that had the text still runs")
	}

	if inside := m.inside(); strings.Contains(inside, "umquat") {
		t.Error("the text is still in the files")
	}

	if found := m.find("kumquat"); slices.Contains(found.entries(), "a1") || m.pid() == 0 {
		t.Errorf("after forget a search lists %v", found.entries())
	}

	pid = m.pid()

	if stdout, stderr, code := m.hep("off", "--yes"); code != 0 {
		t.Fatalf("off = %q, %q, %d", stdout, stderr, code)
	}

	if syscall.Kill(pid, 0) == nil {
		t.Error("the process still runs after off")
	}

	for _, pattern := range []string{filepath.Join(m.state(), "history*"), filepath.Join(m.dir(), "*")} {
		if left, err := filepath.Glob(pattern); err != nil || len(left) != 0 {
			t.Errorf("off left %v, %v", left, err)
		}
	}

	for range 2 {
		if _, stderr, code := m.hep(
			"search",
			"papaya",
		); code != 6 || !strings.Contains(stderr, "`hep history on`") ||
			m.pid() != 0 {
			t.Fatalf("a search after off = %q, %d", stderr, code)
		}
	}

	if _, _, code := m.hep("on"); code != 6 {
		t.Errorf("on without a terminal ended in %d", code)
	}

	if _, stderr, code := m.run("y\n", "on"); code != 0 {
		t.Fatalf("on = %q, %d", stderr, code)
	}

	// What was left out before is left out still.
	if found := m.find("papaya OR kumquat"); !slices.Equal(found.entries(), []string{"a2"}) {
		t.Errorf("after off and on a search lists %v", found.entries())
	}
}

// Regression: a newer hep gets answers from an older process, or an older hep
// ends a newer one.
func TestHistoryBackgroundVersions(t *testing.T) {
	m := newMachine(t)
	m.transcript("s1", m.messages("s1", 0, 1)...)
	m.find("kumquat")

	first := m.pid()

	m.program.Version = "v1.1.0"
	m.save()

	if _, stderr, code := m.hep("search", "kumquat"); code != 0 || strings.Contains(stderr, "background") {
		t.Fatalf("a newer hep = %q, %d", stderr, code)
	}

	second := m.pid()
	if second == 0 || second == first || syscall.Kill(first, 0) == nil {
		t.Errorf("the newer hep did not replace %d; %d runs", first, second)
	}

	m.program.Version = "v1.0.5"
	m.save()

	stdout, stderr, code := m.hep("search", "kumquat")
	if code != 0 || !strings.Contains(stdout, "kumquat number 0") || strings.Count(stderr, "newer hep v1.1.0") != 1 ||
		m.pid() != second {
		t.Errorf("an older hep = %q, %q, %d, pid %d; want it to answer itself", stdout, stderr, code, m.pid())
	}

	m.program.Version = "v1.1.0"
	m.save()
}

// Regression: a process that can't start or hangs takes the answer with it.
func TestHistoryAnswersWithoutTheBackground(t *testing.T) {
	t.Run("it can't start", func(t *testing.T) {
		m := newMachine(t)
		m.transcript("s1", m.messages("s1", 0, 1)...)
		m.write(m.state(), "a file where a directory should be")

		stdout, stderr, code := m.hep("search", "kumquat")
		if code != 0 || !strings.Contains(stdout, "kumquat number 0") ||
			strings.Count(stderr, "does the work itself") != 1 {
			t.Errorf("search = %q, %q, %d; want an answer and one note", stdout, stderr, code)
		}

		if err := os.Remove(m.state()); err != nil {
			t.Fatal(err)
		}
	})
}

// memory is everything the process can write to, as it is now.
func memory(t *testing.T, pid int) []byte {
	t.Helper()

	maps, err := os.ReadFile(fmt.Sprintf("/proc/%d/maps", pid))
	if err != nil {
		t.Fatal(err)
	}

	file, err := os.Open(fmt.Sprintf("/proc/%d/mem", pid))
	if err != nil {
		t.Skipf("the system does not let a process be looked into: %v", err)
	}

	defer file.Close() //nolint:errcheck // Only read.

	var all []byte

	for _, area := range regexp.MustCompile(`(?m)^([0-9a-f]+)-([0-9a-f]+) rw.*$`).FindAllStringSubmatch(string(maps), -1) {
		from, errFrom := strconv.ParseInt(area[1], 16, 64)

		to, errTo := strconv.ParseInt(area[2], 16, 64)
		if errFrom != nil || errTo != nil {
			continue // vsyscall
		}

		if to-from > 1<<30 {
			continue // The race detector's own, which holds no text.
		}

		body := make([]byte, to-from)
		n, _ := file.ReadAt(body, from) //nolint:errcheck // Some areas can't be read.
		all = append(all, body[:n]...)
	}

	return all
}

// Regression: an idle process keeps the model, or the text of its last answers.
func TestHistoryBackgroundLetsGo(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("/proc tells it")
	}

	m := newMachine(t)
	m.program.Idle = 3000
	m.save()
	m.transcript("s1", header("s1", "/src/shop"), person("a1", "the durian ledger"))
	m.find("durian ledger")

	pid := m.pid()
	if !bytes.Contains(memory(t, pid), []byte("durian ledger")) {
		t.Fatal("the text is not even in the memory of a process at work, so this shows nothing")
	}

	eventually(t, "it renews itself", func() bool { return strings.Contains(m.log(), "renewed true") })

	if m.pid() != pid {
		t.Fatalf("the process is another one: %d, was %d", m.pid(), pid)
	}

	if bytes.Contains(memory(t, pid), []byte("durian")) {
		t.Error("the text is still in memory")
	}

	maps, err := os.ReadFile(fmt.Sprintf("/proc/%d/maps", pid))
	if err != nil || bytes.Contains(maps, []byte("safetensors")) {
		t.Errorf("the model is still open: %v", err)
	}

	// It renews itself once, and not for as long as nobody asks.
	<-time.After(4 * time.Second)

	if n := strings.Count(m.log(), "renewed true"); n != 1 {
		t.Errorf("an idle process renewed itself %d times", n)
	}

	if found := m.find("durian"); len(found.Hits) != 1 || m.pid() != pid {
		t.Errorf("after it renewed itself a search = %+v, pid %d", found, m.pid())
	}
}

// Regression: without a network nothing is found, or nobody hears why; or the
// model is not fetched once there is one; or a file that is not the model is used.
func TestHistoryBackgroundDownloads(t *testing.T) {
	m := newMachine(t)
	m.program.Offline, m.program.Wait = true, 2000
	m.save()
	m.transcript("s1", m.messages("s1", 0, 3)...)

	stdout, stderr, code := m.hep("search", "kumquat")
	if code != 0 || !strings.Contains(stdout, "kumquat number 1") || !strings.Contains(stderr, "by exact words only") {
		t.Fatalf("offline = %q, %q, %d", stdout, stderr, code)
	}

	eventually(t, "status says why", func() bool {
		out, _, _ := m.hep("status")

		return strings.Contains(out, "last failure: no such host") && strings.Contains(out, "is not downloaded yet")
	})

	m.hep("shutdown")

	m.program.Offline, m.program.Wrong = false, true
	m.save()

	if found := m.find("kumquat"); found.Meaning {
		t.Error("a file that is not the model is used")
	}

	eventually(t, "status says that it was another file", func() bool {
		out, _, _ := m.hep("status")

		return strings.Contains(out, "not the one hep expects")
	})

	if left, err := os.ReadDir(filepath.Join(m.dir(), "model")); err != nil ||
		slices.ContainsFunc(left, func(e os.DirEntry) bool { return e.Name() != "vocab.txt" }) {
		t.Errorf("a refused download left %v, %v", left, err)
	}

	m.hep("shutdown")

	m.program.Wrong = false
	m.save()
	m.find("kumquat")
	eventually(t, "the search goes by meaning", func() bool { return m.find("kumquat").Meaning })
	m.whole(3)
}

// Regression: the process starts by hand, or before anything may be read.
func TestHistoryBackgroundByHand(t *testing.T) {
	m := newMachine(t)
	m.transcript("s1", m.messages("s1", 0, 1)...)

	if _, _, code := m.hep("background"); code == 0 || m.pid() != 0 {
		t.Errorf("by hand it ended in %d, pid %d", code, m.pid())
	}

	if _, err := os.Stat(m.dir()); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("it left files: %v", err)
	}
}

// Regression: the end of the service or scope a command ran in takes the process
// along; or the person's systemd journal gets paths or questions.
func TestHistoryBackgroundInAUnitOfItsOwn(t *testing.T) {
	runtimeDir := fmt.Sprintf("/run/user/%d", os.Getuid())
	if _, err := os.Stat(filepath.Join(runtimeDir, "systemd", "private")); err != nil {
		t.Skip("no systemd of this person's runs")
	}

	m := newMachine(t)
	m.extra = []string{"XDG_RUNTIME_DIR=" + runtimeDir, "DBUS_SESSION_BUS_ADDRESS=unix:path=" + runtimeDir + "/bus"}
	m.transcript("s1", m.messages("s1", 0, 1)...)

	if _, stderr, code := m.hep("search", "kumquat"); code != 0 || strings.Contains(stderr, "background process of") {
		t.Fatalf("search = %q, %d", stderr, code)
	}

	group, err := os.ReadFile(fmt.Sprintf("/proc/%d/cgroup", m.pid()))
	if err != nil {
		t.Fatal(err)
	}

	unit := regexp.MustCompile(`hep-[0-9a-f]{16}\.scope`).FindString(string(group))
	if unit == "" {
		t.Fatalf("its group = %q", group)
	}

	//nolint:gosec // G204: a unit's name.
	show := exec.CommandContext(t.Context(), "systemctl", "--user", "show", "-p", "Description", unit)
	show.Env = m.extra

	if out, err := show.CombinedOutput(); err != nil || string(out) != "Description=hep background process\n" {
		t.Errorf("the unit says %q, %v", out, err)
	}
}

// Regression: a question that comes while the process renews itself is lost, or
// starts a second process.
func TestHistoryRenewalLosesNoQuestion(t *testing.T) {
	m := newMachine(t)
	m.program.Idle = 1
	m.save()
	m.transcript("s1", m.messages("s1", 0, 3)...)
	m.find("kumquat")

	pid := m.pid()
	results := make(chan string)

	const agents, each = 4, 15

	for range agents {
		go func() {
			for range each {
				out, err := m.command("search", "kumquat").CombinedOutput()
				if err == nil &&
					(!bytes.Contains(out, []byte("kumquat number 2")) || bytes.Contains(out, []byte("background process of"))) {
					err = errors.New("not the background process's answer")
				}

				results <- fmt.Sprintf("%v %s", err, out)
			}
		}()
	}

	for range agents * each {
		if result := <-results; !strings.HasPrefix(result, "<nil>") {
			t.Error(result)
		}
	}

	if m.pid() != pid {
		t.Errorf("another process runs: %d, was %d", m.pid(), pid)
	}

	if n := strings.Count(m.log(), "renewed true"); n < 3 {
		t.Errorf("it renewed itself %d times, so this shows little", n)
	}
}

// Regression: what is left out while the process reads, before a project's first
// conversation or in another case, is read.
func TestHistoryBackgroundLeavesOut(t *testing.T) {
	m := newMachine(t)
	root := foldingRoot(t)
	m.program.Folding, m.program.Wait = root, 1
	m.save()

	if err := os.Mkdir(filepath.Join(root, "Client"), 0o700); err != nil {
		t.Fatal(err)
	}

	m.transcript("s1", m.messages("s1", 0, 800)...)
	m.find("kumquat")
	m.configure("exclude_projects:\n  - " + filepath.Join(root, "client") + "\n")
	m.transcript("s2", header("s2", filepath.Join(root, "CLIENT")), person("b1", "a durian"))
	m.transcript("s3", header("s3", "/src/later"), person("b2", "a durian too"))

	if stdout, stderr, code := m.hep("forget", "--project", "/src/later", "--yes"); code != 0 {
		t.Fatalf("forget = %q, %q, %d", stdout, stderr, code)
	}

	for !m.status().Complete {
		m.find("durian")
	}

	m.transcript("s4", header("s4", filepath.Join(root, "client")), person("b3", "a durian again"))

	if found := m.find(
		"durian",
	); slices.ContainsFunc(
		found.entries(),
		func(entry string) bool { return entry[0] == 'b' },
	) ||
		strings.Contains(m.inside(), "durian") {
		t.Errorf("what is left out was read: %v", found.entries())
	}

	m.whole(800)
}

// Regression: the process of another configuration or history answers.
func TestHistoryBackgroundOfAnotherPlace(t *testing.T) {
	m := newMachine(t)
	m.transcript("s1", m.messages("s1", 0, 1)...)
	m.find("kumquat")

	one, other := filepath.Join(m.home, "one"), filepath.Join(m.home, "other")

	for _, name := range []string{"XDG_CONFIG_HOME", "XDG_DATA_HOME"} {
		m.extra = []string{name + "=" + other}

		if stdout, stderr, code := m.hep(
			"search",
			"kumquat",
		); code != 6 || stdout != "" ||
			!strings.Contains(stderr, name) {
			t.Errorf("a search with another %s = %q, %q, %d; want it refused", name, stdout, stderr, code)
		}
	}

	// Someone with two, and none in the usual place.
	m.extra = nil
	m.hep("shutdown")

	if err := os.RemoveAll(filepath.Join(m.home, ".local", "share")); err != nil {
		t.Fatal(err)
	}

	m.extra = []string{"XDG_DATA_HOME=" + one}
	m.hep("search", "kumquat")

	pid := m.pid()
	m.extra = []string{"XDG_DATA_HOME=" + other}

	if stdout, stderr, code := m.hep("search", "kumquat"); code != 0 || !strings.Contains(stdout, "kumquat number 0") ||
		strings.Count(stderr, "does the work itself") != 1 || pid == 0 || m.pid() != pid {
		t.Errorf("a search in another history = %q, %q, %d", stdout, stderr, code)
	}

	m.extra = nil
}

// Regression: a deep state directory, whose path no socket can have, leaves
// everything to each command.
func TestHistoryBackgroundInADeepDirectory(t *testing.T) {
	m := newMachine(t)
	deep := filepath.Join(m.home, strings.Repeat("deep/", 25))
	m.extra = []string{"XDG_STATE_HOME=" + deep}
	m.transcript("s1", m.messages("s1", 0, 1)...)

	if _, stderr, code := m.hep("search", "kumquat"); code != 0 || strings.Contains(stderr, "background process of") {
		t.Fatalf("search = %q, %d", stderr, code)
	}

	body, err := os.ReadFile(filepath.Join(deep, "hep", "history.pid")) //nolint:gosec // G304: below the test's home.
	if err != nil {
		t.Fatal(err)
	}

	socket := strings.Split(string(body), "\n")[1]
	//nolint:gosec // G703: the path hep wrote.
	if info, err := os.Stat(filepath.Dir(socket)); err != nil || info.Mode().Perm() != 0o700 || len(socket) > 103 {
		t.Errorf("the socket %q is in %v, %v", socket, info, err)
	}

	if stdout, _, code := m.hep("shutdown"); code != 0 || !strings.Contains(stdout, "has ended") {
		t.Errorf("shutdown = %q, %d", stdout, code)
	}

	//nolint:gosec // G703: as above.
	if _, err := os.Stat(filepath.Dir(socket)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the socket's directory is left: %v", err)
	}
}

// Regression: a terminal that closes just as the process starts leaves one that
// reads nothing.
func TestHistoryBackgroundReadsWithoutBeingAsked(t *testing.T) {
	m := newMachine(t)
	m.transcript("s1", m.messages("s1", 0, 3)...)
	m.find("kumquat")

	if err := syscall.Kill(m.pid(), syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}

	m.transcript("s2", header("s2", "/src/shop"), person("b1", "a durian"))

	command := m.command("background", "--detach=session")

	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}

	defer reader.Close() //nolint:errcheck // Only read.

	command.ExtraFiles = []*os.File{writer}
	if out, err := command.CombinedOutput(); err != nil {
		t.Fatalf("the start = %s, %v", out, err)
	}

	if err = writer.Close(); err != nil {
		t.Fatal(err)
	}

	eventually(t, "it reads what is new", func() bool { return m.status().Person == 4 })
}

// Regression: a reading that began before a project was left out goes on adding
// it, and the next answer shows it; or the question waits for that reading.
func TestHistoryBackgroundObeysWhileItReads(t *testing.T) {
	m := newMachine(t)
	m.program.Wait = 1
	m.save()

	// Many steps of the reader, which stores what it has every 200 ms, on a fast
	// computer too.
	const messages = 30000

	lines := []string{header("s1", "/src/client")}
	for i := range messages {
		lines = append(lines, person(fmt.Sprintf("b%d", i), fmt.Sprintf("durian number %d", i)))
	}

	m.transcript("s1", lines...)
	m.transcript("s2", m.messages("s2", 0, 5)...)
	m.find("durian")
	eventually(t, "it reads the client's conversation", func() bool { return m.status().Person > 5 })

	if s := m.status(); s.Person >= messages {
		t.Fatal("everything is read already, so this shows nothing")
	}

	m.configure("exclude_projects:\n  - /src/client\n")

	// By meaning it can list the others.
	if found := m.find(
		"durian",
	); slices.ContainsFunc(
		found.entries(),
		func(entry string) bool { return entry[0] == 'b' },
	) ||
		strings.Contains(m.inside(), "durian") {
		t.Errorf("after it was left out it is found, or left in the files: %v", found.entries())
	}

	m.program.Wait = 20000
	m.save()
	m.find("kumquat")
	eventually(t, "everything is in", func() bool { return m.status().Complete })

	if strings.Contains(m.inside(), "durian") {
		t.Error("what was left out is in the files again")
	}

	m.whole(5)
}

// Regression: a search beside `off` or `forget` starts another process, which
// brings back what is being deleted.
func TestHistoryDeletionBesideSearches(t *testing.T) {
	m := newMachine(t)
	m.transcript("s1", m.messages("s1", 0, 200)...)
	m.transcript("s2", header("s2", "/src/client"), person("b1", "a durian"))
	m.find("kumquat")

	beside := func(args ...string) {
		stop, ended := make(chan struct{}), make(chan struct{}, 4)

		for range cap(ended) {
			go func() {
				defer func() { ended <- struct{}{} }()

				for {
					select {
					case <-stop:
						return
					default:
						m.command("search", "durian").Run() //nolint:errcheck,gosec // It fails once it is off.
					}
				}
			}()
		}

		// A search that reads just then may leave the end of it to the next one.
		if stdout, stderr, code := m.hep(args...); code != 0 && !strings.Contains(stderr, "deletion is not finished") {
			t.Errorf("history %v = %q, %q, %d", args, stdout, stderr, code)
		}

		close(stop)

		for range cap(ended) {
			<-ended
		}
	}

	beside("forget", "--session", "s2", "--yes")

	if found := m.find("durian"); slices.Contains(found.entries(), "b1") || strings.Contains(m.inside(), "durian") {
		t.Errorf("after forget a search lists %v", found.entries())
	}

	beside("off", "--yes")

	left, err := filepath.Glob(filepath.Join(m.state(), "history*"))
	if inside, e := filepath.Glob(
		filepath.Join(m.dir(), "*"),
	); err != nil || e != nil || len(left)+len(inside) != 0 ||
		m.pid() != 0 {
		t.Errorf("after off there are %v and %v, %v, %v, and the process %d", left, inside, err, e, m.pid())
	}
}

// Regression: what a changed configuration leaves out stays in the process's
// memory until it has been idle for long.
func TestHistoryBackgroundLetsGoOfWhatIsLeftOut(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("/proc tells it")
	}

	m := newMachine(t)
	m.program.Idle = int((10 * time.Minute).Milliseconds())
	m.save()
	m.transcript("s1", header("s1", "/src/client"), person("a1", "the durian ledger"))
	m.transcript("s2", header("s2", "/src/shop"), person("a2", "a kumquat"))
	m.find("durian")

	pid := m.pid()

	m.configure("exclude_projects:\n  - /src/client\n")
	m.find("kumquat")
	eventually(t, "it renews itself at once", func() bool { return strings.Contains(m.log(), "renewed true") })
	// It looks into every conversation's file again, to see whose it is.
	m.find("kumquat")

	if m.pid() != pid || bytes.Contains(memory(t, pid), []byte("durian")) {
		t.Errorf("the text is still in the memory of process %d, now %d", pid, m.pid())
	}
}

// Regression: a process that hangs in the middle of a write takes the answer
// with it, although everything there is can be read.
func TestHistoryAnswersWhileAnotherHolds(t *testing.T) {
	c := newChat(t)
	c.plain = true
	c.transcript("s1", header("s1", "/src/shop"), person("a1", "the kumquat ledger"))
	c.setup()

	db := c.connect()
	if err := db.Exec("BEGIN IMMEDIATE"); err != nil {
		t.Fatal(err)
	}

	c.transcript("s2", header("s2", "/src/shop"), person("a2", "a new kumquat"))

	stdout, stderr, code := c.run("", "search", "kumquat")
	if code != 0 || !strings.Contains(stdout, "the kumquat ledger") ||
		!strings.Contains(stderr, "this answer is incomplete") {
		t.Errorf("search = %q, %q, %d; want what is in, and that something is missing", stdout, stderr, code)
	}

	// One that holds all of it lets nobody read.
	if err := db.Exec(
		"ROLLBACK; PRAGMA locking_mode=EXCLUSIVE; BEGIN IMMEDIATE; DELETE FROM setting WHERE name='none'",
	); err != nil {
		t.Fatal(err)
	}

	defer db.Close() //nolint:errcheck // Nothing was written.

	if stdout, stderr, code = c.run(
		"",
		"search",
		"kumquat",
	); code != 6 || stdout != "" ||
		!strings.Contains(stderr, "`hep history shutdown`") {
		t.Errorf("search = %q, %q, %d; want what to do", stdout, stderr, code)
	}
}

// Regression: `enabled: false`, or a mistake, in history.yaml lets a reading that
// goes on end first.
func TestHistoryConfigurationStopsAReading(t *testing.T) {
	for name, text := range map[string]string{"turned off": "enabled: false\n", "a mistake": "exclude_projets: []\n"} {
		t.Run(name, func(t *testing.T) {
			m := newMachine(t)
			m.program.Wait = 1
			m.save()
			m.transcript("s1", m.messages("s1", 0, 20000)...)
			m.find("kumquat")
			eventually(t, "it reads", func() bool { return m.status().Person > 0 })
			m.configure(text)

			eventually(t, "it stops", func() bool {
				before := m.status().Person

				<-time.After(time.Second)

				return m.status().Person == before
			})

			if s := m.status(); s.Person == 20000 {
				t.Error("it read everything first")
			}
		})
	}
}

// Regression: someone deletes the state directory, and the process there stays for
// good beside the next one, where shutdown and off don't find it.
func TestHistoryBackgroundWithoutItsFiles(t *testing.T) {
	m := newMachine(t)
	m.program.Idle = 500
	m.save()
	m.transcript("s1", m.messages("s1", 0, 1)...)
	m.find("kumquat")

	first := m.pid()

	if err := os.RemoveAll(m.state()); err != nil {
		t.Fatal(err)
	}

	m.find("kumquat")

	if m.pid() == 0 || m.pid() == first {
		t.Fatalf("after the files are gone runs %d, before it %d", m.pid(), first)
	}

	eventually(t, "the first one ends", func() bool { return syscall.Kill(first, 0) != nil })
	eventually(t, "the second renews itself", func() bool { return strings.Contains(m.log(), "renewed true") })

	if len(m.find("kumquat").Hits) != 1 {
		t.Error("the second one does not answer")
	}
}

// Regression: who looks at `status` again and again keeps the process from being
// idle, with the model and all texts.
func TestHistoryStatusIsNoWork(t *testing.T) {
	m := newMachine(t)
	m.program.Idle = 1500
	m.save()
	m.transcript("s1", m.messages("s1", 0, 1)...)
	m.find("kumquat")

	eventually(t, "it renews itself", func() bool {
		m.hep("status")

		return strings.Contains(m.log(), "renewed true")
	})
}

// Regression: a process that hangs takes the answer with it, for ever or with
// SQLite's own error: it can hold any of the database's locks just then.
func TestHistoryAnswersBesideAHungProcess(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the locks are taken as on Linux")
	}

	for held, readable := range map[string]bool{
		"nothing": true, "a read": true, "a write": true, "checkpoint": true, "recovery": true, "the start": false, "the end": false,
	} {
		t.Run(held, func(t *testing.T) {
			t.Parallel() // They mostly wait.

			m := newMachine(t)
			m.transcript("s1", m.messages("s1", 0, 1)...)

			number := strconv.FormatInt(m.find("kumquat").Hits[0].Number, 10)
			pid := m.hang(held)

			m.transcript("s2", header("s2", "/src/shop"), person("b1", "a new kumquat"))

			for _, args := range [][]string{{"search", "kumquat"}, {"show", number}} {
				begun := time.Now()
				stdout, stderr, code := m.hep(args...)

				if took := time.Since(begun); took > 8*time.Second {
					t.Errorf("%v took %s", args, took)
				}

				switch {
				case strings.Contains(stderr, "sqlite3"):
					t.Errorf("%v ended with SQLite's words: %q", args, stderr)
				case readable && (code != 0 || !strings.Contains(stdout, "kumquat number 0") || !strings.Contains(stderr, "hep history shutdown")):
					t.Errorf("%v = %q, %q, %d; want what is stored, and what to do", args, stdout, stderr, code)
				case !readable && (code != 6 || stdout != "" || !strings.Contains(stderr, "holds the history")):
					t.Errorf("%v = %q, %q, %d; want why, and what to do", args, stdout, stderr, code)
				}
			}

			// To forget something ends the process, when it can be read what that is.
			stdout, stderr, code := m.hep("forget", "--session", "s1", "--yes")
			if strings.Contains(stderr, "sqlite3") || readable != (code == 0) || !readable && code != 6 {
				t.Errorf("forget = %q, %q, %d", stdout, stderr, code)
			}

			if !readable {
				if stdout, _, code = m.hep("shutdown"); code != 0 {
					t.Errorf("shutdown = %q, %d", stdout, code)
				}
			}

			if syscall.Kill(pid, 0) == nil {
				t.Error("the process that hung is still there")
			}
		})
	}
}

// hang stops the background process while it holds a lock, and gives its PID. The
// commands after that have little patience.
func (m *machine) hang(held string) int {
	m.t.Helper()

	eventually(m.t, "it has nothing else to do", func() bool {
		stdout, _, _ := m.hep("status")

		return strings.Contains(stdout, "it does: nothing")
	})

	pid := m.pid()

	m.program.Hang, m.program.Wait, m.program.Patience = held, 200, 300
	m.save()

	if err := syscall.Kill(pid, syscall.SIGUSR1); err != nil {
		m.t.Fatal(err)
	}

	eventually(m.t, "it hangs", func() bool {
		stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
		if err != nil {
			m.t.Fatal(err)
		}

		return bytes.Contains(stat, []byte(") T "))
	})

	return pid
}

// Regression: a process that took the question and then hangs keeps the command
// waiting for ever.
func TestHistoryBackgroundThatNeverAnswers(t *testing.T) {
	m := newMachine(t)
	m.transcript("s1", m.messages("s1", 0, 1)...)
	m.find("kumquat")
	m.hep("shutdown")

	m.program.Wait, m.program.Patience = 200, 300
	m.save()

	lock, err := daemon.Place{Dir: m.state(), Name: "history"}.Take()
	if err != nil {
		t.Fatal(err)
	}

	defer lock.Release() //nolint:errcheck // The directory goes with the test.

	listener, err := lock.Listen(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	defer listener.Close() //nolint:errcheck // As above.

	if err = lock.Announce(listener.Addr().String(), time.Now()); err != nil {
		t.Fatal(err)
	}

	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}

			if _, err = conn.Write([]byte(`{"protocol":1,"taken":true}` + "\n")); err != nil {
				return
			}

			defer conn.Close() //nolint:errcheck // It stays open for as long as the test.
		}
	}()

	begun := time.Now()

	stdout, stderr, code := m.hep("search", "kumquat")
	if code != 0 || !strings.Contains(stdout, "kumquat number 0") ||
		strings.Count(stderr, "does the work itself") != 1 ||
		time.Since(begun) > 10*time.Second {
		t.Errorf("search = %q, %q, %d after %s", stdout, stderr, code, time.Since(begun))
	}
}

// Regression: a command with another XDG_STATE_HOME does not find the process: it
// says that none runs, starts a second one, or deletes beside it.
func TestHistoryBackgroundIsFoundWithOtherVariables(t *testing.T) {
	m := newMachine(t)
	m.transcript("s1", m.messages("s1", 0, 1)...)
	m.find("kumquat")

	pid := m.pid()
	m.extra = []string{
		"XDG_STATE_HOME=" + filepath.Join(m.home, "other"),
		"XDG_RUNTIME_DIR=" + filepath.Join(m.home, "run"),
	}

	if len(m.find("kumquat").Hits) != 1 || m.pid() != pid {
		t.Errorf("a search went to another process than %d", pid)
	}

	if stdout, _, code := m.hep(
		"shutdown",
	); code != 0 || !strings.Contains(stdout, strconv.Itoa(pid)) ||
		syscall.Kill(pid, 0) == nil {
		t.Errorf("shutdown = %q, %d", stdout, code)
	}
}

// Regression: the process answered before it had noted that it told the person what
// it reads. Killed then, the next one says it again.
func TestHistoryTellsOnceWhateverBecomesOfTheProcess(t *testing.T) {
	m := newMachine(t)
	m.transcript("s1", m.messages("s1", 0, 3000)...) // Its worker is at it for longer than the answer takes.
	m.program.Wait = 1
	m.save()

	for i := range 3 {
		stdout, stderr, code := m.hep("search", "kumquat")
		if code != 0 || strings.Contains(stderr, "from now on") != (i == 0) {
			t.Fatalf("search %d = %q, %q, %d", i, stdout, stderr, code)
		}

		if err := syscall.Kill(m.pid(), syscall.SIGKILL); err != nil {
			t.Fatal(err)
		}
	}
}

// Regression: an answer deletes what is left out beside the process's worker, which
// does the same, and gives up on its lock although nobody hangs.
func TestHistoryAnswersWhileItsWorkerWrites(t *testing.T) {
	m := newMachine(t)
	m.transcript("s1", m.messages("s1", 0, 1)...)
	m.transcript("s2", header("s2", "/src/client"), person("b1", "a durian"))
	m.find("kumquat")

	eventually(t, "it has nothing else to do", func() bool {
		stdout, _, _ := m.hep("status")

		return strings.Contains(stdout, "it does: nothing")
	})

	// A deletion that takes longer than an answer waits for a lock.
	db := m.connect()
	if err := db.Exec("BEGIN IMMEDIATE"); err != nil {
		t.Fatal(err)
	}

	released := make(chan error, 1)

	go func() {
		<-time.After(history.AnswerPatience + time.Second)

		released <- errors.Join(db.Exec("ROLLBACK"), db.Close())
	}()

	m.configure("exclude_projects:\n  - /src/client\n")

	stdout, stderr, code := m.hep("search", "durian")

	if err := <-released; err != nil {
		t.Fatal(err)
	}

	if code != 0 || strings.Contains(stdout, "a durian") || strings.Contains(m.inside(), "durian") {
		t.Errorf("a search = %q, %q, %d; want an answer once the other is deleted", stdout, stderr, code)
	}
}
