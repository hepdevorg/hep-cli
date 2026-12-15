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
	"hepg": gateway.AudienceGateway, "hepx": gateway.AudienceSuite, "hepm": gateway.AudienceHepm,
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
// nothing; switching is a new `hep login`, where the person chooses the
// workspace in Accounts.
type workspaceDirectory struct {
	env     *Env
	service *gateway.Service
	profile gateway.Profile
	session *gateway.Session
}

func errWorkspaceSignIn(profile gateway.Profile) error {
	return exit.New(exit.Auth, "hep is not signed in to hepos for --env "+profile.Name+"; run `hep login --env "+
		profile.Name+"` and choose the workspace in Accounts")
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
			d.service.RememberWorkspaceName(d.profile, d.session, entry.ID, entry.Name)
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
		if gateway.IsNotGranted(err) {
			return nil, &apiFailure{
				code: exit.Blocked, problem: workspaceListNotOffered, next: "hep login --env " + d.profile.Name,
				message: "Accounts for --env " + d.profile.Name + " does not let hep list workspaces yet; choose " +
					"the workspace in Accounts with `hep login --env " + d.profile.Name + "`",
			}
		}

		if err != nil {
			return nil, err
		}

		workspaces, err := person.Workspaces(ctx, minted.Access.Token)
		if refusal, ok := errors.AsType[*accountapi.Error](err); ok && refusal.Code == accountapi.InvalidToken &&
			rejected == "" {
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

	login := "`hep login --env " + d.profile.Name + "`"

	switch refusal.Code {
	case accountapi.SessionEnded, accountapi.InvalidToken:
		return &apiFailure{
			code: exit.Auth, problem: refusal.Code, next: "hep login --env " + d.profile.Name,
			message: "hep's hepos sign-in for --env " + d.profile.Name + " has ended; run " + login,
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

// workspaceListNotOffered is the problem of a listing Accounts does not
// offer hep's sign-in yet (its registry does not list hepaccount-api).
const workspaceListNotOffered = "workspace_list_not_offered"

// listNotOffered reports whether err is the listing Accounts does not offer
// yet: the one refusal that lets a command fall back to the sign-in's
// remembered name. Every other listing error is reported.
func listNotOffered(err error) bool {
	failure, ok := errors.AsType[*apiFailure](err)

	return ok && failure.problem == workspaceListNotOffered
}

// nameOf is the name of the person's workspace id, best effort: the
// remembered one for the sign-in's own, else the listing's. A sign-in whose
// token named no workspace (an old one) is not listed for it, as choose
// does. Without a name it is "", and the person reads "the workspace hep's
// sign-in is for" or "the workspace you named".
func (d *workspaceDirectory) nameOf(ctx context.Context, id string) string {
	if id == d.session.Workspace && d.session.WorkspaceName != "" {
		return d.session.WorkspaceName
	}

	if !chatUUID.MatchString(d.session.Workspace) {
		return ""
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
		return d.remembered(name, err)
	}

	return d.named(entries, name)
}

// choose is the workspace ref (a name or an ID) names when it is the
// sign-in's own. Another workspace is refused with the switch guidance,
// naming both workspaces and never showing an ID, before any product token
// is minted. A sign-in whose token named no workspace (an old one) cannot be
// compared: an ID is taken as it is, for the product to verify.
func (d *workspaceDirectory) choose(ctx context.Context, ref string) (workspaceEntry, error) {
	signIn := d.session.Workspace
	id := strings.ToLower(ref)
	byID := chatUUID.MatchString(id)

	switch {
	case byID && (id == signIn || !chatUUID.MatchString(signIn)):
		entry := workspaceEntry{ID: id, Current: id == signIn}
		if entry.Current {
			entry.Name = d.session.WorkspaceName
		}

		return entry, nil
	case !chatUUID.MatchString(signIn):
		return d.resolve(ctx, ref)
	}

	entries, err := d.list(ctx)

	var target workspaceEntry

	switch {
	case err != nil && byID && listNotOffered(err):
		return workspaceEntry{}, d.otherWorkspace(d.session.WorkspaceName, "")
	case err != nil:
		return d.remembered(ref, err)
	case byID:
		at := slices.IndexFunc(entries, func(entry workspaceEntry) bool { return entry.ID == id })
		if at < 0 {
			return workspaceEntry{}, exit.New(exit.NotFound, "no workspace you can use in --env "+d.profile.Name+
				" has that ID; run `hep workspaces list --env "+d.profile.Name+"`")
		}

		target = entries[at]
	default:
		if target, err = d.named(entries, ref); err != nil {
			return target, err
		}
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
// naming both when known and never by ID: switching is a new sign-in.
func (d *workspaceDirectory) otherWorkspace(signIn, target string) error {
	signIn, target = terminalText(signIn), terminalText(target)
	choose := "that workspace"

	if target == "" {
		target = "the workspace you named"
	} else {
		choose = target
	}

	return exit.New(exit.Auth, "hep's sign-in for --env "+d.profile.Name+" is for "+
		first(signIn, "another workspace")+", not "+target+"; run `hep login --env "+d.profile.Name+
		"` and choose "+choose+" in Accounts")
}

// remembered answers a name when the listing failed: only when Accounts does
// not offer the listing yet, the sign-in's own workspace by its remembered
// name; every other listing error is reported.
func (d *workspaceDirectory) remembered(name string, err error) (workspaceEntry, error) {
	if listNotOffered(err) && d.session.WorkspaceName != "" && strings.EqualFold(name, d.session.WorkspaceName) &&
		chatUUID.MatchString(d.session.Workspace) {
		return workspaceEntry{ID: d.session.Workspace, Name: d.session.WorkspaceName, Current: true}, nil
	}

	return workspaceEntry{}, err
}

// named is the one listed workspace whose name name is (case-insensitive).
func (d *workspaceDirectory) named(entries []workspaceEntry, name string) (workspaceEntry, error) {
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
		strings.Join(described, "; ")+"; pass the chosen one's ID with --workspace")
}

// ---------------------------------------------------------------- workspaces

func workspacesCommand(env *Env) *cobra.Command {
	var envName string

	group := &cobra.Command{
		Use:   "workspaces",
		Short: "List the hepos workspaces you can use, by name",
		Long: "hep acts in the workspace of its sign-in: `hep login --env ENV` opens Accounts, where you " +
			"choose it. `hep workspaces list` names every workspace you belong to, whatever product is on " +
			"there, so an agent can ask you to choose one by name (--json adds each ID). To switch, run " +
			"`hep login` again and choose the workspace in Accounts.",
		RunE: func(cmd *cobra.Command, _ []string) error { return cmd.Help() },
	}
	group.PersistentFlags().StringVar(&envName, "env", gateway.DefaultEnv, "hepos environment (prod or qa)")
	group.AddCommand(&cobra.Command{
		Use:   "list",
		Short: "List your workspaces by name; * marks the one hep's sign-in is for",
		Args:  noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			profile, err := lookupProfile(env, cmd, envName)
			if err != nil {
				return err
			}

			service, err := newHepService(env, cmd, "", "")
			if err != nil {
				return err
			}

			directory, err := newWorkspaceDirectory(env, service, profile)
			if err != nil {
				return err
			}

			entries, err := directory.list(cmd.Context())
			if err != nil {
				return err
			}

			return printWorkspaces(cmd, profile, entries)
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

	fmt.Fprintln(cmd.OutOrStdout(), "* hep's sign-in for --env "+profile.Name+
		". To switch, run `hep login --env "+profile.Name+"` and choose the workspace in Accounts.")

	return nil
}
