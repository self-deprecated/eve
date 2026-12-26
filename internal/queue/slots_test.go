package queue

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/self-deprecated/eve/internal/api"
	"github.com/self-deprecated/eve/internal/store"
)

// gate is a pipeline whose jobs run until released, recording which run at once.
type gate struct {
	mu      sync.Mutex
	running map[string]bool
	slots   map[string]int
	most    int
	release map[string]chan struct{}
}

func newGate() *gate {
	return &gate{running: map[string]bool{}, slots: map[string]int{}, release: map[string]chan struct{}{}}
}

func (g *gate) ch(id string) chan struct{} {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.release[id] == nil {
		g.release[id] = make(chan struct{})
	}
	return g.release[id]
}

func (g *gate) pipeline() Pipeline {
	return fakePipeline{run: func(jc *JobCtx) error {
		id := jc.Job.ID
		g.mu.Lock()
		g.running[id], g.slots[id] = true, jc.derived
		g.most = max(g.most, len(g.running))
		g.mu.Unlock()
		select {
		case <-g.ch(id):
		case <-jc.Ctx.Done():
		}
		g.mu.Lock()
		delete(g.running, id)
		g.mu.Unlock()
		return jc.Succeed("ok", nil)
	}}
}

func (g *gate) isRunning(id string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.running[id]
}

func (g *gate) finish(id string) { close(g.ch(id)) }

func runQueue(t *testing.T, slots int, hold time.Duration) (*Queue, *store.Store, *gate) {
	t.Helper()
	g := newGate()
	q, st := setup(t, g.pipeline())
	q.Slots, q.PhoneHold = slots, hold
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = q.Run(ctx); close(done) }()
	t.Cleanup(func() {
		g.mu.Lock()
		for id, c := range g.release {
			select {
			case <-c:
			default:
				close(c)
			}
			delete(g.release, id)
		}
		g.mu.Unlock()
		cancel()
		<-done
	})
	return q, st, g
}

