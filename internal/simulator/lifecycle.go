// Package simulator manages only devices Eve created and durably registered before boot.
// Callers hold the Eve worker lock during Release/Sweep; a separate lifecycle lock serializes
// borrow-lease changes against shutdown. Other clients must renew before borrowing a device.
package simulator

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"github.com/self-deprecated/eve/internal/api"
	"github.com/self-deprecated/eve/internal/config"
	"github.com/self-deprecated/eve/internal/flock"
	"github.com/self-deprecated/eve/internal/store"
	"github.com/self-deprecated/eve/internal/xcode"
)

type Manager struct {
	Store    *store.Store
	DataDir  string
	Settings config.SimulatorSettings
	Now      func() time.Time
}

func (m *Manager) now() time.Time {
	if m.Now != nil {
		return m.Now()
	}
	return time.Now()
}

// waiting counts this process's callers waiting for the lifecycle lock: checks that want a
// device, mostly. A sweep that sees one stops after the device it is on.
var waiting atomic.Int32

func (m *Manager) lock(ctx context.Context, wait bool) (func(), error) {
	f, err := os.OpenFile(filepath.Join(m.DataDir, "simulators.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if wait {
		waiting.Add(1)
		err = flock.LockContext(ctx, f)
		waiting.Add(-1)
	} else {
		err = flock.Lock(f, false)
	}
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("simulator lifecycle busy: %w", err)
	}
	return func() { _ = flock.Unlock(f); _ = f.Close() }, nil
}

// Renew acquires or renews a finite borrow lease from now, never by adding to its old expiry.
// Excessive durations fail rather than silently granting less time than the caller requested.
func (m *Manager) Renew(ctx context.Context, id string, duration time.Duration) (time.Time, error) {
	if duration < time.Second {
		return time.Time{}, errors.New("lease duration must be at least 1s; use --for, e.g. --for 30m")
	}
	if duration > m.Settings.LeaseLimit() {
		return time.Time{}, fmt.Errorf("requested lease %s exceeds simulators.maxLeaseDuration (%s)", duration, m.Settings.LeaseLimit())
	}
	unlock, err := m.lock(ctx, false)
	if err != nil {
		return time.Time{}, err
	}
	defer unlock()
	until := m.now().Add(duration).UTC().Truncate(time.Millisecond)
	if err := m.Store.RenewSimulator(ctx, strings.ToUpper(id), until); err != nil {
		return time.Time{}, err
	}
	return until, nil
}

// ReleaseLease ends borrowing early. It never boots, shuts down or adopts a device, or
// overrides a running Eve job. Cleanup resumes under the usual idle and ownership checks.
func (m *Manager) ReleaseLease(ctx context.Context, id string) error {
	unlock, err := m.lock(ctx, false)
	if err != nil {
		return err
	}
	defer unlock()
	return m.Store.ReleaseSimulatorLease(ctx, strings.ToUpper(id))
}

// Release attempts teardown even after cancellation, under its own bounded context.
// It never masks the job outcome. A failed shutdown remains pending for Sweep.
func (m *Manager) Release(ctx context.Context, tools xcode.Tools, id string) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), m.Settings.ShutdownWithin())
	defer cancel()
	unlock, err := m.lock(ctx, true)
	if err != nil {
		return err
	}
	defer unlock()
	if err := m.Store.ReleaseSimulator(ctx, id, m.now()); err != nil {
		return err
	}
	ds, err := m.Store.Simulators(ctx)
	if err != nil {
		return err
	}
	for _, d := range ds {
		if d.UDID == id {
			return m.shutdown(ctx, tools, d, d.JobID)
		}
	}
	return store.ErrNotFound
}

