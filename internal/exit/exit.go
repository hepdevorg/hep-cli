// Package exit is the hep command's exit-code contract (ADR 0001). Scripts and
// agents branch on these codes, so a code's meaning never changes once
// released; new meanings get new codes.
package exit

import (
	"context"
	"errors"
)

// Code is a process exit status.
type Code int

const (
	// OK: the command did what was asked (including "nothing to change").
	OK Code = 0
	// Failure: an unexpected or transient failure (I/O, network, a server error).
	Failure Code = 1
	// Usage: invalid flags or arguments; nothing was changed.
	Usage Code = 2
	// NotFound: the named thing does not exist (a harness, a stored credential, an item).
	NotFound Code = 3
	// Conflict: the change would overwrite something the person changed (for
	// example a managed configuration value edited by hand); retry with --force.
	Conflict Code = 4
	// Auth: missing, expired or refused credentials; sign in or store a key.
	Auth Code = 5
	// Blocked: a precondition outside the command's control is unmet (an
	// unsupported harness version, no secure credential storage, no terminal
	// for a required prompt).
	Blocked Code = 6
	// Waiting: the command needs a person's decision, which no hep command can
	// make; it names where the decision is made.
	Waiting Code = 7
	// Rejected: a person's decision, or what replaced it, refuses the thing
	// waited on (hepos Approvals: changes requested, superseded by a newer
	// revision, withdrawn, or its evidence invalidated); change it and ask
	// again.
	Rejected Code = 8
	// StaleCapture: an approval was given for content the local repository
	// no longer has (a covered path changed since capture); capture and
	// propose again.
	StaleCapture Code = 9
	// WrongWorkspace: the credential is for another workspace than the one the
	// command was told to work in; nothing was sent or written there.
	WrongWorkspace Code = 10
	// Interrupted: the command was cancelled (SIGINT, SIGTERM or SIGHUP).
	Interrupted Code = 130
)

// Name is the code's stable machine name, used in --json error output.
func (c Code) Name() string {
	switch c {
	case OK:
		return "ok"
	case Usage:
		return "usage"
	case NotFound:
		return "not_found"
	case Conflict:
		return "conflict"
	case Auth:
		return "auth"
	case Blocked:
		return "blocked"
	case Waiting:
		return "waiting"
	case Rejected:
		return "rejected"
	case StaleCapture:
		return "stale_capture"
	case WrongWorkspace:
		return "wrong_workspace"
	case Interrupted:
		return "interrupted"
	default:
		return "failure"
	}
}

// Error carries an exit code with the error that caused it.
type Error struct {
	Err  error
	Code Code
}

func (e *Error) Error() string { return e.Err.Error() }

func (e *Error) Unwrap() error { return e.Err }

// With wraps err with code. A nil err stays nil.
func With(code Code, err error) error {
	if err == nil {
		return nil
	}

	return &Error{Code: code, Err: err}
}

// New wraps a message with code.
func New(code Code, message string) error {
	return &Error{Code: code, Err: errors.New(message)}
}

// CodeOf is the exit code for err: the outermost wrapped code, Interrupted for
// cancellation, Failure otherwise, and OK for nil.
func CodeOf(err error) Code {
	if err == nil {
		return OK
	}

	if coded, ok := errors.AsType[*Error](err); ok {
		return coded.Code
	}

	if errors.Is(err, context.Canceled) {
		return Interrupted
	}

	return Failure
}
