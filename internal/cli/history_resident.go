package cli

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hepdevorg/hep-cli/internal/history"
)

// historyResident is what the background process keeps between answers: a
// worker that alone reads conversations and prepares the search by meaning, and
// the model while it is of use. Nothing in it waits by asking again and again.
type historyResident struct {
	c historyCommands
	// ctx ends all work.
	ctx context.Context
	// asked counts the readings that were asked for; wake tells the worker.
	asked atomic.Int64
	wake  chan struct{}
	// work and download are what is going on, each written by one goroutine.
	work     atomic.Pointer[historyWork]
	download atomic.Pointer[historyDownload]
	// models gives and takes back the open model.
	models chan func(*historyModel)
	// fetching is the download.
	fetching sync.WaitGroup
	// client downloads the model; nil until a command said through which proxy.
	client atomic.Pointer[http.Client]
	// beat tells the main loop that something ended.
	beat chan struct{}
	// busy counts answers; dirty is whether text was deleted that
	// can still be in this process's memory.
	busy  atomic.Int64
	used  atomic.Bool
	dirty atomic.Bool
	// current is the reading that goes on; nil for none.
	current atomic.Pointer[historyCycle]
}

// historyCycle is one reading, with the configuration it goes by.
type historyCycle struct {
	stop context.CancelFunc
	// policy is set once begun is closed, and nil when nothing may be read.
	policy       *historyPolicy
	begun, ended chan struct{}
}

// historyWork is what the worker does. A new one replaces it at each step.
type historyWork struct {
	// Words and All are the readings (historyResident.asked) that are in: words
	// at first, then vectors.
	Words, All int64
	// Kept are the readings before which everything left out was deleted.
	Kept     int64
	Step     string
	Done, Of int
	Refresh  history.Progress
	Err      error

	// changed is closed once another one took its place.
	changed chan struct{}
}

type historyDownload struct {
	Running   bool
	Done, Of  int64
	Failed    string
	failedFor int64
}

// historyWatch is how often a reading looks at the configuration again.
const historyWatch = 200 * time.Millisecond

const (
	historyReading   = "reading the conversations"
	historyPreparing = "preparing the search by meaning"
	historyFetching  = "downloading the search model"
)

func newHistoryResident(ctx context.Context, c historyCommands) *historyResident {
	r := &historyResident{
		c:      c,
		ctx:    ctx,
		wake:   make(chan struct{}, 1),
		models: make(chan func(*historyModel)),
		beat:   make(chan struct{}, 1),
	}
	r.work.Store(&historyWork{changed: make(chan struct{})})
	r.download.Store(&historyDownload{})

	return r
}

// say replaces what the worker says it does. Only the worker calls it.
func (r *historyResident) say(change func(*historyWork)) {
	before := r.work.Load()
	now := *before
	now.changed = make(chan struct{})
	change(&now)
	r.work.Store(&now)
	close(before.changed)
}

func (r *historyResident) beats() {
	select {
	case r.beat <- struct{}{}:
	default:
	}
}

// request asks for a reading that begins from now on, and returns its number.
func (r *historyResident) request() int64 {
	n := r.asked.Add(1)
	r.wakes()

	return n
}

