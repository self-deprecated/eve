package queue

import (
	"context"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/self-deprecated/eve/internal/api"
	"github.com/self-deprecated/eve/internal/store"
)

// sec is a second of these tests: short, so that the worker's 5 s tick can't hide a missed Kick.
const sec = 100 * time.Millisecond

// phoneWorld is eve's phone, builds and restarts on a virtual clock. Its pipelines behave like the
// real ones, and it checks the phone rules (docs/design.md §5.6) at every step.
type phoneWorld struct {
	t    *testing.T
	st   *store.Store
	dir  string
	hold time.Duration
	n    int // slots

	q    *Queue
	stop func()

	mu      sync.Mutex
	plan    map[string]phonePlan
	log     []string // "build a1", "phone a1", in order
	user    string   // the job on the phone
	last    string   // the checkout the phone is kept for
	until   time.Time
	newest  map[string]time.Time
	kept    map[string]bool // jobs whose build is done
	today   bool            // never build early
	started time.Time
}

type phonePlan struct {
	name       string
	build, use time.Duration
}

func newPhoneWorld(t *testing.T, slots int, hold time.Duration, today ...bool) *phoneWorld {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "eve.db"))
	if err != nil {
		t.Fatal(err)
	}
	w := &phoneWorld{t: t, st: st, dir: dir, hold: hold, n: slots, plan: map[string]phonePlan{}, newest: map[string]time.Time{}, kept: map[string]bool{}, today: len(today) > 0 && today[0], started: time.Now()}
	w.start()
	t.Cleanup(func() { w.stop(); _ = st.Close() })
	return w
}

// start starts a server on the same database, as after a restart.
func (w *phoneWorld) start() {
	p := fakePipeline{run: w.run}
	q := New(w.st, w.dir, map[api.Verb]Pipeline{api.VerbDevice: p, api.VerbExec: p, api.VerbCheck: p}, nil, slog.New(slog.DiscardHandler))
	q.Slots, q.PhoneHold = w.n, w.hold
	if w.today {
		q.early = nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = q.Run(ctx); close(done) }()
	w.q, w.stop = q, func() { cancel(); <-done }
}

func (w *phoneWorld) restart() {
	w.stop()
	w.mu.Lock()
	w.last = "" // the hold lives in memory
	w.mu.Unlock()
	w.start()
}

func (w *phoneWorld) run(jc *JobCtx) error {
	w.mu.Lock()
	p := w.plan[jc.Job.ID]
	built := w.kept[jc.Job.ID] && jc.Job.ResumeFrom == api.StateInstalling
	w.mu.Unlock()
	sleep := func(d time.Duration) error {
		select {
		case <-time.After(d):
			return nil
		case <-jc.Ctx.Done():
			return jc.Ctx.Err()
		}
	}
	defer w.ended(jc.Job)
	switch jc.Job.Verb {
	case api.VerbDevice:
		if !built {
			w.note("build " + p.name)
			if err := jc.Enter(api.StateBuilding, "building"); err != nil {
				return err
			}
			if err := sleep(p.build); err != nil {
				return err
			}
			w.mu.Lock()
			w.kept[jc.Job.ID] = true
			w.mu.Unlock()
		}
		if err := jc.AwaitPhone(); err != nil {
			return err
		}
	case api.VerbCheck:
		if err := jc.Enter(api.StateTesting, "testing"); err != nil {
			return err
		}
		if err := sleep(p.build); err != nil {
			return err
		}
		return jc.Succeed("ok", nil)
	}
	w.take(jc.Job, p)
	if err := jc.Enter(api.StateInstalling, "on the phone"); err != nil {
		return err
	}
	if err := sleep(p.use); err != nil {
		return err
	}
	return jc.Succeed("ok", nil)
}

func (w *phoneWorld) note(what string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.log = append(w.log, what)
}

func (w *phoneWorld) take(j store.Job, p phonePlan) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.log = append(w.log, "phone "+p.name)
	if w.user != "" {
		w.t.Errorf("%s took the phone while %s used it", p.name, w.plan[w.user].name)
	}
	if w.last != "" && w.last != j.Workspace && time.Now().Before(w.until) {
		w.t.Errorf("%s took the phone while it was kept for %s", p.name, w.last)
	}
	if j.CreatedAt.Before(w.newest[j.Workspace]) {
		w.t.Errorf("%s used the phone after a newer job of its checkout", p.name)
	}
	w.newest[j.Workspace] = j.CreatedAt
	w.user, w.last = j.ID, ""
}