func submitAs(t *testing.T, q *Queue, st *store.Store, workspace string, phone bool) store.Job {
	t.Helper()
	j, _, err := st.CreateJob(context.Background(), store.Job{
		App: "driver", Verb: api.VerbTestflight, Workspace: workspace,
		Request: api.JobRequest{App: "driver", Options: api.JobOptions{Phone: phone}},
	})
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * time.Millisecond) // distinct created_at, so queue order is submit order
	q.Kick()
	return j
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting: " + what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func stays(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for range 20 {
		if !ok() {
			t.Fatal(what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestSlotsRunJobsSideBySide(t *testing.T) {
	q, st, g := runQueue(t, 2, 0)
	a := submitAs(t, q, st, "ws/a", false)
	b := submitAs(t, q, st, "ws/b", false)
	c := submitAs(t, q, st, "ws/c", false)
	eventually(t, "a and b run at once", func() bool { return g.isRunning(a.ID) && g.isRunning(b.ID) })
	stays(t, "a third job started with two slots", func() bool { return !g.isRunning(c.ID) })
	if _, err := Lock(q.DataDir, false); err == nil {
		t.Fatal("the server ran jobs without holding the host lock")
	}
	g.finish(a.ID)
	eventually(t, "c takes the free slot", func() bool { return g.isRunning(c.ID) })
	g.mu.Lock()
	if g.slots[c.ID] != g.slots[a.ID] || g.slots[a.ID] == g.slots[b.ID] {
		t.Errorf("slots a=%d b=%d c=%d", g.slots[a.ID], g.slots[b.ID], g.slots[c.ID])
	}
	g.mu.Unlock()
	g.finish(b.ID)
	g.finish(c.ID)
	eventually(t, "the idle server gives up the host lock", func() bool {
		unlock, err := Lock(q.DataDir, false)
		if err == nil {
			unlock()
		}
		return err == nil
	})
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.most != 2 {
		t.Fatalf("at most %d at once, want 2", g.most)
	}
}

func TestOneSlotRunsOneAtATime(t *testing.T) {
	q, st, g := runQueue(t, 1, 0)
	a := submitAs(t, q, st, "ws/a", false)
	b := submitAs(t, q, st, "ws/b", false)
	eventually(t, "a runs", func() bool { return g.isRunning(a.ID) })
	stays(t, "b ran beside a with one slot", func() bool { return !g.isRunning(b.ID) })
	g.finish(a.ID)
	eventually(t, "b runs after a", func() bool { return g.isRunning(b.ID) })
}

func TestPhoneIsOneJobAtATimeWhileOthersPass(t *testing.T) {
	q, st, g := runQueue(t, 3, 0)
	p1 := submitAs(t, q, st, "ws/a", true)
	p2 := submitAs(t, q, st, "ws/b", true)
	sim := submitAs(t, q, st, "ws/c", false)
	eventually(t, "the first phone job and the Simulator job run", func() bool { return g.isRunning(p1.ID) && g.isRunning(sim.ID) })
	stays(t, "a second phone job ran while the phone was busy", func() bool { return !g.isRunning(p2.ID) })
	g.finish(p1.ID)
	eventually(t, "the next phone job gets the phone", func() bool { return g.isRunning(p2.ID) })
}

func TestPhoneStaysWithTheSameCheckoutForTheHold(t *testing.T) {
	synctest.Test(t, testPhoneHold) // on a virtual clock: a slow machine can't outlast the hold
}

func testPhoneHold(t *testing.T) {
	q, st, g := runQueue(t, 3, 300*time.Millisecond)
	first := submitAs(t, q, st, "ws/carplay", true)
	eventually(t, "the CarPlay job runs", func() bool { return g.isRunning(first.ID) })
	other := submitAs(t, q, st, "ws/other", true)
	g.finish(first.ID)
	stays(t, "another checkout took the phone during the hold", func() bool { return !g.isRunning(other.ID) })
	again := submitAs(t, q, st, "ws/carplay", true)
	eventually(t, "the same checkout's next phone job goes first", func() bool { return g.isRunning(again.ID) })
	stays(t, "the other checkout ran while the phone was busy", func() bool { return !g.isRunning(other.ID) })
	g.finish(again.ID)
	eventually(t, "the other checkout gets the phone once the hold ends", func() bool { return g.isRunning(other.ID) })
}

// The hold after a job on the phone: device.hold after an exec, a minute after a plain install,
// and an install never shortens the hold its checkout already had.
func TestPhoneHoldAfterAnInstallIsShort(t *testing.T) {
	const exec, install = true, false
	for name, c := range map[string]struct {
		hold time.Duration
		jobs []bool        // one checkout's, 10 s each and 10 s apart
		want time.Duration // from the last one's end until another checkout's gets the phone
	}{
		"install":             {5 * time.Minute, []bool{install}, time.Minute},
		"exec":                {5 * time.Minute, []bool{exec}, 5 * time.Minute},
		"install, then exec":  {5 * time.Minute, []bool{install, exec}, 5 * time.Minute},
		"exec, then install":  {5 * time.Minute, []bool{exec, install}, 5*time.Minute - 20*time.Second},
		"install, short hold": {30 * time.Second, []bool{install}, 30 * time.Second},
		"install, no hold":    {0, []bool{install}, 0},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				q, st, g := runQueue(t, 2, c.hold)
				q.Pipelines[api.VerbDevice] = g.pipeline()
				submit := func(ws string, phone bool) store.Job {
					j, _, err := st.CreateJob(context.Background(), store.Job{
						App: "driver", Verb: api.VerbDevice, Workspace: ws,
						Request: api.JobRequest{App: "driver", Options: api.JobOptions{Phone: phone}},
					})
					if err != nil {
						t.Fatal(err)
					}
					q.Kick()
					synctest.Wait()
					return j
				}
				var other store.Job
				for i, phone := range c.jobs {
					if i > 0 {
						time.Sleep(10 * time.Second)
					}
					j := submit("ws/a", phone)
					if !g.isRunning(j.ID) {
						t.Fatalf("job %d of the checkout that has the phone waits", i)
					}
					if i == 0 {
						other = submit("ws/b", exec)
					}
					time.Sleep(10 * time.Second)
					g.finish(j.ID)
					synctest.Wait()
				}
				if c.want > 0 {
					time.Sleep(c.want - time.Second)
					synctest.Wait()
					if g.isRunning(other.ID) {
						t.Fatalf("another checkout got the phone before %v", c.want)
					}
					time.Sleep(time.Second)
				}
				synctest.Wait()
				if !g.isRunning(other.ID) {
					t.Fatalf("another checkout still waits after %v", c.want)
				}
			})
		})
	}
}

func TestDerivedDataIsPerSlot(t *testing.T) {
	q, _ := setup(t, nil)
	j := store.Job{ID: "j1", App: "driver"}
	for slot, want := range []string{"check", "check-2", "check-3"} {
		jc := q.newJobCtx(context.Background(), j)
		jc.derived = slot
		if got := jc.DerivedData(api.VerbCheck); got != filepath.Join(q.DataDir, "derived", "driver", want) {
			t.Errorf("slot %d: %s", slot, got)
		}
	}
}
