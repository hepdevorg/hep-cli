// Package cli is the hep command tree. Every command reads its environment,
// streams and credential store from an Env, so tests run the real commands
// against fixture home directories.
package cli

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"

	"github.com/bytedance/sonic"
	"github.com/puzpuzpuz/xsync/v4"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/hepdevorg/hep-cli/internal/config"
	"github.com/hepdevorg/hep-cli/internal/credentials"
	"github.com/hepdevorg/hep-cli/internal/exit"
	"github.com/hepdevorg/hep-cli/internal/gateway"
	"github.com/hepdevorg/hep-cli/internal/registry"
	"github.com/hepdevorg/hep-cli/internal/style"
)

// Env is everything a command may touch outside its own arguments.
type Env struct {
	Stdin  io.Reader
	Stdout io.Writer
	Stderr io.Writer
	// Source is the process environment.
	Source config.Source
	// Keyring is the OS credential store.
	Keyring credentials.Keyring
	// AccountHome overrides the OS account home in command fixtures.
	AccountHome string
	// Terminal reports whether a stream is an interactive terminal.
	Terminal func(stream any) bool
	// ReadSecret prompts on the terminal and reads a line without echo.
	ReadSecret func(prompt string) ([]byte, error)
	// Executable is this program's path; Getwd the working directory.
	Executable func() (string, error)
	Getwd      func() (string, error)
	// OpenURL opens a verified HTTPS URL or hep's private browser handoff in the person's browser.
	// It returns once the browser has the address or could not be started, never waiting for it to close.
	OpenURL func(ctx context.Context, url string) error
	// EditBrain opens a private Markdown draft with the person's configured editor.
	EditBrain func(ctx context.Context, editor, path string) error
	// Exec replaces hep with the program at path, run with argv; it returns
	// only when the program could not start.
	Exec func(path string, argv []string) error
	// Gateway overrides hepos Gateway dependencies in tests; nil in hep.
	Gateway *GatewayHooks
	// Approvals overrides hepos Approvals dependencies in tests; nil in hep.
	Approvals *ApprovalsHooks
	// Todo overrides hepos Todo dependencies in tests; nil in hep.
	Todo *TodoHooks
	// Publish overrides hepos Publish dependencies in tests; nil in hep.
	Publish *PublishHooks
	// Chat overrides hepos Chat dependencies in tests; nil in hep.
	Chat *ChatHooks
	// Brain overrides a hepos Brain setup's limits in tests; nil in hep.
	Brain *BrainHooks
	// Overview overrides `hep overview`'s limits in tests; nil in hep.
	Overview *OverviewHooks
	// History overrides `hep history`'s dependencies in tests; nil in hep.
	History *HistoryHooks
	// Version overrides `hep version --check`'s dependencies in tests; nil in hep.
	Version *VersionHooks
	// lines reads Stdin by line for every prompt of one run, so no prompt's
	// buffer swallows the answers to the next.
	lines *bufio.Reader
	// warned holds the warnings one run already showed.
	warned *xsync.Map[string, struct{}]
	// interrupt cancels the run's context, as SIGINT does: Ctrl+C read as a
	// key by the terminal UI. Execute sets it.
	interrupt context.CancelFunc
}

// accountHome is independent of HOME and XDG paths so commands sharing an
// OS credential store also share the lock and markers for each sign-in.
func (env *Env) accountHome() string {
	if env.AccountHome != "" {
		return env.AccountHome
	}

	return osAccountHome()
}

// accountStateDir is hep's state of the OS account under home (accountHome):
// the sign-in and the Chat device seat, shared by every config directory.
func accountStateDir(home string) string { return filepath.Join(home, ".local", "state", "hep") }

// osAccountHome is the OS account's home from the account database. It is
// assigned only before any command runs: the test binary replaces it so no
// test reaches the person's real sign-in state.
var osAccountHome = func() string {
	if runtime.GOOS == "linux" {
		// With no /etc/passwd entry, pure-Go os/user.Current falls back
		// to process HOME. Fail closed instead of switching locks.
		passwd, err := os.Open("/etc/passwd")
		if err != nil {
			return ""
		}
		defer passwd.Close() //nolint:errcheck // Read-only system account file.

		return passwdHome(passwd, strconv.Itoa(os.Getuid()))
	}

	account, err := user.Current()
	if err != nil {
		return ""
	}

	return account.HomeDir
}