func (w *phoneWorld) ended(j store.Job) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.user == j.ID {
		w.user, w.last, w.until = "", j.Workspace, time.Now().Add(w.hold)
	}
}

// submit queues a job named <checkout><something>: its checkout is the name's first letter.
func (w *phoneWorld) submit(verb api.Verb, name string, build, use time.Duration) string {
	w.t.Helper()
	time.Sleep(2 * time.Millisecond) // distinct created_at, so queue order is submit order
	w.mu.Lock()
	j, _, err := w.st.CreateJob(context.Background(), store.Job{
		App: "driver", Verb: verb, Workspace: name[:1],
		Request: api.JobRequest{App: "driver", Options: api.JobOptions{Phone: verb == api.VerbExec}},
	})
	w.plan[j.ID] = phonePlan{name, build, use}
	w.mu.Unlock()
	if err != nil {
		w.t.Fatal(err)
	}
	w.q.Kick()
	return j.ID
}

func (w *phoneWorld) at(d time.Duration) { time.Sleep(time.Until(w.started.Add(d))) }

func (w *phoneWorld) wantLog(want ...string) {
	w.t.Helper()
	w.mu.Lock()
	defer w.mu.Unlock()
	if !slices.Equal(w.log, want) {
		w.t.Fatalf("got  %q\nwant %q", w.log, want)
	}
}

func (w *phoneWorld) wantEnd(id string, s api.State, at time.Duration) {
	w.t.Helper()
	j := get(w.t, w.st, id)
	if d := j.FinishedAt.Sub(w.started); j.State != s || d < at || d > at+sec {
		w.t.Fatalf("%s: %s after %v, want %s after %v", w.plan[id].name, j.State, d, s, at)
	}
}

// While the phone is a1's, or kept for a, b1 builds and then waits without a slot; it installs
// although both slots are busy.
func TestDeviceJobBuildsEarlyAndInstallsWithoutASlot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newPhoneWorld(t, 2, 100*sec)
		w.submit(api.VerbExec, "a1", 0, 10*sec)
		b := w.submit(api.VerbDevice, "b1", 30*sec, 5*sec)
		w.at(50 * sec)
		if j := get(t, w.st, b); j.State != api.StateInstalling {
			t.Fatalf("%s", j.State)
		}
		evs, _ := w.st.Events(context.Background(), b, 0)
		if e := evs[len(evs)-1]; e.Kind != api.EventTransition || !strings.Contains(e.Message, "waiting for the phone") {
			t.Fatalf("the job says %+v", e)
		}
		unlock, err := Lock(w.dir, false) // `eve run` may have the Mac meanwhile
		if err != nil {
			t.Fatal(err)
		}
		unlock()
		c := w.submit(api.VerbCheck, "c1", 400*sec, 0)
		d := w.submit(api.VerbCheck, "d1", 400*sec, 0)
		w.at(500 * sec)
		w.wantEnd(c, api.StateSucceeded, 450*sec)
		w.wantEnd(d, api.StateSucceeded, 450*sec)
		w.wantEnd(b, api.StateSucceeded, 115*sec)
		w.wantLog("phone a1", "build b1", "phone b1")
	})
}

func TestEarlyBuildYieldsItsSlot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newPhoneWorld(t, 2, 300*sec)
		w.submit(api.VerbExec, "a1", 0, 10*sec)
		b := w.submit(api.VerbDevice, "b1", 60*sec, 5*sec)
		w.at(20 * sec)
		c := w.submit(api.VerbCheck, "c1", 30*sec, 0)
		d := w.submit(api.VerbCheck, "d1", 30*sec, 0)
		w.at(400 * sec)
		w.wantEnd(c, api.StateSucceeded, 50*sec)
		w.wantEnd(d, api.StateSucceeded, 50*sec) // at once: b1 stopped, and builds again after
		w.wantEnd(b, api.StateSucceeded, 315*sec)
		w.wantLog("phone a1", "build b1", "build b1", "phone b1")
	})
}

