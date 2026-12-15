package cli

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"text/tabwriter"
	"unicode"

	"github.com/spf13/cobra"

	"github.com/hepdevorg/hep-cli/internal/exit"
	"github.com/hepdevorg/hep-cli/internal/gateway"
	"github.com/hepdevorg/hep-cli/pkg/byok"
)

const (
	byokConnect = "connect"
	byokSetKey  = "set-api-key"
)

var byokProviderID = regexp.MustCompile(`^[a-z][a-z0-9-]{0,79}$`)

type byokOptions struct {
	environment, name, connection, organization, project string
	parameters                                           []string
	workspace, stdin                                     bool
}

func byokCommand(env *Env) *cobra.Command {
	var options byokOptions

	command := &cobra.Command{
		Use:   "byok [PROVIDER [connect|set-api-key]]",
		Short: "Show or connect your own provider credentials in hepos Gateway",
		Long: "Show connections in your signed-in workspace. Personal connections are the default. " +
			"Use --workspace explicitly for shared billing. Provider sign-in opens a browser; " +
			"API keys are read from a hidden prompt or --key-stdin, never from an argument.",
		Example: "  hep byok claude\n  hep byok openrouter connect\n  hep byok vercel set-api-key --workspace",
		Args:    options.validate,
		RunE: func(cmd *cobra.Command, args []string) error {
			return options.run(cmd, env, args)
		},
	}
	flags := command.Flags()
	flags.StringVar(&options.environment, "env", gateway.DefaultEnv, "hepos environment (prod or qa)")
	flags.BoolVar(&options.workspace, "workspace", false, "Use workspace-shared connections instead of personal ones")
	flags.BoolVar(&options.stdin, "key-stdin", false, "Read the API key from non-terminal stdin")
	flags.StringVar(&options.name, "name", "", "Name of a workspace connection (defaults to the provider ID)")
	flags.StringVar(&options.connection, "connection", "", "Existing API-key connection ID to rotate")
	flags.StringVar(&options.organization, "organization", "", "OpenAI organization ID for a new workspace key")
	flags.StringVar(&options.project, "project", "", "OpenAI project ID for a new workspace key")
	flags.StringArrayVar(
		&options.parameters,
		"parameter",
		nil,
		"Non-secret custom provider setting NAME=VALUE (repeatable)",
	)

	return command
}

func normalizeByokProvider(provider string) string {
	provider = strings.ToLower(provider)
	switch provider {
	case "claude", "anthropic_subscription":
		return "anthropic"
	case "chatgpt", "codex", "openai_chatgpt":
		return "openai"
	case "hugging-face", "hf":
		return "huggingface"
	default:
		return provider
	}
}

func (o byokOptions) validate(_ *cobra.Command, args []string) error {
	if len(args) > 2 {
		return exit.New(
			exit.Usage,
			"unexpected argument: never pass provider credentials on the command line; use a hidden prompt or --key-stdin",
		)
	}

	if len(args) != 0 && !byokProviderID.MatchString(normalizeByokProvider(args[0])) {
		return exit.New(exit.Usage, "invalid provider ID")
	}

	if len(args) == 2 && args[1] != byokConnect && args[1] != byokSetKey {
		return exit.New(exit.Usage, "unknown BYOK operation; choose connect or set-api-key")
	}

	if len(args) < 2 || args[1] != byokSetKey {
		if o.stdin || o.connection != "" || o.organization != "" || o.project != "" || len(o.parameters) != 0 {
			return exit.New(exit.Usage, "key options require set-api-key")
		}
	}

	if o.name != "" && (!o.workspace || len(args) != 2 || o.connection != "") {
		return exit.New(exit.Usage, "--name requires a new --workspace connection")
	}

	return nil
}

