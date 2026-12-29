package cli

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"golang.org/x/sys/unix"

	"github.com/hepdevorg/hep-cli/internal/credentials"
	"github.com/hepdevorg/hep-cli/internal/exit"
	"github.com/hepdevorg/hep-cli/internal/gateway"
)

const (
	// listenCheck is how often a listener looks whether its harness and
	// session are still there.
	listenCheck = 5 * time.Second
	// The pauses after a failed read, doubling from the first to the last.
	firstRetry = 30 * time.Second
	lastRetry  = 5 * time.Minute
)

// listener waits for one product's answers to one session, for as long as its
// harness runs and still shows that session. Each product has its own.
type listener struct {
	now   func() time.Time
	sleep func(context.Context, time.Duration) error
	// record is the path of the product's record of the session.
	record string
	// while is the harness's process, 0 for none. claim is the file that
	// names the session that process listens for, and session this one.
	while          int
	claim, session string
}

func newListener(record string, profile gateway.Profile, while int, now func() time.Time) *listener {
	l := &listener{now: now, sleep: gateway.Sleep, record: record, while: while, session: filepath.Base(record)}

	// A harness can move to another session (/clear, /new, /resume) and stay
	// the same process: the listener of its new session takes over, and the
	// plugin removes the claim when that session has none. Each environment's
	// plugin has its own listener.
	if while != 0 {
		l.claim = filepath.Join(filepath.Dir(record), "process-"+strconv.Itoa(while)+"-"+profile.StoreName())
	}

	return l
}

// asked is what a listener does after it asked its product.
type asked struct {
	// lost is why the product didn't answer. It is asked again, unless hep
	// can't ask it at all (exit.Blocked or exit.Usage).
	lost error
	// pause is how long to wait before asking again, 0 to ask at once.
	pause time.Duration
	// told ends the listener: the session was told something.
	told bool
}

// listen asks until the session was told something, ask fails or nobody is
// left to tell. Only one listener of the product runs for a session.
func (l *listener) listen(ctx context.Context, ask func(context.Context) (asked, error)) error {
	release, err := gateway.LockFile(l.record+".listen", "waiting for this session's answers", 0)
	if err != nil {
		return err
	}
	defer release()

	if l.claim != "" {
		if err = credentials.WritePrivateFile(l.claim, []byte(l.session)); err != nil {
			return err
		}
		defer l.leave()
	}

	for retry := firstRetry; ; {
		got, err := ask(ctx)
		if err != nil || got.told {
			return err
		}

		pause := got.pause

		// An ended sign-in or a lost network only delays: the person may sign
		// in again, or the laptop wake up.
		if got.lost != nil {
			if code := exit.CodeOf(got.lost); ctx.Err() != nil || code == exit.Blocked || code == exit.Usage {
				return got.lost
			}

			pause, retry = retry, min(2*retry, lastRetry)
		} else {
			retry = firstRetry
		}

		if pause == 0 {
			continue
		}

		if err = l.pause(ctx, pause); err != nil {
			return err
		}
	}
}

// leave forgets the claim, unless another session's listener holds it now.
func (l *listener) leave() {
	if l.claimed() {
		//nolint:errcheck,gosec // A claim that stays names a listener that is gone, and the next one replaces it.
		os.Remove(l.claim)
	}
}

func (l *listener) claimed() bool {
	body, err := credentials.ReadPrivateFile(l.claim)

	return err == nil && string(body) == l.session
}

// pause waits, and ends the listener when nobody is left to tell.
func (l *listener) pause(ctx context.Context, pause time.Duration) error {
	for end := l.now().Add(pause); ; {
		if l.while != 0 && (errors.Is(unix.Kill(l.while, 0), unix.ESRCH) || !l.claimed()) {
			return exit.New(exit.NotFound, "the agent session ended")
		}

		left := end.Sub(l.now())
		if left <= 0 {
			return nil
		}

		if err := l.sleep(ctx, min(left, listenCheck)); err != nil {
			return err
		}
	}
}
