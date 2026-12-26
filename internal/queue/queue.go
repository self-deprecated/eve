// Package queue runs eve's jobs: a few at a time in slots, under a host-wide lock while any runs,
// with the paired iPhone used by one job at a time; parked jobs (processing, distributing) on
// watchers off the slots, cancellation, size-guard confirmation, and restart recovery that kills
// orphaned process groups before anything resumes (docs/design.md §4.1, §5.4–§5.6).
package queue

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/self-deprecated/eve/internal/api"
	"github.com/self-deprecated/eve/internal/flock"
	"github.com/self-deprecated/eve/internal/run"
	"github.com/self-deprecated/eve/internal/store"
)

// Pipeline executes one verb.
type Pipeline interface {
	// Run does the job's work on the worker. It must end the job (Finish or Park); returning an
	// error instead fails the job with class eve.internal.
	Run(jc *JobCtx) error
	// Watch continues a parked job (processing/distributing) off the worker. It must end the job
	// or return to let a later watcher retry.
	Watch(jc *JobCtx) error
}

// Router decides who is notified when a job enters a state (docs/design.md §8).
type Router func(j store.Job, s api.State) []store.NewDelivery

// Queue owns job execution.
type Queue struct {
	Store     *store.Store
	Hub       *Hub
	Pipelines map[api.Verb]Pipeline
	Route     Router
	DataDir   string
	Log       *slog.Logger
	// AfterCommit runs after every committed transition (e.g. kick the notification deliverer).
	AfterCommit func()
	// OrphanGrace is how long orphaned process groups get after SIGINT on recovery.
	OrphanGrace time.Duration
	// Maintain runs under the host lock, after recovery and then at most once a minute while a
	// slot is free. It runs beside the worker, never beside itself; jobs may start and run
	// meanwhile, so it must leave their Simulators alone, and return when ctx ends.
	Maintain func(context.Context)
	// Prepare readies what the next job will need while the server is idle: after a start, once the
	// jobs that ran have ended, and hourly. It runs beside the worker without the host lock, so jobs and
	// `eve run` start meanwhile, and it must stay out of their way itself. It reports whether it is
	// done; if not, it is called again a minute later.
	Prepare func(context.Context) bool
	// Slots is how many jobs run at once (at least one).
	Slots int
	// DerivedDirs is how many derived data directories an app and verb may have; at least Slots.
	DerivedDirs int
	// FreeDisk returns the free bytes on dir's filesystem, if known; nil: never.
	FreeDisk func(dir string) (uint64, bool)
	// PhoneHold keeps the phone for the checkout whose phone job just ended, so its next phone job
	// goes before other checkouts' (docs/design.md §5.6). After a device job it is at most
	// installHold.
	PhoneHold time.Duration

	kick     chan struct{}
	mu       sync.Mutex
	running  map[string]*running // job id → cancel
	watching map[string]bool
	slots    []string          // job id in each slot, "" when free
	derived  map[string]string // derived data directory a running job has → the job's checkout
	phone    phoneUse
	// sweeping is Maintain, pruning the retention rules (prune.go).
	sweeping, pruning, preparing chore
	maintainEvery                time.Duration
	prepared                     bool        // Prepare ran, and no job has since; only Run's goroutine uses it
	again                        atomic.Bool // Prepare was not done
	// hostUnlock releases the host lock; only Run's goroutine touches it, and hostWaiting.
	hostUnlock  func()
	hostWaiting bool           // another process has the host lock, and that is logged
	jobs        sync.WaitGroup // running jobs and chores
}

const (
	// hostRetryEvery is how soon the worker tries again for a host lock that queued jobs wait for.
	hostRetryEvery = 200 * time.Millisecond
	// prepareAgain is how soon an idle server looks again whether everything is still ready.
	prepareAgain = time.Hour
)

// chore is housekeeping done off Run's goroutine, so that queued jobs start meanwhile.
type chore struct {
	running bool
	ended   time.Time
}

