package cli

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/bytedance/sonic"
	"github.com/spf13/cobra"

	client "github.com/hepdevorg/hep-cli/pkg/todo"

	"github.com/hepdevorg/hep-cli/internal/credentials"
	"github.com/hepdevorg/hep-cli/internal/exit"
	"github.com/hepdevorg/hep-cli/internal/gateway"
)

const (
	// todoHookTimeout bounds the brief of prime --hook, so a slow API never
	// holds up a session.
	todoHookTimeout = 3 * time.Second
	// todoHookLimit bounds prime --hook in all, a sign-in refresh it lets
	// finish included.
	todoHookLimit = 10 * time.Second
	// todoBriefBytes and todoHookBytes are the size of a brief and of a hook's, as hepos Todo has them.
	todoBriefBytes = 6000
	todoHookBytes  = 2000
	// todoCursorWait is how long prime waits for another one's cursor.
	todoCursorWait = 30 * time.Second
)

// todoBrief is a brief with what its text and its stored cursor need. It holds
// the cursor's lock until close.
type todoBrief struct {
	client.Brief

	since  *int64 // the cursor it was asked with
	path   string // where its cursor is kept; "" when this brief does not hold it
	unlock func()
	env    string
	limit  int // the most bytes notes may fill its text up to
}

func (b *todoBrief) close() {
	if b != nil && b.unlock != nil {
		b.unlock()
	}
}

// todoCursor is the stored position of the last brief printed.
type todoCursor struct {
	Cursor *int64 `json:"cursor"`
}

func (t todoCommands) prime() *cobra.Command {
	var hook bool

	cmd := &cobra.Command{
		Use:   "prime",
		Short: "Print where you stand: your claims, news since the last brief, and ready work",
		Long: "Print where you stand: your claims, what changed since the last brief (claims you lost, answers to " +
			"your decisions), ready work and the work loop. hep remembers the last brief printed per environment, " +
			"workspace and credential; the first one tells no news.",
		Args: noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if hook {
				t.primeHook(cmd)

				return nil
			}

			brief, err := t.brief(cmd, false)
			if err != nil {
				return err
			}
			defer brief.close()

			return t.printBrief(cmd, brief)
		},
	}
	cmd.Flags().BoolVar(&hook, "hook", false,
		"Print the smaller brief of a session-start hook, or nothing (exit 0) when there is none to be had")

	return cmd
}

// brief asks for the news since the stored cursor, which it holds from before
// it is read. The caller closes the brief.
func (t todoCommands) brief(cmd *cobra.Command, hook bool) (*todoBrief, error) {
	c, auth, err := todoClient(t.env, cmd, *t.envName)
	if err != nil {
		return nil, err
	}

	// A refresh can outlast a hook's time: it is stored by now, and nothing more is wanted.
	if err = cmd.Context().Err(); err != nil {
		return nil, err
	}

	brief := &todoBrief{env: auth.profile.Name, limit: todoBriefBytes}
	if hook {
		brief.limit = todoHookBytes
	}

	warn := t.env.warnOnce(cmd.ErrOrStderr())

	path, err := todoCursorPath(t.env, auth)
	if err == nil {
		if lockErr := brief.hold(path, hook); lockErr != nil && !hook {
			warn("this brief's cursor is not kept, so the next one may repeat its news: " + lockErr.Error())
		}

		brief.since, err = readTodoCursor(path)
	}

	if err != nil {
		warn("could not read the last brief's cursor, so this one tells no news: " + err.Error())
	}

	if brief.Brief, err = c.Brief(cmd.Context(), client.BriefQuery{Cursor: brief.since, Hook: hook}); err != nil {
		brief.close()

		return nil, todoError(err, auth)
	}

	return brief, nil
}

// hold takes the lock of the cursor at path, so briefs asked at once do not
// tell the same news or lose any. A hook does not wait for it. Without it the
// brief leaves the cursor alone.
func (b *todoBrief) hold(path string, hook bool) error {
	wait := todoCursorWait
	if hook {
		wait = 0
	}

	unlock, err := gateway.LockFile(path+".lock", "printing a brief", wait)
	if err == nil {
		b.path, b.unlock = path, unlock
	}

	return err
}

