package daemon

import (
	"context"
	"errors"
	"os"
	"syscall"
	"time"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

// Stop ends the daemon and returns once it is gone: ask tells it to end, and when
// that does not work it gets SIGTERM, then SIGKILL. The first result is the one
// that ran, nil for none.
func (p Place) Stop(ctx context.Context, ask func(context.Context, *Running) error) (*Running, error) {
	ran, err := p.Find()
	if err == nil && ran != nil && ran.Elsewhere() {
		err = ErrElsewhere
	}

	if err != nil || ran == nil || ran.Socket == "" {
		return nil, err
	}

	process, err := os.FindProcess(ran.PID)
	if err != nil {
		return nil, err
	}

	defer process.Release() //nolint:errcheck // Nothing to undo.

	for _, step := range []struct {
		do   func() error
		wait time.Duration
	}{
		{func() error { return ask(ctx, ran) }, 10 * time.Second},
		{func() error { return ran.signal(syscall.SIGTERM) }, 5 * time.Second},
		{func() error { return ran.signal(syscall.SIGKILL) }, 2 * time.Second},
	} {
		// Whoever gives up kills nothing any more.
		if ctx.Err() != nil {
			return ran, ctx.Err()
		}

		if err = step.do(); err != nil {
			continue
		}

		err = until(ctx, step.wait, func() (bool, error) {
			now, err := p.Find()

			return err == nil && (now == nil || now.PID != ran.PID), err
		})
		if err == nil {
			// The lock goes a moment before the process. One that nobody collects, as
			// in a container without an init, stays as a name only.
			until(ctx, 2*time.Second, func() (bool, error) { //nolint:errcheck,gosec // As above.
				return process.Signal(syscall.Signal(0)) != nil, nil
			})

			return ran, nil
		}
	}

	if ctx.Err() != nil {
		return ran, ctx.Err()
	}

	return ran, exit.With(exit.Blocked, errors.Join(errors.New("the background process could not be stopped"), err))
}

// TakeOver ends the daemon and takes its lock: until Release none can start.
func (p Place) TakeOver(
	ctx context.Context, ask func(context.Context, *Running) error,
) (*Lock, *Running, error) {
	var ended *Running

	end := time.Now().Add(15 * time.Second)

	// Commands that would start another one wait meanwhile. Without it, it only
	// takes longer.
	if leave, err := p.Gate(ctx, 5*time.Second); err == nil {
		defer leave()
	} else if !errors.Is(err, ErrLate) {
		return nil, nil, err
	}

	for {
		ran, err := p.Stop(ctx, ask)
		if err != nil {
			return nil, ended, err
		}

		if ran != nil {
			ended = ran
		}

		var lock *Lock

		// Another command can hold it for a moment, or have just started one.
		err = until(ctx, 200*time.Millisecond, func() (bool, error) {
			lock, err = p.Take()
			if errors.Is(err, ErrHeld) {
				return false, nil
			}

			return err == nil, err
		})
		if err == nil {
			return lock, ended, nil
		}

		if !errors.Is(err, ErrLate) || time.Now().After(end) {
			return nil, ended, exit.With(exit.Blocked, errors.Join(errors.New("another hep is at work on it"), err))
		}
	}
}

// Settle waits until a daemon that is starting listens or has given up, so that
// Stop finds it. It creates nothing.
func (p Place) Settle(ctx context.Context, wait time.Duration) error {
	if _, err := os.Stat(p.Dir); err != nil {
		return ignoreMissing(err)
	}

	leave, err := p.Gate(ctx, wait) // who starts one holds it
	if err != nil {
		return err
	}
	defer leave()

	err = until(ctx, wait, func() (bool, error) {
		now, err := p.Find()

		return err != nil || now == nil || now.Elsewhere() || now.Socket != "", err
	})
	if errors.Is(err, ErrLate) {
		return nil // another command holds it, to delete something
	}

	return err
}
