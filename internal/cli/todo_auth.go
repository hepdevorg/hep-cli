package cli

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/hepdevorg/accounts/client/apikey"
	heptclient "github.com/hepdevorg/hept/client"
	"github.com/spf13/cobra"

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
	if hooks := env.Todo; hooks != nil {
		return productSessionService(env, cmd, hooks.HTTP, hooks.Now, hooks.Sleep)
	}

	return productSessionService(env, cmd, nil, nil, nil)
}

func todoClient(env *Env, cmd *cobra.Command, envName string) (*heptclient.Client, error) {
	profile, err := todoProfile(env, envName)
	if err != nil {
		return nil, err
	}

	credential := env.Source[todoKeyVariable]
	if credential == "" {
		return todoClientWithPerson(env, cmd, profile)
	} else if !apikey.Valid(credential) {
		return nil, exit.New(exit.Auth, todoKeyVariable+" is not a hep-v1- key")
	}

	return todoClientWithCredential(env, profile, credential), nil
}

func todoPersonClient(env *Env, cmd *cobra.Command, envName string) (*heptclient.Client, error) {
	profile, err := todoProfile(env, envName)
	if err != nil {
		return nil, err
	}

	return todoClientWithPerson(env, cmd, profile)
}

func todoClientWithPerson(env *Env, cmd *cobra.Command, profile gateway.Profile) (*heptclient.Client, error) {
	service, err := todoSessionService(env, cmd)
	if err != nil {
		return nil, err
	}

	minted, err := service.Mint(cmd.Context(), profile, gateway.AudienceTodo, "", "")
	if err != nil {
		return nil, err
	}

	return todoClientWithCredential(env, profile, minted.Access.Token), nil
}

func todoClientWithCredential(env *Env, profile gateway.Profile, credential string) *heptclient.Client {
	return heptclient.New(profile.TodoAPI, credential, heptclient.WithHTTPClient(todoHTTP(env, 90*time.Second)))
}
