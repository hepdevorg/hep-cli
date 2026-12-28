package cli

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/bytedance/sonic"
	"github.com/puzpuzpuz/xsync/v4"
	"github.com/spf13/cobra"
	"golang.org/x/mod/semver"

	"github.com/hepdevorg/hep-cli/internal/daemon"
	"github.com/hepdevorg/hep-cli/internal/exit"
	"github.com/hepdevorg/hep-cli/internal/history"
)

const (
	// historyProtocol is the version of historyCall and historyReply. A hep of
	// another one never gets an answer. The parts that later versions must keep:
	// Protocol, Version, Op state and stop, Refused.
	historyProtocol = 1
	// historyIdle is how long after the last work the background process starts
	// itself anew, which gives back the model and every text it read.
	historyIdle = 30 * time.Second
	// historyMine is how often an idle process looks whether its PID file is still
	// its own.
	historyMine = time.Hour
	// historyCallMax bounds a call: a quote of 1 MiB, escaped.
	historyCallMax = 8 << 20
	// historyAckWait is how long a command waits for the background process to
	// take a call; the answer may take longer.
	historyAckWait = 5 * time.Second
	// historyPatience is how long the background process may take for an answer,
	// beside what a search waits for new messages (historyWait). Whether it can't
	// be reached, hangs or is slow: after that the command answers itself.
	historyPatience = 6 * time.Second
	// historyGrace is what the command's own answer may then take beside its waits.
	historyGrace = 2 * time.Second
)

// historyCall is one line to the background process.
type historyCall struct {
	Protocol int    `json:"protocol"`
	Version  string `json:"version"`
	Build    string `json:"build"`
	// Place is the history and the configuration the caller has.
	Place string `json:"place"`
	Op    string `json:"op"` // ask, state or stop
	// Proxy is the caller's proxy for the download of the search model. The
	// process keeps it in memory only.
	Proxy string      `json:"proxy,omitempty"`
	Ask   *historyAsk `json:"ask,omitempty"`
}

// historyReply is a line back. The first has Taken or Refused.
type historyReply struct {
	Protocol int                `json:"protocol"`
	Version  string             `json:"version"`
	Taken    bool               `json:"taken,omitempty"`
	Refused  string             `json:"refused,omitempty"` // version or place
	State    *historyBackground `json:"state,omitempty"`
	Answer   *historyAnswer     `json:"answer,omitempty"`
	Failed   *historyFailure    `json:"failed,omitempty"`
	Notes    string             `json:"notes,omitempty"`
}

// historyFailure is an error for the caller. With Yourself the caller answers in
// its own process: the background one is ending or can't reach the key.
type historyFailure struct {
	Message  string    `json:"message"`
	Code     exit.Code `json:"code"`
	Yourself bool      `json:"yourself,omitempty"`
}

// historyBackground is what `hep history status` says of the process.
type historyBackground struct {
	Running bool       `json:"running"`
	PID     int        `json:"pid,omitempty"`
	Since   *time.Time `json:"since,omitempty"`
	Version string     `json:"version,omitempty"`
	Memory  int64      `json:"memory_bytes,omitempty"`
	Doing   string     `json:"doing,omitempty"`
	Failed  string     `json:"last_failure,omitempty"`
}

func percent(done, all int64) string { return strconv.FormatInt(100*done/max(1, all), 10) + "%" }

// place is the background process's: one of a person's, for their history. It is
// where the first one was, whatever XDG_STATE_HOME a command has: two processes, or
// one that `off` does not find, would keep what is deleted.
func (c historyCommands) place() (daemon.Place, error) {
	place := daemon.Place{Name: "history"}

	dir, err := c.dir()
	if err != nil {
		return place, err
	}

	bound := &historyBound{}
	if readHistoryFile(dir+historyBoundFile, bound) == nil && bound.State != "" {
		place.Dir = bound.State

		return place, nil
	}

	place.Dir, err = c.stateDir()

	return place, err
}

func (c historyCommands) stateDir() (string, error) {
	state, err := c.env.Source.StateHome()

	return filepath.Join(state, "hep"), err
}

// paths names the history and the configuration, for a caller and the process to
// see that they mean the same.
func (c historyCommands) paths() (string, error) {
	dir, err := c.dir()
	if err != nil {
		return "", err
	}

	path, err := c.configPath()

	return dir + "\n" + path, err
}

