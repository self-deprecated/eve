package queue

import (
	"cmp"
	"context"
	"slices"

	"github.com/self-deprecated/eve/internal/api"
	"github.com/self-deprecated/eve/internal/store"
)

// earlyJob is a device job started before the phone is its own. Its build needs no phone, so a
// server with nothing else to do builds it while another checkout keeps the phone
// (docs/design.md §5.6). It never costs another job anything but the time to stop it.
type earlyJob struct {
	job     store.Job
	phone   chan struct{} // closed when the phone is the job's
	built   bool          // waits for the phone, without a slot
	yielded bool          // stopped, to give its slot to another job
}

// assign gives the phone and the free slots to jobs in queue order. The jobs already building
// early keep their place in that order for the phone.
func (q *Queue) assign(ctx context.Context, queued []store.Job) {
	q.mu.Lock()
	jobs := make([]store.Job, 0, len(queued)+len(q.early))
	for _, j := range queued {
		if q.early[j.ID] == nil && !slices.Contains(q.slotsLocked(), j.ID) {
			jobs = append(jobs, j)
		}
	}
	for _, e := range q.early {
		jobs = append(jobs, e.job)
	}
	q.mu.Unlock()
	slices.SortStableFunc(jobs, func(a, b store.Job) int {
		return cmp.Or(cmp.Compare(b.Priority, a.Priority), a.CreatedAt.Compare(b.CreatedAt))
	})
	var next *store.Job // the first device job that could only build
	slotWanted := false // a job could run now, but has no slot
	phoneTaken := false // that job, or one that is stopping, is to have the phone before later jobs
	for _, j := range jobs {
		phoneFree := !phoneTaken && q.phoneFree(j.Workspace)
		switch {
		case q.isEarly(j.ID):
			if phoneFree && !q.giveEarly(ctx, j.ID) {
				phoneTaken = true
			}
		case UsesPhone(j) && !phoneFree:
			if next == nil && j.Verb == api.VerbDevice && !j.Request.Options.Phone {
				next = &j
			}
		case q.free() == 0:
			slotWanted, phoneTaken = true, phoneTaken || UsesPhone(j)
		default:
			q.start(ctx, j, false)
		}
	}
	switch {
	case slotWanted:
		q.yieldEarly()
	case next != nil && q.early != nil && q.Slots > 1 && q.free() == q.Slots:
		q.start(ctx, *next, true)
	}
}

func (q *Queue) phoneFree(workspace string) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.phoneFreeLocked(workspace)
}

func (q *Queue) isEarly(id string) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.early[id] != nil
}

// giveEarly makes the phone an early job's, which then is like any job that uses it. It reports
// false if the job is stopping.
func (q *Queue) giveEarly(ctx context.Context, id string) bool {
	q.mu.Lock()
	e := q.early[id]
	if e == nil || e.yielded {
		q.mu.Unlock()
		return false
	}
	q.phone = phoneUse{busy: true, job: id}
	delete(q.early, id)
	q.mu.Unlock()
	if _, err := q.Store.Update(ctx, id, func(j *store.Job) { j.Early = false }); err != nil {
		q.Log.Warn("early job", "job", id, "err", err) // a restart would only not put it first
	}
	close(e.phone)
	return true
}

// yieldEarly stops the job that is building early, if there is one. It goes back to the queue.
func (q *Queue) yieldEarly() {
	q.mu.Lock()
	defer q.mu.Unlock()
	for id, e := range q.early {
		if r := q.running[id]; r != nil && !e.built && !e.yielded {
			e.yielded = true
			r.cancel()
		}
	}
}

func (q *Queue) yielded(id string) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.early[id] != nil && q.early[id].yielded
}

// AwaitPhone returns once the phone is the job's, or its context has ended. A job that built early
// gives up its slot first. It is installing by then, so a restart resumes at the install.
func (jc *JobCtx) AwaitPhone() error {
	q, id := jc.q, jc.Job.ID
	if !q.isEarly(id) {
		return nil
	}
	if err := jc.Enter(api.StateInstalling, "built; waiting for the phone, which is another checkout's for now"); err != nil {
		return err
	}
	q.mu.Lock()
	e := q.early[id]
	if e != nil && !e.yielded {
		e.built = true
		q.slots[jc.Slot] = ""
	}
	q.mu.Unlock()
	if e == nil {
		return nil
	}
	q.Kick()
	select {
	case <-e.phone:
		return nil
	case <-jc.Ctx.Done():
		return jc.Ctx.Err()
	}
}
