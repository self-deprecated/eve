package queue

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/self-deprecated/eve/internal/api"
	"github.com/self-deprecated/eve/internal/run"
	"github.com/self-deprecated/eve/internal/simulator"
	"github.com/self-deprecated/eve/internal/store"
	"github.com/self-deprecated/eve/internal/xcode"
)

// simWorld is a fake CoreSimulator that knows which devices are in use, whatever eve.db says.
type simWorld struct {
	mu                       sync.Mutex
	devs                     map[string]*xcode.SimDevice
	users                    map[string]string    // device → job testing on it
	borrowed                 map[string]time.Time // device → lease end
	next                     int
	evelocal                 bool // `eve run` has the host
	bad                      []string
	uses, shutdowns, deletes int
}

func (w *simWorld) Run(ctx context.Context, c run.Cmd) (run.Result, error) {
	time.Sleep(time.Duration(rand.IntN(1500)) * time.Microsecond)
	if ctx.Err() != nil {
		return run.Result{ExitCode: -1}, ctx.Err()
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if filepath.Base(c.Name) == "plutil" {
		_, _ = io.WriteString(c.Stdout, "{}")
		return run.Result{}, nil
	}
	if filepath.Base(c.Name) == "sysctl" { // memory pressure, so that no device is kept
		_, _ = io.WriteString(c.Stdout, "2\n")
		return run.Result{}, nil
	}
	fail := run.Result{ExitCode: 1}
	if filepath.Base(c.Name) == "ps" { // no harm to a device that was never in the background
		return fail, nil
	}
	switch sub := c.Args[1]; sub {
	case "list":
		ds := []xcode.SimDevice{}
		for _, d := range w.devs {
			ds = append(ds, *d)
		}
		_ = json.NewEncoder(c.Stdout).Encode(map[string]any{"devices": map[string]any{"iOS": ds}})
	case "create":
		w.next++
		id := fmt.Sprintf("0825B3D6-A17B-49A1-AC3C-%012X", w.next)
		w.devs[id] = &xcode.SimDevice{UDID: id, Name: c.Args[2], State: "Shutdown"}
		_, _ = io.WriteString(c.Stdout, id+"\n")
	case "shutdown", "delete":
		id := c.Args[2]
		if job := w.users[id]; job != "" {
			w.bad = append(w.bad, fmt.Sprintf("%s %s while job %s used it", sub, id, job))
		}
		if time.Now().Before(w.borrowed[id]) {
			w.bad = append(w.bad, fmt.Sprintf("%s %s while borrowed", sub, id))
		}
		if w.devs[id] == nil {
			return fail, nil
		}
		if sub == "delete" {
			delete(w.devs, id)
			w.deletes++
		} else {
			w.devs[id].State = "Shutdown"
			w.shutdowns++
		}
	default: // boot, bootstatus, listapps, privacy, keychain
		d := w.devs[c.Args[2]]
		if d == nil || (sub != "boot" && d.State != "Booted") {
			return fail, nil
		}
		d.State = "Booted"
	}
	return run.Result{}, nil
}

// TestSweepNeverStopsADeviceInUse runs a server at random (jobs starting, ending, cancelled,
// failing so that their device is retired; borrowers; `eve run`; restarts in the middle of
// sweeps, which requeue jobs) with sweeps back to back on a clock hours ahead, so that each warm
// device looks long unused at times, even while a job tests on it.
func TestSweepNeverStopsADeviceInUse(t *testing.T) {
	w := &simWorld{devs: map[string]*xcode.SimDevice{}, users: map[string]string{}, borrowed: map[string]time.Time{}}
	dir := t.TempDir()
	open := func() *store.Store {
		st, err := store.Open(filepath.Join(dir, "eve.db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = st.Close() })
		return st
	}
	st, runStore := open(), open() // the server's, and `eve run`'s own
	tools := xcode.Tools{Runner: w}
	manager := func(st *store.Store) *simulator.Manager { return &simulator.Manager{Store: st, DataDir: dir} }
	sweeper := manager(st)
	var ahead time.Duration
	sweeper.Now = func() time.Time { return time.Now().Add(ahead) }

	check := func(m *simulator.Manager) Pipeline {
		return fakePipeline{run: func(jc *JobCtx) error {
			_ = jc.Enter(api.StateTesting, "")
			id, _, err := m.Warm(jc.Ctx, tools, "iPhone", "iOS", jc.Job.ID)
			if err != nil {
				return err
			}
			w.mu.Lock()
			w.uses++
			if other := w.users[id]; other != "" {
				w.bad = append(w.bad, fmt.Sprintf("%s given to %s while %s used it", id, jc.Job.ID, other))
			}
			if d := w.devs[id]; d == nil || d.State != "Booted" {
				w.bad = append(w.bad, id+" given out but not booted")
			}
			w.users[id] = jc.Job.ID
			w.mu.Unlock()
			select {
			case <-jc.Ctx.Done():
			case <-time.After(time.Duration(rand.IntN(150)) * time.Millisecond):
			}
			w.mu.Lock()
			delete(w.users, id)
			w.mu.Unlock()
			if jc.Ctx.Err() != nil {
				return jc.Ctx.Err()
			}
			if rand.IntN(6) == 0 {
				_ = jc.Fail("test.crashed", "", "", nil)
				m.Retire(jc.Ctx, tools, id, jc.Job.ID)
				return nil
			}
			return jc.Succeed("ok", nil)
		}}
	}
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	counts := func() (uses, shutdowns, deletes int) {
		w.mu.Lock()
		defer w.mu.Unlock()
		return w.uses, w.shutdowns, w.deletes
	}
	enough := func() bool { u, s, d := counts(); return u >= 40 && s >= 5 && d >= 5 }
	deadline := time.Now().Add(10 * time.Second) // only a very busy machine needs it
	lives := 0
	for ; time.Now().Before(deadline) && (lives < 4 || !enough()); lives++ {
		q := New(st, dir, map[api.Verb]Pipeline{api.VerbTestflight: check(manager(st))}, nil, quiet)
		q.Slots, q.maintainEvery = 3, 0
		q.Maintain = func(ctx context.Context) {
			hosted := func() {
				w.mu.Lock()
				defer w.mu.Unlock()
				if w.evelocal {
					w.bad = append(w.bad, "swept during eve run")
				}
			}
			hosted()
			ahead = 3 * time.Hour
			if rand.IntN(2) == 0 {
				ahead = 7 * time.Hour
			}
			_ = sweeper.Sweep(ctx, tools)
			hosted()
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		var wg sync.WaitGroup
		wg.Go(func() { // stops the server after some work, wherever it is
			from, _, _ := counts()
			for stop := from + rand.IntN(25); ctx.Err() == nil; time.Sleep(time.Millisecond) {
				if n, _, _ := counts(); n > stop {
					cancel()
				}
			}
		})
		wg.Go(func() { _ = q.Run(ctx) })
		wg.Go(func() { // submits and cancels
			for ctx.Err() == nil {
				j, _, err := st.CreateJob(ctx, store.Job{App: "driver", Verb: api.VerbTestflight})
				q.Kick()
				if err == nil && rand.IntN(5) == 0 {
					time.Sleep(time.Duration(rand.IntN(10)) * time.Millisecond)
					_, _ = q.Cancel(ctx, j.ID, false)
				}
				time.Sleep(time.Duration(rand.IntN(25)) * time.Millisecond)
			}
		})
		wg.Go(func() { // borrows
			m := manager(st)
			for ctx.Err() == nil {
				ds, _ := st.Simulators(ctx)
				if len(ds) > 0 {
					d := ds[rand.IntN(len(ds))]
					// A lease that the sweep's clock, 7 h ahead, respects too, given up straight after.
					m.Settings.MaxLeaseDuration = 1 << 62
					if until, err := m.Renew(ctx, d.UDID, 8*time.Hour); err == nil {
						w.mu.Lock()
						w.borrowed[d.UDID] = until
						w.mu.Unlock()
						time.Sleep(time.Duration(rand.IntN(8)) * time.Millisecond)
						w.mu.Lock()
						delete(w.borrowed, d.UDID)
						w.mu.Unlock()
						for m.ReleaseLease(context.Background(), d.UDID) != nil {
							time.Sleep(time.Millisecond)
						}
					}
				}
				time.Sleep(5 * time.Millisecond)
			}
		})
		wg.Go(func() { // `eve run`: another process, with its own handles
			local := New(runStore, dir, map[api.Verb]Pipeline{api.VerbCheck: check(manager(runStore))}, nil, quiet)
			for ctx.Err() == nil {
				if unlock, err := Lock(dir, false); err == nil {
					w.mu.Lock()
					w.evelocal = true
					w.mu.Unlock()
					if j, _, err := runStore.CreateJob(ctx, store.Job{App: "driver", Verb: api.VerbCheck}); err == nil {
						local.Exec(context.Background(), j)
					}
					w.mu.Lock()
					w.evelocal = false
					w.mu.Unlock()
					unlock()
				}
				time.Sleep(time.Duration(rand.IntN(20)) * time.Millisecond)
			}
		})
		wg.Wait()
		cancel()
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	t.Logf("%d server lives, %d uses, %d shutdowns, %d deletes", lives, w.uses, w.shutdowns, w.deletes)
	for i, b := range w.bad {
		if i == 10 {
			t.Fatalf("and %d more", len(w.bad)-i)
		}
		t.Error(b)
	}
	if w.uses == 0 || w.shutdowns == 0 {
		t.Skip("too busy a machine to get anywhere")
	}
}
