package cli

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	accountapi "github.com/hepdevorg/hep-cli/pkg/accounts"

	"github.com/hepdevorg/hep-cli/internal/exit"
	"github.com/hepdevorg/hep-cli/internal/gateway"
)

// maxWorkspaceText bounds a workspace name or role hep keeps and prints.
const maxWorkspaceText = 128

// workspaceEntry is one workspace hep's sign-in can use. Products are the
// products on there: hep's ID for a product its sign-in serves (gateway,
// flows, chat, ...), else the Accounts catalog ID.
type workspaceEntry struct {
	ID       string   `json:"id"`
	Name     string   `json:"name"`
	Role     string   `json:"role,omitempty"`
	Personal bool     `json:"personal"`
	Products []string `json:"products"`
	Current  bool     `json:"current"`
}

// catalogAudiences maps the Accounts catalog's products to the audiences of
// hep's sign-in that serve them.
var catalogAudiences = map[string]string{
	"hepg": gateway.AudienceGateway, "hepm": gateway.AudienceHepm,
	"heps": gateway.AudienceRegistry, "hepw": gateway.AudienceFlows, "hept": gateway.AudienceTodo,
	"hepa": gateway.AudienceApprovals, "hepf": gateway.AudiencePublish, "hepy": gateway.AudienceChat,
	"brains": gateway.AudienceBrain,
}

// otherProducts names the catalog's products hep's sign-in does not serve.
var otherProducts = map[string]string{"hepc": "hepos Content", "hepcr": "hepos Code Review"}

// workspaceDirectory names the workspaces of hep's sign-in. Its source is
// Accounts' GET /v1/me/workspaces (client/accountapi Person), with the
// sign-in's own token for the account API (accounts ADR 0022): every
// workspace the person belongs to, whatever product is on. Listing grants
// nothing; selection only changes which workspace future commands request.
type workspaceDirectory struct {
	env     *Env
	service *gateway.Service
	profile gateway.Profile
	session *gateway.Session
	// once reads with one token and never mints another after a refusal:
	// minting again could end the sign-in, which a lookup must not risk.
	once bool
}

func errWorkspaceSignIn(profile gateway.Profile) error {
	return exit.New(exit.Auth, "hep is not signed in to hepos for --env "+profile.Name+"; run `hep login --env "+
		profile.Name+"`")
}

func newWorkspaceDirectory(env *Env, service *gateway.Service, profile gateway.Profile) (*workspaceDirectory, error) {
	session, _, err := service.LoadSession(profile)
	if err != nil {
		return nil, err
	}

	if session == nil || session.Issuer != profile.Issuer {
		return nil, errWorkspaceSignIn(profile)
	}

	return &workspaceDirectory{env: env, service: service, profile: profile, session: session}, nil
}

// list is every workspace the signed-in person belongs to, as Accounts
// answers it: personal first, then by name.
func (d *workspaceDirectory) list(ctx context.Context) ([]workspaceEntry, error) {
	httpClient := &http.Client{Timeout: 20 * time.Second}
	if hooks := d.env.Gateway; hooks != nil && hooks.HTTP != nil {
		*httpClient = *hooks.HTTP
	}

	httpClient.CheckRedirect = func(*http.Request, []*http.Request) error {
		return errors.New("redirects are not allowed for Accounts requests")
	}

	person, err := accountapi.NewPerson(accountapi.PersonConfig{BaseURL: d.profile.AccountsAPI, HTTPClient: httpClient})
	if err != nil {
		return nil, err
	}

	workspaces, err := d.read(ctx, person)
	if err != nil {
		return nil, err
	}

	entries := make([]workspaceEntry, 0, len(workspaces))

	for _, workspace := range workspaces {
		entry := workspaceEntry{
			ID: workspace.WorkspaceID.String(), Name: gateway.Clean(workspace.Name, maxWorkspaceText),
			Role: gateway.Clean(workspace.Role, maxWorkspaceText), Personal: workspace.Personal,
			Products: make([]string, 0, len(workspace.Products)), Current: workspace.Current,
		}

		for _, product := range workspace.Products {
			if !product.Active {
				continue
			}

			if audience, served := catalogAudiences[product.Product]; served {
				entry.Products = append(entry.Products, audience)
			} else {
				entry.Products = append(entry.Products, gateway.Clean(product.Product, maxWorkspaceText))
			}
		}

		if entry.Current {
			d.service.RememberWorkspaceName(ctx, d.profile, d.session, entry.ID, entry.Name)
		}

		entries = append(entries, entry)
	}

	return entries, nil
}