// build tells one program from another: releases by version and commit, and
// builds of a changed tree by their file.
func (c historyCommands) build() (version, build string) {
	info := buildInfo(c.env)
	build = info.Version + " " + info.Commit

	if info.Commit == "" || info.Modified {
		if file, err := os.Stat(executablePath(c.env)); err == nil {
			build += " " + strconv.FormatInt(file.Size(), 10) + " " + strconv.FormatInt(file.ModTime().UnixNano(), 10)
		}
	}

	return info.Version, build
}

// historyDaemonVariables are what the background process gets of the
// environment: where files are, and how the credential store and certificates are
// found. Nothing else of the caller's goes along.
var historyDaemonVariables = []string{
	"HOME", "USER", "LOGNAME", "XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_STATE_HOME", "XDG_RUNTIME_DIR",
	"DBUS_SESSION_BUS_ADDRESS", "SSL_CERT_FILE", "SSL_CERT_DIR", "TMPDIR",
}

func (c historyCommands) daemonEnv() []string {
	env := []string{"PATH=/usr/bin:/bin:/usr/sbin:/sbin"}

	for _, name := range historyDaemonVariables {
		if value := c.env.Source.Get(name); value != "" {
			env = append(env, name+"="+value)
		}
	}

	return env
}

// background is the hidden command that is the background process. hep starts it;
// by hand it does nothing.
func (c historyCommands) background() *cobra.Command {
	var (
		detach       string
		lock, socket int
	)

	cmd := &cobra.Command{
		Use: "background", Hidden: true, Short: "The background process of hep history; hep starts it",
		Args: noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if detach != "" {
				return daemon.Detach(
					daemon.Way(detach),
					executablePath(c.env),
					[]string{"history", "background"},
					c.daemonEnv(),
				)
			}

			return c.serve(cmd.Context(), lock, socket)
		},
	}
	cmd.Flags().StringVar(&detach, "detach", "", "Start it in this `WAY` and return")
	cmd.Flags().IntVar(&lock, "lock", 0, "The descriptor of its lock, when it renews itself")
	cmd.Flags().IntVar(&socket, "socket", 0, "The descriptor of its socket, when it renews itself")

	return cmd
}

// serve is the background process.
func (c historyCommands) serve(ctx context.Context, lockFile, socketFile int) (err error) {
	syscall.Umask(0o077)

	place, err := c.place()
	if err != nil {
		return err
	}

	var (
		lock     *daemon.Lock
		listener *net.UnixListener
		renewed  = lockFile > 0
	)

	if renewed {
		lock, listener, err = place.Resume(lockFile, socketFile)
	} else {
		lock, listener, err = c.start(ctx, place)
	}

	if err != nil {
		return err
	}

	// A stopped process ends what it does to files, also after a signal.
	release := exit.Hold()
	defer release()

	log, err := lock.OpenLog()
	if err != nil {
		return errors.Join(err, listener.Close(), lock.Release())
	}

	log.Add("runs, pid %d, renewed %t", os.Getpid(), renewed)

	work, stop := context.WithCancel(ctx)
	defer stop()

	s := &historyServer{
		c: c, log: log, resident: newHistoryResident(work, c), stop: stop, since: time.Now(), place: place, lock: lock,
	}
	s.version, s.build = c.build()

	if now, err := os.Stat(place.PIDFile()); err == nil && renewed {
		s.since = now.ModTime()
	}

	again := s.run(work, listener, renewed)

	if again {
		log.Add("renews itself")
		log.Close() //nolint:errcheck,gosec // It has nothing the next start needs.

		err = lock.Renew(listener, executablePath(c.env), func(lock, socket string) []string {
			return []string{"history", "background", "--lock=" + lock, "--socket=" + socket}
		}, c.daemonEnv())

		// It could not, for example because an update removed the program. The next
		// command starts it.
		return errors.Join(err, lock.Release())
	}

	log.Add("ends")

	return errors.Join(log.Close(), lock.Release())
}