// background runs do on its own goroutine, unless c is still running or ended less than every
// ago, and reports whether it did. Only Run's goroutine calls it; Run waits for do before it
// returns.
func (q *Queue) background(c *chore, every time.Duration, do func()) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if c.running || time.Since(c.ended) < every {
		return false
	}
	c.running = true
	q.jobs.Go(func() {
		do()
		q.mu.Lock()
		c.running, c.ended = false, time.Now()
		q.mu.Unlock()
		q.Kick() // an idle worker gives up the host lock
	})
	return true
}

// prepare starts Prepare if the server is idle and something may have changed since it was done.
func (q *Queue) prepare(ctx context.Context) {
	if q.Prepare == nil || q.busy() > 0 || q.maintaining() {
		return
	}
	if q.prepared {
		q.mu.Lock()
		due := !q.preparing.running && time.Since(q.preparing.ended) >= prepareAgain
		q.mu.Unlock()
		if !due {
			return
		}
	}
	q.prepared = q.background(&q.preparing, q.maintainEvery, func() {
		if !q.Prepare(ctx) {
			q.again.Store(true)
		}
	})
}

// installHold is how long the phone stays with a checkout after a device job: time to see the
// result and submit an exec for the app just installed. An install by itself starts no session.
const installHold = time.Minute

// phoneUse is who has the paired iPhone: a running job, or the checkout whose phone job just
// ended, until a moment after.
type phoneUse struct {
	busy      bool
	workspace string
	until     time.Time
}

// UsesPhone reports whether j runs on the paired iPhone, which only one job at a time may do.
func UsesPhone(j store.Job) bool {
	return j.Verb == api.VerbDevice || j.Request.Options.Phone
}

type running struct {
	cancel context.CancelFunc

	// mu orders Cancel against the end of a run: once settled, Cancel no longer relies on the
	// runner and records the cancellation itself.
	mu      sync.Mutex
	settled bool
	// byUser is set by Cancel. A context cancelled without it means the server is shutting
	// down: the job is left as it is, for restart recovery to resume (docs/design.md §5.5).
	byUser bool
}

// settle marks r finished and reports whether a user cancelled it.
func (r *running) settle() (byUser bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.settled = true
	return r.byUser
}

// ErrNotCancellable is returned when cancelling would interrupt an upload in flight.
var ErrNotCancellable = errors.New("job is delivering to App Store Connect; cancel with force to interrupt it")

// New returns a queue; call Run to start it.
func New(st *store.Store, dataDir string, pipelines map[api.Verb]Pipeline, route Router, log *slog.Logger) *Queue {
	if log == nil {
		log = slog.Default()
	}
	return &Queue{
		Store: st, Hub: NewHub(), Pipelines: pipelines, Route: route, DataDir: dataDir, Log: log,
		OrphanGrace: 20 * time.Second, Slots: 1, maintainEvery: time.Minute,
		kick: make(chan struct{}, 1), running: map[string]*running{}, watching: map[string]bool{},
		derived: map[string]string{},
	}
}

// Kick wakes the worker (after a submit or confirm).
func (q *Queue) Kick() {
	select {
	case q.kick <- struct{}{}:
	default:
	}
}

// Run recovers unfinished jobs, then starts queued jobs in free slots until ctx ends, and waits
// for the running ones to return (a shutdown leaves them for restart recovery).
func (q *Queue) Run(ctx context.Context) error {
	if err := q.Recover(ctx); err != nil {
		if ctx.Err() != nil {
			return nil
		}
		return fmt.Errorf("recovery: %w", err)
	}
	defer func() {
		q.jobs.Wait()
		q.releaseHost()
	}()
	tick := time.NewTicker(5 * time.Second)
	defer tick.Stop()
	for {
		q.startWatchers(ctx)
		q.expireConfirmations(ctx)
		q.background(&q.pruning, pruneEvery, func() { q.pruneAndLog(ctx) })
		if err := q.fill(ctx); err != nil {
			q.Log.Error("worker", "err", err)
		}
		for waiting := true; waiting; {
			select {
			case <-ctx.Done():
				return nil
			case <-q.kick:
				waiting = false
			case <-tick.C:
				waiting = false
			case <-q.hostRetry(ctx):
				if err := q.fill(ctx); err != nil {
					q.Log.Error("worker", "err", err)
				}
			}
		}
	}
}

