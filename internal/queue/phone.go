package queue

import (
	"context"
	"slices"
	"time"

	"github.com/self-deprecated/eve/internal/api"
	"github.com/self-deprecated/eve/internal/store"
)

// phoneUse is who has the paired iPhone: a running job, or the checkout whose phone job just
// ended, until a moment after.
type phoneUse struct {
	job       string // the job using it, "" when none is
	workspace string // the checkout it is kept for
	until     time.Time
	// next is a job of that checkout which began building during the hold. The phone is kept until
	// it installs, however long the build, or another checkout's job would break the session.
	next string
	// session is whether an exec used the phone, or a job did while it was kept after one.
	session bool
}

// kept reports whether the phone is kept for a checkout.
func (p phoneUse) kept() bool {
	return p.workspace != "" && (p.next != "" || time.Now().Before(p.until))
}

// UsesPhone reports whether j uses the paired iPhone, which only one job at a time may do: an exec
// for all of its run, a device job once it has built.
func UsesPhone(j store.Job) bool {
	return j.Verb == api.VerbDevice || j.Request.Options.Phone
}

// Built reports whether j is a device job that resumes at the install.
func Built(j store.Job) bool {
	return j.Verb == api.VerbDevice &&
		slices.Contains([]api.State{api.StateInstalling, api.StateWaitingForDevice, api.StateLaunching}, j.ResumeFrom)
}

// phoneNow reports whether j needs the phone as soon as it starts.
func phoneNow(j store.Job) bool { return j.Request.Options.Phone || Built(j) }

// phoneFreeLocked reports whether a job from workspace may take the phone; the caller holds q.mu.
func (q *Queue) phoneFreeLocked(workspace string) bool {
	return q.phone.job == "" && (q.phone.workspace == workspace || !q.phone.kept())
}

// queued returns the queued jobs in order and, by checkout, the phone job whose turn it is: a
// checkout's phone jobs run one at a time, oldest first, so an older build never replaces a newer
// one on the phone, and clicks submitted after a device job wait for its install.
func (q *Queue) queued(ctx context.Context) ([]store.Job, map[string]string, error) {
	// The running ones first: a job going back to the queue meanwhile is then in one list or both.
	turns := map[string]string{}
	q.mu.Lock()
	for _, workspace := range q.phoneJobs {
		turns[workspace] = "" // nobody's until it ends
	}
	q.mu.Unlock()
	jobs, err := q.Store.Queued(ctx)
	if err != nil {
		return nil, nil, err
	}
	oldest := map[string]store.Job{}
	for _, j := range jobs {
		if _, running := turns[j.Workspace]; running || !UsesPhone(j) {
			continue
		}
		if o, ok := oldest[j.Workspace]; !ok || j.CreatedAt.Before(o.CreatedAt) {
			oldest[j.Workspace] = j
		}
	}
	for workspace, j := range oldest {
		turns[workspace] = j.ID
	}
	return jobs, turns, nil
}

// startPhoneLocked records that j starts; the caller holds q.mu and checked phoneFreeLocked.
func (q *Queue) startPhoneLocked(j store.Job) {
	if !UsesPhone(j) {
		return
	}
	q.phoneJobs[j.ID] = j.Workspace
	switch {
	case phoneNow(j):
		q.usePhoneLocked(j)
	case q.phone.kept() && q.phone.workspace == j.Workspace:
		q.phone.next = j.ID
	}
}

// takePhone gives the phone to running job j, unless it is someone else's or a queued job that
// needs it goes before j.
func (q *Queue) takePhone(j store.Job) bool {
	ctx, cancel := bg()
	defer cancel()
	queued, turns, err := q.queued(ctx)
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.phone.job == j.ID {
		return true
	}
	if err != nil || !q.phoneFreeLocked(j.Workspace) {
		return false
	}
	for _, o := range queued {
		before := o.Priority > j.Priority || o.Priority == j.Priority && o.CreatedAt.Before(j.CreatedAt)
		if before && phoneNow(o) && turns[o.Workspace] == o.ID && q.phoneFreeLocked(o.Workspace) {
			return false
		}
	}
	q.usePhoneLocked(j)
	return true
}

func (q *Queue) usePhoneLocked(j store.Job) {
	q.phone = phoneUse{job: j.ID, session: j.Request.Options.Phone || q.phone.session && q.phone.kept()}
}

// execNext reports whether the next phone job of j's checkout is an exec, which may be about the
// app j installs.
func (q *Queue) execNext(j store.Job) bool {
	if !UsesPhone(j) {
		return false
	}
	ctx, cancel := bg()
	defer cancel()
	queued, err := q.Store.Queued(ctx)
	if err != nil {
		return true // keeping the phone a while too long breaks nothing
	}
	var next store.Job
	for _, o := range queued {
		if UsesPhone(o) && o.Workspace == j.Workspace && (next.ID == "" || o.CreatedAt.Before(next.CreatedAt)) {
			next = o
		}
	}
	return next.Request.Options.Phone
}

// endPhoneLocked records that j's run ended. If it had the phone, or the phone was kept for it, the
// phone stays with its checkout for PhoneHold, provided this is a session or an exec comes next: a
// plain install starts nothing that another checkout's job could break. The caller holds q.mu.
func (q *Queue) endPhoneLocked(j store.Job, execNext bool) {
	delete(q.phoneJobs, j.ID)
	if q.phone.job != j.ID && q.phone.next != j.ID {
		return
	}
	session := q.phone.session
	q.phone = phoneUse{}
	if j.Workspace != "" && q.PhoneHold > 0 && (session || execNext) {
		q.phone = phoneUse{workspace: j.Workspace, until: time.Now().Add(q.PhoneHold), session: session}
		time.AfterFunc(q.PhoneHold, q.Kick) // another checkout's phone job may start then
	}
}
