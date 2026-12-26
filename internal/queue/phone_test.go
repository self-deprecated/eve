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
	next    string // a job of that checkout that began building during the hold
	session bool   // an exec used the phone, or a job did during the hold after one
	newest  map[string]time.Time
	started time.Time
}

type phonePlan struct {
	name       string
	build, use time.Duration
}

func newPhoneWorld(t *testing.T, slots int, hold time.Duration) *phoneWorld {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "eve.db"))
	if err != nil {
		t.Fatal(err)
	}
	w := &phoneWorld{t: t, st: st, dir: dir, hold: hold, n: slots, plan: map[string]phonePlan{}, newest: map[string]time.Time{}, started: time.Now()}
	w.start()
	t.Cleanup(func() { w.stop(); _ = st.Close() })
	return w
}

// start starts a server on the same database, as after a restart.
func (w *phoneWorld) start() {
	p := fakePipeline{run: w.run}
	q := New(w.st, w.dir, map[api.Verb]Pipeline{api.VerbDevice: p, api.VerbExec: p, api.VerbCheck: p}, nil, slog.New(slog.DiscardHandler))
	q.Slots, q.PhoneHold = w.n, w.hold
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = q.Run(ctx); close(done) }()
	w.q, w.stop = q, func() { cancel(); <-done }
}

func (w *phoneWorld) restart() {
	w.stop()
	w.mu.Lock()
	w.last, w.next = "", "" // the hold lives in memory
	w.mu.Unlock()
	w.start()
}

func (w *phoneWorld) run(jc *JobCtx) error {
	w.mu.Lock()
	p := w.plan[jc.Job.ID]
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
	switch {
	case jc.Job.Verb == api.VerbDevice && !Built(jc.Job):
		w.building(jc.Job, p)
		if err := jc.Enter(api.StateBuilding, "building"); err != nil {
			return err
		}
		if err := sleep(p.build); err != nil {
			return err
		}
		if has, err := jc.TakePhone(); !has {
			return err
		}
	case jc.Job.Verb == api.VerbCheck:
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

func (w *phoneWorld) building(j store.Job, p phonePlan) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.log = append(w.log, "build "+p.name)
	if w.last == j.Workspace && time.Now().Before(w.until) {
		w.next = j.ID
	}
}

func (w *phoneWorld) take(j store.Job, p phonePlan) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.log = append(w.log, "phone "+p.name)
	if w.user != "" {
		w.t.Errorf("%s took the phone while %s used it", p.name, w.plan[w.user].name)
	}
	if w.last != "" && w.last != j.Workspace && (w.next != "" || time.Now().Before(w.until)) {
		w.t.Errorf("%s took the phone while it was kept for %s", p.name, w.last)
	}
	if j.CreatedAt.Before(w.newest[j.Workspace]) {
		w.t.Errorf("%s used the phone after a newer job of its checkout", p.name)
	}
	w.newest[j.Workspace] = j.CreatedAt
	kept := w.last == j.Workspace && (w.next != "" || time.Now().Before(w.until))
	w.session = j.Request.Options.Phone || kept && w.session
	w.user, w.last, w.next = j.ID, "", ""
}

func (w *phoneWorld) ended(j store.Job) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.next == j.ID {
		w.next = ""
	}
	if w.user == j.ID {
		w.user = ""
		if w.session {
			w.last, w.until = j.Workspace, time.Now().Add(w.hold)
		}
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

func TestDeviceJobBuildsWhileThePhoneIsKeptAndGivesUpItsSlot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newPhoneWorld(t, 1, 300*sec)
		a := w.submit(api.VerbExec, "a1", 0, 10*sec)
		b := w.submit(api.VerbDevice, "b1", 30*sec, 5*sec)
		c := w.submit(api.VerbCheck, "c1", 60*sec, 0)
		w.at(50 * sec)
		j := get(t, w.st, b)
		if j.State != api.StateQueued || j.ResumeFrom != api.StateInstalling {
			t.Fatalf("%s, resumes at %q: want queued for the install", j.State, j.ResumeFrom)
		}
		evs, _ := w.st.Events(context.Background(), b, 0)
		if m := evs[len(evs)-1].Message; !strings.Contains(m, "waiting for the phone") {
			t.Fatalf("the job says %q", m)
		}
		w.at(600 * sec)
		w.wantEnd(a, api.StateSucceeded, 10*sec)
		w.wantEnd(c, api.StateSucceeded, 100*sec) // straight after b's build
		w.wantEnd(b, api.StateSucceeded, 315*sec)
		w.wantLog("phone a1", "build b1", "phone b1")
	})
}

