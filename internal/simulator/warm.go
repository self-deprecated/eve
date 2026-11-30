package simulator

import (
	"context"
	"errors"
	"fmt"
	"strings"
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
	WarmIdle = 6 * time.Hour // unused this long, a warm device is retired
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
		if d.Warm != key || d.Settled || !d.DeletedAt.IsZero() {
			continue
		}
		if err := m.reuse(ctx, tools, d); err != nil {
			if ctx.Err() != nil {
				return "", "", ctx.Err()
			}
			m.retire(ctx, tools, d)
			note = "replaced the warm Simulator (" + err.Error() + ") with a new one"
			continue
		}
		if err := m.Store.UseWarmSimulator(ctx, d.UDID, job, m.now()); err != nil {
			return "", "", err
		}
		return d.UDID, fmt.Sprintf("reset the warm Simulator (check %d on it)", d.Uses+1), nil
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
		m.retire(ctx, tools, store.Simulator{UDID: id, Name: name, JobID: job, Warm: key})
		return "", "", err
	}
	return id, note, nil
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

// Retire stops sharing a warm device after a check that may have left it broken: the next
// check gets a new one.
func (m *Manager) Retire(ctx context.Context, tools xcode.Tools, id string) {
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
		if d.UDID == id && d.Warm != "" {
			m.retire(ctx, tools, d)
		}
	}
}

// retire releases d into the per-job lifecycle and shuts it down now when it can; otherwise the
// sweep does, as for any released device. The caller holds the lifecycle lock.
func (m *Manager) retire(ctx context.Context, tools xcode.Tools, d store.Simulator) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), m.Settings.ShutdownWithin())
	defer cancel()
	now := m.now()
	if err := m.Store.RetireWarmSimulator(ctx, d.UDID, now); err != nil {
		return
	}
	d.Warm, d.ReleasedAt = "", now
	_ = m.shutdown(ctx, tools, d)
}

// sweepWarm retires a warm device nobody has used for WarmIdle. The caller holds the host lock
// and the lifecycle lock, so no check is using it.
func (m *Manager) sweepWarm(ctx context.Context, tools xcode.Tools, d store.Simulator) {
	if m.now().Sub(d.UsedAt) >= WarmIdle && !m.protected(d) {
		m.retire(ctx, tools, d)
	}
}
