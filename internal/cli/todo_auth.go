package cli

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/hepdevorg/accounts/client/apikey"
	heptclient "github.com/hepdevorg/hept/client"
	"github.com/spf13/cobra"

	"github.com/hepdevorg/hep-cli/internal/credentials"
	"github.com/hepdevorg/hep-cli/internal/exit"
	"github.com/hepdevorg/hep-cli/internal/gateway"
)

const todoKeyVariable = "HEP_TODO_API_KEY"

// TodoHooks overrides Todo's compiled-in endpoints, transport and device clock in tests.
type TodoHooks struct {
	APIURL string
	Issuer string
	HTTP   *http.Client
	Now    func() time.Time
	Sleep  func(context.Context, time.Duration) error
}

func todoProfile(env *Env, envName string) (gateway.Profile, error) {
	profile, err := gateway.LookupProfile(envName)
	if err != nil {
		return gateway.Profile{}, exit.With(exit.Usage, err)
	}

	if hooks := env.Todo; hooks != nil {
		if hooks.APIURL != "" {
			profile.TodoAPI = hooks.APIURL
		}

		if hooks.Issuer != "" {
			profile.Issuer = hooks.Issuer
		}
	}

	return profile.ForTodo(), nil
}

func todoHTTP(env *Env, timeout time.Duration) *http.Client {
	client := &http.Client{Timeout: timeout}
	if env.Todo != nil && env.Todo.HTTP != nil {
		*client = *env.Todo.HTTP
	}

	client.CheckRedirect = func(*http.Request, []*http.Request) error {
		return errors.New("redirects are not allowed for Todo requests")
	}

	return client
}

func todoSessionService(env *Env, cmd *cobra.Command) (*gateway.Service, error) {
	if env.Keyring == nil {
		return nil, credentials.ErrUnavailable
	}

	service, err := gateway.NewService(env.Source, env.Keyring, "", "")
	if err != nil {
		return nil, err
	}

	service.HTTP = todoHTTP(env, 30*time.Second)
	// Issuer calls already reject every non-200 status. Keep a redirect's
	// untrusted Location out of the transport error as well as off the wire.
	service.HTTP.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	service.Warn = env.warnOnce(cmd.ErrOrStderr())

	if hooks := env.Todo; hooks != nil {
		if hooks.Now != nil {
			service.Now = hooks.Now
		}

		if hooks.Sleep != nil {
			service.Sleep = hooks.Sleep
		}
	}

	return service, nil
}

func todoClient(env *Env, cmd *cobra.Command, envName string) (*heptclient.Client, error) {
	profile, err := todoProfile(env, envName)
	if err != nil {
		return nil, err
	}

	credential := env.Source[todoKeyVariable]
	if credential == "" {
		service, serviceErr := todoSessionService(env, cmd)
		if serviceErr != nil {
			return nil, serviceErr
		}

		minted, mintErr := service.Mint(cmd.Context(), profile, gateway.AudienceTodo, "", "")
		if mintErr != nil {
			return nil, mintErr
		}

		credential = minted.Access.Token
	} else if !apikey.Valid(credential) {
		return nil, exit.New(exit.Auth, todoKeyVariable+" is not a hep-v1- key")
	}

	return heptclient.New(profile.TodoAPI, credential, heptclient.WithHTTPClient(todoHTTP(env, 90*time.Second))), nil
}

func todoLogin(env *Env, cmd *cobra.Command, envName string, allowFile bool) error {
	profile, err := todoProfile(env, envName)
	if err != nil {
		return err
	}

	service, err := todoSessionService(env, cmd)
	if err != nil {
		return err
	}

	signedIn, err := service.SignIn(cmd.Context(), profile, allowFile, func(code gateway.DeviceCode) {
		fmt.Fprintf(cmd.ErrOrStderr(), "To sign hep in to Todo (%s), open\n  %s\nand confirm the code %s. Waiting…\n",
			profile.Name, code.URL, code.UserCode)
	})
	if err != nil {
		return err
	}

	if signedIn.Location == credentials.InFile {
		fmt.Fprintln(
			cmd.ErrOrStderr(),
			"hep: the Todo sign-in is in a private mode-0600 file (no OS credential store).",
		)
	}

	if signedIn.RevokeErr != nil {
		fmt.Fprintln(cmd.ErrOrStderr(), "hep: the issuer did not confirm signing out the earlier Todo sign-in; "+
			"hep keeps it and tries again at the next Todo login or logout.")
	}

	if jsonOutput(cmd) {
		return printJSON(cmd, struct {
			Env      string               `json:"env"`
			Product  string               `json:"product"`
			Storage  credentials.Location `json:"storage"`
			SignedIn bool                 `json:"signed_in"`
		}{Env: profile.Name, Product: gateway.AudienceTodo, Storage: signedIn.Location, SignedIn: true})
	}

	fmt.Fprintf(cmd.OutOrStdout(), "Signed hep in to Todo (%s).\n", profile.Name)

	return nil
}

func todoLogout(env *Env, cmd *cobra.Command, envName string) error {
	profile, err := todoProfile(env, envName)
	if err != nil {
		return err
	}

	service, err := todoSessionService(env, cmd)
	if err != nil {
		return err
	}

	signedOut, err := service.SignOut(cmd.Context(), profile)
	if err != nil {
		return err
	}

	if jsonOutput(cmd) {
		return printJSON(cmd, struct {
			Env       string `json:"env"`
			Product   string `json:"product"`
			SignedOut bool   `json:"signed_out"`
		}{Env: profile.Name, Product: gateway.AudienceTodo, SignedOut: signedOut})
	}

	if signedOut {
		fmt.Fprintf(cmd.OutOrStdout(), "Signed hep out of Todo (%s).\n", profile.Name)
	} else {
		fmt.Fprintf(cmd.OutOrStdout(), "hep was not signed in to Todo (%s).\n", profile.Name)
	}

	return nil
}
