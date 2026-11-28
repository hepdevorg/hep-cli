package cli

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/hepdevorg/hep-cli/internal/exit"
	"github.com/hepdevorg/hep-cli/internal/gateway"
)

func approvalsProfile(_ *Env, envName string) (gateway.Profile, error) {
	profile, err := gateway.LookupProfile(envName)
	if err != nil {
		return gateway.Profile{}, exit.With(exit.Usage, err)
	}

	return profile.ForApprovals(), nil
}

func approvalsSessionService(env *Env, cmd *cobra.Command) (*gateway.Service, error) {
	if hooks := env.Approvals; hooks != nil {
		return productSessionService(env, cmd, hooks.HTTP, hooks.Now, hooks.Sleep)
	}

	return productSessionService(env, cmd, nil, nil, nil)
}

func approvalsBearer(env *Env, cmd *cobra.Command, envName string) (func(context.Context) (string, error), error) {
	if key, set := env.Source[approvalsKeyVariable]; set {
		key = strings.TrimSpace(key)
		if !validAPIKey(key) {
			return nil, exit.New(exit.Auth, approvalsKeyVariable+" is not a hep-v1- key")
		}

		return func(context.Context) (string, error) { return key, nil }, nil
	}

	profile, err := approvalsProfile(env, envName)
	if err != nil {
		return nil, err
	}

	service, err := approvalsSessionService(env, cmd)
	if err != nil {
		return nil, err
	}

	// Each command sends its requests sequentially. Bind to the first
	// request's saved session, not its token, so refreshes can rotate tokens
	// but a new login cannot switch the workspace partway through the run.
	var signIn string

	return func(ctx context.Context) (string, error) {
		minted, err := service.Mint(ctx, profile, gateway.AudienceApprovals, signIn, "")
		if errors.Is(err, gateway.ErrSignInChanged) {
			return "", fmt.Errorf("the Approvals sign-in changed; rerun the command: %w", err)
		}

		if err != nil {
			return "", err
		}

		signIn = minted.Session.ID

		return minted.Access.Token, nil
	}, nil
}

// validAPIKey accepts hep-v1- followed by printable ASCII without spaces,
// so the key fits one Authorization header.
func validAPIKey(key string) bool {
	rest, ok := strings.CutPrefix(key, "hep-v1-")
	if !ok || rest == "" || len(key) > maxKey {
		return false
	}

	for i := range len(rest) {
		if rest[i] <= ' ' || rest[i] > '~' {
			return false
		}
	}

	return true
}
