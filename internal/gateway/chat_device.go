package gateway

import (
	"cmp"
	"context"
	"errors"
	"fmt"

	"github.com/hepdevorg/hep-cli/internal/credentials"
	"github.com/hepdevorg/hep-cli/internal/exit"
)

var errChatDeviceAlreadyJoined = exit.New(exit.Conflict,
	"a Chat device is already joined for this environment; disconnect it before joining another")

// ChatDeviceLabel identifies Chat enrollment without exposing a hostname.
const ChatDeviceLabel = "hep Chat device"

// ChatDeviceIdentity is the person, workspace, and issuer session verified
// by Chat for the bearer, not the bearer's unverified display claims.
type ChatDeviceIdentity struct {
	WorkspaceID string `json:"workspace_id"`
	SessionID   string `json:"session_id"`
	UserID      string `json:"user_id"`
}

// ChatDeviceBinding records the enrollment and any revocation confirmation.
// An empty ID is pending, not joined. LocalSession never leaves the machine.
type ChatDeviceBinding struct {
	ID string `json:"id,omitempty"`
	// SeatReceiptID records a successful POST without marking the seat active.
	SeatReceiptID   string `json:"seat_receipt_id,omitempty"`
	Name            string `json:"name"`
	WorkspaceID     string `json:"workspace_id"`
	IssuerSessionID string `json:"issuer_session_id,omitempty"`
	UserID          string `json:"user_id,omitempty"`
	LocalSession    string `json:"local_session,omitempty"`
	Revoked         bool   `json:"revoked,omitempty"`
}

// CheckIdentity pins use of a chooser enrollment to its verified issuer
// session and person, including after refresh.
func (b ChatDeviceBinding) CheckIdentity(
	ctx context.Context,
	token string,
	verify func(context.Context, string) (ChatDeviceIdentity, error),
) error {
	if b.IssuerSessionID == "" {
		return nil // Explicit workspace enrollment has no chooser receipt.
	}

	identity, err := verify(ctx, token)
	if err != nil {
		return err
	}

	if identity.WorkspaceID != b.WorkspaceID || identity.SessionID != b.IssuerSessionID || identity.UserID != b.UserID {
		return exit.New(exit.Auth, "Chat returned a different Accounts session, workspace, or person")
	}

	return nil
}

// ChatDeviceJoin describes a local enrollment. Verify is required for the
// Accounts workspace chooser; otherwise Intent already names a workspace.
type ChatDeviceJoin struct {
	Intent ChatDeviceBinding
	Show   func(DeviceCode)
	Verify func(context.Context, string) (ChatDeviceIdentity, error)
	Enroll func(context.Context, string, ChatDeviceBinding, bool, func(string) error) (string, error)
}

// ChatDeviceSeat reads the stored Chat device seat of profile; nil when there
// is none. A store that does not answer, where hep never kept the seat (no
// marker), holds none: hep's private file would.
func (s *Service) ChatDeviceSeat(profile Profile) (*Session, error) {
	profile = profile.ForChatDevice()

	session, _, err := s.LoadSession(profile)
	if errors.Is(err, credentials.ErrUnavailable) && !s.SessionStore.KeyringAvailable() &&
		!s.sessionCredentials().marked(profile.SessionName()) {
		return nil, nil
	}

	return session, err
}