// start takes the lock and listens, and tells the command that waits for it.
func (c historyCommands) start(ctx context.Context, place daemon.Place) (*daemon.Lock, *net.UnixListener, error) {
	report, err := daemon.Begin()
	if err != nil {
		return nil, nil, err
	}

	// Nothing may run while it is off, or before the first search began it.
	if _, err = c.policy(ctx); err == nil {
		var (
			dir   string
			found bool
		)

		if dir, err = c.dir(); err == nil {
			found, err = history.Exists(dir)
		}

		if err == nil && !found {
			err = history.ErrNone
		}
	}

	if err != nil {
		return nil, nil, errors.Join(err, report.End(err))
	}

	lock, err := place.Take()
	if err != nil {
		return nil, nil, errors.Join(err, report.End(err))
	}

	listener, err := lock.Listen(ctx)
	if err == nil {
		err = lock.Announce(listener.Addr().String(), time.Now())
	}

	if err != nil {
		return nil, nil, errors.Join(err, lock.Release(), report.End(err))
	}

	return lock, listener, report.End(nil)
}

type historyServer struct {
	c        historyCommands
	log      *daemon.Log
	resident *historyResident
	stop     context.CancelFunc
	since    time.Time
	place    daemon.Place
	lock     *daemon.Lock
	// version and build are this program's, taken at the start: an update can
	// put another file in its place.
	version, build string
}

// run serves until it is stopped, or is to renew itself (again).
func (s *historyServer) run(ctx context.Context, listener *net.UnixListener, renewed bool) (again bool) {
	var calls, workers sync.WaitGroup

	ended := make(chan struct{})

	workers.Go(s.resident.run)

	keeper := make(chan error, 1)
	go func() { keeper <- s.resident.keepModel(ended) }()

	accepting := s.accept(ctx, listener, &calls)
	idle := s.c.hooks().Idle

	if renewed {
		lean() // Nobody asked for anything yet.
	} else {
		// The command that started it may be gone with its terminal already.
		s.resident.request()
	}

	quiet := time.NewTimer(idle)

	defer quiet.Stop()

	for !again && ctx.Err() == nil {
		due := false

		select {
		case <-ctx.Done():
			continue
		case <-s.resident.beat:
			quiet.Reset(idle)

			due = s.resident.dirty.Load()
		case <-quiet.C:
			due = s.resident.used.Load()

			switch {
			case !s.lock.Mine():
				s.stop() // Nobody can find it any more.
			case due:
				quiet.Reset(idle) // for when it is not idle just now
			default:
				quiet.Reset(historyMine)
			}
		}

		if !due || ctx.Err() != nil || !s.resident.idle() {
			continue
		}

		// No call may be taken and lost: the door closes first.
		listener.SetDeadline(time.Now()) //nolint:errcheck,gosec // A closed socket has no deadline.
		<-accepting

		if again = s.resident.idle(); !again {
			listener.SetDeadline(time.Time{}) //nolint:errcheck,gosec // As above.

			accepting = s.accept(ctx, listener, &calls)
		}
	}

	s.stop()

	if !again {
		listener.Close() //nolint:errcheck,gosec // Nobody is served any more.
	}

	<-accepting
	calls.Wait()
	workers.Wait()
	s.resident.fetching.Wait()
	close(ended)
	<-keeper //nolint:errcheck // It carries nothing.

	return again
}

// accept serves connections until the listener closes or has a deadline.
func (s *historyServer) accept(ctx context.Context, listener *net.UnixListener, calls *sync.WaitGroup) <-chan struct{} {
	done := make(chan struct{})

	go func() {
		defer close(done)

		for {
			conn, err := daemon.Accept(listener)
			if errors.Is(err, os.ErrDeadlineExceeded) {
				return
			}

			if err != nil {
				s.stop() // Without its door it is of no use; the next command starts another.

				return
			}

			s.resident.busy.Add(1)
			calls.Go(func() {
				asked := s.serve(ctx, conn)

				s.resident.busy.Add(-1)

				// Who only looks at `status` doesn't keep it from being idle.
				if asked {
					s.resident.beats()
				} else if !s.resident.used.Load() {
					lean()
				}
			})
		}
	}()

	return done
}