// read asks Accounts with the sign-in's account API token, minting a new
// one once if Accounts refuses the cached one.
func (d *workspaceDirectory) read(ctx context.Context, person *accountapi.Person) ([]accountapi.MeWorkspace, error) {
	rejected := ""

	for {
		minted, err := d.service.Mint(ctx, d.profile, gateway.AudienceAccounts, d.session.ID, rejected)
		if err != nil {
			return nil, err
		}

		workspaces, err := person.Workspaces(ctx, minted.Access.Token)
		if refusal, ok := errors.AsType[*accountapi.Error](err); ok && refusal.Code == accountapi.InvalidToken &&
			rejected == "" && !d.once {
			rejected = minted.Access.Token

			continue
		}

		return workspaces, d.accountsError(err)
	}
}

// accountsError is a failed Accounts read as hep reports it.
func (d *workspaceDirectory) accountsError(err error) error {
	if err == nil {
		return nil
	}

	refusal, ok := errors.AsType[*accountapi.Error](err)
	if !ok {
		if errors.Is(err, context.Canceled) {
			return context.Canceled
		}

		return exit.With(exit.Failure, err)
	}

	switch refusal.Code {
	case accountapi.SessionEnded, accountapi.InvalidToken:
		login := "hep login --env " + d.profile.Name + " --replace"

		return &apiFailure{
			code: exit.Auth, problem: refusal.Code, next: login,
			message: "hep's hepos sign-in for --env " + d.profile.Name + " has ended; run `" + login + "`",
		}
	case accountapi.RateLimited:
		return &apiFailure{
			code: exit.Blocked, problem: refusal.Code,
			message: "Accounts is limiting how often this sign-in lists workspaces; try again shortly",
		}
	}

	return &apiFailure{
		code: problemExit(refusal.Status), problem: "http_" + strconv.Itoa(refusal.Status),
		message: fmt.Sprintf("Accounts request failed (HTTP %d)", refusal.Status),
	}
}

// nameOf returns a display name, never evidence of membership.
func (d *workspaceDirectory) nameOf(ctx context.Context, id string) string {
	if id == d.session.Workspace && d.session.WorkspaceName != "" {
		return d.session.WorkspaceName
	}

	entries, err := d.list(ctx)
	if err != nil {
		return ""
	}

	if at := slices.IndexFunc(entries, func(entry workspaceEntry) bool { return entry.ID == id }); at >= 0 {
		return entries[at].Name
	}

	return ""
}

// resolve is the one workspace of the person's whose name name is
// (case-insensitive), whichever it is. The name is never echoed: it may be
// something pasted in the wrong place.
func (d *workspaceDirectory) resolve(ctx context.Context, name string) (workspaceEntry, error) {
	entries, err := d.list(ctx)
	if err != nil {
		return workspaceEntry{}, err
	}

	return d.named(entries, name)
}

// choose is the workspace ref (a name or an ID) names when it is the
// sign-in's own. Another workspace is refused with the switch guidance,
// naming both workspaces and never showing an ID, before any product token
// is minted.
func (d *workspaceDirectory) choose(ctx context.Context, ref string) (workspaceEntry, error) {
	signIn := d.session.Workspace
	if chatUUID.MatchString(ref) && strings.EqualFold(ref, signIn) {
		return workspaceEntry{ID: signIn, Name: d.session.WorkspaceName, Current: true}, nil
	}

	entries, err := d.list(ctx)
	if err != nil {
		return workspaceEntry{}, err
	}

	target, err := d.named(entries, ref)
	if err != nil {
		return workspaceEntry{}, err
	}

	if target.ID == signIn {
		return target, nil
	}

	current := d.session.WorkspaceName
	if at := slices.IndexFunc(entries, func(entry workspaceEntry) bool { return entry.ID == signIn }); at >= 0 {
		current = entries[at].Name
	}

	return workspaceEntry{}, d.otherWorkspace(current, target.Name)
}

// otherWorkspace refuses a command for a workspace other than the sign-in's,
// naming both when known and never by ID.
func (d *workspaceDirectory) otherWorkspace(signIn, target string) error {
	return exit.New(exit.Auth, "hep's sign-in for --env "+d.profile.Name+" is for "+
		first(terminalText(signIn), "another workspace")+", not "+terminalText(target)+
		"; run `hep workspaces use <name-or-id> --env "+d.profile.Name+"`")
}

