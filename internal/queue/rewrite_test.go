//go:build unix

package queue

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/self-deprecated/eve/internal/api"
	"github.com/self-deprecated/eve/internal/store"
)

// refuse makes the database refuse to put job id into any of states, as a full disk would, until
// the returned allow is called.
func refuse(t *testing.T, dataDir, id string, states ...api.State) (allow func()) {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(dataDir, "eve.db")+"?_pragma=busy_timeout(10000)")
	if err != nil {
		t.Fatal(err)
	}
	do := func(stmt string) {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	in := make([]string, len(states))
	for i, s := range states {
		in[i] = "'" + string(s) + "'"
	}
	do(`CREATE TRIGGER refuse BEFORE UPDATE ON jobs WHEN NEW.id = '` + id + `' AND NEW.state IN (` + strings.Join(in, ",") + `)
		BEGIN SELECT RAISE(ABORT, 'database or disk is full'); END`)
	return func() { do(`DROP TRIGGER refuse`); _ = db.Close() }
}

// builds is a pipeline whose jobs build and succeed at once.
func builds(jc *JobCtx) error {
	if err := jc.Enter(api.StateBuilding, "building"); err != nil {
		return err
	}
	return jc.Succeed("done", nil)
}

func rewriteQueue(st *store.Store, dataDir string, p fakePipeline) *Queue {
	route := func(j store.Job, s api.State) []store.NewDelivery {
		if !s.Terminal() {
			return nil
		}
		return []store.NewDelivery{{Event: "job." + string(s), TargetKind: "webhook", TargetAddress: "https://example.com/x"}}
	}
	return New(st, dataDir, map[api.Verb]Pipeline{api.VerbTestflight: p}, route, nil)
}