// hostRetry fires when it is time to try again for a host lock another process has: soon while
// jobs are queued, never (nil) otherwise, when the tick is enough.
func (q *Queue) hostRetry(ctx context.Context) <-chan time.Time {
	if !q.hostWaiting {
		return nil
	}
	if queued, err := q.Store.HasQueued(ctx); err != nil || !queued {
		return nil
	}
	return time.After(hostRetryEvery)
}

// fill starts queued jobs in free slots, in queue order, skipping a phone job while the phone is
// someone else's. It holds the host lock while any job or Maintain runs, so `eve run` and the
// server never build at once, nor does `eve run` start during a Simulator sweep, and gives it up
// when the server is idle.
func (q *Queue) fill(ctx context.Context) error {
	defer func() {
		if q.busy() == 0 && !q.maintaining() {
			q.releaseHost()
		}
	}()
	if q.free() == 0 {
		return nil
	}
	if q.hostUnlock == nil {
		unlock, err := Lock(q.DataDir, false)
		if err != nil {
			if !q.hostWaiting {
				q.Log.Info("worker waiting for host lock", "err", err)
			}
			q.hostWaiting = errors.Is(err, flock.ErrLocked)
			return nil
		}
		if q.hostWaiting {
			q.prepared = false // `eve run` ran a job
		}
		q.hostUnlock, q.hostWaiting = unlock, false
	}
	if q.Maintain != nil {
		q.background(&q.sweeping, q.maintainEvery, func() { q.Maintain(ctx) })
	}
	queued, err := q.Store.Queued(ctx)
	if err != nil {
		return err
	}
	for _, j := range queued {
		if q.free() == 0 {
			break
		}
		if q.start(ctx, j) {
			q.prepared = false
		}
	}
	if q.again.Swap(false) {
		q.prepared = false
	}
	if len(queued) == 0 {
		q.prepare(ctx)
	}
	return nil
}

func (q *Queue) maintaining() bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.sweeping.running
}

func (q *Queue) releaseHost() {
	if q.hostUnlock != nil {
		q.hostUnlock()
		q.hostUnlock = nil
	}
}

// slotsLocked sizes the slots on first use; the caller holds q.mu.
func (q *Queue) slotsLocked() []string {
	if q.slots == nil {
		q.slots = make([]string, max(q.Slots, 1))
	}
	return q.slots
}

// free is the number of free slots.
func (q *Queue) free() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	n := 0
	for _, id := range q.slotsLocked() {
		if id == "" {
			n++
		}
	}
	return n
}

// busy is the number of running jobs.
func (q *Queue) busy() int {
	q.mu.Lock()
	n := len(q.slotsLocked())
	q.mu.Unlock()
	return n - q.free()
}

// phoneFreeLocked reports whether a phone job from workspace may start; the caller holds q.mu.
func (q *Queue) phoneFreeLocked(workspace string) bool {
	p := q.phone
	return !p.busy && (p.workspace == "" || p.workspace == workspace || !time.Now().Before(p.until))
}