// printBrief prints brief and only then keeps its cursor, so news that was
// not written is told again.
func (t todoCommands) printBrief(cmd *cobra.Command, brief *todoBrief) error {
	if err := printTodo(cmd, *brief); err != nil {
		return err
	}

	if err := brief.keepCursor(); err != nil {
		t.env.warnOnce(cmd.ErrOrStderr())("could not keep the brief's cursor, so the next one may repeat its news: " +
			err.Error())
	}

	return nil
}

// primeHook prints the hook's brief, or nothing: a session starts the same
// without hepos Todo, a sign-in or an answer in time. The credential store and
// the output take no context, so what may block on them runs apart, and is
// left behind when the time is up.
func (t todoCommands) primeHook(cmd *cobra.Command) {
	timeout, limit := todoHookTimeout, todoHookLimit

	if hooks := t.env.Todo; hooks != nil {
		timeout, limit = cmp.Or(hooks.HookTimeout, timeout), cmp.Or(hooks.HookLimit, limit)
	}

	end := time.NewTimer(limit)
	defer end.Stop()

	ctx, cancel := context.WithTimeout(cmd.Context(), timeout)
	defer cancel()

	// What the command has to say, such as an overridden origin, goes with a
	// brief; without one it stays quiet.
	var notices bytes.Buffer

	stderr, quiet := t.env.Stderr, *t.env
	quiet.Stderr = &notices
	t.env = &quiet

	cmd.SetErr(&notices)
	cmd.SetContext(ctx)

	fetched, left := make(chan *todoBrief), make(chan struct{})
	defer close(left)

	go func() {
		brief, err := t.brief(cmd, true)
		if err != nil {
			brief = nil
		}

		select {
		case fetched <- brief:
		case <-left:
			brief.close()
		}
	}()

	select {
	case brief := <-fetched:
		if brief == nil {
			return
		}

		printed := make(chan struct{})

		go func() {
			defer close(printed)
			defer brief.close()

			if t.printBrief(cmd, brief) == nil {
				fmt.Fprint(stderr, notices.String())
			}
		}()

		select {
		case <-printed:
		case <-end.C:
		}
	case <-ctx.Done():
		waitForRefresh(end.C)
	}
}

// waitForRefresh waits until end for a sign-in refresh in progress to be
// stored: exiting halfway could lose the sign-in.
func waitForRefresh(end <-chan time.Time) {
	poll := time.NewTicker(20 * time.Millisecond)
	defer poll.Stop()

	for exit.Held() {
		select {
		case <-end:
			return
		case <-poll.C:
		}
	}
}

// todoCursorPath is <state home>/hep/todo/brief-<environment>-<hash>.json. The
// hash stands for the workspace and who asks, whose news the cursor follows.
func todoCursorPath(env *Env, auth todoAuth) (string, error) {
	dir, err := env.Source.StateHome()
	if err != nil {
		return "", err
	}

	holder := sha256.Sum256([]byte(auth.holder))

	return filepath.Join(dir, "hep", "todo",
		"brief-"+auth.profile.StoreName()+"-"+hex.EncodeToString(holder[:8])+".json"), nil
}

// readTodoCursor is the cursor stored at path; nil when there is none.
func readTodoCursor(path string) (*int64, error) {
	body, err := credentials.ReadPrivateFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}

	if err != nil {
		return nil, err
	}

	var stored todoCursor
	if sonic.Unmarshal(body, &stored) != nil || stored.Cursor == nil || *stored.Cursor < 0 {
		return nil, errors.New(path + " is not a brief cursor")
	}

	return stored.Cursor, nil
}

// keepCursor stores the brief's cursor, never one before the stored one.
func (b *todoBrief) keepCursor() error {
	if b.path == "" || b.since != nil && b.Cursor <= *b.since {
		return nil
	}

	body, err := sonic.Marshal(todoCursor{Cursor: &b.Cursor})
	if err != nil {
		return err
	}

	return credentials.WritePrivateFile(b.path, body)
}