// JoinChatDevice keeps the grant and intent before attempting enrollment. A
// failed or interrupted enrollment can resume on exactly that Accounts session.
func (s *Service) JoinChatDevice(
	ctx context.Context, profile Profile, join ChatDeviceJoin,
) (ChatDeviceBinding, error) {
	profile = profile.ForChatDevice()
	intent := join.Intent
	chooser := join.Verify != nil

	unlock, err := s.lockSession(profile)
	if err != nil {
		return ChatDeviceBinding{}, err
	}

	if err = ctx.Err(); err != nil {
		unlock()
		return ChatDeviceBinding{}, err
	}

	previous, err := s.ChatDeviceSeat(profile)
	if err != nil {
		unlock()
		return ChatDeviceBinding{}, err
	}

	if previous != nil {
		defer unlock()

		binding := previous.ChatDevice
		if binding.Revoked || binding.ID != "" && !chooser {
			return ChatDeviceBinding{}, errChatDeviceAlreadyJoined
		}

		if previous.Issuer != profile.Issuer || binding.Name != intent.Name ||
			binding.LocalSession != intent.LocalSession ||
			(chooser && binding.IssuerSessionID == "") ||
			(!chooser && (binding.IssuerSessionID != "" || binding.WorkspaceID != intent.WorkspaceID)) {
			return ChatDeviceBinding{}, exit.New(
				exit.Conflict,
				"a different Chat device join is stored; use its original session or workspace and label, or disconnect it",
			)
		}

		return s.finishChatDeviceJoin(ctx, profile, previous, join, true, "")
	}

	unlock()

	if chooser {
		if _, err = s.loadRevokes(profile); err != nil {
			return ChatDeviceBinding{}, err
		}
	}

	id, err := newSignInID()
	if err != nil {
		return ChatDeviceBinding{}, err
	}
	// The guarded exchange reacquires the shared lock before redemption, but
	// allows the user to approve the account without holding a lock.
	redeemed, err := s.deviceSignIn(ctx, profile, join.Show, false, chooser)
	if err != nil {
		return ChatDeviceBinding{}, err
	}
	defer redeemed.finish()

	session, access := s.sessionFromRedemption(profile, id, redeemed)

	// Durable pending state is never a replacement, even if another process
	// joined while the browser was granting approval.
	previous, err = s.ChatDeviceSeat(profile)
	if err != nil || previous != nil {
		if err == nil {
			err = errChatDeviceAlreadyJoined
		}

		stageErr := s.stageSignIn(profile, session)

		return ChatDeviceBinding{}, errors.Join(err, s.revokeRejected(ctx, profile, session, stageErr == nil))
	}

	if chooser {
		if err = s.stageSignIn(profile, session); err != nil {
			return ChatDeviceBinding{}, errors.Join(err, s.revokeRejected(ctx, profile, session, false))
		}

		identity, err := join.Verify(ctx, access.Token)
		if err != nil {
			return ChatDeviceBinding{}, errors.Join(err, s.revokeRejected(ctx, profile, session, true))
		}

		if err = ctx.Err(); err != nil {
			return ChatDeviceBinding{}, errors.Join(err, s.revokeRejected(ctx, profile, session, true))
		}

		intent.WorkspaceID, intent.IssuerSessionID, intent.UserID = identity.WorkspaceID, identity.SessionID, identity.UserID
	}

	session.ChatDevice = &intent

	if _, err = s.saveSession(profile, session, false); err != nil {
		return ChatDeviceBinding{}, errors.Join(
			exit.With(exit.Blocked, fmt.Errorf("could not save the pending Chat device: %w", err)),
			s.revokeRejected(ctx, profile, session, chooser),
		)
	}

	if chooser {
		// If the cleanup fails, pending revocation skips the stored sign-in.
		s.removeStagedSignIn(profile, id) //nolint:errcheck,gosec // An already staged, active grant is not orphaned.
	}

	s.cacheToken(profile, redeemed.audience, &access, session.location)

	return s.finishChatDeviceJoin(ctx, profile, session, join, false, access.Token)
}

func (s *Service) finishChatDeviceJoin(
	ctx context.Context, profile Profile, session *Session, join ChatDeviceJoin, resume bool, verified string,
) (ChatDeviceBinding, error) {
	var id string

	err := s.withChatDeviceToken(ctx, profile, session, false, func(token string) error {
		if token != verified {
			if err := session.ChatDevice.CheckIdentity(ctx, token, join.Verify); err != nil {
				return err
			}
		}

		var err error

		id, err = join.Enroll(ctx, token, *session.ChatDevice, resume, func(seatID string) error {
			return s.saveChatDeviceReceipt(profile, session, seatID, false)
		})

		return err
	})
	if err != nil {
		if !resume && errors.Is(err, ErrChatDeviceEnrollmentDenied) {
			// A definitive first rejection did not create a seat. Save that
			// fact so an interrupted Accounts revocation is retryable.
			if saveErr := s.markChatDeviceRevoked(profile, session); saveErr != nil {
				return ChatDeviceBinding{}, errors.Join(err, saveErr)
			}

			_, revokeErr := s.signOutLocked(ctx, profile, nil)

			return ChatDeviceBinding{}, errors.Join(err, revokeErr)
		}

		if session.ChatDevice.ID != "" {
			return ChatDeviceBinding{}, err
		}

		return ChatDeviceBinding{}, errors.Join(err, errors.New(
			"the Chat device join is pending; retry the original join when Chat and Accounts are reachable"))
	}

	if err = ctx.Err(); err != nil {
		return ChatDeviceBinding{}, err
	}

	if session.ChatDevice.ID != "" {
		return *session.ChatDevice, nil // An idempotent join verified the existing active seat.
	}

	if err = s.saveChatDeviceReceipt(profile, session, id, true); err != nil {
		return ChatDeviceBinding{}, err
	}

	return *session.ChatDevice, nil
}