// start runs j in a free slot on its own goroutine, unless it is already running, no slot is
// free, or it needs the phone and the phone is someone else's. It reports whether j started.
func (q *Queue) start(ctx context.Context, j store.Job) bool {
	phone := UsesPhone(j)
	q.mu.Lock()
	slots := q.slotsLocked()
	slot := slices.Index(slots, "")
	if slot < 0 || slices.Contains(slots, j.ID) || (phone && !q.phoneFreeLocked(j.Workspace)) {
		q.mu.Unlock()
		return false
	}
	slots[slot] = j.ID
	q.mu.Unlock()
	// The list may be stale: the job may have run and ended since (only this goroutine starts
	// jobs, so with its slot reserved it can't start meanwhile), or been cancelled.
	cur, err := q.Store.Get(ctx, j.ID)
	builtLately := err == nil && q.builtLately(ctx, cur)
	q.mu.Lock()
	if err != nil || cur.State != api.StateQueued {
		slots[slot] = ""
		q.mu.Unlock()
		return false
	}
	if phone {
		if q.phone.workspace != j.Workspace {
			q.phone = phoneUse{}
		}
		q.phone.busy = true // what is left of its own checkout's hold still counts afterwards
	}
	derived := q.takeDerivedLocked(cur, builtLately)
	q.mu.Unlock()
	j = cur
	q.jobs.Add(1)
	go func() {
		defer q.jobs.Done()
		q.exec(ctx, j, derived)
		q.mu.Lock()
		q.slots[slot] = ""
		if phone {
			held := q.phone.until
			q.phone = phoneUse{}
			if j.Workspace != "" && q.PhoneHold > 0 && ctx.Err() == nil {
				hold := q.PhoneHold
				if !j.Request.Options.Phone {
					hold = max(min(hold, installHold), time.Until(held))
				}
				q.phone = phoneUse{workspace: j.Workspace, until: time.Now().Add(hold)}
				time.AfterFunc(hold, q.Kick) // another checkout's phone job may start then
			}
		}
		q.mu.Unlock()
		q.Kick() // fill the slot straight away
		q.trimDerived(ctx)
	}()
	return true
}

// Exec runs one job synchronously on the calling goroutine (`eve run`).
func (q *Queue) Exec(ctx context.Context, j store.Job) {
	builtLately := q.builtLately(ctx, j)
	q.mu.Lock()
	derived := q.takeDerivedLocked(j, builtLately)
	q.mu.Unlock()
	q.exec(ctx, j, derived)
}

func (q *Queue) exec(ctx context.Context, j store.Job, derived int) {
	p := q.Pipelines[j.Verb]
	jctx, cancel := context.WithCancel(ctx)
	jc := q.newJobCtx(jctx, j)
	jc.stop, jc.derived = ctx, derived
	q.mu.Lock()
	r := &running{cancel: cancel}
	q.running[j.ID] = r
	q.mu.Unlock()
	defer func() {
		cancel()
		q.mu.Lock()
		q.forgetLocked(j.ID, r)
		delete(q.derived, q.derivedData(j.App, j.Verb, derived))
		q.mu.Unlock()
	}()
	if p == nil {
		_ = jc.Fail("eve.unsupported", fmt.Sprintf("verb %s is not implemented yet", j.Verb), "", nil)
		return
	}
	err := p.Run(jc)
	q.settle(jc, r, err)
}

func (q *Queue) cancelledByUser(id string) bool {
	q.mu.Lock()
	r := q.running[id]
	q.mu.Unlock()
	if r == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.byUser
}

// forgetLocked drops job id's runner r; q.mu is held. A parked job's watcher may have taken its
// place while the worker was still finishing, and must stay for Cancel to find.
func (q *Queue) forgetLocked(id string, r *running) {
	if q.running[id] == r {
		delete(q.running, id)
	}
}

func (q *Queue) runner(id string) *running {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.running[id]
}

// settle makes sure a job that returned from its pipeline is terminal or parked.
func (q *Queue) settle(jc *JobCtx, r *running, err error) {
	byUser := r.settle()
	cur, gerr := jc.stored()
	if gerr != nil {
		q.Log.Error("settle", "job", jc.Job.ID, "err", gerr)
		return
	}
	if cur.State.Terminal() || cur.State.Parked() {
		return
	}
	switch {
	case errors.Is(jc.Ctx.Err(), context.Canceled) && !byUser:
		// Shutdown, not a cancel: leave the job for Recover on the next start.
		q.Log.Info("leaving job for restart recovery", "job", jc.Job.ID, "state", cur.State)
	case errors.Is(jc.Ctx.Err(), context.Canceled):
		_ = jc.finishDetached(api.StateCancelled, "cancelled", nil)
	case err != nil:
		_ = jc.failDetached("eve.internal", err.Error())
	default:
		_ = jc.failDetached("eve.internal", "pipeline returned without finishing the job")
	}
}

