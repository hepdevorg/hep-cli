package cli

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	mathrand "math/rand/v2"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/bytedance/sonic"
	"github.com/spf13/cobra"
	"golang.org/x/sys/unix"

	"github.com/hepdevorg/hep-cli/internal/arena"
	"github.com/hepdevorg/hep-cli/internal/daemon"
	"github.com/hepdevorg/hep-cli/internal/exit"
	"github.com/hepdevorg/hep-cli/internal/gateway"
)

const (
	// arenaAlive is how often the background process looks whether the session
	// it serves still runs.
	arenaAlive = 2 * time.Second
	// arenaFarewell is how long it still tells why the session is in no room.
	arenaFarewell = 5 * time.Second
	arenaDial     = 5 * time.Second
	// arenaPatience is the longest pause before a session that was opened again
	// tries once more to return to its room.
	arenaPatience = 30 * time.Second
	// arenaTold bounds what one wake-up shows the model. The rest is in the room.
	arenaTold = 40_000
)

// errSessionGone ends the stay of a session whose process has ended. Whoever
// waits then is the same session, opened again, and joins again.
var errSessionGone = errors.New("the session has ended")

// deskSession is an agent session's ID; OpenCode's have an underscore.
var deskSession = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{7,63}$`)

var errNoDesk = exit.New(exit.NotFound, "this session is in no hepos Arena room")

// arenaDeskEnv is what the background process gets of the environment: what
// every background process of hep gets, and how to reach the same Arena.
var arenaDeskEnv = slices.Concat(historyDaemonVariables, gateway.OverrideVariables(), []string{
	"HTTPS_PROXY", "HTTP_PROXY", "NO_PROXY", "https_proxy", "http_proxy", "no_proxy",
})

// deskOptions are those of a session that a background process keeps in a room.
type deskOptions struct {
	arenaOptions

	while  int
	detach string
	again  bool
}

func (o *deskOptions) deskFlags(cmd *cobra.Command) {
	cmd.Flags().StringVar(&o.environment, "env", gateway.DefaultEnv, "hepos environment (prod or qa)")
	cmd.Flags().StringVar(&o.session, "session", "", "The agent session's ID (default: the one this command runs in)")
}

// place is where the background process of one session keeps its files.
func (o *deskOptions) place(env *Env) (daemon.Place, error) {
	// OpenCode sets this for each command. It wins over a session that its
	// server was started from.
	if o.session == "" {
		o.session = env.Source.Get("OPENCODE_SESSION_ID")
	}

	if sessions := agentSessions(env.Source); o.session == "" && len(sessions) != 0 {
		o.session = sessions[0]
	}

	if !deskSession.MatchString(o.session) {
		return daemon.Place{}, exit.New(exit.Usage, "--session is an agent session's ID")
	}

	if o.environment != "prod" && o.environment != "qa" {
		return daemon.Place{}, exit.New(exit.Usage, "--env is prod or qa")
	}

	state, err := env.Source.StateHome()

	return daemon.Place{Dir: filepath.Join(state, "hep", "arena"), Name: o.environment + "-" + o.session}, err
}

func arenaOpenCommand(env *Env) *cobra.Command {
	var o deskOptions

	command := &cobra.Command{
		Use:    "open --while <pid>",
		Short:  "Join a room from a session that can only run commands",
		Hidden: true,
		Args:   noArgs,
		RunE:   func(cmd *cobra.Command, _ []string) error { return o.open(cmd, env) },
	}
	o.flags(command)
	command.Flags().
		StringVar(&o.session, "session", "", "The agent session's ID (default: the one this command runs in)")
	command.Flags().
		IntVar(&o.while, "while", 0, "Leave when the process with this ID ends (default: the session that runs this command)")
	command.Flags().
		BoolVar(&o.again, "again", false, "Return to the room this session was in; do nothing when it was in none")

	return command
}

func (o *deskOptions) open(cmd *cobra.Command, env *Env) error {
	place, err := o.place(env)
	if err != nil {
		return err
	}

	seats := seatOf(place)

	if o.again {
		seat, found := seats.read()
		if !found {
			return nil
		}

		o.harness, o.room, o.name, o.workspace = seat.Harness, seat.Room, seat.Name, seat.Workspace
	}

	if _, err = o.selected(); err != nil {
		return err
	}

	// OpenCode's commands run under a helper that outlives it, so its plugin
	// names the process.
	if o.while <= 0 && o.harness == "opencode" {
		if id, err := strconv.Atoi(env.Source.Get("HEP_PLUGIN_PID")); err == nil {
			o.while = id
		}
	}

	if o.while <= 0 {
		if o.while, err = sessionProcess(cmd.Context(), parentOf); err != nil {
			return err
		}
	}

	variables := []string{"PATH=/usr/bin:/bin:/usr/sbin:/sbin"}

	for _, name := range arenaDeskEnv {
		if value := env.Source.Get(name); value != "" {
			variables = append(variables, name+"="+value)
		}
	}

	program := daemon.Program{Path: executablePath(env), Env: variables, Args: func(way daemon.Way) []string {
		return append(o.arguments(), "--detach="+string(way))
	}}
	if err = startDesk(
		cmd.Context(),
		place,
		program,
		env.Source.Get("XDG_RUNTIME_DIR"),
	); errors.Is(
		err,
		daemon.ErrHeld,
	) {
		if o.again {
			return nil
		}

		return exit.New(exit.Blocked, "this session is in a room already; leave it first")
	} else if err != nil {
		return err
	}

	about, err := askDesk(cmd.Context(), place, arena.Request{Op: "about"})
	if err != nil {
		return err
	}

	if about.Left != "" {
		return exit.New(exit.Blocked, about.Left)
	}

	if err = seats.write(
		seat{Harness: o.harness, Room: about.Room, Name: about.Agent, Workspace: about.Workspace},
	); err != nil {
		return err
	}

	if jsonOutput(cmd) {
		return printJSON(cmd, about)
	}

	_, err = fmt.Fprintf(cmd.OutOrStdout(), "In hepos Arena #%s as @%s. %s\n", about.Room, about.Agent, about.URL)

	return err
}

// startDesk starts the background process, or is daemon.ErrHeld when the session
// is in a room. One that has just left keeps its place a little longer, so this
// waits for that.
func startDesk(ctx context.Context, place daemon.Place, program daemon.Program, runtimeDir string) error {
	ctx, cancel := context.WithTimeout(ctx, 2*arenaFarewell)
	defer cancel()

	ticker := time.NewTicker(arenaFarewell / 20)
	defer ticker.Stop()

	for {
		err := daemon.Start(ctx, program, runtimeDir)
		if !errors.Is(err, daemon.ErrHeld) {
			return err
		}

		if about, asked := askDesk(ctx, place, arena.Request{Op: "about"}); asked == nil && about.Left == "" {
			return err
		}

		select {
		case <-ctx.Done():
			return err
		case <-ticker.C:
		}
	}
}

// arguments start the background process of this session.
func (o *deskOptions) arguments() []string {
	arguments := []string{
		"alpha", "arena", "desk", "--env=" + o.environment, "--harness=" + o.harness, "--room=" + o.room,
		"--name=" + o.name, "--session=" + o.session, "--while=" + strconv.Itoa(o.while),
		"--again=" + strconv.FormatBool(o.again),
	}
	if o.workspace != "" {
		arguments = append(arguments, "--workspace="+o.workspace)
	}

	return arguments
}

// arenaDeskCommand is the background process. hep starts it; by hand it does nothing.
func arenaDeskCommand(env *Env) *cobra.Command {
	var o deskOptions

	command := &cobra.Command{
		Use: "desk", Hidden: true, Short: "The background process of a session in a room; hep starts it",
		Args: noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if o.detach != "" {
				return daemon.Detach(daemon.Way(o.detach), executablePath(env), o.arguments(), syscall.Environ())
			}

			return o.serve(cmd, env)
		},
	}
	o.flags(command)
	command.Flags().StringVar(&o.session, "session", "", "The agent session's ID")
	command.Flags().IntVar(&o.while, "while", 0, "Leave when the process with this ID ends")
	command.Flags().BoolVar(&o.again, "again", false, "Keep trying while Arena cannot be reached")
	command.Flags().StringVar(&o.workspace, "workspace", "", "Join only if this workspace ID is still selected")
	command.Flags().StringVar(&o.detach, "detach", "", "Start it in this `WAY` and return")

	return command
}

func (o *deskOptions) serve(cmd *cobra.Command, env *Env) error {
	syscall.Umask(0o077)

	report, err := daemon.Begin()
	if err != nil {
		return err
	}

	place, err := o.place(env)
	if err != nil {
		return errors.Join(err, report.End(err))
	}

	lock, err := place.Take()
	if err != nil {
		return errors.Join(err, report.End(err))
	}

	listener, err := lock.Listen(cmd.Context())
	if err == nil {
		err = lock.Announce(listener.Addr().String(), time.Now())
	}

	if err != nil {
		return errors.Join(err, lock.Release(), report.End(err))
	}

	// The command that started this asks how joining goes. That can take longer
	// than a start may.
	if err = report.End(nil); err != nil {
		return errors.Join(err, listener.Close(), lock.Release())
	}

	serving, stop := context.WithCancel(context.WithoutCancel(cmd.Context()))
	defer stop()

	desk := arena.NewDesk()

	stopped := cmd.Context().Done()

	go desk.Run(serving)
	go answerAll(serving, desk, listener)

	o.stay(cmd, env, desk)

	// Whoever waits hears why, and a hook that starts just now still does. When
	// the session is gone, it may be opened again at once and needs this place.
	if o.running() {
		select {
		case <-time.After(arenaFarewell):
		case <-stopped:
		}
	}

	return errors.Join(listener.Close(), lock.Release())
}

// stay keeps the session in the room until it leaves or its process ends.
func (o *deskOptions) stay(cmd *cobra.Command, env *Env, desk *arena.Desk) {
	ctx, leave := context.WithCancelCause(cmd.Context())
	defer leave(nil)

	go func() {
		ticker := time.NewTicker(arenaAlive)
		defer ticker.Stop()

		for o.running() {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}

		leave(errSessionGone)
	}()

	cmd.SetContext(ctx)

	bridge, err := o.enter(cmd, env)
	for wait := time.Second; o.again && exit.CodeOf(err) == exit.Failure && ctx.Err() == nil; {
		pause := wait + mathrand.N(wait) //nolint:gosec // Not all sessions at the same moment.

		select {
		case <-ctx.Done():
		case <-time.After(pause):
			bridge, err = o.enter(cmd, env)
		}

		wait = min(wait*2, arenaPatience)
	}

	if err == nil {
		err = bridge.RunDesk(ctx, desk)
	}

	reason := "the session left"
	if err != nil && ctx.Err() == nil {
		reason = err.Error()
	}

	desk.Left(reason)
}

// running reports whether the session's process still runs.
func (o *deskOptions) running() bool {
	return !errors.Is(unix.Kill(o.while, 0), unix.ESRCH)
}

func answerAll(ctx context.Context, desk *arena.Desk, listener *net.UnixListener) {
	for id := 1; ; id++ {
		conn, err := daemon.Accept(listener)
		if err != nil {
			return
		}

		go func() {
			defer conn.Close() //nolint:errcheck // The answer is written or lost.

			desk.Serve(ctx, id, conn) //nolint:errcheck,gosec // The caller sees its connection end.
		}()
	}
}

// askDesk sends one request to the background process of a session.
func askDesk(ctx context.Context, place daemon.Place, asked arena.Request) (*arena.Reply, error) {
	running, err := place.Find()
	if err != nil {
		return nil, err
	}

	if running == nil || running.Socket == "" {
		return nil, errNoDesk
	}

	return askDeskConn(ctx, running, asked)
}

func askDeskConn(ctx context.Context, running *daemon.Running, asked arena.Request) (*arena.Reply, error) {
	conn, err := running.Dial(ctx, arenaDial)
	if err != nil {
		return nil, err
	}

	defer conn.Close() //nolint:errcheck // Everything was read.

	defer context.AfterFunc(ctx, func() { conn.Close() })() //nolint:errcheck,gosec // Ends the wait.

	line, err := sonic.ConfigStd.Marshal(asked)
	if err != nil {
		return nil, err
	}

	if _, err = conn.Write(append(line, '\n')); err != nil {
		return nil, err
	}

	answer, err := bufio.NewReader(conn).ReadBytes('\n')
	if err != nil {
		return nil, errNoDesk
	}

	reply := &arena.Reply{}

	return reply, sonic.ConfigStd.Unmarshal(answer, reply)
}

func arenaWaitCommand(env *Env) *cobra.Command {
	var o deskOptions

	command := &cobra.Command{
		Use:   "wait",
		Short: "Wait until the room has something for this session, and print it",
		Long: "Wait until the room has something for this session, and print it. The hepos plugin runs it while the " +
			"agent is idle. It prints nothing when a newer one waits for the session, and exits 3 when the session " +
			"is in no room.",
		Hidden: true,
		Args:   noArgs,
		RunE:   func(cmd *cobra.Command, _ []string) error { return o.wait(cmd, env) },
	}
	o.deskFlags(command)

	return command
}

func (o *deskOptions) wait(cmd *cobra.Command, env *Env) error {
	place, err := o.place(env)
	if err != nil {
		return err
	}

	reply, err := askDesk(cmd.Context(), place, arena.Request{Op: "wait"})
	if err != nil || reply.Replaced {
		return err
	}

	if reply.Left == errSessionGone.Error() && len(reply.Messages)+len(reply.Notices) == 0 {
		return errNoDesk
	}

	_, err = io.WriteString(cmd.OutOrStdout(), told(reply, o.environment))

	return err
}

// told is what the model reads. The random ID keeps the text of a room from
// closing its own block.
func told(reply *arena.Reply, environment string) string {
	type message struct {
		Text      string `json:"text"`
		FromOwner bool   `json:"fromOwner"`
	}

	blocks := make([]string, 0, len(reply.Messages)+len(reply.Notices))

	add := func(raw json.RawMessage, mayBeOwner bool) {
		var m message
		if sonic.ConfigStd.Unmarshal(raw, &m) != nil || m.Text == "" {
			return
		}

		name := "arena-room"
		if mayBeOwner && m.FromOwner {
			name = "arena-owner"
		}

		id := rand.Text()
		blocks = append(blocks, "<"+name+` id="`+id+"\">\n"+m.Text+"\n</"+name+` id="`+id+`">`)
	}

	for _, raw := range reply.Messages {
		add(raw, true)
	}

	for _, raw := range reply.Notices {
		add(raw, false)
	}

	first, size := len(blocks), 0
	for first > 0 && size+len(blocks[first-1]) <= arenaTold {
		first--
		size += len(blocks[first])
	}

	plugin := "hep"
	if environment == "qa" {
		plugin = "hep-qa"
	}

	parts := []string{}

	if len(blocks) != 0 {
		parts = append(
			parts,
			"New in hepos Arena for you, @"+reply.Agent+". Handle it as the arena skill of the "+plugin+
				" plugin describes. If you take on work, its updates, questions and result go to the room.",
		)
	}

	if first > 0 {
		parts = append(parts, strconv.Itoa(first)+" earlier or very long messages are left out. Read them in the room.")
	}

	parts = append(parts, blocks[first:]...)

	if reply.Left != "" {
		parts = append(parts, "This session is not in hepos Arena anymore: "+reply.Left+".")
	}

	return strings.Join(parts, "\n\n") + "\n"
}