func (o byokOptions) run(cmd *cobra.Command, env *Env, args []string) error {
	run, err := newGatewayRun(env, cmd, o.environment)
	if err != nil {
		return err
	}

	ctx := cmd.Context()

	grant, err := run.service.Mint(ctx, run.profile, gateway.AudienceBYOK, "", "")
	if err != nil {
		return err
	}

	httpClient := *run.service.HTTP
	httpClient.Timeout = byokCompleteTimeout

	api, err := byok.New(run.profile.GatewayControl, grant.Session.Workspace, grant.Access.Token, &httpClient)
	if err != nil {
		return err
	}

	scope := byok.Personal
	if o.workspace {
		scope = byok.Workspace
	}

	var provider string
	if len(args) != 0 {
		provider = normalizeByokProvider(args[0])
	}

	if len(args) < 2 {
		return byokError(run.profile, showByok(cmd, api, scope, provider))
	}

	var conn byok.Connection

	if args[1] == byokConnect {
		reopen := func(ctx context.Context) (*byok.Client, error) {
			current, mintErr := run.service.Mint(ctx, run.profile, gateway.AudienceBYOK, grant.Session.ID, "")
			if mintErr != nil {
				return nil, mintErr
			}

			if current.Session.Workspace != grant.Session.Workspace {
				return nil, gateway.ErrSignInChanged
			}

			return byok.New(run.profile.GatewayControl, current.Session.Workspace, current.Access.Token, &httpClient)
		}
		conn, err = o.connect(ctx, env, api, scope, provider, run.service.SessionDir, reopen)
	} else {
		conn, err = o.setAPIKey(ctx, env, api, scope, provider)
	}

	if err != nil {
		return byokError(run.profile, err)
	}

	if jsonOutput(cmd) {
		return printJSON(cmd, conn)
	}

	return writeByokConnections(cmd, []byok.Connection{conn})
}

func showByok(cmd *cobra.Command, api *byok.Client, scope byok.Scope, provider string) error {
	connections, err := api.Connections(cmd.Context(), scope)
	if err != nil {
		return err
	}

	matches := make([]byok.Connection, 0, len(connections))
	for _, conn := range connections {
		if provider == "" || normalizeByokProvider(conn.Provider) == provider {
			matches = append(matches, conn)
		}
	}

	if jsonOutput(cmd) {
		return printJSON(cmd, matches)
	}

	if len(matches) == 0 {
		fmt.Fprintf(cmd.OutOrStdout(), "No matching %s provider connections.\n", scope)

		return nil
	}

	return writeByokConnections(cmd, matches)
}

func writeByokConnections(cmd *cobra.Command, conns []byok.Connection) error {
	out := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 0, 2, ' ', 0)
	fmt.Fprintln(out, "PROVIDER\tSTATUS\tNAME\tCONNECTION ID")

	for _, conn := range conns {
		fmt.Fprintf(out, "%s\t%s\t%s\t%s\n", terminalText(conn.Provider), terminalText(conn.Status),
			terminalText(conn.Name), terminalText(conn.ID))
	}

	return out.Flush()
}

func (o byokOptions) connectionName(provider string) string {
	if o.name != "" {
		return o.name
	}

	return provider
}

func (o byokOptions) setAPIKey(
	ctx context.Context,
	env *Env,
	api *byok.Client,
	scope byok.Scope,
	provider string,
) (byok.Connection, error) {
	options, err := api.Options(ctx)
	if err != nil {
		return byok.Connection{}, err
	}

	if err = keyOption(options, scope, provider); err != nil {
		return byok.Connection{}, err
	}

	settings, parameters, err := o.keySettings(scope, provider)
	if err != nil {
		return byok.Connection{}, err
	}

	if o.connection != "" {
		if err = requireByokKeyConnection(ctx, api, scope, provider, o.connection); err != nil {
			return byok.Connection{}, err
		}
	}

	key, err := readByokKey(env, o.stdin)
	if err != nil {
		return byok.Connection{}, err
	}

	return api.SetAPIKey(ctx, scope, provider, o.connectionName(provider), o.connection, key, settings, parameters)
}

func requireByokKeyConnection(ctx context.Context, api *byok.Client, scope byok.Scope, provider, id string) error {
	conns, err := api.Connections(ctx, scope)
	if err != nil {
		return err
	}

	for _, conn := range conns {
		if conn.ID == id && normalizeByokProvider(conn.Provider) == provider &&
			(scope == byok.Personal || conn.Source == "key") {
			return nil
		}
	}

	return exit.New(exit.NotFound, "no matching API-key connection in the selected provider and scope")
}

