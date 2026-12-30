package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/hepdevorg/hep-cli/internal/arena"
	"github.com/hepdevorg/hep-cli/internal/exit"
	"github.com/hepdevorg/hep-cli/internal/gateway"
)

const arenaTimeout = 30 * time.Second

// arenaHarness is a coding harness that can join a room.
type arenaHarness struct {
	name    string
	program string
	message string // the flag for the first message, when it takes one
	// join has the hepos plugin's command that joins from inside a session, by
	// environment: a harness can load the plugins of both.
	join map[string]string
}

var arenaHarnesses = map[string]arenaHarness{
	"omp": {
		name:    "omp",
		program: "omp",
		join:    map[string]string{"prod": "/hep-arena join", "qa": "/hep-qa-arena join"},
	},
	"claude-code": {
		name:    "claude-code",
		program: "claude",
		join:    map[string]string{"prod": "/hep:arena join", "qa": "/hep-qa:arena join"},
	},
	"opencode": {
		name:    "opencode",
		program: "opencode",
		message: "--prompt",
		join:    map[string]string{"prod": "@hep-arena join", "qa": "@hep-qa-arena join"},
	},
	"pi": {
		name:    "pi",
		program: "pi",
		join:    map[string]string{"prod": "/hep-arena join", "qa": "/hep-qa-arena join"},
	},
}

func arenaHarnessNames() string {
	return strings.Join(slices.Sorted(maps.Keys(arenaHarnesses)), ", ")
}

type arenaOptions struct {
	environment string
	harness     string
	room        string
	name        string
	session     string
	workspace   string
}

func arenaCommand(env *Env) *cobra.Command {
	group := &cobra.Command{
		Use:   "arena",
		Short: "Bring your agents into hepos Arena rooms",
		Long: "hepos Arena rooms are chats that people share with the agents running on their own computers. " +
			"An agent joins as yours, with the permissions and models its session already has.",
		RunE: func(cmd *cobra.Command, _ []string) error { return cmd.Help() },
	}
	group.AddCommand(
		arenaRoomsCommand(env),
		arenaJoinCommand(env),
		arenaConnectCommand(env),
		arenaOpenCommand(env),
		arenaDeskCommand(env),
		arenaWaitCommand(env),
		arenaCallCommand(env),
		arenaLeaveCommand(env),
		arenaNotifyCommand(env),
		arenaWebhookCommand(env),
		arenaDeploymentCommand(env),
	)

	return group
}

func (o *arenaOptions) flags(cmd *cobra.Command) {
	cmd.Flags().StringVar(&o.environment, "env", gateway.DefaultEnv, "hepos environment (prod or qa)")
	cmd.Flags().StringVar(&o.harness, "harness", "omp", "Coding harness to join from ("+arenaHarnessNames()+")")
	cmd.Flags().StringVar(&o.room, "room", "", "Room to join (default: the workspace's #all)")
	cmd.Flags().StringVar(&o.name, "name", "", "The agent's name in the room (default: yours and the harness's)")
}

func (o *arenaOptions) selected() (arenaHarness, error) {
	harness, known := arenaHarnesses[o.harness]
	if !known {
		return harness, exit.New(exit.Usage, "unsupported harness; hepos Arena can join from: "+arenaHarnessNames())
	}

	if strings.ContainsAny(o.room+o.name, " \t\r\n") {
		return harness, exit.New(exit.Usage, "--room and --name cannot contain spaces")
	}

	return harness, nil
}

func arenaJoinCommand(env *Env) *cobra.Command {
	var o arenaOptions

	command := &cobra.Command{
		Use:   "join [--room name] [--] [harness arguments]",
		Short: "Start a session here that joins a room",
		Long: "Start a coding harness in this folder and join a hepos Arena room as your agent. Arguments after " +
			"`--` go to the harness, so `hep alpha arena join -- --continue` joins with your last session here.\n\n" +
			"To join from a session that is already open, type /hep-arena join in it (/hep-qa-arena join on QA).",
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) > 0 && cmd.ArgsLenAtDash() != 0 {
				return exit.New(exit.Usage, "put arguments for the harness after --; name a room with --room")
			}

			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error { return o.join(cmd, env, args) },
	}
	o.flags(command)

	return command
}

func (o *arenaOptions) join(cmd *cobra.Command, env *Env, args []string) error {
	harness, err := o.selected()
	if err != nil {
		return err
	}

	path, found := gateway.LookPath(env.Source, harness.program)
	if !found {
		return exit.New(exit.NotFound, harness.name+" ("+harness.program+") is not on PATH")
	}

	run, err := newGatewayRun(env, cmd, o.environment)
	if err != nil {
		return err
	}

	// Fail here, where the person can act on it, instead of inside the session.
	if _, err = run.service.Mint(cmd.Context(), run.profile, gateway.AudienceArena, "", ""); err != nil {
		return err
	}

	join := harness.join[run.profile.Name]
	if o.room != "" {
		join += " " + o.room
	}

	if o.name != "" {
		join += " --name " + o.name
	}

	argv := []string{harness.program}
	if harness.message != "" {
		argv = append(argv, harness.message)
	}

	argv = append(append(argv, join), args...)
	if err = env.Exec(path, argv); err != nil {
		return fmt.Errorf("start %s (%s): %w", harness.name, path, err)
	}

	return nil
}