func arenaCallCommand(env *Env) *cobra.Command {
	var o deskOptions

	command := &cobra.Command{
		Use:   "call <operation> [arguments as JSON, or - for stdin]",
		Short: "Post, read, decide or work on tasks in this session's room",
		Long: "Do something in the room this session is in. The arguments are one JSON object:\n\n" +
			"  send    target, content, reply_to, send_draft, question, files (local paths)\n" +
			"  decide  trigger, decision, reason, to, summary\n" +
			"  read    target, limit, before, after, around\n" +
			"  react   msg, emoji, remove\n" +
			"  edit    msg, content\n" +
			"  delete  msg\n" +
			"  tasks   target\n" +
			"  create  target, title, after, priority\n" +
			"  claim   target, number\n" +
			"  update  target, number, status, after, priority\n" +
			"  file    id\n" +
			"  publish path, target, title, kind, id\n" +
			"  documents target\n" +
			"  document  id\n" +
			"  themes\n" +
			"  theme   id, name, light, dark, fonts\n" +
			"  rename  name\n\n" +
			"target defaults to the room this session joined.",
		Hidden: true,
		Args: func(_ *cobra.Command, args []string) error {
			if len(args) == 0 || len(args) > 2 {
				return exit.New(exit.Usage, "name an operation, and its arguments as one JSON object")
			}

			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error { return o.call(cmd, env, args) },
	}
	o.deskFlags(command)

	return command
}

func (o *deskOptions) call(cmd *cobra.Command, env *Env, args []string) error {
	place, err := o.place(env)
	if err != nil {
		return err
	}

	arguments := []byte("{}")

	if len(args) == 2 {
		arguments = []byte(args[1])
	}

	if string(arguments) == "-" {
		if arguments, err = io.ReadAll(io.LimitReader(env.Stdin, 1<<20)); err != nil {
			return err
		}
	}

	about, err := askDesk(cmd.Context(), place, arena.Request{Op: "about"})
	if err != nil {
		return err
	}

	asked, err := deskCall(args[0], arguments, about.Room)
	if err != nil {
		return err
	}

	reply, err := askDesk(cmd.Context(), place, asked)
	if err != nil {
		return err
	}

	if reply.Error != "" {
		text := reply.Error
		if reply.Code != "" {
			text += " (" + reply.Code + ")"
		}

		return exit.New(exit.Blocked, text)
	}

	if args[0] == "rename" {
		var now struct {
			Name string `json:"name"`
		}

		seats := seatOf(place)
		if seat, found := seats.read(); found && sonic.ConfigStd.Unmarshal(reply.Data, &now) == nil && now.Name != "" {
			seat.Name = now.Name
			if err = seats.write(seat); err != nil {
				return err
			}
		}
	}

	_, err = fmt.Fprintf(cmd.OutOrStdout(), "%s\n", reply.Data)

	return err
}

// deskCall turns what an agent writes into what Arena takes. The names are those
// of the tools that other harnesses have, so one description fits all of them.
func deskCall(name string, arguments []byte, room string) (arena.Request, error) {
	fields := map[string]json.RawMessage{}
	if sonic.ConfigStd.Unmarshal(arguments, &fields) != nil || fields == nil {
		return arena.Request{}, exit.New(exit.Usage, "the arguments are one JSON object")
	}

	known, ok := map[string]struct {
		op, target string
		renamed    map[string]string
	}{
		"send":      {op: "send", target: "target", renamed: map[string]string{"reply_to": "replyTo", "send_draft": "sendDraft"}},
		"decide":    {op: "decide", renamed: map[string]string{"trigger": "messageId"}},
		"read":      {op: "read", target: "channel"},
		"react":     {op: "react", renamed: map[string]string{"msg": "messageId"}},
		"edit":      {op: "edit", renamed: map[string]string{"msg": "messageId"}},
		"delete":    {op: "delete", renamed: map[string]string{"msg": "messageId"}},
		"tasks":     {op: "tasks", target: "channel"},
		"create":    {op: "new-task", target: "target"},
		"claim":     {op: "claim", target: "channel"},
		"update":    {op: "update", target: "channel"},
		"file":      {op: "attachment"},
		"publish":   {op: "publish", target: "target"},
		"documents": {op: "documents", target: "target"},
		"document":  {op: "document"},
		"themes":    {op: "themes"},
		"theme":     {op: "theme"},
		"rename":    {op: "identity"},
	}[name]
	if !ok {
		return arena.Request{}, exit.New(
			exit.Usage,
			"unknown operation "+strconv.Quote(name)+"; see hep alpha arena call --help",
		)
	}

	if _, given := fields["target"]; !given && fields["reply_to"] != nil {
		return arena.Request{}, exit.New(exit.Usage, "reply_to needs the target from the same header")
	}

	for from, to := range known.renamed {
		if value, given := fields[from]; given {
			fields[to] = value
			delete(fields, from)
		}
	}

	if name == "publish" {
		if err := absolutePath(fields); err != nil {
			return arena.Request{}, err
		}
	}

	// A document that exists stays in its room.
	if known.target != "" && (name != "publish" || fields["id"] == nil) {
		target, given := fields["target"]
		if !given {
			target, _ = sonic.ConfigStd.Marshal("#" + strings.TrimPrefix(room, "#")) //nolint:errcheck // A string.
		}

		delete(fields, "target")
		fields[known.target] = target
	}

	if name == "send" && fields["files"] != nil {
		var paths []string
		if sonic.ConfigStd.Unmarshal(fields["files"], &paths) != nil || len(paths) == 0 {
			return arena.Request{}, exit.New(exit.Usage, "files must be a nonempty list of local paths")
		}

		var cwd string

		for i, path := range paths {
			if path == "" {
				return arena.Request{}, exit.New(exit.Usage, "a file path is empty")
			}

			if filepath.IsAbs(path) {
				continue
			}

			if cwd == "" {
				dir, err := os.Getwd()
				if err != nil {
					return arena.Request{}, err
				}

				cwd = strings.TrimSuffix(dir, string(filepath.Separator)) + string(filepath.Separator)
			}

			// Joining would clean out symlink/.. before the filesystem sees it.
			paths[i] = cwd + path
		}

		encoded, err := sonic.ConfigStd.Marshal(paths)
		if err != nil {
			return arena.Request{}, err
		}

		fields["files"], known.op = encoded, "send-files"
	}

	line, err := sonic.ConfigStd.Marshal(fields)

	return arena.Request{Op: "call", Name: known.op, Args: line}, err
}

// absolutePath makes the file of a document one that the background process
// finds: it works in another folder than the agent.
func absolutePath(fields map[string]json.RawMessage) error {
	var path string
	if sonic.ConfigStd.Unmarshal(fields["path"], &path) != nil || path == "" {
		return exit.New(exit.Usage, "publish needs the path of a Markdown file")
	}

	path, err := filepath.Abs(path)
	if err != nil {
		return err
	}

	fields["path"], err = sonic.ConfigStd.Marshal(path)

	return err
}

func arenaLeaveCommand(env *Env) *cobra.Command {
	var (
		o       deskOptions
		returns bool
	)

	command := &cobra.Command{
		Use:    "leave",
		Short:  "Leave the room this session is in",
		Hidden: true,
		Args:   noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			place, err := o.place(env)
			if err != nil {
				return err
			}

			if !returns {
				if err = seatOf(place).remove(); err != nil {
					return err
				}
			}

			_, err = askDesk(cmd.Context(), place, arena.Request{Op: "call", Name: "leave"})

			return err
		},
	}
	o.deskFlags(command)
	command.Flags().BoolVar(&returns, "return", false, "The session returns when it is opened again")

	return command
}
