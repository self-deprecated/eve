package simulator

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/self-deprecated/eve/internal/api"
	"github.com/self-deprecated/eve/internal/config"
	"github.com/self-deprecated/eve/internal/run"
	"github.com/self-deprecated/eve/internal/store"
	"github.com/self-deprecated/eve/internal/xcode"
)

const ownedID = "0825B3D6-A17B-49A1-AC3C-0DADB895B9F8"

type rig struct {
	m              *Manager
	tools          xcode.Tools
	fake           *run.Fake
	job            store.Job
	now            time.Time
	device         xcode.SimDevice
	inventoryError bool
	shutdownError  bool
	shutdowns      []string
	deleteError    bool
	deletes        []string
}

// newRig registers one device for a testing job: a job's own device, or a warm one.
func newRig(t *testing.T, warm ...bool) *rig {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "eve.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	j, _, err := st.CreateJob(context.Background(), store.Job{App: "test", Verb: api.VerbCheck})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.Transition(context.Background(), j.ID, store.Transition{To: api.StateTesting}); err != nil {
		t.Fatal(err)
	}
	r := &rig{job: j, now: time.Date(2026, 10, 19, 12, 0, 0, 0, time.UTC), device: xcode.SimDevice{UDID: ownedID, Name: "eve-" + j.ID, State: "Booted"}}
	r.device.LastUsedAt = r.now.Format(time.RFC3339) // CoreSimulator sets it at boot
	r.m = &Manager{Store: st, DataDir: dir, Now: func() time.Time { return r.now }}
	register := func() error { return st.RegisterSimulator(context.Background(), ownedID, r.device.Name, j.ID) }
	if len(warm) > 0 && warm[0] {
		r.device.Name = "eve-warm-" + j.ID
		register = func() error {
			return st.RegisterWarmSimulator(context.Background(), ownedID, r.device.Name, j.ID, "iPhone-17-Pro iOS-26-5", r.now)
		}
	}
	if err := register(); err != nil {
		t.Fatal(err)
	}
	r.fake = &run.Fake{Handler: func(c run.Cmd) (string, int, error) {
		if c.Name != "/usr/bin/xcrun" || c.Args[0] != "simctl" {
			t.Fatalf("unexpected command: %s", c.String())
		}
		switch c.Args[1] {
		case "list":
			if r.inventoryError {
				return `{"devices":`, 0, nil
			}
			// Shared/legacy devices are deliberately present, including a misleading Eve name.
			ds := []xcode.SimDevice{
				{UDID: "2A8D25F8-B2D2-4E62-9CCE-A0A0C764B856", Name: "iPhone 17 Pro", State: "Booted"},
				{UDID: "4979D925-3782-4A2F-B08C-3381651EBD20", Name: "ScreenGate Screenshots", State: "Booted"},
				{UDID: "75302A75-37B5-41F5-8C51-D6A8F423869C", Name: "eve-not-owned", State: "Booted"},
			}
			if r.device.UDID != "" {
				ds = append(ds, r.device)
			}
			b, _ := json.Marshal(map[string]any{"devices": map[string]any{"iOS-26-5": ds}})
			return string(b), 0, nil
		case "shutdown":
			r.shutdowns = append(r.shutdowns, c.Args[2])
			if r.shutdownError {
				return "CoreSimulator busy", 1, nil
			}
			r.device.State = "Shutdown"
			return "", 0, nil
		case "delete":
			r.deletes = append(r.deletes, c.Args[2])
			if r.deleteError {
				return "Unable to delete device", 1, nil
			}
			if !strings.EqualFold(c.Args[2], r.device.UDID) || r.device.State != "Shutdown" {
				t.Fatalf("deleted a device Eve does not own or that is not stopped: %s %+v", c.String(), r.device)
			}
			r.device = xcode.SimDevice{}
			return "", 0, nil
		default:
			t.Fatalf("unsafe/unexpected command: %s", c.String())
		}
		return "", 0, nil
	}}
	r.tools = xcode.Tools{Runner: r.fake, OnStart: func(int) { t.Fatal("cleanup must not overwrite the job's process group") }}
	return r
}

func (r *rig) record(t *testing.T) store.Simulator {
	t.Helper()
	ds, err := r.m.Store.Simulators(context.Background())
	if err != nil || len(ds) != 1 {
		t.Fatalf("records: %+v %v", ds, err)
	}
	return ds[0]
}

// end fails the rig's job: only then may the sweep stop its device.
func (r *rig) end(t *testing.T) {
	t.Helper()
	if _, _, err := r.m.Store.Transition(context.Background(), r.job.ID, store.Transition{To: api.StateFailed}); err != nil {
		t.Fatal(err)
	}
}