func passwdHome(passwd io.Reader, uid string) string {
	lines := bufio.NewScanner(passwd)
	for lines.Scan() {
		fields := strings.SplitN(lines.Text(), ":", 7)
		if len(fields) == 7 && fields[2] == uid && filepath.IsAbs(fields[5]) {
			return fields[5]
		}
	}

	return ""
}

// input is Stdin as the prompts read it: every read of one run goes through
// it, so a prompt's buffer cannot swallow what the next read wants.
func (env *Env) input() *bufio.Reader {
	if env.lines == nil {
		env.lines = bufio.NewReader(env.Stdin)
	}

	return env.lines
}

// readLine reads one answer from Stdin.
func (env *Env) readLine() (string, error) {
	return env.input().ReadString('\n')
}

// styleOf is how to write on the stream w: in colors where a person sees them.
func (env *Env) styleOf(w io.Writer) style.Style {
	return style.For(env.Source, env.Terminal != nil && env.Terminal(w))
}

// path resolves a file name the person gave against the working directory.
func (env *Env) path(name string) (string, error) {
	if filepath.IsAbs(name) || env.Getwd == nil {
		return name, nil
	}

	cwd, err := env.Getwd()
	if err != nil {
		return "", err
	}

	return filepath.Join(cwd, name), nil
}

// warnOnce returns a warning sink that shows each warning on w once per
// run, however many products or steps hit it.
func (env *Env) warnOnce(w io.Writer) func(text string) {
	return func(text string) {
		if _, seen := env.warned.LoadOrStore(text, struct{}{}); !seen {
			fmt.Fprintln(w, "hep: warning: "+text)
		}
	}
}

// noteOnce writes line to stderr, once per run.
func (env *Env) noteOnce(line string) {
	if _, seen := env.warned.LoadOrStore(line, struct{}{}); !seen {
		fmt.Fprintln(env.Stderr, line)
	}
}

// fileNotice reports private storage once per run, never the credential.
func (env *Env) fileNotice(what string) func(dir string) {
	return func(dir string) {
		env.noteOnce("hep: keeping " + what + " in " + dir + " (mode 0600)")
	}
}

// New builds the hep command tree for env. The tree works on its own copy
// of env, so its stdin buffer never outlives one execution.
func New(env *Env) *cobra.Command { return newTree(env, nil) }

// newTree is New with the run's interrupt (Env.interrupt).
func newTree(env *Env, interrupt context.CancelFunc) *cobra.Command {
	own := *env
	own.lines = nil
	own.warned = xsync.NewMap[string, struct{}]()
	own.interrupt = interrupt
	env = &own

	root := &cobra.Command{
		Use:           "hep",
		Short:         "The hepos command-line client",
		SilenceUsage:  true,
		SilenceErrors: true,
		Args:          noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if show, err := cmd.Flags().GetBool("version"); err == nil && show {
				return printVersion(cmd, env)
			}

			return cmd.Help()
		},
	}
	root.SetIn(env.Stdin)
	root.SetOut(env.Stdout)
	root.SetErr(env.Stderr)
	root.SetFlagErrorFunc(func(_ *cobra.Command, err error) error { return exit.With(exit.Usage, flagError(err)) })
	root.PersistentFlags().Bool("json", false, "Print machine-readable JSON instead of text (help stays text)")
	root.PersistentFlags().Bool("qa", false, "Use hepos QA instead of production")
	root.Flags().Bool("version", false, "Print the hep version (as hep version)")
	root.CompletionOptions.DisableDefaultCmd = true
	root.SetHelpCommand(helpCommand())

	root.AddCommand(versionCommand(env), loginCommand(env), logoutCommand(env), keyCommand(env), installCommand(env),
		uninstallCommand(env), statusCommand(env), gatewayCommand(env), mcpCommand(env), approvalsCommand(env),
		registryCommand(env), skillsCommand(env), subagentCommand(env), todoCommand(env), flowsCommand(env),
		publishCommand(env), chatCommand(env), alphaCommand(env), brainCommand(env), workspacesCommand(env),
		byokCommand(env), claudeCommand(env), doctorCommand(env), overviewCommand(env), usageCommand(env),
		historyCommand(env))
	requireArgs(root)
	oneEnvironment(root)

	return root
}

