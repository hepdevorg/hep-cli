package cli

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/spf13/cobra"

	accountapi "github.com/hepdevorg/hep-cli/pkg/accounts"
	"github.com/hepdevorg/hep-cli/pkg/accounts/keyrequest"
	"github.com/hepdevorg/hep-cli/pkg/accounts/scopedkey"

	"github.com/hepdevorg/hep-cli/internal/exit"
	"github.com/hepdevorg/hep-cli/internal/gateway"
)

const accountsKeyVariable = "HEP_ACCOUNTS_API_KEY"

// permissionID is the form of a permission catalog ID. Accounts decides which
// exist, so a permission newer than this hep still works.
var permissionID = regexp.MustCompile(`^[a-z][a-z0-9_]*\.[a-z][a-z0-9_]*$`)

func keyLinkCommand(env *Env, envName *string) *cobra.Command {
	var workspace string

	command := &cobra.Command{
		Use:   "link PERMISSION...",
		Short: "Print a link that opens Create API key with these permissions chosen",
		Long: "Ask hepos Accounts for a link to Create API key with the permissions you name already chosen, " +
			"for example `hep key link gateway.read gateway.execute`. The page shows who asked: the key in " +
			accountsKeyVariable + ", or else your hep sign-in. A member of the workspace checks the " +
			"permissions there and creates the key; hep never opens the link, and never sees the key. " +
			"The link stops opening after 5 minutes.",
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) == 0 {
				return exit.New(exit.Usage, "usage: "+cmd.CommandPath()+" PERMISSION...")
			}

			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			permissions, err := requestedPermissions(args)
			if err != nil {
				return err
			}

			l := keyLink{env: env, cmd: cmd, args: args, permissions: permissions}
			if cmd.Flags().Changed("workspace") {
				if l.workspace, err = workspaceID(workspace); err != nil {
					return err
				}
			}

			if l.profile, err = lookupProfile(env, cmd, *envName); err != nil {
				return err
			}

			return l.run(cmd.Context())
		},
	}
	command.Flags().StringVar(&workspace, "workspace", "", "Only ask in the workspace with this `ID` "+
		"(see hep workspaces list --json); exit 10 when the credential is for another one")

	return command
}

// requestedPermissions is args without repeats. A refusal names a permission
// by its place: it may be a secret pasted in the wrong place.
func requestedPermissions(args []string) ([]string, error) {
	permissions := make([]string, 0, len(args))

	for i, id := range args {
		if !permissionID.MatchString(id) {
			return nil, exit.New(exit.Usage, "permission "+strconv.Itoa(i+1)+" is not a permission ID; "+
				"write each as product.action, such as gateway.read, separated by spaces")
		}

		if !slices.Contains(permissions, id) {
			permissions = append(permissions, id)
		}
	}

	if len(permissions) > keyrequest.MaxPermissions {
		return nil, exit.New(exit.Usage, "a link takes at most "+strconv.Itoa(keyrequest.MaxPermissions)+" permissions")
	}

	return permissions, nil
}

func workspaceID(value string) (uuid.UUID, error) {
	id, err := uuid.Parse(value)
	if err != nil || !strings.EqualFold(id.String(), value) || id == uuid.Nil {
		return uuid.Nil, exit.New(exit.Usage, "--workspace takes a workspace ID; see `hep workspaces list --json`")
	}

	return id, nil
}

// keyLink is one `hep key link`.
type keyLink struct {
	env     *Env
	cmd     *cobra.Command
	profile gateway.Profile
	// permissions are args without repeats.
	args, permissions []string
	// workspace is --workspace, uuid.Nil without it.
	workspace uuid.UUID
	// auth is whose link it is: gateway.AuthKey or gateway.AuthLogin.
	auth string
}

func (l *keyLink) run(ctx context.Context) error {
	key, found, err := envAPIKey(l.env, accountsKeyVariable, l.profile)
	if err != nil {
		return err
	}

	httpClient := &http.Client{Timeout: 20 * time.Second}
	if hooks := l.env.Gateway; hooks != nil && hooks.HTTP != nil {
		*httpClient = *hooks.HTTP
	}

	client := keyrequest.New(l.profile.AccountsAPI, httpClient)

	var link keyrequest.Link

	if found {
		l.auth = gateway.AuthKey
		link, err = client.Create(ctx, string(key), keyrequest.Request{
			Permissions: l.permissions, WorkspaceID: l.workspace,
		})
	} else {
		l.auth = gateway.AuthLogin
		link, err = l.asPerson(ctx, client)
	}

	if err != nil {
		return l.refused(err)
	}

	return l.print(link)
}

// asPerson asks with hep's sign-in in its selected workspace.
func (l *keyLink) asPerson(ctx context.Context, client *keyrequest.Client) (keyrequest.Link, error) {
	service, err := newHepService(l.env, l.cmd, "", "")
	if err != nil {
		return keyrequest.Link{}, err
	}

	return asAccountsPerson(ctx, service, l.profile, func(token string, selected uuid.UUID) (keyrequest.Link, error) {
		if l.workspace != uuid.Nil && l.workspace != selected {
			return keyrequest.Link{}, exit.New(exit.WrongWorkspace, "hep's sign-in is for workspace "+
				selected.String()+", not "+l.workspace.String()+"; no link was made. Run `hep workspaces use "+
				l.workspace.String()+"` to switch")
		}

		return client.Create(ctx, token, keyrequest.Request{Permissions: l.permissions, WorkspaceID: selected})
	})
}