// Recovery puts interrupted jobs first, but an early one had no turn yet: b1 was before b2.
func TestRestartKeepsAnEarlyJobInItsPlace(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newPhoneWorld(t, 2, 300*sec)
		w.submit(api.VerbExec, "a1", 0, 10*sec)
		w.submit(api.VerbExec, "b1", 0, 10*sec)
		w.submit(api.VerbDevice, "b2", 20*sec, 5*sec)
		w.at(50 * sec)
		w.restart()
		w.at(200 * sec)
		w.wantLog("phone a1", "build b2", "phone b1", "phone b2")
	})
}

// A stopped early build is queued again although it has started: nothing may take it for new.
func TestStoppedEarlyBuildIsStillTheSameJob(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newPhoneWorld(t, 2, 300*sec)
		var notified []api.State
		w.q.Route = func(_ store.Job, s api.State) []store.NewDelivery {
			if api.NotifyEventFor(s) != "" {
				notified = append(notified, s)
			}
			return nil
		}
		w.submit(api.VerbExec, "a1", 0, 10*sec)
		b := w.submit(api.VerbDevice, "b1", 60*sec, 5*sec)
		w.at(20 * sec)
		started := get(t, w.st, b).StartedAt
		w.submit(api.VerbCheck, "b2", 200*sec, 0)
		w.submit(api.VerbCheck, "d1", 200*sec, 0)
		w.at(30 * sec)
		ctx := context.Background()
		if j := get(t, w.st, b); j.State != api.StateQueued || !j.StartedAt.Equal(started) || j.Pgid != 0 {
			t.Fatalf("%s, started %v, pgid %d", j.State, j.StartedAt, j.Pgid)
		}
		if older, err := w.st.Supersedable(ctx, "driver", "b", "new"); err != nil || len(older) != 0 {
			t.Fatalf("a newer check would supersede %v (%v)", older, err)
		}
		if _, err := w.q.Prune(ctx, time.Now().Add(365*24*time.Hour)); err != nil || len(notified) > 1 {
			t.Fatalf("notified %v (%v)", notified, err)
		}
		w.restart()
		w.restart()
		w.at(1200 * sec)
		if j := get(t, w.st, b); j.State != api.StateSucceeded {
			t.Fatalf("%s", j.State)
		}
	})
}

func TestNoEarlyBuildWithOneSlotOrBesideAnotherJob(t *testing.T) {
	for slots := 1; slots <= 2; slots++ {
		synctest.Test(t, func(t *testing.T) {
			w := newPhoneWorld(t, slots, 100*sec)
			w.submit(api.VerbExec, "a1", 0, 10*sec)
			w.submit(api.VerbCheck, "c1", 200*sec, 0)
			w.submit(api.VerbDevice, "b1", 30*sec, 5*sec)
			w.at(100 * sec)
			w.wantLog("phone a1")
			w.at(400 * sec)
			w.wantLog("phone a1", "build b1", "phone b1")
		})
	}
}

func TestWaitingForThePhoneSurvivesRestartsAndCancels(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newPhoneWorld(t, 2, 300*sec)
		w.submit(api.VerbExec, "a1", 0, 5*sec)
		b := w.submit(api.VerbDevice, "b1", 10*sec, 50*sec)
		c := w.submit(api.VerbDevice, "c1", 10*sec, 5*sec)
		w.at(40 * sec) // both built, and wait
		w.restart()    // drops the hold: b1 installs, and c1 waits
		w.at(50 * sec)
		if _, err := w.q.Cancel(context.Background(), c, false); err != nil {
			t.Fatal(err)
		}
		w.at(51 * sec)
		w.wantEnd(c, api.StateCancelled, 50*sec)
		w.restart()
		w.at(200 * sec)
		w.wantEnd(b, api.StateSucceeded, 101*sec)
		w.wantLog("phone a1", "build b1", "build c1", "phone b1", "phone b1")
	})
}