// startWatchers starts a watcher for every parked processing/distributing job not yet watched.
func (q *Queue) startWatchers(ctx context.Context) {
	for _, s := range []api.State{api.StateProcessing, api.StateDistributing} {
		jobs, err := q.Store.List(ctx, store.Filter{State: s, Limit: 100})
		if err != nil {
			q.Log.Error("list parked", "err", err)
			continue
		}
		for _, j := range jobs {
			q.mu.Lock()
			if q.watching[j.ID] {
				q.mu.Unlock()
				continue
			}
			q.watching[j.ID] = true
			q.mu.Unlock()
			go q.watch(ctx, j)
		}
	}
}

func (q *Queue) watch(ctx context.Context, j store.Job) {
	defer func() {
		q.mu.Lock()
		delete(q.watching, j.ID)
		q.mu.Unlock()
	}()
	p := q.Pipelines[j.Verb]
	if p == nil {
		return
	}
	jctx, cancel := context.WithCancel(ctx)
	defer cancel()
	jc := q.newJobCtx(jctx, j)
	jc.stop = ctx
	q.mu.Lock()
	r := &running{cancel: cancel}
	q.running[j.ID] = r
	q.mu.Unlock()
	defer func() {
		q.mu.Lock()
		q.forgetLocked(j.ID, r)
		q.mu.Unlock()
	}()
	if err := p.Watch(jc); err != nil {
		q.Log.Warn("watcher", "job", j.ID, "err", err)
	}
	if r.settle() {
		if cur, err := jc.stored(); err == nil && !cur.State.Terminal() {
			_ = jc.finishDetached(api.StateCancelled, "cancelled", nil)
		}
	}
}

// expireConfirmations cancels size-guard pauses nobody answered (docs/design.md §6.7.3).
func (q *Queue) expireConfirmations(ctx context.Context) {
	jobs, err := q.Store.List(ctx, store.Filter{State: api.StateAwaitingConfirmation, Limit: 100})
	if err != nil {
		return
	}
	for _, j := range jobs {
		if !j.DeadlineAt.IsZero() && time.Now().After(j.DeadlineAt) {
			jc := q.newJobCtx(ctx, j)
			jc.stop = nil // the next tick tries again; the worker must not wait here
			_ = jc.Fail("size.confirmation_timeout", "Nobody confirmed or rejected the size increase in time.",
				"Resubmit, then `eve confirm` or fix the project.", func(j *store.Job) {
					if j.Result.Size != nil {
						j.Result.Size.Gate = api.GateFailed
					}
				}, api.StateCancelled)
		}
	}
}

// Confirm accepts a size-guard pause; the job is requeued at the front to continue delivery.
func (q *Queue) Confirm(ctx context.Context, id, reason string) (store.Job, error) {
	if reason == "" {
		return store.Job{}, errors.New("a reason is required: say what the growth is")
	}
	j, err := q.Store.Get(ctx, id)
	if err != nil {
		return store.Job{}, err
	}
	if j.State != api.StateAwaitingConfirmation {
		return j, fmt.Errorf("job %s is %s, not awaiting confirmation", id, j.State)
	}
	j, err = q.transition(ctx, id, store.Transition{
		To: api.StateQueued, Message: "size increase confirmed: " + reason,
		Mutate: func(j *store.Job) {
			j.ResumeFrom, j.Confirmation, j.Priority, j.DeadlineAt = api.StateDelivering, reason, 10, time.Time{}
			if j.Result.Size != nil {
				j.Result.Size.Gate, j.Result.Size.Confirmation = api.GateConfirmed, reason
			}
		},
	})
	q.Kick()
	return j, err
}

