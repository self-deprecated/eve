//go:build unix

package queue

import (
	"context"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/self-deprecated/eve/internal/api"
	"github.com/self-deprecated/eve/internal/incremental"
	"github.com/self-deprecated/eve/internal/store"
)

// builder is a pipeline that builds, as far as the records beside the derived data go, and then
// takes as long as the job's requester says.
type builder struct {
	t     *testing.T
	mu    sync.Mutex
	inUse map[string]string // derived data directory → job
	dirs  map[string]string // job → name of its derived data directory
	start map[string]time.Time
}

func newBuilder(t *testing.T) *builder {
	return &builder{t: t, inUse: map[string]string{}, dirs: map[string]string{}, start: map[string]time.Time{}}
}

func (b *builder) Watch(*JobCtx) error { return nil }

func (b *builder) Run(jc *JobCtx) error {
	dir := jc.DerivedData(jc.Job.Verb)
	b.mu.Lock()
	if other := b.inUse[dir]; other != "" {
		b.t.Errorf("%s and %s build in %s at once", other, jc.Job.ID, dir)
	}
	b.inUse[dir], b.dirs[jc.Job.ID], b.start[jc.Job.ID] = jc.Job.ID, filepath.Base(dir), time.Now()
	b.mu.Unlock()
	defer func() {
		b.mu.Lock()
		delete(b.inUse, dir)
		b.mu.Unlock()
	}()
	tree, err := incremental.Open(jc.Ctx, dir)
	if err != nil {
		return err
	}
	defer tree.Close()
	tree.Checkout = jc.Job.Workspace
	if err := os.MkdirAll(tree.Src, 0o755); err != nil {
		return err
	}
	if _, err := tree.Ready([]byte("inputs"), time.Now()); err != nil {
		return err
	}
	took, _ := time.ParseDuration(jc.Job.Requester)
	time.Sleep(took)
	if err := tree.Built(true, nil, time.Now()); err != nil {
		return err
	}
	return jc.Succeed("ok", nil)
}

func (b *builder) queue(st *store.Store, dataDir string, slots int) *Queue {
	q := New(st, dataDir, map[api.Verb]Pipeline{api.VerbCheck: b}, nil, nil)
	q.Slots = slots
	return q
}

func submitCheck(t *testing.T, st *store.Store, app, workspace string, took time.Duration) store.Job {
	t.Helper()
	j, _, err := st.CreateJob(context.Background(), store.Job{
		App: app, Verb: api.VerbCheck, Workspace: workspace, Requester: took.String(), Request: api.JobRequest{App: app},
	})
	if err != nil {
		t.Fatal(err)
	}
	return j
}

// inBubble runs f with a fake clock, a store and a data directory.
func inBubble(t *testing.T, f func(t *testing.T, st *store.Store, dataDir string)) {
	dir := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		st, err := store.Open(filepath.Join(dir, "eve.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = st.Close() }()
		f(t, st, dir)
	})
}

// serve runs q until the returned stop.
func serve(q *Queue) (stop func()) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = q.Run(ctx); close(done) }()
	return func() { cancel(); <-done }
}

func TestAJobBuildsWhereItSavesMost(t *testing.T) {
	inBubble(t, func(t *testing.T, st *store.Store, dataDir string) {
		b := newBuilder(t)
		q := b.queue(st, dataDir, 2)
		stop := serve(q)
		check := func(app, workspace string, took time.Duration) string {
			t.Helper()
			j := submitCheck(t, st, app, workspace, took)
			q.Kick()
			time.Sleep(time.Second)
			b.mu.Lock()
			defer b.mu.Unlock()
			return b.dirs[j.ID]
		}
		expect := func(what, got, want string) {
			t.Helper()
			if got != want {
				t.Errorf("%s: built in %q, want %q", what, got, want)
			}
		}
		expect("the first build", check("driver", "ws/a", time.Minute), "check")
		expect("one beside it", check("driver", "ws/b", time.Minute), "check-2")
		time.Sleep(2 * time.Minute)
		expect("the same checkout", check("driver", "ws/b", time.Minute), "check-2")
		time.Sleep(2 * time.Minute)

		// Slot 1 is taken by another app; that must not send driver's job to other derived data.
		check("notes", "ws/n", 90*time.Second)
		expect("the same checkout in the other slot", check("driver", "ws/a", time.Minute), "check")
		time.Sleep(2 * time.Minute)
		expect("a new checkout, where the last build was", check("driver", "ws/c", time.Minute), "check")
		time.Sleep(2 * time.Minute)

		// The server restarts: the records are on disk.
		stop()
		q = b.queue(st, dataDir, 2)
		stop = serve(q)
		expect("after a restart", check("driver", "ws/b", time.Minute), "check-2")
		time.Sleep(2 * time.Minute)

		stop()
		q = b.queue(st, dataDir, 1)
		stop = serve(q)
		expect("with one slot", check("driver", "ws/b", time.Minute), "check")
		time.Sleep(2 * time.Minute)
		stop()

		q = b.queue(st, dataDir, 3) // `eve run`
		j := submitCheck(t, st, "driver", "ws/b", time.Minute)
		q.Exec(context.Background(), j)
		expect("eve run", b.dirs[j.ID], "check")
	})
}

