//go:build unix

package queue

import (
	"context"
	"os/exec"
	"syscall"
	"testing"
	"time"

	"github.com/self-deprecated/eve/internal/api"
	"github.com/self-deprecated/eve/internal/run"
	"github.com/self-deprecated/eve/internal/store"
)

func TestRecoverKillsOrphanedGroup(t *testing.T) {
	q, st := setup(t, fakePipeline{run: func(jc *JobCtx) error { return nil }})
	cmd := exec.Command("sh", "-c", "trap '' INT; sleep 30")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { _ = cmd.Wait() }()
	pgid := cmd.Process.Pid
	j := submit(t, st)
	ctx := context.Background()
	_, _, _ = st.Transition(ctx, j.ID, store.Transition{To: api.StateArchiving, Mutate: func(j *store.Job) { j.Pgid = pgid }})
	if err := q.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	if run.GroupAlive(pgid) {
		t.Fatal("orphaned group survived recovery")
	}
}

// Each leftover gets its whole grace, but all at the same time, and no job resumes before the last
// one is gone. Groups that are not ours to kill, or already gone, are left alone.
func TestRecoverStopsOrphansSideBySide(t *testing.T) {
	q, st := setup(t, fakePipeline{run: func(jc *JobCtx) error { return nil }})
	q.OrphanGrace = 2 * time.Second
	ctx := context.Background()
	start := func(script string) int {
		cmd := exec.Command("sh", "-c", script)
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		out, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		_, _ = out.Read(make([]byte, 1)) // the trap is set
		pgid := cmd.Process.Pid
		t.Cleanup(func() { _ = syscall.Kill(-pgid, syscall.SIGKILL) })
		go func() { _ = cmd.Wait() }()
		return pgid
	}
	leave := func(state api.State, pgid int) store.Job {
		j := submit(t, st)
		if _, _, err := st.Transition(ctx, j.ID, store.Transition{To: state, Mutate: func(j *store.Job) { j.Pgid = pgid }}); err != nil {
			t.Fatal(err)
		}
		return j
	}
	stubborn := "trap '' INT; echo; while :; do sleep 0.1; done"
	var pgids []int
	var jobs []store.Job
	for range 4 {
		pgids = append(pgids, start(stubborn))
		jobs = append(jobs, leave(api.StateBuilding, pgids[len(pgids)-1]))
	}
	finished := start(stubborn) // named only by a job that has ended: the id may be anyone's now
	leave(api.StateSucceeded, finished)
	leave(api.StateBuilding, 1)     // never a group to kill
	leave(api.StateBuilding, 1<<22) // above any process id: long gone

	began := time.Now()
	if err := q.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(began); took < q.OrphanGrace || took > 3*q.OrphanGrace {
		t.Errorf("recovery took %s with a grace of %s", took, q.OrphanGrace)
	}
	eventually(t, "the leftovers to be gone", func() bool {
		for _, pgid := range pgids {
			if run.GroupAlive(pgid) {
				return false
			}
		}
		return true
	})
	if !run.GroupAlive(finished) {
		t.Error("killed a group that belongs to no unfinished job")
	}
	for _, j := range jobs {
		if got := get(t, st, j.ID); got.State != api.StateQueued || got.Pgid != 0 {
			t.Errorf("%s with group %d", got.State, got.Pgid)
		}
	}
}