// Reject refuses a size-guard pause; the job ends cancelled.
func (q *Queue) Reject(ctx context.Context, id string) (store.Job, error) {
	j, err := q.Store.Get(ctx, id)
	if err != nil {
		return store.Job{}, err
	}
	if j.State != api.StateAwaitingConfirmation {
		return j, fmt.Errorf("job %s is %s, not awaiting confirmation", id, j.State)
	}
	return q.finish(ctx, id, api.StateCancelled, "size increase rejected", func(j *store.Job) {
		j.Result.Failure = &api.Failure{Class: "size.rejected", Summary: "The size increase was rejected; nothing was uploaded.", By: "rules"}
		if j.Result.Size != nil {
			j.Result.Size.Gate = api.GateFailed
		}
	})
}

// Cancel stops a job. A job in delivering is refused unless force is set (docs/design.md §11).
func (q *Queue) Cancel(ctx context.Context, id string, force bool) (store.Job, error) {
	j, err := q.Store.Get(ctx, id)
	if err != nil {
		return store.Job{}, err
	}
	if j.State == api.StateWaitingForDevice {
		// Nothing has to stop before the job can end, so record it now: a server that dies before
		// its worker returns must not install the app after all.
		done, err := q.transition(ctx, id, store.Transition{From: j.State, To: api.StateCancelled, Message: "cancelled"})
		if err == nil {
			if r := q.runner(id); r != nil {
				r.mu.Lock()
				r.byUser = true
				r.mu.Unlock()
				r.cancel()
			}
			return done, nil
		}
		if j, err = q.Store.Get(ctx, id); err != nil { // it has moved on
			return store.Job{}, err
		}
	}
	if j.State.Terminal() {
		return j, nil
	}
	if r := q.runner(id); r != nil {
		r.mu.Lock()
		if !r.settled {
			// It may have moved on since; jc.Job is its goroutine's own, so ask the store.
			if j, err = q.Store.Get(ctx, id); err != nil {
				r.mu.Unlock()
				return j, err
			}
			if j.State == api.StateDelivering && !force {
				r.mu.Unlock()
				return j, ErrNotCancellable
			}
			r.byUser = true
			r.mu.Unlock()
			r.cancel()
			// The worker or watcher records the cancellation when it returns.
			return j, nil
		}
		r.mu.Unlock()
	}
	// Queued, parked without a watcher, or its run already ended: record it here.
	return q.finish(ctx, id, api.StateCancelled, "cancelled", nil)
}

// Supersede cancels job id, which must still be queued, because newer replaced it: a newer check
// from the same checkout. It returns store.ErrStateChanged if the job has started or ended.
func (q *Queue) Supersede(ctx context.Context, id, newer string) error {
	_, err := q.transition(ctx, id, store.Transition{
		From: api.StateQueued, To: api.StateCancelled,
		Message: "superseded by " + newer + ", a newer check from the same checkout",
		Mutate:  func(j *store.Job) { j.Result.SupersededBy = newer },
	})
	return err
}

// Reuse ends job id, which must still be queued, on the strength of passed: a finished check of
// the same tree with the same inputs. The result says that its own tests did not run. It returns
// store.ErrStateChanged if the job has started or ended.
func (q *Queue) Reuse(ctx context.Context, id string, passed store.Job) (store.Job, error) {
	t := passed.Result.Tests
	what := fmt.Sprintf("%d tests", t.Passed)
	if len(t.Groups) > 0 {
		what += " (" + strings.Join(t.Groups, ", ") + ")"
	}
	return q.transition(ctx, id, store.Transition{
		From: api.StateQueued, To: api.StateSucceeded,
		Message: "tests not rerun: reused " + passed.ID + ", which passed on the same tree",
		Mutate: func(j *store.Job) {
			j.RecordSource()
			j.Result.Reused = passed.ID
			// No test counts of its own: older clients would show them as this job's.
			j.Result.Notes = append(j.Result.Notes, api.Note{Kind: "reused", Detail: fmt.Sprintf(
				"Tests were not rerun. %s passed %s on %s at %s, on this exact tree with the same Xcode, Simulator and server settings. --no-reuse runs them.",
				passed.ID, what, t.Simulator, passed.FinishedAt.UTC().Format("2006-01-02 15:04 UTC"))})
		},
	})
}