// Which derived data a job gets must never decide when it starts: jobs start in queue order, each as
// soon as a slot is free, and no two at once share a directory.
func TestDerivedDataNeverDelaysAJob(t *testing.T) {
	for _, slots := range []int{1, 2, 3} {
		t.Run(fmt.Sprint(slots, " slots"), func(t *testing.T) {
			inBubble(t, func(t *testing.T, st *store.Store, dataDir string) {
				r := rand.New(rand.NewSource(int64(slots)))
				disk := rand.New(rand.NewSource(1)) // its own: used beside the jobs, under a lock
				var mu sync.Mutex
				b := newBuilder(t)
				q := b.queue(st, dataDir, slots)
				q.DerivedDirs, q.FreeDisk = 3, func(string) (uint64, bool) {
					mu.Lock()
					defer mu.Unlock()
					return uint64(disk.Int63n(60e9)), true
				}
				stop := serve(q)
				free := make([]time.Time, slots) // when each slot of an ideal queue is free
				want := map[string]time.Time{}
				for range 40 {
					time.Sleep(time.Duration(r.Intn(9000)) * time.Millisecond)
					app := fmt.Sprintf("app%d", r.Intn(2))
					took := time.Duration(1000+r.Intn(20000)) * time.Millisecond
					j := submitCheck(t, st, app, fmt.Sprintf("ws/%s/%d", app, r.Intn(3)), took)
					q.Kick()
					first := 0
					for i := range free {
						if free[i].Before(free[first]) {
							first = i
						}
					}
					want[j.ID] = time.Now()
					if free[first].After(want[j.ID]) {
						want[j.ID] = free[first]
					}
					free[first] = want[j.ID].Add(took)
					time.Sleep(time.Millisecond) // distinct created_at
				}
				time.Sleep(time.Until(slices.MaxFunc(free, time.Time.Compare)) + time.Second)
				stop()
				for id, at := range want {
					got, ok := b.start[id]
					if !ok || got.Sub(at).Abs() > 100*time.Millisecond {
						t.Errorf("%s started at %v (%t), want %v", id, got, ok, at)
					}
				}
			})
		})
	}
}

// run submits a check, waits for it to end and returns the name of the derived data it built in.
func (b *builder) run(t *testing.T, q *Queue, workspace string) string {
	t.Helper()
	j := submitCheck(t, q.Store, "driver", workspace, 10*time.Second)
	q.Kick()
	time.Sleep(time.Minute)
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.dirs[j.ID]
}

func derivedDirs(q *Queue) []string {
	works, _ := filepath.Glob(filepath.Join(q.DataDir, "derived", "driver", "*"+incremental.WorkExt, "state.json"))
	for i, w := range works {
		works[i] = strings.TrimSuffix(filepath.Base(filepath.Dir(w)), incremental.WorkExt)
	}
	slices.Sort(works)
	return works
}

func TestCheckoutsTakingTurnsGetTheirOwnDerivedData(t *testing.T) {
	inBubble(t, func(t *testing.T, st *store.Store, dataDir string) {
		b := newBuilder(t)
		q := b.queue(st, dataDir, 1)
		var free atomic.Uint64
		free.Store(100e9)
		q.DerivedDirs, q.FreeDisk = 3, func(string) (uint64, bool) { return free.Load(), true }
		stop := serve(q)
		defer func() { stop() }()
		expect := func(what, workspace, want string) {
			t.Helper()
			if got := b.run(t, q, workspace); got != want {
				t.Errorf("%s: built in %q, want %q", what, got, want)
			}
		}
		// One checkout after another, as worktrees come and go, needs no more than it did.
		for i := range 4 {
			expect("a checkout that follows another", fmt.Sprint("ws/", i), "check")
			expect("its next build", fmt.Sprint("ws/", i), "check")
		}
		expect("one that comes back", "ws/2", "check-2")
		expect("the one that was there", "ws/3", "check")
		expect("its own again", "ws/2", "check-2")
		free.Store(30e9)
		expect("a third, without room for more", "ws/1", "check")
		free.Store(100e9)
		expect("the third, with room", "ws/3", "check-3")
		expect("a fourth, at the limit: the least recently used", "ws/0", "check-2")

		free.Store(10e9) // nearly full: the extra ones go, one per slot stays
		expect("the first of them", "ws/1", "check")
		if got := derivedDirs(q); !slices.Equal(got, []string{"check"}) {
			t.Errorf("with the disk nearly full: %q", got)
		}
	})
}

func TestExtraDerivedDataGoes(t *testing.T) {
	inBubble(t, func(t *testing.T, st *store.Store, dataDir string) {
		b := newBuilder(t)
		serveWith := func(limit int) (q *Queue, stop func()) {
			q = b.queue(st, dataDir, 1)
			q.DerivedDirs, q.FreeDisk = limit, func(string) (uint64, bool) { return 100e9, true }
			return q, serve(q)
		}
		expect := func(what string, want ...string) {
			t.Helper()
			if got := derivedDirs(b.queue(st, dataDir, 1)); !slices.Equal(got, want) {
				t.Errorf("%s: %q, want %q", what, got, want)
			}
		}
		q, stop := serveWith(4)
		for _, ws := range []string{"ws/a", "ws/b", "ws/a", "ws/c", "ws/a"} {
			b.run(t, q, ws)
		}
		expect("checkouts taking turns", "check", "check-2", "check-3")
		stop()
		time.Sleep(extraIdle)
		q, stop = serveWith(4)
		b.run(t, q, "ws/new")
		expect("a week later, one of them in use again", "check", "check-3")
		stop()
		q, stop = serveWith(1)
		b.run(t, q, "ws/new")
		expect("with a lower limit", "check")
		stop()
	})
}