// ended counts how often the job's end was recorded, and announced.
func ended(t *testing.T, st *store.Store, id string) (events, deliveries int) {
	t.Helper()
	evs, err := st.Events(context.Background(), id, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range evs {
		if e.Kind == api.EventTransition && e.State.Terminal() {
			events++
		}
	}
	out, err := st.OutboxForJob(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return events, len(out)
}

func TestAJobsEndIsWrittenOnceTheDatabaseTakesIt(t *testing.T) {
	inBubble(t, func(t *testing.T, st *store.Store, dir string) {
		q := rewriteQueue(st, dir, fakePipeline{run: builds})
		stuck, second, third := submit(t, st), submit(t, st), submit(t, st)
		allow := refuse(t, dir, stuck.ID, api.StateSucceeded, api.StateFailed)
		q.Slots = 2
		stop := serve(q)
		defer stop()
		time.Sleep(10 * time.Minute)
		if s := get(t, st, stuck.ID).State; s != api.StateBuilding {
			t.Fatalf("stuck job is %s", s)
		}
		for _, j := range []store.Job{second, third} { // the other slot goes on
			if s := get(t, st, j.ID).State; s != api.StateSucceeded {
				t.Fatalf("the other slot's job is %s", s)
			}
		}
		ch, unsubscribe := q.Hub.Subscribe(stuck.ID)
		defer unsubscribe()
		allow()
		time.Sleep(maxRewrite)
		synctest.Wait()
		if s := get(t, st, stuck.ID).State; s != api.StateSucceeded || len(ch) != 1 || q.free() != 2 {
			t.Fatalf("%s, %d events for waiters, %d slots free", s, len(ch), q.free())
		}
		if e, d := ended(t, st, stuck.ID); e != 1 || d != 1 {
			t.Fatalf("recorded %d times, announced %d times", e, d)
		}
	})
}

func TestAShutdownDoesNotWaitForTheDatabase(t *testing.T) {
	inBubble(t, func(t *testing.T, st *store.Store, dir string) {
		q := rewriteQueue(st, dir, fakePipeline{run: builds})
		j := submit(t, st)
		allow := refuse(t, dir, j.ID, api.StateSucceeded, api.StateFailed)
		stop := serve(q)
		time.Sleep(time.Minute)
		at := time.Now()
		stop()
		if d := time.Since(at); d > 0 {
			t.Fatalf("the stop took %s", d)
		}
		allow()
		if s := get(t, st, j.ID).State; s != api.StateBuilding {
			t.Fatalf("left as %s", s)
		}
		stop = serve(rewriteQueue(st, dir, fakePipeline{run: builds})) // restart recovery
		defer stop()
		time.Sleep(time.Second)
		if e, d := ended(t, st, j.ID); get(t, st, j.ID).State != api.StateSucceeded || e != 1 || d != 1 {
			t.Fatalf("%s, recorded %d times, announced %d times", get(t, st, j.ID).State, e, d)
		}
	})
}

// What is stored wins over what is still to be written: another end, or the same one, which is how
// a commit that failed but landed looks.
func TestAJobAlreadyEndedIsLeftAlone(t *testing.T) {
	for _, stored := range []api.State{api.StateCancelled, api.StateSucceeded} {
		t.Run(string(stored), func(t *testing.T) {
			inBubble(t, func(t *testing.T, st *store.Store, dir string) {
				q := rewriteQueue(st, dir, fakePipeline{run: builds})
				j := submit(t, st)
				allow := refuse(t, dir, j.ID, api.StateSucceeded, api.StateFailed)
				stop := serve(q)
				defer stop()
				time.Sleep(time.Minute)
				ch, unsubscribe := q.Hub.Subscribe(j.ID)
				defer unsubscribe()
				allow()
				if _, _, err := st.Transition(context.Background(), j.ID, store.Transition{To: stored, Message: "stored"}); err != nil {
					t.Fatal(err)
				}
				time.Sleep(maxRewrite)
				synctest.Wait()
				if e, d := ended(t, st, j.ID); get(t, st, j.ID).State != stored || e != 1 || d != 0 || q.busy() != 0 {
					t.Fatalf("%s, recorded %d times, announced %d times, %d busy", get(t, st, j.ID).State, e, d, q.busy())
				}
				if stored == api.StateSucceeded && len(ch) != 1 {
					t.Fatal("its waiters were not woken")
				}
			})
		})
	}
}

func TestAQueuedJobSurvivesAFullDisk(t *testing.T) {
	for _, cancel := range []bool{false, true} {
		inBubble(t, func(t *testing.T, st *store.Store, dir string) {
			runs := 0
			q := rewriteQueue(st, dir, fakePipeline{run: func(jc *JobCtx) error { runs++; return builds(jc) }})
			j := submit(t, st)
			allow := refuse(t, dir, j.ID, api.StateBuilding, api.StateFailed)
			stop := serve(q)
			defer stop()
			time.Sleep(time.Minute)
			if s := get(t, st, j.ID).State; s != api.StateQueued || runs != 1 {
				t.Fatalf("%s after %d runs", s, runs)
			}
			want := api.StateSucceeded
			if cancel {
				want = api.StateCancelled
				if _, err := q.Cancel(context.Background(), j.ID, false); err != nil {
					t.Fatal(err)
				}
				synctest.Wait() // no wait for the next try
			} else {
				allow()
				time.Sleep(maxRewrite)
			}
			if s := get(t, st, j.ID).State; s != want || runs != 1 {
				t.Fatalf("%s after %d runs, want %s", s, runs, want)
			}
			if cancel {
				allow()
			}
		})
	}
}

func TestACancelIsWrittenOnceTheDatabaseTakesIt(t *testing.T) {
	for _, watched := range []bool{false, true} {
		inBubble(t, func(t *testing.T, st *store.Store, dir string) {
			wait := func(jc *JobCtx) error { <-jc.Ctx.Done(); return nil }
			q := rewriteQueue(st, dir, fakePipeline{watch: wait, run: func(jc *JobCtx) error {
				if watched {
					return jc.Park(api.StateProcessing, time.Now().Add(time.Hour), "uploaded", nil)
				}
				_ = jc.Enter(api.StateBuilding, "")
				return wait(jc)
			}})
			j := submit(t, st)
			stop := serve(q)
			defer stop()
			time.Sleep(10 * time.Second)
			allow := refuse(t, dir, j.ID, api.StateCancelled)
			if _, err := q.Cancel(context.Background(), j.ID, false); err != nil {
				t.Fatal(err)
			}
			time.Sleep(time.Minute)
			allow()
			time.Sleep(maxRewrite)
			synctest.Wait()
			if e, d := ended(t, st, j.ID); get(t, st, j.ID).State != api.StateCancelled || e != 1 || d != 1 {
				t.Fatalf("watched %v: %s, recorded %d times, announced %d times", watched, get(t, st, j.ID).State, e, d)
			}
		})
	}
}

// Expiring a size-guard pause runs on the worker's own goroutine.
func TestExpiryNeverHoldsUpTheWorker(t *testing.T) {
	inBubble(t, func(t *testing.T, st *store.Store, dir string) {
		q := rewriteQueue(st, dir, fakePipeline{run: builds})
		paused := submit(t, st)
		if _, _, err := st.Transition(context.Background(), paused.ID, store.Transition{
			To: api.StateAwaitingConfirmation, Mutate: func(j *store.Job) { j.DeadlineAt = time.Now().Add(time.Second) },
		}); err != nil {
			t.Fatal(err)
		}
		allow := refuse(t, dir, paused.ID, api.StateCancelled)
		stop := serve(q)
		defer stop()
		time.Sleep(time.Minute)
		j := submit(t, st)
		q.Kick()
		synctest.Wait()
		if s := get(t, st, j.ID).State; s != api.StateSucceeded {
			t.Fatalf("another job is %s", s)
		}
		allow()
		time.Sleep(10 * time.Second)
		if s := get(t, st, paused.ID).State; s != api.StateCancelled {
			t.Fatalf("the pause is %s", s)
		}
	})
}

func TestRecoveryReportsAnEndItCannotRecord(t *testing.T) {
	q, st := setup(t, fakePipeline{run: builds})
	j := submit(t, st)
	ctx := context.Background()
	if _, _, err := st.Transition(ctx, j.ID, store.Transition{To: api.StateBuilding, Mutate: func(j *store.Job) {
		j.ResumeFrom, j.PhaseAttempts = api.StateBuilding, 1
	}}); err != nil {
		t.Fatal(err)
	}
	allow := refuse(t, q.DataDir, j.ID, api.StateInterrupted)
	if q.Recover(ctx) == nil {
		t.Fatal("the job would stay as it is until another restart")
	}
	allow()
	if err := q.Recover(ctx); err != nil || get(t, st, j.ID).State != api.StateInterrupted {
		t.Fatalf("%v, %s", err, get(t, st, j.ID).State)
	}
}