// serve answers one call, and reports whether that was a question.
func (s *historyServer) serve(ctx context.Context, conn *net.UnixConn) (asked bool) {
	defer conn.Close() //nolint:errcheck // The caller has its answer, or is gone.

	begun := time.Now()

	conn.SetReadDeadline(begun.Add(historyAckWait)) //nolint:errcheck,gosec // A closed connection fails the read.

	line, err := bufio.NewReader(io.LimitReader(conn, historyCallMax)).ReadBytes('\n')
	if err != nil {
		return false
	}

	reply := func(r historyReply) {
		r.Protocol, r.Version = historyProtocol, s.version

		if body, err := sonic.Marshal(r); err == nil {
			conn.Write(append(body, '\n')) //nolint:errcheck,gosec // The caller sees a broken connection.
		}
	}

	var call historyCall
	if sonic.Unmarshal(line, &call) != nil {
		reply(historyReply{Refused: "version"})

		return false
	}

	switch call.Op {
	case "stop":
		s.log.Add("was asked to end")
		s.stop()
		reply(historyReply{Taken: true})

		return false
	case "state":
		reply(historyReply{Taken: true, State: s.state()})

		return false
	}

	paths, err := s.c.paths()

	switch {
	case call.Protocol != historyProtocol || call.Build != s.build || call.Op != "ask" || call.Ask == nil:
		reply(historyReply{Refused: "version"})

		return false
	case err != nil || call.Place != paths:
		reply(historyReply{Refused: "place"})

		return false
	}

	reply(historyReply{Taken: true})
	s.resident.client.Store(s.c.downloader(call.Proxy))

	answer := s.ask(ctx, conn, call.Ask)
	reply(answer)

	code := exit.OK
	if answer.Failed != nil {
		code = answer.Failed.Code
	}

	s.log.Add("answered in %d ms: %s", time.Since(begun).Milliseconds(), code.Name())

	return true
}

func (s *historyServer) ask(ctx context.Context, conn *net.UnixConn, ask *historyAsk) (reply historyReply) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	// A caller that goes away needs no answer.
	conn.SetReadDeadline(time.Time{}) //nolint:errcheck,gosec // As in serve.

	go func() {
		conn.Read(make([]byte, 1)) //nolint:errcheck,gosec // It ends when the caller does.
		cancel()
	}()

	defer func() {
		if recover() != nil {
			// What it says can be a person's text. The next command starts anew.
			s.log.Add("failed in %s", failedIn())
			s.stop()

			reply = historyReply{Failed: &historyFailure{Message: "it failed", Code: exit.Failure, Yourself: true}}
		}
	}()

	s.resident.used.Store(true)

	// Each caller hears its own notes.
	var notes bytes.Buffer

	env := *s.c.env
	env.Stderr, env.warned = &notes, xsync.NewMap[string, struct{}]()

	answer, err := historyCommands{env: &env}.answer(ctx, ask, s.resident)
	if err == nil {
		return historyReply{Answer: answer, Notes: notes.String()}
	}

	failed := &historyFailure{Message: err.Error(), Code: exit.CodeOf(err)}

	if _, ok := errors.AsType[historyKeyError](err); ok {
		// The caller can reach a credential store that this process can't, or no
		// longer.
		failed.Yourself = true

		s.stop()
	}

	if s.resident.ctx.Err() != nil {
		failed.Yourself = true
	}

	return historyReply{Failed: failed, Notes: notes.String()}
}

// failedIn is the function that failed, by name alone.
func failedIn() string {
	callers := make([]uintptr, 32)
	frames := runtime.CallersFrames(callers[:runtime.Callers(3, callers)])

	for {
		frame, more := frames.Next()
		if strings.Contains(frame.Function, "hep-cli/") || !more {
			return frame.Function
		}
	}
}

func (s *historyServer) state() *historyBackground {
	work, download := s.resident.work.Load(), s.resident.download.Load()

	var doing []string

	if work.Step != "" {
		step := work.Step
		if work.Of > 0 {
			step += " (" + strconv.Itoa(work.Done) + " of " + strconv.Itoa(work.Of) + ")"
		}

		doing = append(doing, step)
	}

	if download.Running {
		doing = append(doing, historyFetching+" ("+percent(download.Done, download.Of)+")")
	}

	state := &historyBackground{
		Running: true, PID: os.Getpid(), Since: &s.since, Version: s.version, Doing: strings.Join(doing, ", "),
		Failed: download.Failed,
	}

	if work.Err != nil && state.Failed == "" {
		state.Failed = work.Err.Error()
	}

	if state.Doing == "" {
		state.Doing = "nothing"
	}

	return state
}

