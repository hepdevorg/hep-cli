package gateway

import (
	"context"
	"errors"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

var errChatDeviceAlreadyJoined = exit.New(exit.Conflict,
	"a Chat device is already joined for this environment; disconnect it before joining another")

// ChatDeviceBinding records the explicit enrollment intent, verified seat and
// any subsequent revocation confirmation. An empty ID is pending, not joined.
type ChatDeviceBinding struct {
	ID          string `json:"id,omitempty"`
	Name        string `json:"name"`
	WorkspaceID string `json:"workspace_id"`
	Revoked     bool   `json:"revoked,omitempty"`
}

// JoinChatDevice keeps the grant and intent before contacting Chat. A failed
// or interrupted enrollment can resume on exactly that Accounts session.
func (s *Service) JoinChatDevice(
	ctx context.Context, profile Profile, show func(DeviceCode), intent ChatDeviceBinding,
	enroll func(context.Context, string, bool) (string, error),
) (string, error) {
	profile = profile.ForChatDevice()

	if !s.SessionStore.KeyringAvailable() {
		return "", exit.New(exit.Blocked, "unlock the OS credential store before joining a Chat device")
	}

	unlock, err := s.lockSession(profile)
	if err != nil {
		return "", err
	}

	previous, _, err := s.LoadSession(profile)
	if err != nil {
		unlock()
		return "", err
	}

	if previous != nil {
		defer unlock()

		binding := previous.ChatDevice
		if binding.ID != "" || binding.Revoked {
			return "", errChatDeviceAlreadyJoined
		}

		if previous.Issuer != profile.Issuer || binding.Name != intent.Name ||
			binding.WorkspaceID != intent.WorkspaceID {
			return "", exit.New(
				exit.Conflict,
				"a different Chat device join is pending; use its original workspace and label or disconnect it",
			)
		}

		return s.finishChatDeviceJoin(ctx, profile, previous, true, enroll)
	}

	unlock()

	id, err := newSignInID()
	if err != nil {
		return "", err
	}
	// The guarded exchange reacquires the shared lock before redemption, but
	// allows the user to approve the account without holding a lock.
	redeemed, err := s.deviceSignIn(ctx, profile, show, true)
	if err != nil {
		return "", err
	}
	defer redeemed.finish()

	session, access := s.sessionFromRedemption(profile, id, redeemed)
	session.ChatDevice = &intent

	// Durable pending state is never a replacement, even if another process
	// joined while the browser was granting approval.
	previous, _, err = s.LoadSession(profile)
	if err != nil || previous != nil {
		if err == nil {
			err = errChatDeviceAlreadyJoined
		}

		stageErr := s.stageSignIn(profile, session)

		return "", errors.Join(err, s.revokeRejected(ctx, profile, session, stageErr == nil))
	}

	if _, err = s.saveSession(profile, session, false); err != nil {
		return "", errors.Join(
			exit.New(exit.Blocked, "could not save the pending Chat device in the OS credential store"),
			s.revokeRejected(ctx, profile, session, false),
		)
	}

	s.cacheToken(profile, redeemed.audience, &access, false)

	return s.finishChatDeviceJoin(ctx, profile, session, false, enroll)
}

func (s *Service) finishChatDeviceJoin(
	ctx context.Context, profile Profile, session *Session, resume bool,
	enroll func(context.Context, string, bool) (string, error),
) (string, error) {
	var id string

	err := s.withChatDeviceToken(ctx, profile, session, false, func(token string) error {
		var err error

		id, err = enroll(ctx, token, resume)

		return err
	})
	if err != nil {
		if !resume && errors.Is(err, ErrChatDeviceEnrollmentDenied) {
			// A definitive first rejection did not create a seat. Save that
			// fact so an interrupted Accounts revocation is retryable.
			if saveErr := s.markChatDeviceRevoked(profile, session); saveErr != nil {
				return "", errors.Join(err, saveErr)
			}

			_, revokeErr := s.signOutLocked(ctx, profile, nil)

			return "", errors.Join(err, revokeErr)
		}

		return "", errors.Join(err, exit.New(exit.Failure,
			"Chat device join is pending; retry the same workspace and label when Chat and Accounts are reachable"))
	}

	// Recheck the shared entry before promotion. The receipt must attach to
	// precisely the pending grant and locally chosen intent.
	current, _, err := s.LoadSession(profile)
	if err != nil {
		return "", err
	}

	if current == nil || current.ID != session.ID || *current.ChatDevice != *session.ChatDevice {
		return "", ErrSignInChanged
	}

	current.ChatDevice.ID = id
	if _, err = s.saveSession(profile, current, false); err != nil {
		return "", exit.New(
			exit.Blocked,
			"could not save the Chat device receipt; retry the same join after unlocking the OS credential store",
		)
	}

	return id, nil
}

// DisconnectChatDevice confirms seat revocation before revoking Accounts. If
// the grant ended, a known seat may be revoked using a separately verified
// person sign-in; an unknown seat remains pending rather than dropping proof.
func (s *Service) DisconnectChatDevice(
	ctx context.Context, profile Profile, workspace string,
	lookup func(token, name, workspace string) (string, error),
	revokeSeat func(token, id string) error,
	revokeAsPerson func(id, workspace string) error,
) (bool, error) {
	profile = profile.ForChatDevice()

	unlock, err := s.lockSession(profile)
	if err != nil {
		return false, err
	}
	defer unlock()

	return s.signOutLocked(ctx, profile, func(session *Session) error {
		binding := session.ChatDevice
		if session.Issuer != profile.Issuer || workspace != "" && binding.WorkspaceID != workspace {
			return exit.New(exit.Auth, "the local Chat device does not match this issuer or workspace")
		}

		if binding.Revoked {
			return nil
		}

		id := binding.ID

		err := s.withChatDeviceToken(ctx, profile, session, true, func(token string) error {
			if id == "" {
				var err error

				id, err = lookup(token, binding.Name, binding.WorkspaceID)
				if err != nil {
					return errors.Join(
						err,
						exit.New(
							exit.Failure,
							"cannot confirm the pending seat; retry the original Chat device join before disconnecting",
						),
					)
				}
				// Preserve the reconciled ID even if the seat DELETE fails.
				session.ChatDevice.ID = id
				if _, err = s.saveSession(profile, session, false); err != nil {
					return err
				}
			}

			return revokeSeat(token, id)
		})
		if errors.Is(err, errChatDeviceGrantEnded) && id != "" {
			if err = revokeAsPerson(id, binding.WorkspaceID); err != nil {
				return errors.Join(err, exit.New(
					exit.Auth,
					"Accounts ended the device sign-in; run `hep login --env "+profile.Name+
						"` and select the original workspace, then retry disconnect",
				))
			}
		}

		if err != nil {
			return err
		}

		return s.markChatDeviceRevoked(profile, session)
	})
}

func (s *Service) withChatDeviceToken(
	ctx context.Context, profile Profile, session *Session, retryForbidden bool, operation func(string) error,
) error {
	audience := profile.sessionAudiences()[0]

	var rejected string
	for {
		minted, err := s.mintLocked(ctx, profile, audience, session.ID, rejected)
		if err != nil {
			return err
		}
		// Mint may have rotated the refresh token. Persist or revoke the successor.
		*session = *minted.Session
		token := minted.Access.Token
		err = operation(token)

		canRetry := errors.Is(err, ErrChatDeviceUnauthorized) ||
			retryForbidden && errors.Is(err, ErrChatDeviceForbidden)
		if rejected != "" || !canRetry {
			return err
		}

		rejected = token
	}
}

func (s *Service) markChatDeviceRevoked(profile Profile, session *Session) error {
	session.ChatDevice.Revoked = true
	if _, err := s.saveSession(profile, session, false); err != nil {
		return exit.New(
			exit.Blocked,
			"could not save the Chat device revocation receipt; unlock the OS credential store and retry disconnect",
		)
	}

	return nil
}

// ErrChatDeviceUnauthorized signals an explicit bearer rejection, not a missing seat.
var ErrChatDeviceUnauthorized = exit.New(exit.Auth, "Chat refused the device sign-in")

// ErrChatDeviceForbidden may warrant one refresh on disconnect; only the
// issuer, not this Chat status, can establish that the grant ended.
var ErrChatDeviceForbidden = exit.New(exit.Auth, "Chat denied the device request")

// ErrChatDeviceEnrollmentDenied marks a definitive denial before enrollment.
var ErrChatDeviceEnrollmentDenied = exit.New(
	exit.Auth,
	"Chat denied the device for the selected workspace; check the workspace in Accounts",
)

var errChatDeviceGrantEnded = exit.New(
	exit.Auth,
	"Accounts ended the device sign-in; Chat still has to confirm seat revocation",
)
