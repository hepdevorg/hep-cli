package cli

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/hepdevorg/hep-cli/internal/exit"
	"github.com/hepdevorg/hep-cli/internal/gateway"
	"github.com/hepdevorg/hep-cli/internal/history"
)

// historyAsk is what search, show and quote want to know.
type historyAsk struct {
	Caller historyCaller `json:"caller"`
	// Question is a search's.
	Question string `json:"question,omitempty"`
	// Numbers and Full are a show's.
	Numbers []int64 `json:"numbers,omitempty"`
	Full    bool    `json:"full,omitempty"`
	// Number and Quote are a quote's.
	Number int64  `json:"number,omitempty"`
	Quote  string `json:"quote,omitempty"`
}

// historyAnswer has the part its question asked for.
type historyAnswer struct {
	Found    *historyFound    `json:"found,omitempty"`
	Passages []*history.Shown `json:"passages,omitempty"`
	Quoted   *history.Quoted  `json:"quoted,omitempty"`
	Match    history.Match    `json:"match,omitempty"`
}

// historyRun is one answer's open history.
type historyRun struct {
	*history.Store

	policy *historyPolicy
	model  *history.Model
	wait   time.Duration
	// prepared is HistoryHooks.Prepared.
	prepared func(done, all int)
	// busy is whether another hep would not let this one write.
	busy bool
}

// open opens the history as policy has it.
func (c historyCommands) open(
	ctx context.Context, policy *historyPolicy, patience time.Duration,
) (*historyRun, error) {
	run, err := c.openToRead(ctx, policy, patience)
	if err != nil {
		return nil, err
	}

	// Whatever command comes next ends a deletion another process held up.
	if err = run.Purge(); err != nil && !errors.Is(err, history.ErrDeletionPending) {
		return nil, errors.Join(err, run.Close())
	}

	return run, nil
}

// openToRead is open without a write.
func (c historyCommands) openToRead(
	ctx context.Context, policy *historyPolicy, patience time.Duration,
) (*historyRun, error) {
	dir, err := c.dir()
	if err != nil {
		return nil, err
	}

	if found, err := history.Exists(dir); err != nil || !found {
		return nil, errors.Join(err, history.ErrNone)
	}

	hooks := c.hooks()

	var key []byte
	if !hooks.Plain {
		if key, _, err = c.key(dir); err != nil {
			return nil, err
		}
	}

	store, err := history.Open(ctx, dir, key, patience)
	if err != nil {
		return nil, err
	}

	store.Disk = c.disk()
	if policy != nil {
		store.Left = policy.left
	}

	return &historyRun{
		Store:    store,
		policy:   policy,
		model:    hooks.Model,
		wait:     hooks.Wait,
		prepared: hooks.Prepared,
	}, nil
}

// begin makes the empty history on the first use, with a key of its own and
// what was left out before.
func (c historyCommands) begin(ctx context.Context) error {
	dir, err := c.dir()
	if err != nil {
		return err
	}

	if found, err := history.Exists(dir); err != nil || found {
		return err
	}

	path, err := c.configPath()
	if err != nil {
		return err
	}

	unlock, err := gateway.LockFile(dir+historyLockFile, "starting hep history", history.Patience)
	if err != nil {
		return err
	}
	defer unlock()

	// Under the lock: another command's key must never be replaced, and a
	// person can have turned it off meanwhile.
	bound, err := c.bound(path)
	if err != nil {
		return err
	}

	if found, err := history.Exists(dir); err != nil || found {
		return err
	}

	kept, err := c.kept()
	if err != nil {
		return err
	}

	// From the first moment there is a file of what is left out, and the history
	// goes by this command's history.yaml.
	kept.Begun = true
	if err = c.keep(kept); err != nil {
		return err
	}

	if bound.Config == "" {
		before := &history.Before{}
		if bound.Unknown {
			before = nil
		}

		if err = c.bind(dir, path, before, bound); err != nil {
			return err
		}
	}

	var key []byte

	if !c.hooks().Plain {
		store, name, err := c.keys(dir)
		if err != nil {
			return err
		}

		key = make([]byte, history.KeySize)
		if _, err = rand.Read(key); err != nil {
			return err
		}

		if _, err = store.Save(name, []byte(hex.EncodeToString(key))); err != nil {
			return fmt.Errorf("keep the key of hep history: %w", err)
		}
	}

	store, err := history.Create(ctx, dir, key, &history.Excluded{Projects: kept.Projects, Sessions: kept.Sessions})
	if err != nil {
		return err
	}

	if err = errors.Join(c.noteChoice(store, bound), store.Close()); err != nil {
		return err
	}

	_, err = c.policy(ctx) // It notes the projects of history.yaml.

	return err
}

