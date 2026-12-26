package simulator

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/self-deprecated/eve/internal/store"
	"github.com/self-deprecated/eve/internal/xcode"
)

// A warm device is shared by checks on one device type and runtime (docs/design.md §6.5).
// It stays booted between them and is reset instead of replaced: a new device's first boot
// spends about a minute of most of the build Mac's cores on iOS's own setup, alongside the
// check's compile. Retired devices follow the per-job lifecycle: shut down, then deleted.
const (
	WarmUses = 50            // checks before a warm device is replaced, so drift cannot build up
	WarmIdle = 6 * time.Hour // unused this long, a warm device is retired, but see keep
)

// Warm returns the booted device for deviceType and runtime, reset for job, and a note saying
// how it was got. A device that cannot be reused is retired and replaced with a new one, which
// is registered before it boots.
func (m *Manager) Warm(ctx context.Context, tools xcode.Tools, deviceType, runtime, job string) (id, note string, err error) {
	key := deviceType + " " + runtime
	unlock, err := m.lock(ctx, true)
	if err != nil {
		return "", "", err
	}
	defer unlock()
	ds, err := m.Store.Simulators(ctx)
	if err != nil {
		return "", "", err
	}
	note = "booted a new Simulator"
	for _, d := range ds {
		if d.Warm != key || d.Settled || !d.DeletedAt.IsZero() || m.inUse(ctx, d, job) {
			continue
		}
		if err := m.reuse(ctx, tools, d); err != nil {
			if ctx.Err() != nil {
				return "", "", ctx.Err()
			}
			m.retire(ctx, tools, d, job)
			note = "replaced the warm Simulator (" + err.Error() + ") with a new one"
			continue
		}
		if got, err := m.Store.UseWarmSimulator(ctx, d.UDID, job, m.now()); err != nil {
			return "", "", err
		} else if !got {
			continue // retired meanwhile
		}
		if d.Uses == 0 && !d.PreparedAt.IsZero() {
			return d.UDID, "took the Simulator prepared while eve was idle", nil
		}
		return d.UDID, fmt.Sprintf("reset the warm Simulator (check %d on it)", d.Uses+1), nil
	}
	// A device being prepared for another kind of check would compete with this one's boot.
	var stopping sync.WaitGroup
	defer stopping.Wait() // under the lifecycle lock; it takes less time than a boot
	for _, d := range ds {
		if d.Warm != "" && d.Warm != key && m.now().Sub(d.PreparedAt) < idleLimit && !m.inUse(ctx, d, job) {
			stopping.Go(func() { m.abandon(ctx, tools, d) })
		}
	}
	name := xcode.SimulatorPrefix + "warm-" + job
	id, err = tools.CreateSimulator(ctx, name, deviceType, runtime)
	if err != nil {
		return "", "", err
	}
	// Register before boot: a crash or failed database write must never leave an untracked
	// booted device. A create/register gap leaves only a stopped device for manual review.
	if err := m.Store.RegisterWarmSimulator(ctx, id, name, job, key, m.now()); err != nil {
		return "", "", err
	}
	if err := tools.BootSimulator(ctx, id); err != nil {
		m.retire(ctx, tools, store.Simulator{UDID: id, Name: name, JobID: job, Warm: key}, job)
		return "", "", err
	}
	return id, note, nil
}

// inUse reports whether another unfinished job has warm device d: checks run side by side, each
// on a warm device of its own, so the shared pool grows to as many as run at once. A job that was
// requeued after a restart keeps its device, and gets it back when it runs.
func (m *Manager) inUse(ctx context.Context, d store.Simulator, job string) bool {
	if d.JobID == job {
		return false
	}
	j, err := m.Store.Get(ctx, d.JobID)
	return err == nil && !j.State.Terminal()
}

// reuse readies d for another check, or says why it cannot be.
func (m *Manager) reuse(ctx context.Context, tools xcode.Tools, d store.Simulator) error {
	switch {
	case m.protected(d):
		return errors.New("borrowed or protected")
	case d.Uses >= WarmUses:
		return fmt.Errorf("used for %d checks", d.Uses)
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
			return errors.New("device renamed")
		}
		if actual.State != "Shutdown" {
			// Out of the background it was booted in, also if the server that did so crashed.
			if err := tools.SetSimulatorBackground(ctx, d.UDID, false); err != nil && !d.PreparedAt.IsZero() {
				return err
			}
		}
		if !d.PreparedAt.IsZero() {
			limit := m.bootLeft(d)
			if actual.State == "Shutdown" { // the build Mac restarted: this boot is a new one
				limit = bootLimit
			}
			if err := tools.AwaitBoot(ctx, d.UDID, limit); err != nil {
				return err
			}
			if d.Uses == 0 {
				return nil // nothing to reset
			}
			actual.State = "Booted"
		}
		switch actual.State {
		case "Booted":
		case "Shutdown": // e.g. after the build Mac restarted; a later boot is quicker than the first
			if err := tools.BootSimulator(ctx, d.UDID); err != nil {
				return err
			}
		default:
			return fmt.Errorf("device state %q", actual.State)
		}
		reset, cancel := context.WithTimeout(ctx, 2*time.Minute)
		defer cancel()
		return tools.ResetSimulator(reset, d.UDID)
	}
	return errors.New("device missing from inventory")
}

// Retire stops sharing a warm device after job's check may have left it broken: the next check
// gets a new one. By the time it runs, another slot's check may already have taken the device
// (job ended first); then it is that check's, and this leaves it alone.
func (m *Manager) Retire(ctx context.Context, tools xcode.Tools, id, job string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), m.Settings.ShutdownWithin())
	defer cancel()
	unlock, err := m.lock(ctx, true)
	if err != nil {
		return
	}
	defer unlock()
	ds, err := m.Store.Simulators(ctx)
	if err != nil {
		return
	}
	for _, d := range ds {
		if d.UDID == id && d.Warm != "" && d.JobID == job {
			m.retire(ctx, tools, d, job)
		}
	}
}

// retire releases d into the per-job lifecycle and shuts it down now when it can; otherwise the
// sweep does, as for any released device. It leaves d alone, and reports false, while an
// unfinished job other than job has it. The caller holds the lifecycle lock.
func (m *Manager) retire(ctx context.Context, tools xcode.Tools, d store.Simulator, job string) bool {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), m.Settings.ShutdownWithin())
	defer cancel()
	now := m.now()
	if ok, err := m.Store.RetireWarmSimulator(ctx, d.UDID, job, now); err != nil || !ok {
		return false
	}
	d.Warm, d.ReleasedAt = "", now
	_ = m.shutdown(ctx, tools, d, job)
	return true
}

// sweepWarm retires a warm device nobody has used for WarmIdle, and one prepared for a check that
// did not come in time, unless its latest check is still unfinished or it is kept for the next
// one. It reports whether it did.
func (m *Manager) sweepWarm(ctx context.Context, tools xcode.Tools, d store.Simulator, all []store.Simulator) bool {
	due := m.now().Sub(lastTouched(d)) >= WarmIdle || !d.PreparedAt.IsZero() && !m.expected(all)
	if !due || m.protected(d) || m.keep(ctx, tools, d, all) {
		return false
	}
	return m.retire(ctx, tools, d, "")
}
