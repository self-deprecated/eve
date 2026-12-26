package store

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/self-deprecated/eve/internal/api"
)

func open(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "eve.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func newJob(app, sha, key string) Job {
	return Job{
		App: app, Verb: api.VerbTestflight, SourceSHA: sha, IdempotencyKey: key,
		Request: api.JobRequest{App: app, Verb: api.VerbTestflight},
	}
}

func TestMigrationsAreIdempotent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "eve.db")
	for i := 0; i < 2; i++ {
		s, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		_ = s.Close()
	}
}

func TestIdempotencyExplicitKey(t *testing.T) {
	s, ctx := open(t), context.Background()
	a, existing, err := s.CreateJob(ctx, newJob("driver", "abc", "k1"))
	if err != nil || existing {
		t.Fatal(err, existing)
	}
	b, existing, err := s.CreateJob(ctx, newJob("driver", "zzz", "k1"))
	if err != nil || !existing || b.ID != a.ID {
		t.Fatalf("same key must return the same job: %v %v %s %s", err, existing, a.ID, b.ID)
	}
}

func checkJob(workspace, fingerprint string) Job {
	return Job{
		App: "driver", Verb: api.VerbCheck, SourceSHA: "abc", IdempotencyKey: NewKey(), Workspace: workspace, Fingerprint: fingerprint,
		Request: api.JobRequest{App: "driver", Verb: api.VerbCheck, Source: api.JobSource{WorkspaceLabel: workspace}},
	}
}

func TestChecksJoinALiveJobFromAnotherWorkspace(t *testing.T) {
	s, ctx := open(t), context.Background()
	a, _, _ := s.CreateJob(ctx, checkJob("laptop/one", "fp"))
	b, existing, err := s.CreateJob(ctx, checkJob("laptop/two", "fp"))
	if err != nil || !existing || !b.Joined || b.ID != a.ID {
		t.Fatalf("another workspace's identical check must join: %v %v %+v", err, existing, b)
	}
	if got, _ := s.Get(ctx, a.ID); !got.Shared || got.Joined {
		t.Fatalf("the joined job must be marked shared (and Joined is never stored): %+v", got)
	}
	evs, _ := s.Events(ctx, a.ID, 0)
	if last := evs[len(evs)-1]; last.Kind != api.EventMessage || last.Message != "joined by laptop/two" {
		t.Fatalf("the join is recorded on the job: %+v", last)
	}
	if c, existing, _ := s.CreateJob(ctx, checkJob("laptop/one", "fp")); existing || c.ID == a.ID {
		t.Fatal("the same workspace resubmitting the same tree means to run it again")
	}
	if c, existing, _ := s.CreateJob(ctx, checkJob("laptop/two", "")); existing || c.ID == a.ID {
		t.Fatal("no fingerprint (--no-reuse) never joins")
	}
	if c, existing, _ := s.CreateJob(ctx, checkJob("laptop/three", "other")); existing || c.ID == a.ID {
		t.Fatal("a different fingerprint never joins")
	}
}

func TestChecksNeverJoinAFinishedJob(t *testing.T) {
	s, ctx := open(t), context.Background()
	a, _, _ := s.CreateJob(ctx, checkJob("laptop/one", "fp"))
	if _, _, err := s.Transition(ctx, a.ID, Transition{To: api.StateSucceeded}); err != nil {
		t.Fatal(err)
	}
	if c, existing, _ := s.CreateJob(ctx, checkJob("laptop/two", "fp")); existing || c.ID == a.ID {
		t.Fatal("a resubmit after a terminal job must start a new job")
	}
}