func (r *rig) sweep(t *testing.T) {
	t.Helper()
	if err := r.m.Sweep(context.Background(), r.tools); err != nil {
		t.Fatal(err)
	}
}

func TestReleaseAfterCancellationOnlyShutsDownOwnedDeviceOnce(t *testing.T) {
	r := newRig(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := r.m.Release(ctx, r.tools, ownedID); err != nil {
		t.Fatal(err)
	}
	if d := r.record(t); !d.Settled || !d.ReleasedAt.Equal(r.now) {
		t.Fatalf("%+v", d)
	}
	// A human/another client reboots it later; settled ownership is never a new cleanup request.
	r.device.State = "Booted"
	r.now = r.now.Add(24 * time.Hour)
	r.sweep(t)
	if !slices.Equal(r.shutdowns, []string{ownedID}) {
		t.Fatal(r.shutdowns)
	}
}

func TestQuietActiveLeaseNeverExpires(t *testing.T) {
	r := newRig(t)
	r.now = r.now.Add(365 * 24 * time.Hour)
	r.sweep(t)
	if !r.record(t).ReleasedAt.IsZero() || len(r.fake.Commands()) != 0 {
		t.Fatal("a quiet active job lost its lease")
	}
}

func TestRecoveryReleasesTerminalJobsDespiteStaleProcessGroupAndStartsFreshIdlePeriod(t *testing.T) {
	for _, phase := range []api.State{api.StateQueued, api.StateSucceeded, api.StateCancelled, api.StateInterrupted} {
		t.Run(string(phase), func(t *testing.T) {
			r := newRig(t)
			ctx := context.Background()
			if _, _, err := r.m.Store.Transition(ctx, r.job.ID, store.Transition{To: phase, Mutate: func(j *store.Job) { j.Pgid = 12345 }}); err != nil {
				t.Fatal(err)
			}
			r.now = r.now.Add(48 * time.Hour)
			r.sweep(t)
			if !phase.Terminal() {
				if !r.record(t).ReleasedAt.IsZero() {
					t.Fatal("unrecovered queued job lost its lease")
				}
				if _, err := r.m.Store.Update(ctx, r.job.ID, func(j *store.Job) { j.Pgid = 0 }); err != nil {
					t.Fatal(err)
				}
				r.sweep(t)
			}
			if !r.record(t).ReleasedAt.Equal(r.now) || len(r.shutdowns) != 0 {
				t.Fatal("recovery must grant a new idle period")
			}
			r.now = r.now.Add(15*time.Minute - time.Millisecond)
			r.sweep(t)
			if len(r.shutdowns) != 0 {
				t.Fatal("shutdown before idle threshold")
			}
			r.now = r.now.Add(time.Millisecond)
			r.sweep(t)
			if !phase.Terminal() {
				if len(r.shutdowns) != 0 {
					t.Fatal("stopped the device of a job that will run again")
				}
				r.end(t)
				r.sweep(t)
			}
			if !slices.Equal(r.shutdowns, []string{ownedID}) {
				t.Fatal(r.shutdowns)
			}
		})
	}
}

func TestFailedCleanupPersistsAndRetriesAfterIdle(t *testing.T) {
	r := newRig(t)
	r.shutdownError = true
	if err := r.m.Release(context.Background(), r.tools, ownedID); err == nil {
		t.Fatal("expected shutdown failure")
	}
	r.end(t)
	d := r.record(t)
	if d.Settled || d.ReleasedAt.IsZero() || !strings.Contains(d.LastError, "CoreSimulator busy") {
		t.Fatalf("%+v", d)
	}
	// Reopen the database as a new server would; no in-memory ownership is needed.
	if err := r.m.Store.Close(); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(filepath.Join(r.m.DataDir, "eve.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	r.m.Store = st
	r.sweep(t)
	if len(r.shutdowns) != 1 {
		t.Fatal("retry before idle period")
	}
	r.now = r.now.Add(15 * time.Minute)
	r.shutdownError = false
	r.sweep(t)
	if len(r.shutdowns) != 2 || !r.record(t).Settled || r.record(t).LastError != "" {
		t.Fatalf("%v %+v", r.shutdowns, r.record(t))
	}
}

func TestBorrowLeaseSurvivesRestartAndExpiresAtDeadline(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	until, err := r.m.Renew(ctx, strings.ToLower(ownedID), 30*time.Minute)
	if err != nil || !until.Equal(r.now.Add(30*time.Minute)) {
		t.Fatal(until, err)
	}
	if err := r.m.Release(ctx, r.tools, ownedID); err == nil {
		t.Fatal("expected deferred job teardown")
	}
	r.end(t)
	r.now = r.now.Add(30*time.Minute - time.Millisecond)
	// Reopen as a new server; deadlines retain their original value, not a fresh TTL.
	if err := r.m.Store.Close(); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(filepath.Join(r.m.DataDir, "eve.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	r.m = &Manager{Store: st, DataDir: r.m.DataDir, Now: func() time.Time { return r.now }}
	r.sweep(t)
	if len(r.fake.Commands()) != 0 || !r.record(t).LeaseUntil.Equal(until) {
		t.Fatal("borrow lease was lost/reset")
	}
	r.now = r.now.Add(time.Millisecond)
	r.sweep(t)
	if !r.record(t).Settled || len(r.shutdowns) != 1 {
		t.Fatal("expired borrow lease should permit normal cleanup")
	}
	if _, err := r.m.Renew(ctx, ownedID, time.Minute); !errors.Is(err, store.ErrSimulatorSettled) {
		t.Fatal("renew must not promise retention after cleanup settled", err)
	}
}

func TestRenewSetsFreshDeadlineWithoutStackingAndAppliesServerLimit(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	limit := config.Duration(40 * time.Minute)
	r.m.Settings.MaxLeaseDuration = limit
	first, err := r.m.Renew(ctx, ownedID, 30*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.m.Release(ctx, r.tools, ownedID); err == nil {
		t.Fatal("expected deferred job teardown")
	}
	r.end(t)
	r.now = r.now.Add(20 * time.Minute)
	until, err := r.m.Renew(ctx, ownedID, 40*time.Minute)
	if err != nil || !until.Equal(r.now.Add(40*time.Minute)) || !until.After(first) {
		t.Fatal(until, err)
	}
	for _, duration := range []time.Duration{0, -time.Minute, time.Millisecond, 40*time.Minute + time.Second} {
		if _, err := r.m.Renew(ctx, ownedID, duration); err == nil {
			t.Fatal("invalid lease duration accepted", duration)
		}
		if !r.record(t).LeaseUntil.Equal(until) {
			t.Fatal("rejected renewal altered the existing lease")
		}
	}
	// Repeated requests do not accumulate hours beyond the per-request cap.
	again, err := r.m.Renew(ctx, ownedID, 40*time.Minute)
	if err != nil || !again.Equal(until) {
		t.Fatal(again, err)
	}
	if _, err := r.m.Renew(ctx, "2A8D25F8-B2D2-4E62-9CCE-A0A0C764B856", time.Minute); !errors.Is(err, store.ErrNotFound) {
		t.Fatal("must not adopt unknown devices", err)
	}
	r.now = first
	r.sweep(t)
	if len(r.shutdowns) != 0 {
		t.Fatal("renewed device shut down at its original expiry")
	}
	r.now = until
	r.sweep(t)
	if !r.record(t).Settled {
		t.Fatal("renewed lease did not expire at its new deadline")
	}
}

func TestReleaseAlreadyIdleBorrowedDeviceDoesNotAddGrace(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	if _, err := r.m.Renew(ctx, ownedID, 30*time.Minute); err != nil {
		t.Fatal(err)
	}
	if err := r.m.Release(ctx, r.tools, ownedID); err == nil {
		t.Fatal("expected deferred job teardown")
	}
	r.end(t)
	r.now = r.now.Add(20 * time.Minute)
	if err := r.m.ReleaseLease(ctx, ownedID); err != nil {
		t.Fatal(err)
	}
	r.sweep(t)
	if !r.record(t).Settled {
		t.Fatal("already-idle device got another grace period after borrow release")
	}
}

func TestExpiredBorrowLeaseRetainsNormalIdleGrace(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	if _, err := r.m.Renew(ctx, ownedID, time.Minute); err != nil {
		t.Fatal(err)
	}
	if err := r.m.Release(ctx, r.tools, ownedID); err == nil {
		t.Fatal("expected deferred job teardown")
	}
	r.end(t)
	r.now = r.now.Add(time.Minute)
	r.sweep(t)
	if len(r.shutdowns) != 0 {
		t.Fatal("borrow expiry bypassed the job's idle grace")
	}
	// A new agent can acquire again after expiry if cleanup has not already settled.
	until, err := r.m.Renew(ctx, ownedID, 30*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	r.now = r.now.Add(15 * time.Minute)
	r.sweep(t)
	if len(r.shutdowns) != 0 {
		t.Fatal("new borrow lease after expiry was ignored")
	}
	r.now = until
	r.sweep(t)
	if !r.record(t).Settled {
		t.Fatal("new borrow lease did not expire")
	}
}

func TestReleaseBorrowLeaseEarlyPreservesJobAndIdleChecks(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	if _, err := r.m.Renew(ctx, ownedID, 30*time.Minute); err != nil {
		t.Fatal(err)
	}
	if err := r.m.ReleaseLease(ctx, ownedID); err != nil {
		t.Fatal(err)
	}
	r.sweep(t)
	if !r.record(t).ReleasedAt.IsZero() || len(r.fake.Commands()) != 0 {
		t.Fatal("borrow release must not expire the running job lease")
	}
	if _, err := r.m.Renew(ctx, ownedID, 30*time.Minute); err != nil {
		t.Fatal(err)
	}
	if err := r.m.Release(ctx, r.tools, ownedID); err == nil {
		t.Fatal("expected deferred job teardown")
	}
	r.end(t)
	released := r.now
	r.now = r.now.Add(5 * time.Minute)
	if err := r.m.ReleaseLease(ctx, ownedID); err != nil {
		t.Fatal(err)
	}
	r.sweep(t)
	if len(r.shutdowns) != 0 || !r.record(t).ReleasedAt.Equal(released) || !r.record(t).LeaseUntil.IsZero() {
		t.Fatal("borrow release must retain the normal job idle grace")
	}
	r.now = released.Add(15 * time.Minute)
	r.sweep(t)
	if !r.record(t).Settled {
		t.Fatal("early release did not restore normal cleanup")
	}
}

func TestBorrowExpiryNeverExpiresQuietJobLease(t *testing.T) {
	r := newRig(t)
	if _, err := r.m.Renew(context.Background(), ownedID, time.Minute); err != nil {
		t.Fatal(err)
	}
	r.now = r.now.Add(24 * time.Hour)
	r.sweep(t)
	if !r.record(t).ReleasedAt.IsZero() || len(r.fake.Commands()) != 0 {
		t.Fatal("borrow expiry interrupted the Eve job")
	}
}

func TestBorrowLeaseDoesNotDelayCrashRecoveryGrace(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	if _, err := r.m.Renew(ctx, ownedID, 30*time.Minute); err != nil {
		t.Fatal(err)
	}
	if _, _, err := r.m.Store.Transition(ctx, r.job.ID, store.Transition{To: api.StateQueued, Mutate: func(j *store.Job) { j.Pgid = 0 }}); err != nil {
		t.Fatal(err)
	}
	r.sweep(t)
	if !r.record(t).ReleasedAt.Equal(r.now) {
		t.Fatal("recovered job lease must release even during borrowing")
	}
	r.now = r.now.Add(30 * time.Minute)
	r.sweep(t)
	if len(r.shutdowns) != 0 {
		t.Fatal("stopped the device of a job that will run again")
	}
	r.end(t)
	r.sweep(t)
	if !r.record(t).Settled {
		t.Fatal("lease expiry added another idle grace after crash recovery")
	}
}

func TestConfiguredProtectionAndDisabledIdleCleanup(t *testing.T) {
	r := newRig(t)
	r.m.Settings.ProtectedDevices = []string{strings.ToLower(ownedID)}
	if err := r.m.Release(context.Background(), r.tools, ownedID); err == nil {
		t.Fatal("expected configured protection")
	}
	zero := config.Duration(0)
	r.m.Settings = config.SimulatorSettings{IdleTimeout: &zero}
	r.now = r.now.Add(24 * time.Hour)
	r.sweep(t)
	if len(r.fake.Commands()) != 0 {
		t.Fatal("automatic cleanup must be disabled")
	}
	// Disabling the idle fallback does not disable explicit job teardown.
	if err := r.m.Release(context.Background(), r.tools, ownedID); err != nil {
		t.Fatal(err)
	}
	if len(r.shutdowns) != 1 {
		t.Fatal(r.shutdowns)
	}
}

func TestUncertainInventoryFailsClosed(t *testing.T) {
	for _, scenario := range []string{"renamed", "missing", "invalid JSON", "unknown state", "already stopped"} {
		t.Run(scenario, func(t *testing.T) {
			r := newRig(t)
			switch scenario {
			case "renamed":
				r.device.Name = "Human session"
			case "missing":
				r.device.UDID = "6CD831DA-23C4-47FA-A7C8-195406C19DC3"
			case "invalid JSON":
				r.inventoryError = true
			case "unknown state":
				r.device.State = "Creating"
			case "already stopped":
				r.device.State = "Shutdown"
			}
			err := r.m.Release(context.Background(), r.tools, ownedID)
			if scenario == "already stopped" {
				if err != nil || !r.record(t).Settled {
					t.Fatal(err)
				}
			} else if err == nil || r.record(t).Settled {
				t.Fatalf("must retain unresolved ownership: %v", err)
			}
			if len(r.shutdowns) != 0 {
				t.Fatal(r.shutdowns)
			}
		})
	}
}

type runnerFunc func(context.Context, run.Cmd) (run.Result, error)

func (f runnerFunc) Run(ctx context.Context, c run.Cmd) (run.Result, error) { return f(ctx, c) }

func TestCleanupDeadlineAndLeaseSerialization(t *testing.T) {
	r := newRig(t)
	r.m.Settings.ShutdownTimeout = config.Duration(10 * time.Millisecond)
	r.tools.Runner = runnerFunc(func(ctx context.Context, c run.Cmd) (run.Result, error) {
		if c.Args[1] != "shutdown" {
			return r.fake.Run(ctx, c)
		}
		if _, err := r.m.Renew(context.Background(), ownedID, time.Minute); err == nil {
			t.Fatal("renewal must not succeed while shutdown is in flight")
		}
		<-ctx.Done()
		return run.Result{}, ctx.Err()
	})
	started := time.Now()
	if err := r.m.Release(context.Background(), r.tools, ownedID); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	if time.Since(started) > time.Second || r.record(t).Settled {
		t.Fatal("shutdown was not bounded/pending")
	}
	if _, err := r.m.Renew(context.Background(), ownedID, time.Minute); err != nil {
		t.Fatal("cleanup lock leaked", err)
	}
}

func TestJobTeardownWaitsForBriefBorrowLockContention(t *testing.T) {
	r := newRig(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // Job cancellation must not prevent bounded teardown, including lock acquisition.
	unlock, err := r.m.lock(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if unlock != nil {
			unlock()
		}
	})
	done := make(chan error, 1)
	go func() { done <- r.m.Release(ctx, r.tools, ownedID) }()
	select {
	case err := <-done:
		t.Fatal("teardown did not wait for the borrower", err)
	case <-time.After(50 * time.Millisecond):
	}
	if !r.record(t).ReleasedAt.IsZero() || len(r.fake.Commands()) != 0 {
		t.Fatal("teardown acted before acquiring the lifecycle lock")
	}
	unlock()
	unlock = nil
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("teardown did not resume after borrowing released the lock")
	}
	if !r.record(t).Settled || !slices.Equal(r.shutdowns, []string{ownedID}) {
		t.Fatal("brief lock contention deferred cleanup")
	}
}

func TestJobTeardownLockWaitHonoursShutdownDeadline(t *testing.T) {
	r := newRig(t)
	r.m.Settings.ShutdownTimeout = config.Duration(20 * time.Millisecond)
	unlock, err := r.m.lock(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	started := time.Now()
	if err := r.m.Release(context.Background(), r.tools, ownedID); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	if time.Since(started) > time.Second || !r.record(t).ReleasedAt.IsZero() || len(r.fake.Commands()) != 0 {
		t.Fatal("lock wait exceeded the teardown deadline or acted without the lock")
	}
}

// settle runs normal job teardown at r.now, leaving a settled, stopped device.
func (r *rig) settle(t *testing.T) time.Time {
	t.Helper()
	if err := r.m.Release(context.Background(), r.tools, ownedID); err != nil {
		t.Fatal(err)
	}
	if d := r.record(t); !d.Settled || !d.SettledAt.Equal(r.now) {
		t.Fatalf("%+v", d)
	}
	return r.now
}

func (r *rig) listings() int {
	n := 0
	for _, c := range r.fake.Commands() {
		if strings.Contains(c, "simctl list") {
			n++
		}
	}
	return n
}

func TestSettledDeviceIsDeletedOnceAfterDefaultGrace(t *testing.T) {
	r := newRig(t)
	settled := r.settle(t)
	r.end(t)
	r.now = settled.Add(2*time.Hour - time.Millisecond)
	listed := r.listings()
	r.sweep(t)
	if len(r.deletes) != 0 || r.listings() != listed {
		t.Fatal("deleted, or listed devices, before the grace period", r.deletes)
	}
	r.now = settled.Add(2 * time.Hour)
	r.sweep(t)
	if !slices.Equal(r.deletes, []string{ownedID}) || !r.record(t).DeletedAt.Equal(r.now) {
		t.Fatalf("%v %+v", r.deletes, r.record(t))
	}
	// A deleted record is finished: no further inventory or commands.
	commands := len(r.fake.Commands())
	r.now = r.now.Add(48 * time.Hour)
	r.sweep(t)
	if len(r.fake.Commands()) != commands {
		t.Fatal("deleted device was revisited")
	}
	if _, err := r.m.Renew(context.Background(), ownedID, time.Minute); !errors.Is(err, store.ErrSimulatorSettled) {
		t.Fatal("deleted device must not be leasable", err)
	}
}

// The fast-lane CLI migrates eve.db while an older eve serve keeps running: that server settles
// devices without settled_at. The sweep must still delete them, timed from the shutdown.
func TestDeviceSettledByOlderServerIsDeletedAfterGrace(t *testing.T) {
	r := newRig(t)
	settled := r.settle(t)
	r.end(t)
	db, err := sql.Open("sqlite", filepath.Join(r.m.DataDir, "eve.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.Exec(`UPDATE simulators SET settled_at=0`); err != nil {
		t.Fatal(err)
	}
	r.now = settled.Add(time.Hour)
	r.sweep(t)
	if d := r.record(t); len(r.deletes) != 0 || !d.SettledAt.Equal(settled) {
		t.Fatalf("grace must start at the old server's shutdown: %v %+v", r.deletes, d)
	}
	r.now = settled.Add(2 * time.Hour)
	r.sweep(t)
	if !slices.Equal(r.deletes, []string{ownedID}) || !r.record(t).DeletedAt.Equal(r.now) {
		t.Fatalf("%v %+v", r.deletes, r.record(t))
	}
}

func TestDeleteAfterIsConfigurableAndIndependentOfIdleRetry(t *testing.T) {
	r := newRig(t)
	zero, hour := config.Duration(0), config.Duration(time.Hour)
	r.m.Settings = config.SimulatorSettings{IdleTimeout: &zero, DeleteAfter: &hour}
	settled := r.settle(t)
	r.end(t)
	r.now = settled.Add(time.Hour)
	r.sweep(t)
	if !slices.Equal(r.deletes, []string{ownedID}) {
		t.Fatal("deleteAfter must work with idle retries disabled", r.deletes)
	}

	r = newRig(t)
	r.m.Settings = config.SimulatorSettings{DeleteAfter: &zero}
	settled = r.settle(t)
	r.end(t)
	r.now = settled.Add(365 * 24 * time.Hour)
	r.sweep(t)
	if len(r.deletes) != 0 || !r.record(t).DeletedAt.IsZero() {
		t.Fatal("deleteAfter: 0s must keep stopped devices")
	}
}

func TestDeletionKeepsDevicesAdoptedOrChangedAfterCleanup(t *testing.T) {
	for _, scenario := range []string{"booted now", "booted and stopped again", "booted per legacy lastBootedAt", "renamed", "unreadable boot time", "operator protected"} {
		t.Run(scenario, func(t *testing.T) {
			r := newRig(t)
			settled := r.settle(t)
			r.end(t)
			r.now = settled.Add(13 * time.Hour)
			switch scenario {
			case "booted now":
				r.device.State = "Booted"
				r.device.LastUsedAt = settled.Add(time.Hour).Format(time.RFC3339)
			case "booted and stopped again":
				r.device.LastUsedAt = settled.Add(time.Hour).Format(time.RFC3339)
			case "booted per legacy lastBootedAt":
				r.device.LastBootedAt = settled.Add(time.Second).Format(time.RFC3339)
			case "renamed":
				r.device.Name = "Human session"
			case "unreadable boot time":
				r.device.LastUsedAt = "yesterday"
			case "operator protected":
				r.m.Settings.ProtectedDevices = []string{ownedID}
			}
			r.sweep(t) // kept devices are notes, not errors retried every minute
			r.now = r.now.Add(time.Hour)
			r.sweep(t)
			d := r.record(t)
			if len(r.deletes) != 0 || !d.DeletedAt.IsZero() {
				t.Fatalf("deleted a device that is no longer provably Eve's: %+v", d)
			}
			if (scenario == "operator protected") != (d.LastError == "") {
				t.Fatalf("kept reason: %q", d.LastError)
			}
		})
	}
}

func TestDeviceAlreadyGoneEndsLifecycleWithoutCommand(t *testing.T) {
	r := newRig(t)
	settled := r.settle(t)
	r.device = xcode.SimDevice{} // deleted by hand or by another tool
	r.now = settled.Add(2 * time.Hour)
	r.sweep(t)
	if len(r.deletes) != 0 || !r.record(t).DeletedAt.Equal(r.now) {
		t.Fatalf("%v %+v", r.deletes, r.record(t))
	}
}

func TestFailedDeletionIsReportedAndRetried(t *testing.T) {
	r := newRig(t)
	settled := r.settle(t)
	r.end(t)
	r.now = settled.Add(2 * time.Hour)
	r.deleteError = true
	if err := r.m.Sweep(context.Background(), r.tools); err == nil || !strings.Contains(err.Error(), "Unable to delete device") {
		t.Fatal(err)
	}
	if d := r.record(t); !d.DeletedAt.IsZero() || !strings.Contains(d.LastError, "delete deferred") {
		t.Fatalf("%+v", d)
	}
	r.deleteError = false
	r.now = r.now.Add(time.Minute)
	r.sweep(t)
	if d := r.record(t); len(r.deletes) != 2 || d.DeletedAt.IsZero() || d.LastError != "" {
		t.Fatalf("%v %+v", r.deletes, d)
	}
}

func TestPassedJobsDeviceIsDeletedWithoutGrace(t *testing.T) {
	r := newRig(t)
	if _, _, err := r.m.Store.Transition(context.Background(), r.job.ID, store.Transition{To: api.StateSucceeded}); err != nil {
		t.Fatal(err)
	}
	settled := r.settle(t)
	r.now = settled.Add(time.Minute)
	r.sweep(t)
	if !slices.Equal(r.deletes, []string{ownedID}) {
		t.Fatal("a passed job's device has nothing to inspect: delete it at the next sweep", r.deletes)
	}

	r = newRig(t)
	zero := config.Duration(0)
	r.m.Settings = config.SimulatorSettings{DeleteAfter: &zero}
	if _, _, err := r.m.Store.Transition(context.Background(), r.job.ID, store.Transition{To: api.StateSucceeded}); err != nil {
		t.Fatal(err)
	}
	settled = r.settle(t)
	r.now = settled.Add(time.Hour)
	r.sweep(t)
	if len(r.deletes) != 0 {
		t.Fatal("deleteAfter: 0s keeps every device, passed or not")
	}
}

func TestSweepRetiresAWarmDeviceOnlyAfterItSatUnused(t *testing.T) {
	r := newRig(t, true)
	off := config.Duration(0) // else one stays for the next check
	r.m.Settings.PrepareWithin = &off
	r.now = r.now.Add(WarmIdle - time.Minute)
	r.sweep(t)
	if d := r.record(t); len(r.shutdowns) != 0 || d.Warm == "" || d.Settled {
		t.Fatalf("a warm device in recent use stays booted: %v %+v", r.shutdowns, d)
	}
	r.now = r.now.Add(time.Minute)
	r.sweep(t)
	if d := r.record(t); len(r.shutdowns) != 0 || d.Warm == "" {
		t.Fatalf("retired the device of an unfinished job: %v %+v", r.shutdowns, d)
	}
	r.end(t)
	r.sweep(t)
	d := r.record(t)
	if !slices.Equal(r.shutdowns, []string{ownedID}) || d.Warm != "" || !d.Settled || d.ReleasedAt.IsZero() {
		t.Fatalf("an unused warm device must be retired and shut down: %v %+v", r.shutdowns, d)
	}
	r.now = r.now.Add(r.m.Settings.DeleteSettledAfter())
	r.sweep(t)
	if d := r.record(t); !slices.Equal(r.deletes, []string{ownedID}) || d.DeletedAt.IsZero() {
		t.Fatalf("a retired device then follows the usual deletion: %v %+v", r.deletes, d)
	}
}

func TestSweepKeepsABorrowedWarmDevice(t *testing.T) {
	r := newRig(t, true)
	r.now = r.now.Add(WarmIdle)
	if _, err := r.m.Renew(context.Background(), ownedID, 30*time.Minute); err != nil {
		t.Fatal(err)
	}
	r.sweep(t)
	if d := r.record(t); len(r.shutdowns) != 0 || d.Warm == "" {
		t.Fatalf("a borrowed warm device must not be retired: %v %+v", r.shutdowns, d)
	}
}

func TestRetireLeavesAWarmDeviceAnotherCheckHasTaken(t *testing.T) {
	r := newRig(t, true)
	tools := xcode.Tools{Runner: r.fake}
	// The failed check ended; before its deferred Retire ran, another slot's check took the device.
	next, _, err := r.m.Store.CreateJob(context.Background(), store.Job{App: "test", Verb: api.VerbCheck})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := r.m.Store.UseWarmSimulator(context.Background(), ownedID, next.ID, r.now); err != nil || !got {
		t.Fatal(err)
	}
	r.m.Retire(context.Background(), tools, ownedID, r.job.ID)
	if d := r.record(t); len(r.shutdowns) != 0 || d.Warm == "" || d.Settled {
		t.Fatalf("the other check's device was retired under it: %v %+v", r.shutdowns, d)
	}
	r.m.Retire(context.Background(), tools, ownedID, next.ID)
	if d := r.record(t); !slices.Equal(r.shutdowns, []string{ownedID}) || d.Warm != "" {
		t.Fatalf("its own check's Retire must retire it: %v %+v", r.shutdowns, d)
	}
}

// A check that starts during a sweep gets its warm device after the device the sweep is on, not
// after all of them; the next sweep does the rest.
func TestSweepLetsAWaitingCheckInBetweenDevices(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	warm := "3A8D25F8-B2D2-4E62-9CCE-A0A0C764B856"
	devices := map[string]xcode.SimDevice{warm: {UDID: warm, Name: "eve-warm-x", State: "Booted"}}
	if err := r.m.Store.RegisterWarmSimulator(ctx, warm, "eve-warm-x", r.job.ID, "iPhone iOS", r.now); err != nil {
		t.Fatal(err)
	}
	if _, _, err := r.m.Store.Transition(ctx, r.job.ID, store.Transition{To: api.StateSucceeded}); err != nil {
		t.Fatal(err)
	}
	// The rig's own device, and two more, are settled and due for deletion.
	due := []string{ownedID, "4A8D25F8-B2D2-4E62-9CCE-A0A0C764B856", "5A8D25F8-B2D2-4E62-9CCE-A0A0C764B856"}
	for i, id := range due {
		name := r.device.Name
		if i > 0 {
			name = "eve-due-" + id
			if err := r.m.Store.RegisterSimulator(ctx, id, name, r.job.ID); err != nil {
				t.Fatal(err)
			}
		}
		devices[id] = xcode.SimDevice{UDID: id, Name: name, State: "Shutdown"}
		if err := r.m.Store.ReleaseSimulator(ctx, id, r.now); err != nil {
			t.Fatal(err)
		}
		if err := r.m.Store.SimulatorCleanup(ctx, id, true, "", r.now); err != nil {
			t.Fatal(err)
		}
	}
	check, _, err := r.m.Store.CreateJob(ctx, store.Job{App: "test", Verb: api.VerbCheck})
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	deletes := 0
	got := make(chan string, 1)
	r.tools = xcode.Tools{Runner: &run.Fake{Handler: func(c run.Cmd) (string, int, error) {
		if c.Name == "/usr/bin/plutil" {
			return `{}`, 0, nil
		}
		switch c.Args[1] {
		case "list":
			mu.Lock()
			defer mu.Unlock()
			var ds []xcode.SimDevice
			for _, d := range devices {
				ds = append(ds, d)
			}
			b, _ := json.Marshal(map[string]any{"devices": map[string]any{"iOS": ds}})
			return string(b), 0, nil
		case "delete":
			mu.Lock()
			deletes++
			first := deletes == 1
			delete(devices, c.Args[2])
			mu.Unlock()
			if first { // a check starts now, and waits for the lock before the delete ends
				go func() {
					id, _, err := r.m.Warm(ctx, r.tools, "iPhone", "iOS", check.ID)
					if err != nil {
						t.Error(err)
					}
					got <- id
				}()
				for end := time.Now().Add(5 * time.Second); waiting.Load() == 0 && time.Now().Before(end); {
					time.Sleep(time.Millisecond)
				}
			}
		}
		return "", 0, nil
	}}}
	r.sweep(t)
	if id := <-got; id != warm {
		t.Fatalf("the check got %s, want the warm device", id)
	}
	if deletes != 1 {
		t.Fatalf("the sweep deleted %d devices while a check waited, want 1", deletes)
	}
	r.sweep(t)
	if _, kept := devices[warm]; deletes != len(due) || !kept {
		t.Fatalf("after the next sweep: %d deletes, devices %v", deletes, devices)
	}
}

// A device belongs to a check or to cleanup, decided by one statement each: neither can take it
// from the other, lock or no lock.
func TestAWarmDeviceGoesToACheckOrToCleanupNeverBoth(t *testing.T) {
	r := newRig(t, true)
	ctx := context.Background()
	if ok, err := r.m.Store.RetireWarmSimulator(ctx, ownedID, "", r.now); err != nil || ok {
		t.Fatal("cleanup took an unfinished job's device", err)
	}
	r.end(t)
	if ok, err := r.m.Store.RetireWarmSimulator(ctx, ownedID, "", r.now); err != nil || !ok {
		t.Fatal("cleanup must get an ended job's device", err)
	}
	if ok, err := r.m.Store.UseWarmSimulator(ctx, ownedID, r.job.ID, r.now); err != nil || ok {
		t.Fatal("a check got a retired device", err)
	}
}