// Sweep retries released leases, and releases crash leases only after queue recovery has
// cleared their process group and requeued/finished the job. It then deletes settled devices
// whose deleteAfter grace period has passed, and those of jobs that succeeded straight away:
// nobody needs to inspect a passing run's device. The caller holds the host lock, so `eve run`
// is not running; the server's jobs may start, run and end during a sweep. It stops no device an
// unfinished job names: unused reads the record again right before each command, and a warm
// device is retired, in one statement, only once its job has ended. A check that waits for the
// lifecycle lock gets it after the device the sweep is on; the next sweep does the rest.
func (m *Manager) Sweep(ctx context.Context, tools xcode.Tools) error {
	idle, keep := m.Settings.IdleAfter(), m.Settings.DeleteSettledAfter()
	if idle <= 0 && keep <= 0 {
		return nil
	}
	tools.OnStart = nil // cleanup must not overwrite any job's process group
	unlock, err := m.lock(ctx, false)
	if err != nil {
		return err
	}
	defer unlock()
	if keep > 0 {
		if _, err := m.Store.RepairSettledAt(ctx); err != nil {
			return fmt.Errorf("repair settled times: %w", err)
		}
	}
	ds, err := m.Store.Simulators(ctx)
	if err != nil {
		return err
	}
	var errs []error
	var inventory []xcode.SimDevice // fetched once, only when a settled device is due
	acted := false                  // each sweep handles at least one device, however busy the server
	for _, d := range ds {
		if ctx.Err() != nil {
			return errors.Join(append(errs, ctx.Err())...)
		}
		if acted && waiting.Load() > 0 {
			break
		}
		if !d.DeletedAt.IsZero() {
			continue
		}
		if d.Warm != "" {
			acted = m.sweepWarm(ctx, tools, d, ds) || acted
			continue
		}
		if d.Settled {
			if keep <= 0 || d.SettledAt.IsZero() || m.protected(d) {
				continue
			}
			if m.now().Sub(d.SettledAt) < keep {
				if j, err := m.Store.Get(ctx, d.JobID); err != nil || j.State != api.StateSucceeded {
					continue
				}
			}
			if inventory == nil {
				list, cancel := context.WithTimeout(ctx, m.Settings.ShutdownWithin())
				inventory, err = tools.Simulators(list)
				cancel()
				if err != nil {
					return errors.Join(append(errs, fmt.Errorf("simulator inventory: %w", err))...)
				}
			}
			acted = true
			if err := m.delete(ctx, tools, d, inventory); err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", d.UDID, err))
			}
			continue
		}
		if idle <= 0 {
			continue
		}
		if d.ReleasedAt.IsZero() {
			j, err := m.Store.Get(ctx, d.JobID)
			if err != nil {
				errs = append(errs, err)
				continue
			}
			// Terminal jobs may retain a stale pgid after cancellation/interruption. Execution
			// has stopped under the host lock, so that bookkeeping must not pin their lease.
			if !j.State.Terminal() && (j.Pgid > 1 || j.State != api.StateQueued) {
				continue
			}
			// Start a fresh grace period on recovery; timestamps/CPU never expire live leases.
			if err := m.Store.ReleaseSimulator(ctx, d.UDID, m.now()); err != nil {
				errs = append(errs, err)
			}
			continue
		}
		if m.protected(d) {
			continue
		}
		if m.now().Sub(d.ReleasedAt) < idle || m.unused(ctx, d.UDID, "") != nil {
			continue
		}
		acted = true
		attempt, cancel := context.WithTimeout(ctx, m.Settings.ShutdownWithin())
		err := m.shutdown(attempt, tools, d, "")
		cancel()
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", d.UDID, err))
		}
	}
	return errors.Join(errs...)
}

// unused reads device id's record afresh and says why it must not be shut down or deleted, if so.
// job is the one it is stopped for, which may still be unfinished; empty for the sweep.
func (m *Manager) unused(ctx context.Context, id, job string) error {
	ds, err := m.Store.Simulators(ctx)
	if err != nil {
		return err
	}
	for _, d := range ds {
		if d.UDID != id {
			continue
		}
		if d.Warm != "" || !d.DeletedAt.IsZero() || m.protected(d) {
			return errors.New("device is warm, deleted or protected")
		}
		if j, err := m.Store.Get(ctx, d.JobID); err != nil {
			return err
		} else if d.JobID != job && !j.State.Terminal() {
			return fmt.Errorf("unfinished job %s has the device", d.JobID)
		}
		return nil
	}
	return store.ErrNotFound
}