func TestSessionKeepsThePhoneThroughItsOwnBuild(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newPhoneWorld(t, 2, 60*sec)
		w.submit(api.VerbExec, "a1", 0, 10*sec)
		w.submit(api.VerbDevice, "b1", 20*sec, 5*sec)
		w.at(30 * sec)
		w.submit(api.VerbDevice, "a2", 180*sec, 5*sec) // outlasts the hold
		w.submit(api.VerbExec, "a3", 0, 10*sec)
		w.at(600 * sec)
		w.wantLog("phone a1", "build b1", "build a2", "phone a2", "phone a3", "phone b1")
	})
}

func TestPlainInstallDoesNotKeepThePhone(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newPhoneWorld(t, 2, 300*sec)
		w.submit(api.VerbDevice, "a1", 10*sec, 5*sec)
		b := w.submit(api.VerbDevice, "b1", 12*sec, 5*sec)
		w.at(600 * sec)
		w.wantLog("build a1", "build b1", "phone a1", "phone b1")
		w.wantEnd(b, api.StateSucceeded, 20*sec)
	})
}

func TestInstallKeepsThePhoneForTheExecQueuedAfterIt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newPhoneWorld(t, 2, 300*sec)
		w.submit(api.VerbDevice, "a1", 10*sec, 5*sec)
		w.submit(api.VerbDevice, "b1", 12*sec, 5*sec)
		w.submit(api.VerbExec, "a2", 0, 5*sec)
		w.at(600 * sec)
		w.wantLog("build a1", "build b1", "phone a1", "phone a2", "phone b1")
	})
}

func TestInstallDuringASessionKeepsThePhone(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newPhoneWorld(t, 2, 60*sec)
		w.submit(api.VerbExec, "a1", 0, 10*sec)
		w.submit(api.VerbDevice, "a2", 10*sec, 5*sec)
		w.submit(api.VerbDevice, "b1", 10*sec, 5*sec)
		w.at(50 * sec) // a2 has installed; the agent looks at it, then clicks
		w.submit(api.VerbExec, "a3", 0, 5*sec)
		w.at(600 * sec)
		w.wantLog("phone a1", "build b1", "build a2", "phone a2", "phone a3", "phone b1")
	})
}

func TestWaitingForThePhoneSurvivesARestartAndCancels(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newPhoneWorld(t, 2, 300*sec)
		w.submit(api.VerbExec, "a1", 0, 60*sec)
		b := w.submit(api.VerbDevice, "b1", 10*sec, 5*sec)
		c := w.submit(api.VerbDevice, "c1", 10*sec, 5*sec)
		w.at(40 * sec)
		if _, err := w.q.Cancel(context.Background(), c, false); err != nil {
			t.Fatal(err)
		}
		w.wantEnd(c, api.StateCancelled, 40*sec)
		w.at(50 * sec)
		w.restart()
		w.at(1200 * sec)
		if s := get(t, w.st, b).State; s != api.StateSucceeded {
			t.Fatalf("b1 is %s", s)
		}
		n := 0
		for _, l := range w.log {
			if l == "build b1" {
				n++
			}
		}
		if n != 1 {
			t.Fatalf("b1 built %d times: %q", n, w.log)
		}
	})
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