func keyOption(options []byok.Option, scope byok.Scope, provider string) error {
	for _, option := range options {
		if option.Provider != provider {
			continue
		}

		if option.Connect == "oauth" {
			return exit.New(exit.Blocked, "this provider accepts browser sign-in instead of pasted keys; use connect")
		}

		if option.Connect == "key" && option.KeyOwner == string(scope) {
			return nil
		}

		if scope == byok.Personal && option.KeyOwner == string(byok.Workspace) {
			return exit.New(
				exit.Usage,
				"this provider needs an owner or admin to set a shared API key; use set-api-key --workspace",
			)
		}
	}

	return exit.New(exit.Blocked, "Gateway does not allow an API key for that provider in this scope")
}

func (o byokOptions) keySettings(scope byok.Scope, provider string) (map[string]string, map[string]string, error) {
	var settings, parameters map[string]string

	if o.organization != "" || o.project != "" {
		if scope != byok.Workspace || provider != "openai" || o.connection != "" {
			return nil, nil, exit.New(
				exit.Usage,
				"organization and project apply to new OpenAI workspace connections only",
			)
		}

		settings = make(map[string]string, 2)
		if o.organization != "" {
			settings["organization"] = o.organization
		}

		if o.project != "" {
			settings["project"] = o.project
		}
	}

	if len(o.parameters) != 0 {
		if !strings.HasPrefix(provider, "custom-") || (scope == byok.Workspace && o.connection != "") {
			return nil, nil, exit.New(
				exit.Usage,
				"parameters apply to custom providers and cannot change during workspace rotation",
			)
		}

		parameters = make(map[string]string, len(o.parameters))
		for _, arg := range o.parameters {
			key, value, ok := strings.Cut(arg, "=")
			if !ok || key == "" || parameters[key] != "" || value == "" {
				return nil, nil, exit.New(exit.Usage, "use one nonempty NAME=VALUE per custom parameter")
			}

			parameters[key] = value
		}
	}

	return settings, parameters, nil
}

func readByokKey(env *Env, fromStdin bool) (string, error) {
	var (
		key []byte
		err error
	)

	terminal := env.Terminal != nil && env.Terminal(env.Stdin)
	if fromStdin {
		if terminal {
			return "", exit.New(
				exit.Usage,
				"--key-stdin requires a pipe or redirected input; omit it for a hidden prompt",
			)
		}

		key, err = bufio.NewReader(io.LimitReader(env.Stdin, maxKey+3)).ReadBytes('\n')
		if errors.Is(err, io.EOF) {
			err = nil
		}
	} else {
		if !terminal || env.ReadSecret == nil {
			return "", exit.New(
				exit.Blocked,
				"a hidden prompt is unavailable; use --key-stdin with a pipe or redirected input",
			)
		}

		key, err = env.ReadSecret("Provider API key: ")
	}

	defer clear(key)

	if err != nil {
		return "", exit.New(exit.Failure, "could not read the provider API key")
	}

	value := bytes.TrimSuffix(bytes.TrimSuffix(key, []byte("\n")), []byte("\r"))
	if len(value) == 0 || len(value) > maxKey || bytes.IndexFunc(value, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsControl(r)
	}) >= 0 {
		return "", exit.New(
			exit.Usage,
			"provider API key is empty, too long, or contains whitespace or control characters",
		)
	}

	return string(value), nil
}

func byokError(profile gateway.Profile, err error) error {
	var status *byok.HTTPError
	if !errors.As(err, &status) {
		return err
	}

	switch status.Status {
	case http.StatusUnauthorized, http.StatusPreconditionRequired:
		return exit.New(
			exit.Auth,
			"hepos Gateway BYOK needs a fresh sign-in; run `hep login --env "+profile.Name+" --replace` and try again",
		)
	case http.StatusForbidden:
		return exit.New(exit.Blocked, "Gateway did not allow this connection for the current workspace and sign-in")
	case http.StatusNotFound:
		return exit.With(exit.NotFound, err)
	case http.StatusConflict:
		return exit.With(exit.Conflict, err)
	default:
		return err
	}
}
