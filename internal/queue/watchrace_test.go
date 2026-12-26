//go:build unix

package queue

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/self-deprecated/eve/internal/api"
	"github.com/self-deprecated/eve/internal/store"
)

// A parked job's watcher may start before the worker that parked it has finished. Cancel must
// still find the watcher, or it would go on with a cancelled job.
func TestCancelStopsAWatcherThatStartedBeforeItsWorkerEnded(t *testing.T) {
	inBubble(t, func(t *testing.T, st *store.Store, dir string) {
		watching, stopped := make(chan struct{}), false
		var q *Queue
		q = rewriteQueue(st, dir, fakePipeline{
			run: func(jc *JobCtx) error {
				if err := jc.Park(api.StateProcessing, time.Now().Add(time.Hour), "uploaded", nil); err != nil {
					return err
				}
				q.Kick()
				<-watching
				return nil
			},
			watch: func(jc *JobCtx) error {
				close(watching)
				<-jc.Ctx.Done()
				stopped = true
				return nil
			},
		})
		j := submit(t, st)
		stop := serve(q)
		defer stop()
		time.Sleep(time.Second)
		if _, err := q.Cancel(context.Background(), j.ID, false); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if s := get(t, st, j.ID).State; s != api.StateCancelled || !stopped {
			t.Fatalf("%s, watcher stopped: %v", s, stopped)
		}
	})
}
