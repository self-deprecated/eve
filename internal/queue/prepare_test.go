package queue

import (
	"context"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestPrepareRunsOnlyWhileIdleAndOncePerIdleTime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := newGate()
		q, st := setup(t, g.pipeline())
		defer func() { _ = st.Close() }()
		var calls, wrong atomic.Int32
		var again atomic.Bool
		q.Maintain = func(context.Context) { time.Sleep(time.Second) }
		q.Prepare = func(context.Context) bool {
			calls.Add(1)
			if q.busy() > 0 || q.maintaining() {
				wrong.Add(1)
			}
			time.Sleep(time.Second)
			if !hostFree(q) {
				wrong.Add(1) // `eve run` need not wait for it
			}
			return !again.Load()
		}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() { _ = q.Run(ctx); close(done) }()
		defer func() { cancel(); <-done }()
		expect := func(when string, want int32) {
			t.Helper()
			if n := calls.Swap(0); n != want {
				t.Errorf("%s: prepared %d times, want %d", when, n, want)
			}
		}
		time.Sleep(5*time.Minute + time.Second/2)
		expect("after a start", 1)
		j := submitAs(t, q, st, "ws/a", false)
		time.Sleep(5 * time.Minute)
		expect("while a job runs", 0)
		again.Store(true)
		g.finish(j.ID)
		time.Sleep(3*time.Minute + 30*time.Second)
		if n := calls.Swap(0); n < 3 || n > 4 {
			t.Errorf("not done: tried %d times in 3.5 minutes, want one a minute", n)
		}
		again.Store(false)
		time.Sleep(5 * time.Minute)
		expect("once it is done", 1)
		if wrong.Load() > 0 {
			t.Error("prepared beside a job or a sweep, or held the host lock")
		}
	})
}