// requireArgs gives every command without an argument validator noArgs, so
// no command falls through to cobra's legacy validation, which echoes
// unknown arguments.
func requireArgs(command *cobra.Command) {
	if command.Args == nil {
		command.Args = noArgs
	}

	for _, child := range command.Commands() {
		requireArgs(child)
	}
}

// errTwoEnvironments refuses a command line that names two environments: a
// permission given for one must never reach the other through a later flag.
var errTwoEnvironments = exit.New(exit.Usage, "--env names two environments; choose one environment")

// environmentValue is an --env that takes no second, different value.
type environmentValue struct {
	pflag.Value
	set bool
}

func (v *environmentValue) Set(name string) error {
	if v.set && name != v.String() {
		return errTwoEnvironments
	}

	v.set = true

	return v.Value.Set(name)
}

// oneEnvironment makes command and its children refuse arguments that name two
// environments, with --env, --qa or both, before they run.
func oneEnvironment(command *cobra.Command) {
	for _, flags := range []*pflag.FlagSet{command.Flags(), command.PersistentFlags()} {
		if flag := flags.Lookup("env"); flag != nil {
			if _, done := flag.Value.(*environmentValue); !done {
				flag.Value = &environmentValue{Value: flag.Value}
			}
		}
	}

	args := command.Args
	command.Args = func(cmd *cobra.Command, values []string) error {
		qa, err := cmd.Flags().GetBool("qa")
		if flag := cmd.Flags().Lookup("env"); err == nil && qa && flag != nil && flag.Changed &&
			flag.Value.String() != "qa" {
			return exit.New(exit.Usage, "--qa conflicts with --env; choose one environment")
		}

		return args(cmd, values)
	}

	for _, child := range command.Commands() {
		oneEnvironment(child)
	}
}

// completionCommands are cobra's hidden shell-completion entry points. They
// parse arguments outside hep's redaction and print to the process's
// streams, so hep refuses them; it ships no shell completion.
var completionCommands = map[string]bool{
	cobra.ShellCompRequestCmd:       true,
	cobra.ShellCompNoDescRequestCmd: true,
}

func refusesCompletion(args []string) bool {
	for _, arg := range args {
		if completionCommands[arg] {
			return true
		}
	}

	return false
}

// helpCommand replaces cobra's help, which ignores topics it cannot find and
// exits 0; an unknown topic is a usage error here.
func helpCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "help [command]",
		Short: "Help about any command",
		Args:  cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			target, rest, err := cmd.Root().Find(args)
			if err != nil || len(rest) > 0 {
				return exit.New(exit.Usage, "unknown help topic; run `hep help` for the list of commands")
			}

			return target.Help()
		},
	}
}