func TestSupersedableIsQueuedUnsharedChecksOfTheWorkspace(t *testing.T) {
	s, ctx := open(t), context.Background()
	old, _, _ := s.CreateJob(ctx, checkJob("laptop/one", "fp1"))
	started, _, _ := s.CreateJob(ctx, checkJob("laptop/one", "fp2"))
	_, _, _ = s.Transition(ctx, started.ID, Transition{To: api.StatePreparing})
	shared, _, _ := s.CreateJob(ctx, checkJob("laptop/one", "fp3"))
	_, _, _ = s.CreateJob(ctx, checkJob("laptop/two", "fp3")) // joins, marking it shared
	other, _, _ := s.CreateJob(ctx, checkJob("laptop/two", "fp4"))
	tf := newJob("driver", "abc", "")
	tf.Workspace = "laptop/one"
	_, _, _ = s.CreateJob(ctx, tf)
	newer, _, _ := s.CreateJob(ctx, checkJob("laptop/one", "fp5"))

	got, err := s.Supersedable(ctx, "driver", "laptop/one", newer.ID)
	if err != nil || len(got) != 1 || got[0].ID != old.ID {
		t.Fatalf("want only %s, got %+v %v (other %s, shared %s)", old.ID, got, err, other.ID, shared.ID)
	}
	if got, _ := s.Supersedable(ctx, "driver", "", newer.ID); len(got) != 0 {
		t.Fatal("clients without a workspace never supersede")
	}
}

func TestFinishedSince(t *testing.T) {
	s, ctx := open(t), context.Background()
	before := time.Now().Add(-time.Minute)
	j, _, _ := s.CreateJob(ctx, checkJob("laptop/one", "fp1"))
	gone, _, _ := s.CreateJob(ctx, checkJob("laptop/two", "fp2"))
	_, _, _ = s.Transition(ctx, gone.ID, Transition{To: api.StateCancelled})
	is := func(what string, want bool, app string, verb api.Verb, workspace string, since time.Time) {
		t.Helper()
		if got, err := s.FinishedSince(ctx, app, verb, workspace, since); got != want || err != nil {
			t.Errorf("%s: %t, %v", what, got, err)
		}
	}
	is("queued", false, j.App, j.Verb, "laptop/one", before)
	_, _, _ = s.Transition(ctx, j.ID, Transition{To: api.StateFailed})
	is("failed", true, j.App, j.Verb, "laptop/one", before)
	is("cancelled", false, j.App, j.Verb, "laptop/two", before)
	is("another verb", false, j.App, api.VerbDevice, "laptop/one", before)
	is("another app", false, "other", j.Verb, "laptop/one", before)
	is("too long ago", false, j.App, j.Verb, "laptop/one", time.Now().Add(time.Minute))
}

func TestTransitionFromGuard(t *testing.T) {
	s, ctx := open(t), context.Background()
	j, _, _ := s.CreateJob(ctx, newJob("driver", "abc", ""))
	_, _, _ = s.Transition(ctx, j.ID, Transition{To: api.StatePreparing})
	if _, _, err := s.Transition(ctx, j.ID, Transition{From: api.StateQueued, To: api.StateCancelled}); !errors.Is(err, ErrStateChanged) {
		t.Fatal("a guarded transition must not apply in another state:", err)
	}
	if got, _ := s.Get(ctx, j.ID); got.State != api.StatePreparing {
		t.Fatal(got.State)
	}
}

