package queue

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/self-deprecated/eve/internal/api"
	"github.com/self-deprecated/eve/internal/store"
)

func hostFree(q *Queue) bool {
	unlock, err := Lock(q.DataDir, false)
	if err == nil {
		unlock()
	}
	return err == nil
}

func TestJobsStartAndEndWhileMaintenanceRuns(t *testing.T) {
	g := newGate()
	q, st := setup(t, g.pipeline())
	var calls atomic.Int32
	entered, release := make(chan struct{}), make(chan struct{})
	q.Maintain = func(context.Context) {
		if calls.Add(1) == 1 {
			close(entered)
		}
		<-release
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = q.Run(ctx); close(done) }()
	<-entered
	for range 2 {
		j := submitAs(t, q, st, "ws/a", false)
		eventually(t, "a job starts during maintenance", func() bool { return g.isRunning(j.ID) })
		g.finish(j.ID)
		eventually(t, "the job ends", func() bool { return get(t, st, j.ID).State.Terminal() })
	}
	stays(t, "the host lock was given up during maintenance", func() bool { return !hostFree(q) })
	if n := calls.Load(); n != 1 {
		t.Errorf("maintenance started %d times, want once", n)
	}
	close(release)
	eventually(t, "the idle server gives up the host lock after maintenance", func() bool { return hostFree(q) })
	stays(t, "maintenance ran again at once", func() bool { return calls.Load() == 1 })
	cancel()
	<-done
}

func TestShutdownCancelsAndWaitsForMaintenance(t *testing.T) {
	q, _ := setup(t, nil)
	entered := make(chan struct{})
	var ended atomic.Bool
	q.Maintain = func(ctx context.Context) {
		close(entered)
		<-ctx.Done()
		time.Sleep(50 * time.Millisecond)
		if hostFree(q) {
			t.Error("shutdown gave up the host lock during maintenance")
		}
		ended.Store(true)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = q.Run(ctx); close(done) }()
	<-entered
	cancel()
	<-done
	if !ended.Load() {
		t.Fatal("Run returned while maintenance was running")
	}
}

func TestQueuedJobStartsSoonAfterAnotherProcessFreesTheHost(t *testing.T) {
	g := newGate()
	q, st := setup(t, g.pipeline())
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = q.Run(ctx); close(done) }()
	defer func() { cancel(); <-done }()
	time.Sleep(100 * time.Millisecond) // past recovery, which waits for the lock itself
	lk, stop := context.WithTimeout(ctx, 3*time.Second)
	defer stop()
	unlock, err := LockContext(lk, q.DataDir)
	if err != nil {
		t.Fatal(err)
	}
	j := submitAs(t, q, st, "ws/a", false)
	stays(t, "a job started while eve run had the host", func() bool { return !g.isRunning(j.ID) })
	unlock()
	eventually(t, "the job starts before the 5 s tick", func() bool { return g.isRunning(j.ID) })
}

func TestHostLockIsRetriedSoonOnlyWhileJobsAreQueued(t *testing.T) {
	q, st := setup(t, nil)
	ctx := context.Background()
	unlock, err := Lock(q.DataDir, false)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	if q.hostRetry(ctx) != nil {
		t.Fatal("retries a lock nobody has")
	}
	if err := q.fill(ctx); err != nil {
		t.Fatal(err)
	}
	if q.hostRetry(ctx) != nil {
		t.Fatal("retries with nothing queued")
	}
	submit(t, st)
	if q.hostRetry(ctx) == nil {
		t.Fatal("a queued job waits for the tick")
	}
}

func TestPruneLeavesDirectoriesWithoutAJobAlone(t *testing.T) {
	q, st := setup(t, nil)
	ctx := context.Background()
	now := time.Now()
	st.SetClock(func() time.Time { return now.Add(-40 * 24 * time.Hour) })
	j := submit(t, st)
	if _, _, err := st.Transition(ctx, j.ID, store.Transition{To: api.StateFailed}); err != nil {
		t.Fatal(err)
	}
	dirs := []string{j.ID}
	for i := range pruneBatch + 50 { // more than one query's worth
		dirs = append(dirs, fmt.Sprintf("a-stranger-%d", i))
	}
	for _, d := range dirs {
		if err := os.MkdirAll(filepath.Join(q.DataDir, jobsDir, d, "src"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	got, err := q.Prune(ctx, now)
	if err != nil || got.Deleted != 1 || got.Slimmed != 0 {
		t.Fatalf("stats %+v, %v", got, err)
	}
	for i, d := range dirs {
		if _, err := os.Stat(filepath.Join(q.DataDir, jobsDir, d, "src")); (err == nil) != (i > 0) {
			t.Fatalf("%s: %v", d, err)
		}
	}
}

func TestPruneStopsWhenCancelled(t *testing.T) {
	q, _ := setup(t, nil)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := os.MkdirAll(filepath.Join(q.DataDir, jobsDir, "x"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := q.Prune(ctx, time.Now()); err == nil {
		t.Fatal("pruned after shutdown")
	}
}

func TestRemovalStopsBetweenFilesAndRestsWhileAJobRuns(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "job")
	for i := range 50 {
		p := filepath.Join(dir, "src", fmt.Sprint(i%5), fmt.Sprint(i))
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	looks := 0
	rm := remover{ctx: ctx, busy: func() bool { looks++; cancel(); return true }, since: time.Now().Add(-time.Hour)}
	began := time.Now()
	if rm.remove(dir) || rm.bytes != 0 { // its first pause, three hours long, ends with the server
		t.Fatal("went on removing after shutdown")
	}
	if looks != 1 || time.Since(began) > 10*time.Second {
		t.Fatalf("looked for running jobs %d times, paused %v", looks, time.Since(began))
	}
	rm = remover{ctx: context.Background(), busy: func() bool { return false }}
	if !rm.remove(dir) || rm.bytes != 50 {
		t.Fatalf("the next pass removed %d bytes, want 50", rm.bytes)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatal("left the directory")
	}
}