// downloader is the client that downloads the model, through the caller's proxy.
func (c historyCommands) downloader(proxy string) *http.Client {
	client := c.hooks().HTTP
	if proxy == "" || client.Transport != nil {
		return client
	}

	address, err := url.Parse(proxy)
	if err != nil {
		return client
	}

	through := *client
	through.Transport = &http.Transport{Proxy: http.ProxyURL(address), ForceAttemptHTTP2: true}

	return &through
}

// proxy is the proxy this command's environment names for the download.
func (c historyCommands) proxy() string {
	//nolint:noctx // It is never sent.
	request, err := http.NewRequest(http.MethodGet, c.hooks().Model.Origin, http.NoBody)
	if err != nil {
		return ""
	}

	address, err := http.ProxyFromEnvironment(request)
	if err != nil || address == nil {
		return ""
	}

	return address.String()
}

// lean gives back the memory the start took.
func lean() {
	debug.FreeOSMemory()
	daemon.TrimProgram()
}

// historyKeyError is a key that can't be read.
type historyKeyError struct{ error }

func (e historyKeyError) Unwrap() error { return e.error }

// historyUnavailable is why the background process does not answer. The command
// then answers itself.
type historyUnavailable struct {
	why string
	// quiet needs no note: it ended because it was told to.
	quiet bool
}

var errHistoryHangs = &historyUnavailable{why: "it does not answer; `hep history shutdown` ends it"}

func (e *historyUnavailable) Error() string { return e.why }

// call sends one call and reads the reply to its end. A nil taken reply is a
// connection that broke before the process took the call.
func (c historyCommands) call(ctx context.Context, at *daemon.Running, call *historyCall) (_ *historyReply, err error) {
	conn, err := at.Dial(ctx, historyAckWait)
	if err != nil {
		return nil, err
	}

	defer conn.Close() //nolint:errcheck // The reply is read.

	stop := context.AfterFunc(ctx, func() { conn.SetDeadline(time.Now()) }) //nolint:errcheck,gosec // Ends the read.
	defer stop()

	call.Protocol = historyProtocol
	call.Version, call.Build = c.build()

	if call.Place, err = c.paths(); err != nil {
		return nil, err
	}

	body, err := sonic.Marshal(call)
	if err != nil {
		return nil, err
	}

	if _, err = conn.Write(append(body, '\n')); err != nil {
		return nil, err
	}

	conn.SetReadDeadline(time.Now().Add(historyAckWait)) //nolint:errcheck,gosec // A closed connection fails the read.

	lines, reply := bufio.NewReader(conn), &historyReply{}

	read := func() error {
		line, err := lines.ReadBytes('\n')
		if err == nil {
			*reply = historyReply{}
			err = sonic.Unmarshal(line, reply)
		}

		return err
	}

	if err = read(); err != nil || reply.Refused != "" || call.Op != "ask" {
		return reply, err
	}

	// It took the call, and answers as long as the caller waits.
	limit, _ := ctx.Deadline()
	conn.SetReadDeadline(limit) //nolint:errcheck,gosec // As above.

	return reply, read()
}

func (c historyCommands) stopCall(ctx context.Context, at *daemon.Running) error {
	_, err := c.call(ctx, at, &historyCall{Op: "stop"})

	return err
}