// Recover resolves jobs left unfinished by a previous run: kill orphaned process groups first,
// then requeue or resume each job by phase (docs/design.md §5.5).
func (q *Queue) Recover(ctx context.Context) error {
	// Wait for a live `eve run` without killing it or making the server restart repeatedly.
	unlock, err := LockContext(ctx, q.DataDir)
	if err != nil {
		return err
	}
	defer unlock()
	jobs, err := q.Store.Unfinished(ctx)
	if err != nil {
		return err
	}
	// Side by side, as each may take all of its grace; nothing is resumed before all are gone.
	var orphans sync.WaitGroup
	for _, j := range jobs {
		if j.Pgid > 1 && run.GroupAlive(j.Pgid) && run.OwnedByUs(j.Pgid) {
			q.Log.Warn("killing orphaned process group", "job", j.ID, "pgid", j.Pgid)
			orphans.Go(func() { run.KillGroup(j.Pgid, q.OrphanGrace) })
		}
	}
	orphans.Wait()
	for _, j := range jobs {
		switch j.State {
		case api.StateQueued, api.StateAwaitingConfirmation, api.StateProcessing, api.StateDistributing:
			// Queued jobs wait for the worker, pauses keep their deadline, watchers resume parked jobs.
			continue
		}
		resume := j.State
		if j.ResumeFrom == resume && j.PhaseAttempts >= 1 {
			if _, err := q.finish(ctx, j.ID, api.StateInterrupted, fmt.Sprintf("interrupted twice in %s", resume), func(j *store.Job) {
				j.Result.Failure = &api.Failure{Class: "eve.interrupted", Summary: fmt.Sprintf("The server stopped twice while this job was %s.", resume), By: "rules"}
			}); err != nil {
				return err
			}
			continue
		}
		if _, err := q.transition(ctx, j.ID, store.Transition{
			To: api.StateQueued, Message: fmt.Sprintf("server restarted during %s; resuming", resume),
			Mutate: func(j *store.Job) {
				j.ResumeFrom, j.Priority, j.Pgid = resume, 10, 0
				j.PhaseAttempts++
			},
		}); err != nil {
			return err
		}
	}
	return nil
}

func (q *Queue) transition(ctx context.Context, id string, t store.Transition) (store.Job, error) {
	if t.Deliveries == nil && q.Route != nil && t.To != "" {
		to := t.To
		t.Deliveries = func(j store.Job) []store.NewDelivery { return q.Route(j, to) }
	}
	j, ev, err := q.Store.Transition(ctx, id, t)
	if err != nil {
		return j, err
	}
	q.Hub.Publish(ev)
	if q.AfterCommit != nil {
		q.AfterCommit()
	}
	return j, nil
}

func (q *Queue) finish(ctx context.Context, id string, to api.State, msg string, mutate func(*store.Job)) (store.Job, error) {
	return q.transition(ctx, id, store.Transition{To: to, Message: msg, Mutate: mutate})
}

// Lock takes the host-wide build lock shared by the server's worker and `eve run`. With wait
// false it fails immediately when the lock is held.
func Lock(dataDir string, wait bool) (func(), error) {
	return lock(dataDir, func(f *os.File) error { return flock.Lock(f, wait) })
}

// LockContext waits for the host lock until ctx ends.
func LockContext(ctx context.Context, dataDir string) (func(), error) {
	return lock(dataDir, func(f *os.File) error { return flock.LockContext(ctx, f) })
}

func lock(dataDir string, acquire func(*os.File) error) (func(), error) {
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(dataDir, "eve.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := acquire(f); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("another eve build holds %s: %w", f.Name(), err)
	}
	return func() {
		_ = flock.Unlock(f)
		_ = f.Close()
	}, nil
}