// The shared lock covers both the recovery receipt and promotion to an active
// seat. Recheck that each write still belongs to exactly the same local grant.
func (s *Service) saveChatDeviceReceipt(profile Profile, session *Session, id string, confirmed bool) error {
	current, err := s.ChatDeviceSeat(profile)
	if err != nil {
		return err
	}

	if current == nil || current.ID != session.ID || *current.ChatDevice != *session.ChatDevice {
		return ErrSignInChanged
	}

	if confirmed {
		current.ChatDevice.ID, current.ChatDevice.SeatReceiptID = id, ""
	} else {
		current.ChatDevice.SeatReceiptID = id
	}

	if _, err = s.saveSession(profile, current, false); err != nil {
		return exit.With(
			exit.Blocked,
			fmt.Errorf("could not save the Chat device receipt; retry the same join: %w", err),
		)
	}

	*session = *current

	return nil
}

// DisconnectChatDevice confirms seat revocation before revoking Accounts. If
// the grant ended, a known seat may be revoked using a separately verified
// person sign-in; an unknown seat remains pending rather than dropping proof.
func (s *Service) DisconnectChatDevice(
	ctx context.Context, profile Profile, workspace string,
	verify func(context.Context, string) (ChatDeviceIdentity, error),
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

	if err = ctx.Err(); err != nil {
		return false, err
	}

	return s.signOutLocked(ctx, profile, func(session *Session) error {
		binding := session.ChatDevice
		if session.Issuer != profile.Issuer || workspace != "" && binding.WorkspaceID != workspace {
			return exit.New(exit.Auth, "the local Chat device does not match this issuer or workspace")
		}

		if binding.Revoked {
			return nil
		}

		id := cmp.Or(binding.ID, binding.SeatReceiptID)

		err := s.withChatDeviceToken(ctx, profile, session, true, func(token string) error {
			if err := binding.CheckIdentity(ctx, token, verify); err != nil {
				return err
			}

			if id == "" {
				var err error

				id, err = lookup(token, binding.Name, binding.WorkspaceID)
				if err != nil {
					if binding.IssuerSessionID != "" && exit.CodeOf(err) == exit.NotFound {
						return nil // No active seat exists for the verified issuer session.
					}

					return errors.Join(
						err,
						exit.New(
							exit.Failure,
							"cannot confirm the pending seat; retry the original Chat device join before disconnecting",
						),
					)
				}
				// Preserve the reconciled ID even if the seat DELETE fails.
				if err = s.saveChatDeviceReceipt(profile, session, id, false); err != nil {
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

// WithChatDevice authorizes one device operation on an existing chooser
// enrollment. Keep the same session lock as join and disconnect until the
// operation ends.
func (s *Service) WithChatDevice(
	ctx context.Context, profile Profile, workspace, localSession, deviceID string,
	verify func(context.Context, string) (ChatDeviceIdentity, error),
	operation func(token string, binding ChatDeviceBinding) error,
) error {
	profile = profile.ForChatDevice()

	unlock, err := s.lockSession(profile)
	if err != nil {
		return err
	}
	defer unlock()

	session, err := s.ChatDeviceSeat(profile)
	if err != nil {
		return err
	}

	if session == nil || session.Issuer != profile.Issuer {
		return exit.New(exit.Auth, "no Chat device enrollment for this environment")
	}

	binding := *session.ChatDevice
	if binding.Revoked || binding.ID == "" || binding.ID != deviceID ||
		binding.WorkspaceID != workspace || binding.LocalSession == "" || binding.LocalSession != localSession ||
		binding.IssuerSessionID == "" || binding.UserID == "" {
		return exit.New(exit.Auth, "no active Chat device enrollment matches this session, device and workspace")
	}

	return s.withChatDeviceToken(ctx, profile, session, false, func(token string) error {
		if *session.ChatDevice != binding {
			return ErrSignInChanged
		}

		if err := binding.CheckIdentity(ctx, token, verify); err != nil {
			return err
		}

		return operation(token, binding)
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
		return exit.With(
			exit.Blocked,
			fmt.Errorf("could not save the Chat device revocation receipt; retry disconnect: %w",
				err),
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