// ask answers ask in the background process, which it starts when none runs, and
// else in this one.
func (c historyCommands) ask(ctx context.Context, ask *historyAsk) (*historyAnswer, error) {
	if hooks := c.hooks(); c.env.Executable == nil || hooks.Here {
		return c.answer(ctx, ask, nil)
	}

	// What only the caller's environment allows, or says, comes first: nothing
	// starts while it is off.
	policy, err := c.policy(ctx)
	if err != nil {
		return nil, err
	}

	if _, err = policy.visible(ask.Caller); err != nil {
		return c.answer(ctx, ask, nil) // It refuses, and starts nothing.
	}

	if ask.Question != "" {
		if !policy.some() {
			return nil, errHistoryEmpty
		}

		if err = c.begin(ctx); err != nil {
			return nil, err
		}
	}

	limited, cancel := context.WithTimeout(ctx, c.hooks().Wait+c.hooks().Patience)
	defer cancel()

	reply, err := c.reach(limited, &historyCall{Op: "ask", Proxy: c.proxy(), Ask: ask})

	if ctx.Err() != nil {
		return nil, ctx.Err()
	}

	if limited.Err() != nil {
		err = errHistoryHangs
	}

	if err != nil {
		if unavailable, ok := errors.AsType[*historyUnavailable](err); !ok || !unavailable.quiet {
			c.env.noteOnce("hep: the background process of hep history does not answer (" + err.Error() +
				"), so this command does the work itself")
		}

		if errors.Is(err, errHistoryHangs) {
			return c.answerSoon(ctx, ask)
		}

		return c.answer(ctx, ask, nil)
	}

	if reply.Notes != "" {
		c.env.noteOnce(strings.TrimSuffix(reply.Notes, "\n"))
	}

	if reply.Failed != nil {
		return nil, exit.With(reply.Failed.Code, errors.New(reply.Failed.Message))
	}

	return reply.Answer, nil
}

// answerSoon is answer beside a process that hangs. It can hold any lock of the
// database, and SQLite does not always let a wait for one be ended: after the limit
// the command goes without an answer.
func (c historyCommands) answerSoon(ctx context.Context, ask *historyAsk) (*historyAnswer, error) {
	ctx, cancel := context.WithTimeout(ctx, c.hooks().Wait+history.AnswerPatience+historyGrace)
	defer cancel()

	// What it leaves behind may still write notes when the command is done.
	var notes bytes.Buffer

	env := *c.env
	env.Stderr, env.warned = &notes, xsync.NewMap[string, struct{}]()

	type result struct {
		answer *historyAnswer
		err    error
	}

	done := make(chan result, 1)

	go func() {
		answer, err := historyCommands{env: &env}.answer(ctx, ask, nil)
		done <- result{answer, err}
	}()

	select {
	case r := <-done:
		if notes.Len() > 0 {
			c.env.noteOnce(strings.TrimSuffix(notes.String(), "\n"))
		}

		if errors.Is(r.err, context.DeadlineExceeded) {
			return nil, errHistoryBusy
		}

		return r.answer, r.err
	case <-ctx.Done():
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return nil, errHistoryBusy
		}

		return nil, ctx.Err()
	}
}

// reach calls the background process, and first starts or replaces it.
func (c historyCommands) reach(ctx context.Context, call *historyCall) (*historyReply, error) {
	place, err := c.place()
	if err != nil {
		return nil, err
	}

	dir, err := c.dir()
	if err != nil {
		return nil, err
	}

	if found, err := history.Exists(dir); err != nil || !found {
		return nil, errors.Join(err, &historyUnavailable{why: "there is nothing to answer from", quiet: true})
	}

	// Without the gate at first: most of the time it runs.
	reply, err := c.tryCall(ctx, place, call)
	if err == nil || !errors.Is(err, errHistoryStart) {
		return reply, err
	}

	leave, err := place.Gate(ctx, 2*historyAckWait)
	if err != nil {
		return nil, err
	}

	// Another command can have started it meanwhile.
	reply, err = c.tryCall(ctx, place, call)
	if err == nil || !errors.Is(err, errHistoryStart) {
		leave()

		return reply, err
	}

	err = daemon.Start(ctx, daemon.Program{
		Path: executablePath(c.env), Env: c.daemonEnv(),
		Args: func(way daemon.Way) []string { return []string{"history", "background", "--detach=" + string(way)} },
	}, c.env.Source.Get("XDG_RUNTIME_DIR"))

	leave()

	if err != nil && !errors.Is(err, daemon.ErrHeld) {
		return nil, err
	}

	if reply, err = c.tryCall(ctx, place, call); errors.Is(err, errHistoryStart) {
		err = &historyUnavailable{why: "it ended at once"}
	}

	return reply, err
}

// errHistoryStart is no background process, or one of an older hep that was
// ended: a new one is to be started.
var errHistoryStart = errors.New("none runs")