// answer answers ask here, in this process. In the background process, resident
// does the reading and has the model, and it alone writes: an answer that did would
// wait for the worker's lock. It is nil in a command.
func (c historyCommands) answer(
	ctx context.Context, ask *historyAsk, resident *historyResident,
) (answer *historyAnswer, err error) {
	defer func() {
		if err = heldHistory(err); err != nil {
			answer = nil
		}
	}()

	policy, err := c.policy(ctx)
	if err != nil {
		return nil, err
	}

	// Who may see nothing still has what is left out now deleted below.
	visible, refused := policy.visible(ask.Caller)

	open := c.open

	if resident != nil {
		open = c.openToRead

		if err = resident.obey(ctx, policy); err != nil {
			return nil, err
		}
	}

	run, err := open(ctx, policy, history.AnswerPatience)
	if errors.Is(err, history.ErrNone) && refused != nil {
		return nil, refused
	}

	if errors.Is(err, history.ErrNone) && ask.Question != "" && resident == nil {
		if !policy.some() {
			return nil, errHistoryEmpty
		}

		if err = c.begin(ctx); err == nil {
			run, err = c.open(ctx, policy, history.AnswerPatience)
		}
	}

	if err != nil {
		return nil, err
	}

	defer func() { err = errors.Join(err, run.Close()) }()

	run.Visible = visible

	// What the configuration leaves out since the last answer goes first.
	if resident != nil {
		err = resident.enforce(ctx, run)
	} else {
		err = run.enforce()
	}

	if err != nil {
		return nil, err
	}

	if refused != nil {
		return nil, refused
	}

	switch {
	case ask.Question != "":
		if answer, err = run.search(ctx, ask.Question, resident); err == nil && resident == nil {
			err = c.mirror(run)
		}

		return answer, err
	case ask.Quote != "":
		quoted, err := run.Quote(ask.Number, ask.Quote)
		if err != nil {
			return nil, err
		}

		return &historyAnswer{Quoted: quoted, Match: quoted.Match}, nil
	default:
		answer = &historyAnswer{}

		for _, n := range ask.Numbers {
			shown, err := run.Show(n, ask.Full)
			if err != nil {
				return nil, err
			}

			answer.Passages = append(answer.Passages, shown)
		}

		return answer, nil
	}
}

// errHistoryBusy is another process that lets nobody read, as one does that was
// suspended while it closed the database.
var errHistoryBusy = exit.New(
	exit.Blocked,
	"another hep holds the history and does not go on, so nothing can be read; try "+
		"again, or end the background process with `hep history shutdown`",
)

// heldHistory says that instead of what SQLite says.
func heldHistory(err error) error {
	if history.Busy(err) {
		return errHistoryBusy
	}

	return err
}

var errHistoryEmpty = exit.New(
	exit.NotFound,
	"hep history found no conversations to read; it reads omp's, below ~/.omp. "+
		"Nothing was written or downloaded",
)

// enforce deletes what is left out by now.
func (r *historyRun) enforce() error {
	forgotten, err := r.Enforce(r.policy.sources)
	if err != nil || forgotten == 0 {
		return err
	}

	if err = r.Purge(); errors.Is(err, history.ErrDeletionPending) {
		return nil
	}

	return err
}

// historyFound is a search's answer.
type historyFound struct {
	Hits    []history.Hit     `json:"hits"`
	Refresh *history.Progress `json:"refresh"`
	// Complete is whether every conversation there is was searched.
	Complete bool `json:"complete"`
	// Meaning is whether the search went by meaning too, and not only by words.
	Meaning bool `json:"by_meaning"`
	// Model says why it did not.
	Model string `json:"model,omitempty"`
	// Background is whether hep goes on reading after this answer.
	Background bool `json:"continues_in_background"`
	// Deleting is whether deleted text is still in the database's log.
	Deleting bool `json:"deletion_pending"`
}

func (r *historyRun) search(ctx context.Context, question string, resident *historyResident) (*historyAnswer, error) {
	found := &historyFound{}

	var (
		vector []float32
		err    error
	)

	if resident != nil {
		vector, err = resident.prepare(ctx, r, question, found)
	} else {
		vector, err = r.prepare(ctx, question, found)
	}

	if err != nil {
		return nil, err
	}

	if resident == nil {
		if err = r.Purge(); err != nil && !errors.Is(err, history.ErrDeletionPending) {
			return nil, err
		}
	}

	if found.Deleting, err = r.Purging(); err != nil {
		return nil, err
	}

	if found.Refresh.Pending, err = r.Pending(); err != nil {
		return nil, err
	}

	found.Complete = !found.Refresh.Missing && found.Refresh.Unread+found.Refresh.Unclear == 0
	found.Meaning = vector != nil

	if found.Hits, err = r.Search(question, vector); err != nil {
		return nil, err
	}

	return &historyAnswer{Found: found}, nil
}

// prepare takes in what is new, for as long as a command may take, and gives the
// question's vector, nil without the model.
func (r *historyRun) prepare(ctx context.Context, question string, found *historyFound) (vector []float32, err error) {
	until := time.Now().Add(r.wait)

	found.Refresh, err = r.Read(ctx, r.policy.sources, until, nil)

	if r.busy = history.Busy(err); r.busy {
		// Another hep holds it, perhaps for long: the answer is from what is in.
		found.Refresh, err = &history.Progress{Unread: 1}, nil
	}

	if err != nil {
		return nil, err
	}

	model, err := r.OpenModel(r.model)
	if errors.Is(err, history.ErrModelChanged) {
		found.Model = "the search model is not downloaded, and only hep's background process downloads it"

		return nil, nil
	}

	if err != nil {
		return nil, err
	}

	defer func() { err = errors.Join(err, model.Close()) }()

	if !r.busy {
		if err = r.Embed(ctx, model, until, r.prepared); err != nil && !history.Busy(err) {
			return nil, err
		}
	}

	return model.Vector(question)
}
