package pipeline

import (
	"context"
	"sync"
	"time"

	"github.com/self-deprecated/eve/internal/asc"
	"github.com/self-deprecated/eve/internal/queue"
)

// earlyShare is the most early looks an hour, for all jobs together: one per so many requests
// of the key's hourly limit.
const earlyShare = 20

// earlyGap is the least time between two looks of one watcher.
const earlyGap = 10 * time.Second

// earlyLooks hands out the early looks of all watchers, evenly spaced and in turn.
type earlyLooks struct {
	mu   sync.Mutex
	free time.Time
}

// reserve returns when to look next, at least earlyGap from now; ok is false when that is too
// close to the regular poll at next to be worth it.
func (e *earlyLooks) reserve(limit int, now, next time.Time) (at time.Time, ok bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	at = now.Add(earlyGap)
	if e.free.After(at) {
		at = e.free
	}
	if next.Sub(at) < earlyGap/2 {
		return at, false
	}
	e.free = at.Add(earlyShare * time.Hour / time.Duration(limit))
	return at, true
}

// plenty reports whether at least half of the key's allowance is known to be left.
func plenty(r asc.Rate) bool { return r.Limit > 0 && r.Remaining >= r.Limit/2 }

// lookEarly looks at a build Apple is working on between two regular polls, while there is
// allowance to spare (docs/design.md §6.3 step 5). It only adds to the regular polls: it returns
// by next, says nothing about a failed look and leaves the rest to them. done reports that the
// watcher has to stop.
func (t *Testflight) lookEarly(jc *queue.JobCtx, appID string, b *asc.Build, next time.Time) (done bool, err error) {
	for {
		v := asc.BuildVerdict(b)
		rate := t.ASC.Rate()
		if b == nil || v.Kind != asc.Wait || v.State == "IN_EXPORT_COMPLIANCE_REVIEW" || !plenty(rate) {
			return false, nil
		}
		at, ok := t.early.reserve(rate.Limit, t.Now(), next)
		if !ok {
			return false, nil
		}
		if err := t.Sleep(jc.Ctx, at.Sub(t.Now())); err != nil {
			return true, nil
		}
		if !plenty(t.ASC.Rate()) {
			return false, nil
		}
		ctx, cancel := context.WithTimeout(asc.SingleTry(jc.Ctx), next.Sub(t.Now()))
		b, err = t.ASC.FindBuild(ctx, appID, jc.Job.BuildVersion, jc.Job.BuildNumber)
		cancel()
		if err != nil || b == nil || asc.BuildVerdict(b).Kind == asc.Unknown {
			return false, nil
		}
		if done, err := t.step(jc, appID, b); done || err != nil {
			return done, err
		}
	}
}