// TestEarlyBuildsMakeNothingLater runs the same random jobs with and without early builds. Of jobs
// that are all queued, none may end later. When jobs keep arriving, one can: a checkout's hold is
// over sooner when its install was, so its next job may miss it. Together they must not end later.
func TestEarlyBuildsMakeNothingLater(t *testing.T) {
	const seeds = 12
	for seed := range uint64(seeds) {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			t.Parallel()
			arriving := seed%2 == 1
			var ends [2]map[string]time.Duration
			for i := range ends {
				synctest.Test(t, func(t *testing.T) { ends[i] = sameJobs(t, seed, arriving, i == 0) })
			}
			var change time.Duration
			for name, without := range ends[0] {
				change += ends[1][name] - without
				if !arriving && ends[1][name] > without+sec/10 {
					t.Errorf("%s ends after %v, and without early builds after %v", name, ends[1][name], without)
				}
			}
			if change > sec {
				t.Errorf("together the jobs end %v later", change)
			}
		})
	}
}

func sameJobs(t *testing.T, seed uint64, arriving, today bool) map[string]time.Duration {
	r := rand.New(rand.NewPCG(seed, 2))
	upTo := func(d time.Duration) time.Duration { return time.Duration(r.Int64N(int64(d))) }
	w := newPhoneWorld(t, 1+r.IntN(3), []time.Duration{20 * sec, 120 * sec, 300 * sec}[r.IntN(3)], today)
	ids := map[string]string{}
	for i := range 10 {
		verb := []api.Verb{api.VerbDevice, api.VerbDevice, api.VerbExec, api.VerbCheck}[r.IntN(4)]
		name := fmt.Sprintf("%c%d-%s", 'a'+rune(r.IntN(3)), i, verb)
		ids[name] = w.submit(verb, name, upTo(180*sec), upTo(20*sec))
		if arriving {
			time.Sleep(upTo(120 * sec))
		}
	}
	ends := map[string]time.Duration{}
	for name, id := range ids {
		for !get(t, w.st, id).State.Terminal() {
			time.Sleep(20 * sec)
		}
		ends[name] = get(t, w.st, id).FinishedAt.Sub(w.started)
	}
	return ends
}

// TestPhoneRulesHoldInAnyOrder runs random jobs with random cancels and restarts. phoneWorld checks
// who has the phone; here every job must end, and as soon as one job at a time would manage.
func TestPhoneRulesHoldInAnyOrder(t *testing.T) {
	const seeds = 16
	for seed := range uint64(seeds) {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) { randomPhoneJobs(t, seed) })
		})
	}
}

func randomPhoneJobs(t *testing.T, seed uint64) {
	r := rand.New(rand.NewPCG(seed, 1))
	upTo := func(d time.Duration) time.Duration { return time.Duration(r.Int64N(int64(d))) }
	w := newPhoneWorld(t, 1+r.IntN(3), []time.Duration{0, 20 * sec, 120 * sec}[r.IntN(3)])
	var ids []string
	cancelled := map[string]bool{}
	var budget time.Duration
	for i := range 14 {
		verb := []api.Verb{api.VerbDevice, api.VerbDevice, api.VerbExec, api.VerbCheck}[r.IntN(4)]
		build, use := upTo(90*sec), upTo(20*sec)
		ids = append(ids, w.submit(verb, fmt.Sprintf("%c%d", 'a'+rune(r.IntN(3)), i), build, use))
		budget += build + use + w.hold + sec
		switch r.IntN(6) {
		case 0:
			id := ids[r.IntN(len(ids))]
			if j, err := w.q.Cancel(context.Background(), id, false); err != nil {
				t.Fatal(err)
			} else if j.State != api.StateSucceeded {
				cancelled[id] = true
			}
		case 1:
			w.restart()
		}
		if r.IntN(3) > 0 {
			time.Sleep(upTo(60 * sec))
		}
	}
	unfinished := func(id string) bool { return !get(t, w.st, id).State.Terminal() }
	for end := time.Now().Add(budget); time.Now().Before(end) && slices.ContainsFunc(ids, unfinished); {
		time.Sleep(20 * sec)
	}
	for _, id := range ids {
		j := get(t, w.st, id)
		if ok := j.State == api.StateSucceeded || cancelled[id] && j.State == api.StateCancelled; !ok {
			t.Errorf("%s (%s) is %s after %v; cancelled: %v", w.plan[id].name, j.Verb, j.State, budget, cancelled[id])
		}
	}
	if t.Failed() {
		t.Logf("slots %d, hold %v: %q", w.n, w.hold, w.log)
	}
}
