package cli

import (
	"context"
	"errors"
	"fmt"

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

// approvalsBearer authenticates with HEP_APPROVALS_API_KEY, else the key
// `hep login --product approvals --auth key` stored, else Approvals' own
// sign-in.
func approvalsBearer(env *Env, cmd *cobra.Command, envName string) (func(context.Context) (string, error), error) {
	profile, err := approvalsProfile(env, envName)
	if err != nil {
		return nil, err
	}

	key, found, err := envAPIKey(env, approvalsKeyVariable, profile)
	if err != nil {
		return nil, err
	}

	if found {
		return func(context.Context) (string, error) { return string(key), nil }, nil
	}

	service, err := approvalsSessionService(env, cmd)
	if err != nil {
		return nil, err
	}

	if key, found, err = storedAPIKey(service, profile, gateway.AudienceApprovals); err != nil {
		return nil, err
	}

	if found {
		return func(context.Context) (string, error) { return string(key), nil }, nil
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