func (m *Manager) shutdown(ctx context.Context, tools xcode.Tools, d store.Simulator, job string) (err error) {
	if d.Settled {
		return nil
	}
	// Cleanup must not overwrite the job's process group (including after a terminal result).
	tools.OnStart = nil
	defer func() {
		detail := ""
		if err != nil {
			detail = err.Error()
		}
		record, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		err = errors.Join(err, m.Store.SimulatorCleanup(record, d.UDID, err == nil, detail, m.now()))
	}()
	if d.ReleasedAt.IsZero() {
		return errors.New("job still holds Simulator lease")
	}
	if m.protected(d) {
		if d.LeaseUntil.After(m.now()) {
			return fmt.Errorf("borrow lease valid until %s; shutdown deferred", d.LeaseUntil.Format(time.RFC3339Nano))
		}
		return errors.New("operator/legacy protection; shutdown deferred")
	}
	devices, err := tools.Simulators(ctx)
	if err != nil {
		return err
	}
	for _, actual := range devices {
		if !strings.EqualFold(actual.UDID, d.UDID) {
			continue
		}
		if actual.Name != d.Name {
			return errors.New("device renamed; ownership needs operator review")
		}
		switch actual.State {
		case "Shutdown":
			return nil
		case "Booted", "Booting":
			if err := m.unused(ctx, d.UDID, job); err != nil {
				return err
			}
			return tools.ShutdownSimulator(ctx, d.UDID)
		default:
			return fmt.Errorf("device state %q; shutdown deferred", actual.State)
		}
	}
	return errors.New("device missing from inventory; ownership needs operator review")
}

// delete removes a settled device only while it is provably still Eve's: same UDID and exact
// name, stopped, and not booted since Eve shut it down. A later boot means a person or another
// workflow adopted it; such devices, and renamed ones, are kept and noted, never retried as
// errors. A device already gone from the inventory ends its lifecycle without a command.
func (m *Manager) delete(ctx context.Context, tools xcode.Tools, d store.Simulator, inventory []xcode.SimDevice) error {
	record := func(deleted bool, detail string) error {
		rec, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		return m.Store.SimulatorDeletion(rec, d.UDID, deleted, detail, m.now())
	}
	for _, actual := range inventory {
		if !strings.EqualFold(actual.UDID, d.UDID) {
			continue
		}
		if actual.Name != d.Name {
			return record(false, "device renamed after cleanup; kept for operator review")
		}
		if actual.State != "Shutdown" {
			return record(false, fmt.Sprintf("device %s after cleanup; kept for its new user", strings.ToLower(actual.State)))
		}
		// Eve's own boot precedes settling; any later boot means someone else used the device.
		booted, err := actual.LastBoot()
		if err != nil {
			return record(false, err.Error()+"; kept for operator review")
		}
		if booted.After(d.SettledAt) {
			return record(false, "booted after cleanup; kept for its new user")
		}
		if err := m.unused(ctx, d.UDID, ""); err != nil {
			return nil // the next sweep looks again
		}
		del, cancel := context.WithTimeout(ctx, m.Settings.ShutdownWithin())
		err = tools.DeleteSimulator(del, d.UDID)
		cancel()
		if err != nil {
			return errors.Join(err, record(false, "delete deferred: "+err.Error()))
		}
		return record(true, "")
	}
	return record(true, "")
}

func (m *Manager) protected(d store.Simulator) bool {
	if d.LegacyProtected || d.LeaseUntil.After(m.now()) {
		return true
	}
	for _, id := range m.Settings.ProtectedDevices {
		if strings.EqualFold(id, d.UDID) {
			return true
		}
	}
	return false
}