// Execute runs the command line args and returns the process exit code. An
// error is printed once, to stderr: as text, or as a JSON object with
// --json. A cancelled context always ends in exit interrupted.
func Execute(ctx context.Context, env *Env, args []string) int {
	ctx, interrupt := context.WithCancel(ctx)
	defer interrupt()

	root := newTree(env, interrupt) //nolint:contextcheck // commands take ctx from ExecuteContext below.
	root.SetArgs(args)

	var (
		err error
		ran *cobra.Command
	)

	if refusesCompletion(args) {
		// cobra's hidden completion handlers would parse and print outside
		// hep's redaction; never dispatch to them.
		err = exit.New(exit.Usage, "shell completion is not supported")
	} else if err = ctx.Err(); err == nil {
		ran, err = root.ExecuteContextC(ctx)
	}

	if ctx.Err() != nil {
		if rejected, ok := errors.AsType[*gateway.RejectedSignIn](err); ok {
			err = exit.New(exit.Interrupted, "interrupted: "+rejected.Error())
		} else if err == nil || errors.Is(err, context.Canceled) {
			if retry, ok := errors.AsType[*chatPostRetry](err); ok {
				err = exit.New(exit.Interrupted, "interrupted"+retry.retrySuffix())
			} else {
				err = exit.New(exit.Interrupted, "interrupted")
			}
		} else {
			err = exit.With(exit.Interrupted, fmt.Errorf("interrupted: %w", err))
		}
	}

	if err == nil {
		return int(exit.OK)
	}

	code := exit.CodeOf(err)
	// A command the message suggests runs where this one ran.
	message := commandHints(ran, err.Error())

	if jsonRequested(args) {
		fields := jsonError{Code: code.Name(), Message: message}
		// Product API refusals can carry allowlisted retry or recovery details.
		if failure, ok := errors.AsType[*apiFailure](err); ok {
			fields.Problem, fields.Next = failure.problem, commandHint(ran, failure.next)
			fields.RetryAfterSeconds, fields.Fields = failure.retryAfterSeconds, failure.fields
			fields.problemFacts = failure.facts
		} else if refusal, ok := errors.AsType[*registry.Refusal](err); ok {
			fields.State, fields.Reasons = refusal.State, refusal.Reasons
		}

		body, marshalErr := sonic.Marshal(struct {
			Error jsonError `json:"error"`
		}{fields})
		if marshalErr == nil {
			fmt.Fprintln(env.Stderr, string(body))

			return int(code)
		}
	}

	fmt.Fprintln(env.Stderr, "hep:", message)

	return int(code)
}

// jsonRequested reports whether --json is on, as pflag would read it: the
// last --json or --json=<bool> before a "--" terminator wins. It scans the
// raw arguments so even a command that failed to parse reports its error as
// JSON.
func jsonRequested(args []string) bool {
	requested := false

	for _, arg := range args {
		if arg == "--" {
			break
		}

		if arg == "--json" {
			requested = true

			continue
		}

		if value, ok := strings.CutPrefix(arg, "--json="); ok {
			if parsed, err := strconv.ParseBool(value); err == nil {
				requested = parsed
			}
		}
	}

	return requested
}

// noArgs refuses positional arguments as a usage error. It never echoes an
// argument: a person may have pasted a secret in the wrong place.
func noArgs(cmd *cobra.Command, args []string) error {
	if len(args) > 0 {
		return exit.New(exit.Usage, fmt.Sprintf("%s takes no arguments (got %d)", cmd.CommandPath(), len(args)))
	}

	return nil
}

// flagError rewrites a flag parsing error so it names the flag but never
// echoes a value, which may be a secret pasted in the wrong place.
func flagError(err error) error {
	if errors.Is(err, errTwoEnvironments) {
		return errTwoEnvironments
	}

	if invalid, ok := errors.AsType[*pflag.InvalidValueError](err); ok {
		return fmt.Errorf("invalid value for --%s", invalid.GetFlag().Name)
	}

	if missing, ok := errors.AsType[*pflag.ValueRequiredError](err); ok {
		return fmt.Errorf("flag --%s needs a value", missing.GetFlag().Name)
	}

	if _, ok := errors.AsType[*pflag.NotExistError](err); ok {
		// Even the flag's name is not echoed: `--<pasted secret>` is a name.
		return errors.New("unknown flag; run the command with --help for its flags")
	}

	if _, ok := errors.AsType[*pflag.InvalidSyntaxError](err); ok {
		return errors.New("invalid flag syntax")
	}

	return errors.New("invalid flags")
}

// jsonOutput reports whether the command was asked for --json.
func jsonOutput(cmd *cobra.Command) bool {
	value, err := cmd.Flags().GetBool("json")

	return err == nil && value
}

// printJSON writes value as one line of JSON to the command's stdout.
func printJSON(cmd *cobra.Command, value any) error {
	body, err := sonic.Marshal(value)
	if err != nil {
		return err
	}

	_, err = fmt.Fprintln(cmd.OutOrStdout(), string(body))

	return err
}