func TestTransitionWritesEventAndOutboxAtomically(t *testing.T) {
	s, ctx := open(t), context.Background()
	j, _, _ := s.CreateJob(ctx, newJob("driver", "abc", ""))
	if _, _, err := s.Transition(ctx, j.ID, Transition{To: api.StateBuilding, Message: "building"}); err != nil {
		t.Fatal(err)
	}
	done, ev, err := s.Transition(ctx, j.ID, Transition{
		To: api.StateSucceeded, Message: "done",
		Mutate: func(j *Job) { j.BuildNumber = "202610161512"; j.Result.Build = &api.BuildInfo{Number: "202610161512"} },
		Deliveries: func(j Job) []NewDelivery {
			return []NewDelivery{
				{Event: api.NotifySucceeded, TargetKind: "t3", TargetAddress: "thread-1", Payload: api.Notification{Event: api.NotifySucceeded, ID: j.ID, Result: j.Result}},
				{Event: api.NotifySucceeded, TargetKind: "webhook", TargetAddress: "https://x.ts.net/h", Payload: api.Notification{Event: api.NotifySucceeded, ID: j.ID, Result: j.Result}},
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if done.Result.Outcome != api.StateSucceeded || done.Phase != api.StateBuilding || done.FinishedAt.IsZero() {
		t.Fatalf("result/phase not maintained: %+v", done)
	}
	rows, _ := s.OutboxForJob(ctx, j.ID)
	if len(rows) != 2 || rows[0].Payload.Result.Build.Number != "202610161512" || rows[0].Payload.DeliveryID == "" {
		t.Fatalf("outbox rows: %+v", rows)
	}
	if rows[0].Payload.DeliveryID == rows[1].Payload.DeliveryID {
		t.Fatal("delivery ids must differ per target")
	}
	evs, _ := s.Events(ctx, j.ID, 0)
	if len(evs) != 3 || evs[2].Seq != ev.Seq {
		t.Fatalf("events: %+v", evs)
	}
	if _, _, err := s.Transition(ctx, j.ID, Transition{To: api.StateFailed}); err == nil {
		t.Fatal("transition out of a terminal state accepted")
	}
}

func TestOutboxLifecycle(t *testing.T) {
	s, ctx := open(t), context.Background()
	j, _, _ := s.CreateJob(ctx, newJob("driver", "abc", ""))
	_, _, _ = s.Transition(ctx, j.ID, Transition{To: api.StateFailed, Deliveries: func(j Job) []NewDelivery {
		return []NewDelivery{{Event: api.NotifyFailed, TargetKind: "t3", TargetAddress: "t", Payload: api.Notification{ID: j.ID}}}
	}})
	now := time.Now()
	rows, _ := s.OutboxDue(ctx, "t", now.Add(time.Second), 10)
	if err := s.OutboxRetry(ctx, rows[0].ID, 1, now.Add(time.Minute), "refused"); err != nil {
		t.Fatal(err)
	}
	if due, _ := s.OutboxDue(ctx, "t", now.Add(time.Second), 10); len(due) != 0 {
		t.Fatal("retry not deferred")
	}
	if due, _ := s.OutboxDue(ctx, "t", now.Add(2*time.Minute), 10); len(due) != 1 || due[0].LastError != "refused" {
		t.Fatal("retry not due later")
	}
	_ = s.OutboxExhausted(ctx, rows[0].ID, "gave up")
	all, _ := s.OutboxForJob(ctx, j.ID)
	if all[0].Status != "exhausted" {
		t.Fatal(all[0].Status)
	}
}

func TestOutboxByHost(t *testing.T) {
	s, ctx := open(t), context.Background()
	now := time.Now()
	s.SetClock(func() time.Time { return now })
	j, _, _ := s.CreateJob(ctx, newJob("driver", "abc", ""))
	hosts := map[string][]string{
		"http://a":                  {"http://a", "http://a/", "http://a/x/y"},
		"https://a":                 {"https://a/x"},
		"https://hook.ts.net:8443":  {"https://hook.ts.net:8443/j/1", "https://hook.ts.net:8443/j/2?k=/v"},
		"http://[fd7a:115c::1]:900": {"http://[fd7a:115c::1]:900/h"},
	}
	for _, urls := range hosts {
		for _, u := range urls {
			if err := s.Enqueue(ctx, j.ID, NewDelivery{Event: api.NotifyFailed, TargetKind: "webhook", TargetAddress: u}); err != nil {
				t.Fatal(err)
			}
		}
	}
	got, err := s.OutboxDueHosts(ctx, now)
	if err != nil || len(got) != len(hosts) {
		t.Fatalf("hosts %q, %v", got, err)
	}
	for host, urls := range hosts {
		rows, _ := s.OutboxDue(ctx, host, now, 10)
		var addrs []string
		for _, r := range rows {
			addrs = append(addrs, r.TargetAddress)
		}
		if !slices.Contains(got, host) || !slices.Equal(addrs, urls) {
			t.Errorf("%s: %q, want %q in order", host, addrs, urls)
		}
		for _, r := range rows {
			_ = s.OutboxRetry(ctx, r.ID, 1, now.Add(time.Minute), "timeout")
		}
	}
	if got, _ := s.OutboxDueHosts(ctx, now); len(got) != 0 {
		t.Errorf("hosts %q with nothing due", got)
	}
}

func TestAllocateBuildNumber(t *testing.T) {
	s, ctx := open(t), context.Background()
	s.SetClock(func() time.Time { return time.Date(2026, 10, 16, 15, 12, 30, 0, time.UTC) })
	n1, _ := s.AllocateBuildNumber(ctx, "driver", "", "")
	n2, _ := s.AllocateBuildNumber(ctx, "driver", "", "")
	if n1 != "202610161512" || n2 != "202610161513" {
		t.Fatalf("same-minute allocations must stay unique: %s %s", n1, n2)
	}
	// App Store Connect already has a higher build (uploaded outside eve).
	n3, _ := s.AllocateBuildNumber(ctx, "driver", "202610161600", "")
	if n3 != "202610161600" {
		t.Fatalf("ASC floor ignored: %s", n3)
	}
	// Lineage's old builds were "1" and "2": the timestamp wins.
	l, _ := s.AllocateBuildNumber(ctx, "lineage", "3", "")
	if l != "202610161512" {
		t.Fatal(l)
	}
	if _, err := s.AllocateBuildNumber(ctx, "driver", "", "5"); err == nil {
		t.Fatal("a requested number below the last one was accepted")
	}
	if n, err := s.AllocateBuildNumber(ctx, "driver", "", "202701010000"); err != nil || n != "202701010000" {
		t.Fatal(n, err)
	}
}

func TestAllocateConcurrentIsUnique(t *testing.T) {
	s, ctx := open(t), context.Background()
	seen := sync.Map{}
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			n, err := s.AllocateBuildNumber(ctx, "driver", "", "")
			if err != nil {
				t.Error(err)
				return
			}
			if _, dup := seen.LoadOrStore(n, true); dup {
				t.Errorf("duplicate build number %s", n)
			}
		}()
	}
	wg.Wait()
}

func TestTokens(t *testing.T) {
	s, ctx := open(t), context.Background()
	tok, err := s.CreateToken(ctx, "lattice", false)
	if err != nil {
		t.Fatal(err)
	}
	ti, err := s.VerifyToken(ctx, tok)
	if err != nil || ti.Name != "lattice" || ti.Owner {
		t.Fatal(ti, err)
	}
	if _, err := s.VerifyToken(ctx, tok+"x"); err != ErrNotFound {
		t.Fatal("wrong token accepted")
	}
	_ = s.RevokeToken(ctx, "lattice")
	if _, err := s.VerifyToken(ctx, tok); err != ErrNotFound {
		t.Fatal("revoked token accepted")
	}
}

func TestUnfinishedAndQueued(t *testing.T) {
	s, ctx := open(t), context.Background()
	a, _, _ := s.CreateJob(ctx, newJob("a", "1", ""))
	time.Sleep(2 * time.Millisecond)
	b, _, _ := s.CreateJob(ctx, newJob("b", "2", ""))
	_, _ = s.Update(ctx, b.ID, func(j *Job) { j.Priority = 1 })
	queued, _ := s.Queued(ctx)
	if len(queued) != 2 || queued[0].ID != b.ID || queued[1].ID != a.ID {
		t.Fatal("priority not honoured")
	}
	_, _, _ = s.Transition(ctx, a.ID, Transition{To: api.StateArchiving})
	un, _ := s.Unfinished(ctx)
	if len(un) != 2 {
		t.Fatal(len(un))
	}
}

func TestFinishedAtAndHasQueued(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "eve.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	ctx := context.Background()
	at := time.UnixMilli(1_760_000_000_000)
	st.SetClock(func() time.Time { return at })
	queued := func(want bool) {
		t.Helper()
		if got, err := st.HasQueued(ctx); err != nil || got != want {
			t.Fatalf("HasQueued %v, %v; want %v", got, err, want)
		}
	}
	queued(false)
	var ids []string
	for _, to := range []api.State{api.StateSucceeded, api.StateTesting} {
		j, _, err := st.CreateJob(ctx, Job{App: "driver", Verb: api.VerbCheck})
		if err != nil {
			t.Fatal(err)
		}
		queued(true)
		if _, _, err := st.Transition(ctx, j.ID, Transition{To: to}); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, j.ID)
	}
	queued(false)
	got, err := st.FinishedAt(ctx, append(ids, "unknown"))
	if err != nil || len(got) != 1 || !got[ids[0]].Equal(at) {
		t.Fatalf("FinishedAt %v, %v: want only the finished job", got, err)
	}
}