func (r *historyResident) wakes() {
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

// obey ends a reading that goes by another configuration than policy, and
// returns once it adds nothing more.
func (r *historyResident) obey(ctx context.Context, policy *historyPolicy) error {
	now := r.current.Load()
	if now == nil {
		return nil // the next one reads the configuration after this
	}

	select {
	case <-now.begun:
	case <-ctx.Done():
		return ctx.Err()
	}

	if now.policy != nil && reflect.DeepEqual(now.policy, policy) {
		return nil
	}

	now.stop()

	select {
	case <-now.ended:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// watch looks a few times a second whether the reading that goes on still goes by
// the configuration, and ends it when it doesn't: nobody may ask for long.
func (r *historyResident) watch(ctx context.Context, policy *historyPolicy) func() {
	last := time.Now()

	return func() {
		if time.Since(last) < historyWatch {
			return
		}

		last = time.Now()

		if now, err := r.c.policy(ctx); err != nil || !reflect.DeepEqual(now, policy) {
			r.current.Load().stop()
		}
	}
}

// enforce has the worker delete what is left out by now, and returns once that is
// done.
func (r *historyResident) enforce(ctx context.Context, run *historyRun) error {
	due, err := run.Due(run.policy.sources)
	if err != nil {
		return err
	}

	if !due {
		// What another process held up is for the worker, too.
		if waiting, err := run.Purging(); err != nil || !waiting {
			return err
		}

		r.request()

		return nil
	}

	n := r.request()

	// Deleting comes first in a reading; one that goes on can take minutes.
	if now := r.current.Load(); now != nil {
		now.stop()
	}

	for {
		work := r.work.Load()

		switch {
		case work.Err != nil && work.Words >= n:
			return work.Err
		case work.Kept >= n:
			return nil
		}

		select {
		case <-work.changed:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// deleted notes that text was deleted.
func (r *historyResident) deleted() { r.dirty.Store(true) }

// idle reports whether nothing is going on.
func (r *historyResident) idle() bool {
	work := r.work.Load()

	return r.busy.Load() == 0 && !r.download.Load().Running && work.Step == "" && work.All >= r.asked.Load()
}

// run is the worker.
func (r *historyResident) run() {
	for {
		select {
		case <-r.ctx.Done():
			return
		case <-r.wake:
		}

		n := r.asked.Load()
		if n > r.work.Load().All {
			r.read(n)
		}

		r.beats()
	}
}

// read is one reading, which obey can end.
func (r *historyResident) read(n int64) {
	ctx, stop := context.WithCancel(r.ctx)
	defer stop()

	now := &historyCycle{stop: stop, begun: make(chan struct{}), ended: make(chan struct{})}
	r.current.Store(now)

	policy, err := r.c.policy(ctx)
	if err == nil {
		now.policy = policy
	}

	close(now.begun)

	if err == nil {
		err = r.cycle(ctx, policy, n)
	}

	switch {
	case err != nil && ctx.Err() != nil && r.ctx.Err() == nil:
		// The configuration changed: once more, by the new one.
		r.say(func(w *historyWork) { w.Step = "" })
		r.wakes()
	case err != nil:
		r.say(func(w *historyWork) { w.Words, w.All, w.Step, w.Err = n, n, "", err })
	}

	r.current.Store(nil)
	close(now.ended)
}

// cycle takes in all there is: words first, then vectors, which stop when there
// is something new to read.
func (r *historyResident) cycle(ctx context.Context, policy *historyPolicy, n int64) (err error) {
	r.used.Store(true)

	run, err := r.c.open(ctx, policy, history.Patience)
	if err != nil {
		return err
	}

	defer func() { err = errors.Join(err, run.Close()) }()

	run.Check = r.watch(ctx, policy)

	r.say(func(w *historyWork) { w.Step, w.Done, w.Of, w.Err = historyReading, 0, 0, nil })

	forgotten, err := run.Enforce(policy.sources)
	if forgotten > 0 {
		r.deleted()
	}

	if err == nil {
		err = run.Purge()
	}

	if err != nil && !errors.Is(err, history.ErrDeletionPending) {
		return err
	}

	r.say(func(w *historyWork) { w.Kept = n })

	refresh, err := run.Read(ctx, policy.sources, time.Time{}, func(done, all int) {
		r.say(func(w *historyWork) { w.Done, w.Of = done, all })
	})
	if err != nil {
		return err
	}

	if refresh.Forgotten > 0 {
		r.deleted()
	}

	if err = r.c.mirror(run); err != nil {
		return err
	}

	if err = run.Purge(); err != nil && !errors.Is(err, history.ErrDeletionPending) {
		return err
	}

	r.say(func(w *historyWork) { w.Words, w.Step, w.Refresh = n, historyPreparing, *refresh })

	complete, err := r.embed(ctx, run, n)
	if err != nil {
		return err
	}

	if complete && !refresh.Missing && refresh.Unclear == 0 {
		if err = run.Finish(); err != nil {
			return err
		}
	}

	r.say(func(w *historyWork) { w.All, w.Step = n, "" })

	return nil
}

// embed gives the vectors that are missing, until another reading is asked for.
func (r *historyResident) embed(
	ctx context.Context, run *historyRun, n int64,
) (complete bool, err error) {
	model, back, err := r.model(run)
	if errors.Is(err, history.ErrModelChanged) {
		r.fetch(n)

		return false, nil
	}

	if err != nil {
		return false, err
	}

	defer back()

	whole := ctx

	ctx, stop := context.WithCancel(ctx)
	defer stop()

	go func() {
		select {
		case <-r.wake:
			// The worker reads next; the sign is put back for it.
			stop()
			r.wakes()
		case <-ctx.Done():
		}
	}()

	err = run.Embed(ctx, model, time.Time{}, func(done, all int) {
		r.say(func(w *historyWork) { w.Done, w.Of = done, all })
		run.Check()
	})

	if whole.Err() == nil && errors.Is(err, context.Canceled) {
		return false, nil
	}

	return err == nil, err
}

// fetch downloads the model beside everything else, unless that runs, or failed
// for the reading n already.
func (r *historyResident) fetch(n int64) {
	if now := r.download.Load(); now.Running || now.Failed != "" && now.failedFor == n || r.client.Load() == nil {
		return
	}

	r.download.Store(&historyDownload{Running: true})

	r.fetching.Go(func() {
		err := r.fetchNow()
		now := &historyDownload{failedFor: n}

		if err != nil {
			now.Failed = err.Error()
		}

		r.download.Store(now)
		r.beats()

		if err == nil {
			r.request()
		}
	})
}

func (r *historyResident) fetchNow() (err error) {
	policy, err := r.c.policy(r.ctx)
	if err != nil {
		return err
	}

	run, err := r.c.open(r.ctx, policy, history.Patience)
	if err != nil {
		return err
	}

	defer func() { err = errors.Join(err, run.Close()) }()

	return run.Download(r.ctx, r.client.Load(), run.model, func(done, all int64) {
		r.download.Store(&historyDownload{Running: true, Done: done, Of: all})
	})
}

// prepare is historyRun.prepare with the worker: it waits for a reading that
// begins now, and answers with what is in when the time is over.
func (r *historyResident) prepare(
	ctx context.Context, run *historyRun, question string, found *historyFound,
) ([]float32, error) {
	n := r.request()

	limit := time.NewTimer(run.wait)
	defer limit.Stop()

	work := r.work.Load()

	for late := false; work.All < n && !late; work = r.work.Load() {
		select {
		case <-work.changed:
		case <-limit.C:
			late = true
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}

	if work.Err != nil && work.Words >= n {
		return nil, work.Err
	}

	refresh := work.Refresh
	if work.Words < n {
		// It still reads: what it has not come to is missing.
		refresh = history.Progress{Unread: max(1, work.Of-work.Done)}
	}

	found.Refresh, found.Background = &refresh, work.All < n || r.download.Load().Running

	model, back, err := r.model(run)
	if errors.Is(err, history.ErrModelChanged) {
		found.Model = r.download.Load().why()

		return nil, nil
	}

	if err != nil {
		return nil, err
	}

	defer back()

	return model.Vector(question)
}

func (d *historyDownload) why() string {
	switch {
	case d.Failed != "":
		return "the search model could not be downloaded: " + d.Failed
	case d.Of > 0:
		return "the search model is being downloaded (" + percent(d.Done, d.Of) + ")"
	default:
		return "the search model is being downloaded"
	}
}

// historyModel is the open model and who uses it.
type historyModel struct {
	open  *history.Loaded
	users int
	// old is one that was replaced while it was in use.
	old map[*history.Loaded]int
}

// keepModel owns the model until the process ends or renews itself.
func (r *historyResident) keepModel(ended <-chan struct{}) error {
	held := &historyModel{old: map[*history.Loaded]int{}}

	for {
		select {
		case do := <-r.models:
			do(held)
		case <-ended:
			if held.open == nil {
				return nil
			}

			return held.open.Close()
		}
	}
}

// model is the open model, checked as at every opening. back gives it back.
func (r *historyResident) model(run *historyRun) (model *history.Loaded, back func(), err error) {
	done := make(chan struct{})

	r.models <- func(held *historyModel) {
		defer close(done)

		if held.open != nil && held.open.Unchanged() != nil {
			if held.users > 0 {
				held.old[held.open] = held.users
			} else {
				err = held.open.Close()
			}

			held.open, held.users = nil, 0
		}

		if held.open == nil && err == nil {
			held.open, err = run.OpenModel(run.model)
		}

		if err == nil {
			held.users++
			model = held.open
		}
	}

	<-done

	return model, func() {
		r.models <- func(held *historyModel) {
			if held.open == model {
				held.users--

				return
			}

			if held.old[model]--; held.old[model] == 0 {
				delete(held.old, model)
				model.Close() //nolint:errcheck,gosec // It was only read.
			}
		}
	}, err
}