// asAccountsPerson calls Accounts with hep's sign-in in its selected
// workspace, minting a new token once if Accounts refuses the cached one.
func asAccountsPerson[T any](
	ctx context.Context, service *gateway.Service, profile gateway.Profile,
	call func(token string, workspace uuid.UUID) (T, error),
) (T, error) {
	var none T

	signIn, rejected := "", ""

	for {
		minted, err := service.Mint(ctx, profile, gateway.AudienceAccounts, signIn, rejected)
		if err != nil {
			return none, err
		}

		selected, err := uuid.Parse(minted.Session.Workspace)
		if err != nil {
			return none, exit.New(exit.Auth, "no workspace selected; run `hep workspaces list`, "+
				"then `hep workspaces use <name-or-id>`")
		}

		answer, err := call(minted.Access.Token, selected)
		if refusal, ok := errors.AsType[*accountapi.Error](err); ok && refusal.Code == accountapi.InvalidToken &&
			rejected == "" {
			signIn, rejected = minted.Session.ID, minted.Access.Token

			continue
		}

		return answer, err
	}
}

func (l *keyLink) print(link keyrequest.Link) error {
	if jsonOutput(l.cmd) {
		return printJSON(l.cmd, struct {
			Env       string    `json:"env"`
			Auth      string    `json:"auth"`
			ID        uuid.UUID `json:"id"`
			URL       string    `json:"url"`
			ExpiresAt time.Time `json:"expires_at"`
		}{l.profile.Name, l.auth, link.ID, link.URL, link.ExpiresAt})
	}

	asker := "your hep sign-in"
	if l.auth == gateway.AuthKey {
		asker = "the key in " + accountsKeyVariable
	}

	_, err := fmt.Fprintf(l.cmd.OutOrStdout(), "%s\nOpen it before %s. Only members of the workspace can. "+
		"The page shows that %s asked.\n", link.URL, link.ExpiresAt.Local().Format("2006-01-02 15:04:05 MST"), asker)

	return err
}

// refused is a failed request as hep reports it.
func (l *keyLink) refused(err error) error {
	switch {
	case errors.Is(err, keyrequest.ErrUnsupported):
		return &apiFailure{
			code: exit.Blocked, problem: "unsupported",
			message: "this hepos Accounts does not make key links yet; create the key in " + l.profile.KeysPage(),
		}
	case errors.Is(err, keyrequest.ErrNoAnswer):
		return exit.New(exit.Failure, "hepos Accounts did not answer; try again")
	}

	refusal, ok := errors.AsType[*accountapi.Error](err)
	if !ok {
		return err
	}

	failure := &apiFailure{problem: refusal.Code}

	switch refusal.Status {
	case http.StatusBadRequest:
		failure.code, failure.message = exit.Usage, l.unknownPermissions()
	case http.StatusUnauthorized:
		failure.code = exit.Auth
		if l.auth == gateway.AuthKey {
			failure.message = "hepos Accounts refused the key in " + accountsKeyVariable +
				": it is unknown, expired or revoked; use another key, or unset it to ask with your hep sign-in"
		} else {
			failure.next = "hep login --replace"
			failure.message = "hep's hepos sign-in has ended; run `" + failure.next + "`"
		}
	case http.StatusForbidden:
		failure.code = exit.Auth
		failure.message = "hepos Accounts does not let this sign-in ask for key links"

		if l.auth == gateway.AuthKey {
			failure.message = "hepos Accounts does not let the key in " + accountsKeyVariable + " ask for key links; " +
				"use a workspace key of a current member, or unset it to ask with your hep sign-in"
		}
	case http.StatusNotFound:
		l.notMember(failure)
	case http.StatusConflict:
		failure.code, failure.message = exit.Blocked, "this workspace is archived and takes no new keys"
	case http.StatusTooManyRequests:
		failure.code, failure.retryAfterSeconds = exit.Blocked, int(refusal.RetryAfter/time.Second)
		failure.message = "too many key links were asked for; try again shortly"

		if failure.retryAfterSeconds > 0 {
			failure.message = "too many key links were asked for; try again in " +
				strconv.Itoa(failure.retryAfterSeconds) + " s"
		}
	default:
		failure.code, failure.problem = problemExit(refusal.Status), "http_"+strconv.Itoa(refusal.Status)
		failure.message = fmt.Sprintf("Accounts request failed (HTTP %d)", refusal.Status)
	}

	return failure
}

// notMember is a refusal of the workspace itself. A key has only one, so
// Accounts refuses it only when --workspace names another.
func (l *keyLink) notMember(failure *apiFailure) {
	if l.auth == gateway.AuthKey {
		failure.code = exit.WrongWorkspace
		failure.message = "the key in " + accountsKeyVariable + " is for another workspace than --workspace " +
			"names; no link was made"

		return
	}

	failure.code, failure.next = exit.NotFound, "hep workspaces list"
	failure.message = "you are not a member of the selected workspace; run `hep workspaces list`, " +
		"then `hep workspaces use <name-or-id>`"
}

// unknownPermissions says which permissions hep does not know either, by
// place: arguments are never echoed.
func (l *keyLink) unknownPermissions() string {
	message := "hepos Accounts refused the permissions: one does not exist, or a key cannot have it"

	var unknown []string

	for i, id := range l.args {
		if _, known := scopedkey.Lookup(id); !known {
			unknown = append(unknown, strconv.Itoa(i+1))
		}
	}

	if len(unknown) > 0 {
		message += "; check number " + strings.Join(unknown, ", ")
	}

	return message + ". The Create API key page lists them all: " + l.profile.KeysPage()
}
