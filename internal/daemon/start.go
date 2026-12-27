package daemon

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

// Way is how a daemon gets away from the process that starts it.
type Way string

const (
	// Unit is a scope of the person's own systemd: it also survives the end of
	// the service or scope it was started from.
	Unit Way = "unit"
	// Session is a session of its own, which a closed terminal does not reach.
	Session Way = "session"
)

// Program is how a daemon is started: Args(way) makes Path call Detach(way), and
// that runs Path again with the daemon's own arguments.
type Program struct {
	Path string
	Args func(way Way) []string
	// Env is its whole environment.
	Env []string
}

// reportFile is the descriptor on which a starting daemon reports.
const reportFile = 3

// systemdRun is where systemd-run is; it is not looked for on the person's PATH.
const systemdRun = "/usr/bin/systemd-run"

// ways are those that can work here, the best first.
func ways(runtimeDir string) []Way {
	for _, path := range []string{"/run/systemd/system", filepath.Join(runtimeDir, "systemd", "private"), systemdRun} {
		if _, err := os.Stat(path); runtimeDir == "" || err != nil {
			return []Way{Session}
		}
	}

	return []Way{Unit, Session}
}

// startWait bounds one way of starting.
const startWait = 5 * time.Second

// Start starts the daemon and returns once it listens. It gets no descriptor,
// terminal or working directory of this process, and no variable but Env.
// runtimeDir is $XDG_RUNTIME_DIR. ErrHeld is one that runs already.
func Start(ctx context.Context, program Program, runtimeDir string) error {
	keepDescriptors()

	var failed error

	for _, way := range ways(runtimeDir) {
		began, err := start(ctx, program, way)
		if err == nil || began {
			return err // it ran, so another way would end the same
		}

		failed = err
	}

	return failed
}

func start(ctx context.Context, program Program, way Way) (began bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, startWait)
	defer cancel()

	report, end, err := os.Pipe()
	if err != nil {
		return false, err
	}

	defer report.Close() //nolint:errcheck // Only read.

	command := exec.CommandContext(ctx, program.Path, program.Args(way)...) //nolint:gosec // G204: this program.
	command.Env, command.Dir = program.Env, "/"
	command.ExtraFiles = []*os.File{end}
	command.SysProcAttr = &syscall.SysProcAttr{Setsid: true}

	if err = errors.Join(command.Run(), end.Close()); err != nil {
		return false, err
	}

	stop := context.AfterFunc(ctx, func() {
		report.SetReadDeadline(time.Now()) //nolint:errcheck,gosec // Ends the wait.
	})
	defer stop()

	lines := bufio.NewReader(report)

	if _, err = lines.ReadString('\n'); err != nil {
		return false, errors.New("it did not start")
	}

	line, err := lines.ReadString('\n')
	if err != nil {
		return true, errors.New("it ended while it was starting")
	}

	return true, reported(strings.TrimSpace(line))
}

// reported is the outcome a daemon reported.
func reported(line string) error {
	if line == "ready" {
		return nil
	}

	code, text, _ := strings.Cut(line, " ")
	if text == ErrHeld.Error() {
		return ErrHeld
	}

	n, err := strconv.Atoi(code)
	if err != nil {
		return errors.New("it reported something else")
	}

	return exit.New(exit.Code(n), text)
}

// keepDescriptors closes, in every program started from here on, what this
// process got from the one that started it, such as an agent's pipes.
func keepDescriptors() {
	entries, err := os.ReadDir("/dev/fd")
	if err != nil {
		return
	}

	for _, entry := range entries {
		if fd, err := strconv.Atoi(entry.Name()); err == nil && fd > 2 {
			unix.CloseOnExec(fd)
		}
	}
}

// Detach runs the daemon in its way and leaves it: the caller then ends, so that
// the daemon is no descendant of the command that asked for it. env is the
// environment to pass on.
func Detach(way Way, path string, args, env []string) error {
	// The daemon starts with it ignored, before it can say so itself.
	signal.Ignore(syscall.SIGHUP)

	report, err := reporting()
	if err != nil {
		return err
	}

	if way == Unit {
		name := make([]byte, 8)
		if _, err := rand.Read(name); err != nil {
			return err
		}

		// The person's systemd writes the unit's name and description to its
		// journal; without one of its own it would be the command line.
		args = append([]string{
			"--user", "--scope", "--quiet", "--collect", "--unit=hep-" + hex.EncodeToString(name),
			"--description=hep background process", "--", path,
		}, args...)
		path = systemdRun
	}

	command := exec.Command(path, args...) //nolint:gosec,noctx // G204: this program. It outlives any context.
	command.Env, command.Dir = env, "/"
	command.ExtraFiles = []*os.File{report}
	command.SysProcAttr = &syscall.SysProcAttr{Setsid: true}

	if err := command.Start(); err != nil {
		return err
	}

	return command.Process.Release()
}

var errNotStarted = exit.New(exit.Usage, "hep starts this itself; there is nothing to run by hand")

// reporting is the pipe to the process that waits in Start.
func reporting() (*os.File, error) {
	var stat unix.Stat_t
	if err := unix.Fstat(reportFile, &stat); err != nil || stat.Mode&unix.S_IFMT != unix.S_IFIFO {
		return nil, errNotStarted
	}

	return os.NewFile(reportFile, "report"), nil
}

// Report tells the process that waits in Start how the start goes.
type Report struct{ file *os.File }

// Begin reports that the daemon's program runs. It is an error when nobody
// started it with Start.
func Begin() (*Report, error) {
	file, err := reporting()
	if err != nil {
		return nil, err
	}

	unix.CloseOnExec(reportFile)
	signal.Ignore(syscall.SIGHUP)

	_, err = file.WriteString("run\n")

	return &Report{file}, err
}

// End reports that the daemon listens, or why it can't.
func (r *Report) End(err error) error {
	line := "ready"
	if err != nil {
		line = strconv.Itoa(int(exit.CodeOf(err))) + " " + strings.ReplaceAll(err.Error(), "\n", " ")
	}

	_, wrote := r.file.WriteString(line + "\n")

	return errors.Join(wrote, r.file.Close())
}
