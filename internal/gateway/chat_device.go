package gateway

import (
	"context"
	"errors"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

var errChatDeviceAlreadyJoined = exit.New(exit.Conflict,
	"a Chat device is already joined for this environment; disconnect it before joining another")

// ChatDeviceBinding records the verified seat separately from the token's display claims.
// Keeping the seat ID allows DELETE to be replayed even after GET current stops admitting it.
type ChatDeviceBinding struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	WorkspaceID string `json:"workspace_id"`
	Revoked     bool   `json:"revoked,omitempty"`
}

// JoinChatDevice promotes only a verified enrollment receipt, without replacing an active seat.
func (s *Service) JoinChatDevice(
	ctx context.Context, profile Profile, show func(DeviceCode),
	enroll func(context.Context, string) (ChatDeviceBinding, error),
	revokeSeat func(context.Context, string, string) error,
) (*SignedIn, error) {
	profile = profile.ForChatDevice()

	return s.signIn(ctx, profile, false, show, func(ctx context.Context, session *Session, token string) error {
		// Another process could have joined while the operator approved this grant.
		previous, err := s.previousSignIn(profile, false)
		if err != nil {
			return err
		}

		if previous != nil {
			return errChatDeviceAlreadyJoined
		}

		binding, err := enroll(ctx, token)
		if err == nil {
			session.ChatDevice = &binding
		}

		return err
	}, func(ctx context.Context, session *Session, token string) error {
		if session.ChatDevice == nil {
			return nil
		}

		if err := revokeSeat(ctx, token, session.ChatDevice.ID); err != nil {
			return exit.New(exit.Failure, "Chat did not confirm revoking the new seat; check the device in Chat")
		}

		return nil
	})
}

// DisconnectChatDevice confirms seat revocation before revoking the matching Accounts
// grant. The receipt survives a failed Accounts call, so retry never needs a revoked bearer.
func (s *Service) DisconnectChatDevice(
	ctx context.Context, profile Profile, workspace string,
	revokeSeat func(token, id string) error,
) (bool, error) {
	profile = profile.ForChatDevice()

	unlock, err := s.lockSession(profile)
	if err != nil {
		return false, err
	}
	defer unlock()

	return s.signOutLocked(ctx, profile, func(session *Session) error {
		binding := session.ChatDevice
		if session.Issuer != profile.Issuer || binding == nil || workspace != "" && binding.WorkspaceID != workspace {
			return exit.New(exit.Auth, "the local Chat device does not match this issuer or workspace")
		}

		if binding.Revoked {
			return nil
		}

		audience := profile.sessionAudiences()[0]

		var rejected string
		for {
			minted, err := s.mintLocked(ctx, profile, audience, session.ID, rejected)
			if err != nil {
				return err
			}

			token := minted.Access.Token
			if err = revokeSeat(token, binding.ID); err != nil {
				if rejected != "" || !errors.Is(err, ErrChatDeviceUnauthorized) {
					return err
				}

				rejected = token

				continue
			}

			// Mint may have rotated the refresh token. Revoke the saved successor.
			*session = *minted.Session

			session.ChatDevice.Revoked = true
			if _, err = s.saveSession(profile, session, false); err != nil {
				return exit.New(
					exit.Blocked,
					"Chat revoked the device, but hep could not save the receipt; unlock the OS credential store and retry disconnect",
				)
			}

			return nil
		}
	})
}

// ErrChatDeviceUnauthorized signals an explicit bearer rejection, not a missing seat.
var ErrChatDeviceUnauthorized = exit.New(exit.Auth, "Chat refused the device sign-in")