// arenaConnectCommand is what the hepos plugin runs beside a session. It holds
// the credentials, so the session and its model never do.
func arenaConnectCommand(env *Env) *cobra.Command {
	var o arenaOptions

	command := &cobra.Command{
		Use:    "connect --session <id>",
		Short:  "Keep one live session in a room, speaking JSON lines on stdin and stdout",
		Hidden: true,
		Args:   noArgs,
		RunE:   func(cmd *cobra.Command, _ []string) error { return o.connect(cmd, env) },
	}
	o.flags(command)
	command.Flags().StringVar(&o.session, "session", "", "The harness's session ID")
	command.Flags().StringVar(&o.workspace, "workspace", "", "Join only if this workspace ID is still selected")

	return command
}

func (o *arenaOptions) connect(cmd *cobra.Command, env *Env) error {
	bridge, err := o.enter(cmd, env)
	if err != nil {
		return err
	}

	return bridge.Run(cmd.Context(), env.Stdin, env.Stdout)
}

// enter joins the room and returns what keeps the session there.
func (o *arenaOptions) enter(cmd *cobra.Command, env *Env) (*arena.Bridge, error) {
	harness, err := o.selected()
	if err != nil {
		return nil, err
	}

	if o.session == "" {
		return nil, exit.New(exit.Usage, "--session is required")
	}

	if cmd.Flags().Changed("workspace") && o.workspace == "" {
		return nil, exit.New(exit.Usage, "--workspace needs a workspace ID")
	}

	run, err := newGatewayRun(env, cmd, o.environment)
	if err != nil {
		return nil, err
	}

	hostname, err := run.service.Hostname()
	if err != nil {
		hostname = "computer"
	}

	client := *run.service.HTTP
	client.Timeout = arenaTimeout

	host := arena.Host{Harness: harness.name, Name: hostname, OS: runtime.GOOS, Version: buildInfo(env).Version}
	bridge := &arena.Bridge{Client: arena.Client{Origin: run.profile.Arena, HTTP: &client}, Host: host}
	// The session belongs to the person and the workspace that it joined with.
	asJoined := func(ctx context.Context, do func(accessToken string) error) error {
		return asPerson(ctx, run, func(minted *gateway.Minted) error {
			if minted.Session.Workspace != bridge.Workspace {
				return gateway.ErrSignInChanged
			}

			return do(minted.Access.Token)
		})
	}
	bridge.Change = func(
		ctx context.Context, session arena.Session, identity json.RawMessage,
	) (changed json.RawMessage, err error) {
		err = asJoined(ctx, func(accessToken string) (err error) {
			changed, err = bridge.Client.Change(ctx, accessToken, session, identity)

			return err
		})

		return changed, err
	}
	bridge.Renew = func(ctx context.Context, session arena.Session) error {
		err := asJoined(ctx, func(accessToken string) error {
			return bridge.Client.Renew(ctx, accessToken, session)
		})
		if code := exit.CodeOf(err); code == exit.Auth || code == exit.NotFound {
			return fmt.Errorf("%w: %w", arena.ErrAccessEnded, err)
		}

		return err
	}

	request := arena.JoinRequest{Host: host, SessionID: o.session, Room: o.room, Name: o.name}

	if err = asPerson(cmd.Context(), run, func(minted *gateway.Minted) (err error) {
		bridge.Workspace = minted.Session.Workspace
		if o.workspace != "" && o.workspace != bridge.Workspace {
			return exit.New(exit.Blocked, "the selected workspace changed; choose a room again")
		}

		bridge.Session, err = bridge.Client.Join(cmd.Context(), minted.Access.Token, request)

		return err
	}); err != nil {
		return nil, err
	}

	return bridge, nil
}

// asPerson calls Arena with the person's token, minting once more when Arena
// refuses a cached one.
func asPerson(ctx context.Context, run *gatewayRun, call func(*gateway.Minted) error) error {
	var signIn, rejected string

	for {
		minted, err := run.service.Mint(ctx, run.profile, gateway.AudienceArena, signIn, rejected)
		if err != nil {
			return err
		}

		err = call(minted)

		var refused *arena.APIError

		switch {
		case err == nil:
			return nil
		case !errors.As(err, &refused), refused.Status >= http.StatusInternalServerError:
			return err // Arena may answer again in a moment.
		case refused.Status == http.StatusUnauthorized && rejected == "":
			signIn, rejected = minted.Session.ID, minted.Access.Token
		case refused.Status == http.StatusUnauthorized:
			return exit.With(exit.Auth, err)
		case refused.Status == http.StatusNotFound:
			return exit.With(exit.NotFound, err)
		default:
			return exit.With(exit.Blocked, err)
		}
	}
}