// named resolves only current directory entries, including for explicit IDs.
func (d *workspaceDirectory) named(entries []workspaceEntry, name string) (workspaceEntry, error) {
	if chatUUID.MatchString(strings.ToLower(name)) {
		for _, entry := range entries {
			if strings.EqualFold(entry.ID, name) {
				return entry, nil
			}
		}

		return workspaceEntry{}, exit.New(exit.NotFound, "no workspace you can use in --env "+d.profile.Name+
			" has that ID; run `hep workspaces list --env "+d.profile.Name+" --json`")
	}

	var matches []workspaceEntry

	for _, entry := range entries {
		if entry.Name != "" && strings.EqualFold(name, entry.Name) {
			matches = append(matches, entry)
		}
	}

	switch len(matches) {
	case 1:
		return matches[0], nil
	case 0:
		return workspaceEntry{}, exit.New(exit.NotFound, "no workspace you can use in --env "+d.profile.Name+
			" has that name; run `hep workspaces list --env "+d.profile.Name+"`")
	}

	described := make([]string, len(matches))
	for i, m := range matches {
		role := ""
		if m.Role != "" {
			role = terminalText(m.Role) + ", "
		}

		described[i] = terminalText(m.Name) + " (" + role + m.ID + ")"
	}

	return workspaceEntry{}, exit.New(exit.Usage, "several workspaces have that name: "+
		strings.Join(described, "; ")+"; pass the chosen workspace ID instead of its name")
}

// ---------------------------------------------------------------- workspaces

func workspacesCommand(env *Env) *cobra.Command {
	var envName string

	group := &cobra.Command{
		Use:   "workspaces",
		Short: "List or select a hepos workspace",
		Long: "List every workspace you belong to, including those with no products enabled. " +
			"Use --json for IDs. Select a workspace for all terminals with `hep workspaces use <name-or-id>`.",
		RunE: func(cmd *cobra.Command, _ []string) error { return cmd.Help() },
	}
	group.PersistentFlags().StringVar(&envName, "env", gateway.DefaultEnv, "hepos environment (prod or qa)")

	directory := func(cmd *cobra.Command) (*workspaceDirectory, error) {
		run, err := newSignInRun(env, cmd, envName)
		if err != nil {
			return nil, err
		}

		return newWorkspaceDirectory(env, run.service, run.profile)
	}
	group.AddCommand(&cobra.Command{
		Use:   "list",
		Short: "List your workspaces by name; * marks the selected one",
		Args:  noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			d, err := directory(cmd)
			if err != nil {
				return err
			}

			entries, err := d.list(cmd.Context())
			if err != nil {
				return err
			}

			return printWorkspaces(cmd, d.profile, entries)
		},
	}, &cobra.Command{
		Use:   "use <name-or-id>",
		Short: "Select a workspace for all terminals in this environment without signing in again",
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) != 1 || strings.TrimSpace(args[0]) == "" {
				return exit.New(exit.Usage, "usage: "+cmd.UseLine())
			}

			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			d, err := directory(cmd)
			if err != nil {
				return err
			}

			entry, err := d.resolve(cmd.Context(), strings.TrimSpace(args[0]))
			if err != nil {
				return err
			}

			if err = d.service.UseWorkspace(d.profile, d.session.ID, entry.ID, entry.Name); err != nil {
				return err
			}

			if jsonOutput(cmd) {
				entry.Current = true

				return printJSON(cmd, struct {
					Env       string         `json:"env"`
					Workspace workspaceEntry `json:"workspace"`
				}{d.profile.Name, entry})
			}

			fmt.Fprintf(
				cmd.OutOrStdout(),
				"Using %s for all terminals in %s.\n",
				terminalText(entry.Name),
				env.styleOf(cmd.OutOrStdout()).Named(heposName(d.profile)),
			)

			return nil
		},
	})

	return group
}

func printWorkspaces(cmd *cobra.Command, profile gateway.Profile, entries []workspaceEntry) error {
	if jsonOutput(cmd) {
		return printJSON(cmd, struct {
			Env        string           `json:"env"`
			Workspaces []workspaceEntry `json:"workspaces"`
		}{profile.Name, entries})
	}

	w := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "\tNAME\tROLE\tPRODUCTS ON")

	for _, entry := range entries {
		mark := ""
		if entry.Current {
			mark = "*"
		}

		products := make([]string, len(entry.Products))
		for i, id := range entry.Products {
			products[i] = terminalText(id)
			if audience, ok := profile.Audience(id); ok {
				products[i] = audience.Name
			} else if name, ok := otherProducts[id]; ok {
				products[i] = name
			}
		}

		fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", mark, terminalText(entry.Name), first(terminalText(entry.Role), "-"),
			first(strings.Join(products, ", "), "-"))
	}

	if err := w.Flush(); err != nil {
		return err
	}

	fmt.Fprintln(
		cmd.OutOrStdout(),
		"* Selected workspace. To switch, run `hep workspaces use <name-or-id> --env "+profile.Name+"`.",
	)

	return nil
}