func (c historyCommands) tryCall(
	ctx context.Context, place daemon.Place, call *historyCall,
) (*historyReply, error) {
	at, err := c.running(ctx, place)
	if err != nil {
		return nil, err
	}

	if at == nil {
		return nil, errHistoryStart
	}

	reply, err := c.call(ctx, at, call)

	switch {
	case ctx.Err() != nil:
		return nil, ctx.Err()
	case err != nil:
		// It ended in between, or hangs.
		if now, e := place.Find(); e != nil || now == nil || now.PID != at.PID {
			return nil, errHistoryStart
		}

		return nil, errHistoryHangs
	case reply.Refused == "place":
		return nil, &historyUnavailable{why: "it is another history's, because XDG_DATA_HOME or XDG_CONFIG_HOME differ"}
	case reply.Refused != "":
		mine, _ := c.build()
		if semver.IsValid(mine) && semver.IsValid(reply.Version) && semver.Compare(reply.Version, mine) > 0 {
			return nil, &historyUnavailable{why: "it is of the newer hep " + terminalText(reply.Version)}
		}

		if _, err = place.Stop(ctx, c.stopCall); err != nil {
			return nil, err
		}

		return nil, errHistoryStart
	case reply.Failed != nil && reply.Failed.Yourself:
		return nil, &historyUnavailable{why: reply.Failed.Message, quiet: true}
	case reply.Failed == nil && reply.Answer == nil:
		return nil, &historyUnavailable{why: "it gave no answer"}
	}

	return reply, nil
}

// running is the background process, once it listens; nil for none. While
// another command deletes, it holds the lock without listening.
func (c historyCommands) running(ctx context.Context, place daemon.Place) (*daemon.Running, error) {
	limit := time.NewTimer(historyAckWait)
	defer limit.Stop()

	again := time.NewTicker(10 * time.Millisecond)
	defer again.Stop()

	for {
		at, err := place.Find()
		if err != nil || at == nil || at.Socket != "" {
			return at, err
		}

		if at.Elsewhere() {
			return nil, &historyUnavailable{why: "it runs in another container"}
		}

		select {
		case <-again.C:
		case <-limit.C:
			return nil, &historyUnavailable{why: "another hep is deleting from the history"}
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

func (c historyCommands) shutdown() *cobra.Command {
	return &cobra.Command{
		Use:   "shutdown",
		Short: "End the background process of hep history",
		Long: "End the background process that reads conversations and answers searches, and wait until it is gone. What it " +
			"has read stays. When none runs there is nothing to do, and that is no error.\n\n" +
			"The next `hep history search`, `show` or `quote` starts it again. To keep it from running, turn hep history off " +
			"with `hep history off`, or write `enabled: false` in history.yaml.",
		Args: noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			place, err := c.place()
			if err != nil {
				return err
			}

			if err = place.Settle(cmd.Context(), 2*historyAckWait); err != nil {
				return err
			}

			ran, err := place.Stop(cmd.Context(), c.stopCall)
			if err != nil {
				return err
			}

			if err = place.Tidy(); err != nil {
				return err
			}

			if jsonOutput(cmd) {
				ended := struct {
					Ended bool `json:"ended"`
					PID   int  `json:"pid,omitempty"`
				}{}
				if ran != nil {
					ended.Ended, ended.PID = true, ran.PID
				}

				return printJSON(cmd, ended)
			}

			text := "No background process of hep history runs."
			if ran != nil {
				text = "The background process of hep history (PID " + strconv.Itoa(
					ran.PID,
				) + ") has ended. The next search starts it again."
			}

			_, err = io.WriteString(cmd.OutOrStdout(), text+"\n")

			return err
		},
	}
}

// state is what the background process says of itself. It never starts one.
func (c historyCommands) state(ctx context.Context) (*historyBackground, error) {
	place, err := c.place()
	if err != nil {
		return nil, err
	}

	at, err := place.Find()
	if err == nil && at != nil && at.Elsewhere() {
		return &historyBackground{Running: true, Doing: "it runs in another container"}, nil
	}

	if err != nil || at == nil || at.Socket == "" {
		return &historyBackground{}, err
	}

	// Before the question, which itself takes some.
	memory := daemon.Memory(ctx, at.PID)
	state := &historyBackground{Running: true, PID: at.PID, Since: &at.Since, Doing: "it does not answer"}

	if reply, err := c.call(ctx, at, &historyCall{Op: "state"}); err == nil && reply.State != nil {
		state = reply.State
	}

	state.Memory = memory

	return state, nil
}
