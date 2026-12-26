package simulator

import (
	"context"
	"strings"
	"time"

	"github.com/self-deprecated/eve/internal/store"
	"github.com/self-deprecated/eve/internal/xcode"
)

const (
	bootLimit   = 4 * time.Minute        // a check that takes over a boot gives it up after this
	idleLimit   = 10 * time.Minute       // the same while nobody waits: in the background it is slower
	settleTime  = 2 * time.Minute        // after a boot, until iOS's own setup is over
	prepareLook = 500 * time.Millisecond // how often a preparation looks whether a check has the device
)

// WhileIdle readies the build Mac for the next check while no job is queued or running: first the
// dyld shared cache of the runtime that check will use, then its device, never both at once, as a
// cache takes many times longer to build beside a Simulator that boots without it. It reports false
// if it is worth looking again in a while; say hears what it does.
func (m *Manager) WhileIdle(ctx context.Context, tools xcode.Tools, say func(string)) (done bool, err error) {
	tools.OnStart = nil // no job's process group
	if jobs, err := m.active(ctx); err != nil || len(jobs) > 0 {
		return false, err
	}
	ds, err := m.Store.Simulators(ctx)
	if err != nil || len(ds) == 0 { // no check uses Simulators here
		return true, err
	}
	look, stop := context.WithTimeout(ctx, time.Minute)
	runtimes, err := tools.Runtimes(look)
	late := look.Err() != nil
	stop()
	if err != nil {
		return !late, err // a Mac too busy to answer will have time later
	}
	deviceType, runtime, err := nextDevice(runtimes, lastChecked(ds))
	if err != nil {
		return true, err
	}
	m.EnsureCache(ctx, tools, runtimes, runtime, say)
	if missing, err := tools.DyldCacheMissing(ctx, runtimes, runtime); err == nil && missing {
		return true, ctx.Err() // nobody waits for a device that takes minutes to boot without it
	}
	note, done, err := m.prepare(ctx, tools, deviceType, runtime)
	if note != "" {
		say(note)
	}
	return done, err
}

// nextDevice is the device type and runtime that a check like the one that used last would pick now;
// what checks pick by default if none is known.
func nextDevice(runtimes []xcode.SimRuntime, last store.Simulator) (deviceType, runtime string, err error) {
	want := ""
	used, _, _ := strings.Cut(last.Kind, " ")
	for _, r := range runtimes {
		for _, t := range r.DeviceTypes {
			if t.Identifier == used {
				want = t.Name
			}
		}
	}
	runtime, deviceType, err = xcode.PickSimulator(runtimes, want)
	return deviceType, runtime, err
}

// prepare boots the warm device that the next check will want, while no job is queued or running,
// and makes it first if there is none, if a check used one recently enough (docs/design.md §6.5).
// The device is recorded before it boots, so a check that arrives takes over the boot in progress
// by the usual way (Warm). Any other job goes before the boot, which is in the background band, and
// is no more in its way than the warm device that stays booted after every check.
//
// The lifecycle lock is held for one simctl command at a time and never during the boot. note says
// what was done, if anything; done is false if it is worth looking again in a while.
func (m *Manager) prepare(ctx context.Context, tools xcode.Tools, deviceType, runtime string) (note string, done bool, err error) {
	for {
		d, next, err := m.choose(ctx, tools, deviceType, runtime)
		switch {
		case err != nil || next == nothingToDo:
			return "", true, err
		case next == lookLater:
			return "", false, nil
		case next == bootIt:
			return m.bringUp(ctx, tools, d)
		}
	}
}

type step int

const (
	nothingToDo step = iota
	lookLater
	chooseAgain // a device was retired
	bootIt
)

// choose picks the device to prepare as Warm would for a check on deviceType and runtime, or makes it.
func (m *Manager) choose(ctx context.Context, tools xcode.Tools, deviceType, runtime string) (store.Simulator, step, error) {
	none := store.Simulator{}
	unlock, err := m.lock(ctx, true)
	if err != nil {
		return none, nothingToDo, err
	}
	defer unlock()
	if jobs, err := m.active(ctx); err != nil || len(jobs) > 0 {
		return none, lookLater, err
	}
	ds, err := m.Store.Simulators(ctx)
	if err != nil {
		return none, nothingToDo, err
	}
	if !m.expected(ds) {
		return none, nothingToDo, nil
	}
	if tools.Strain(ctx) != "" {
		return none, lookLater, nil
	}
	devices, err := tools.Simulators(ctx)
	if err != nil {
		return none, nothingToDo, err
	}
	stateOf := func(d store.Simulator) string {
		for _, actual := range devices {
			if strings.EqualFold(actual.UDID, d.UDID) && actual.Name == d.Name {
				return actual.State
			}
		}
		return ""
	}
	for _, d := range ds {
		// One that eve could not shut down yet: never another beside it, on a Mac in trouble perhaps.
		if s := stateOf(d); d.Warm == "" && !d.Settled && !m.protected(d) && s != "" && s != "Shutdown" {
			return none, lookLater, nil
		}
	}
	var candidates []store.Simulator
	for _, d := range ds {
		if d.Warm == "" {
			continue
		}
		if !d.PreparedAt.IsZero() { // one at a time, whatever it is for
			candidates = []store.Simulator{d}
			break
		}
		if d.Warm == deviceType+" "+runtime {
			candidates = append(candidates, d)
		}
	}
	if len(candidates) > 0 {
		d := candidates[0]
		if m.protected(d) {
			return none, nothingToDo, nil // it may be free again by the next check
		}
		state := stateOf(d)
		switch {
		case state == "" || d.Uses >= WarmUses:
			if !m.retire(ctx, tools, d, "") {
				return none, nothingToDo, nil
			}
			return none, chooseAgain, nil
		case state == "Shutdown":
			d.PreparedAt = m.now()
			if err := m.Store.SetSimulatorPrepared(ctx, d.UDID, d.PreparedAt); err != nil {
				return none, nothingToDo, err
			}
			return d, bootIt, m.begin(ctx, tools, d)
		case m.now().Sub(d.PreparedAt) < idleLimit: // an earlier server began it
			return d, bootIt, tools.SetSimulatorBackground(ctx, d.UDID, true)
		}
		return none, nothingToDo, nil
	}
	last := lastChecked(ds)
	d := store.Simulator{Name: xcode.SimulatorPrefix + "warm-after-" + last.JobID, JobID: last.JobID, Warm: deviceType + " " + runtime, PreparedAt: m.now()}
	if d.UDID, err = tools.CreateSimulator(ctx, d.Name, deviceType, runtime); err != nil {
		return none, nothingToDo, err
	}
	// Even if the server is stopping: an unrecorded device would be nobody's.
	if err := m.Store.RegisterPreparedSimulator(context.WithoutCancel(ctx), d.UDID, d.Name, d.JobID, d.Warm, d.PreparedAt); err != nil {
		return none, nothingToDo, err
	}
	return d, bootIt, m.begin(ctx, tools, d)
}

// begin starts to boot d in the background band, so that a job that comes meanwhile goes first, or
// not at all. It holds the lifecycle lock, as choose does, so that no check has taken d yet.
func (m *Manager) begin(ctx context.Context, tools xcode.Tools, d store.Simulator) error {
	start, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	err := tools.StartSimulator(start, d.UDID)
	if err == nil {
		err = tools.SetSimulatorBackground(start, d.UDID, true)
	}
	if err != nil && ctx.Err() == nil {
		m.retire(ctx, tools, d, "")
	}
	return err
}

// bringUp stays with the boot of d until it has booted and settled, or a check has taken it. It
// returns what prepare does.
func (m *Manager) bringUp(ctx context.Context, tools xcode.Tools, d store.Simulator) (string, bool, error) {
	boot, stop := context.WithCancel(ctx)
	booted, exited := make(chan error, 1), make(chan struct{})
	go func() {
		defer close(exited)
		booted <- tools.AwaitBoot(boot, d.UDID, idleLimit)
	}()
	defer func() {
		stop()
		<-exited
		// Whoever has it now. If this fails, the next check does it, or does without the device; so
		// also if the server stops, as the boot may go on beside the next server's jobs.
		if ctx.Err() == nil {
			_ = tools.SetSimulatorBackground(ctx, d.UDID, false)
		}
	}()
	look := time.NewTicker(prepareLook)
	defer look.Stop()
	var ready time.Time
	for {
		select {
		case <-ctx.Done():
			return "", true, ctx.Err()
		case err := <-booted:
			if err != nil && ctx.Err() == nil {
				m.giveUp(ctx, tools, d)
				return "", true, err
			}
			ready = m.now()
		case <-look.C:
		}
		ds, err := m.Store.Simulators(ctx)
		switch {
		case err != nil:
			return "", true, err
		case !m.untaken(ds, d):
			return "the Simulator being prepared was taken over", true, nil
		case !ready.IsZero() && m.now().Sub(ready) >= settleTime:
			return "prepared a Simulator for the next check", true, nil
		}
	}
}

// giveUp retires device d, which did not boot, unless a check has it, which sees for itself.
func (m *Manager) giveUp(ctx context.Context, tools xcode.Tools, d store.Simulator) {
	unlock, err := m.lock(ctx, true)
	if err != nil {
		return
	}
	defer unlock()
	if ds, err := m.Store.Simulators(ctx); err == nil && m.untaken(ds, d) {
		m.retire(ctx, tools, d, "")
	}
}

// untaken reports whether d is still being prepared, for no check in particular.
func (m *Manager) untaken(ds []store.Simulator, d store.Simulator) bool {
	for _, cur := range ds {
		if cur.UDID == d.UDID {
			return cur.Warm != "" && cur.JobID == d.JobID && !cur.PreparedAt.IsZero() && !m.protected(cur)
		}
	}
	return false
}

// active lists the jobs that are queued or running, `eve run`'s included; parked ones only wait.
func (m *Manager) active(ctx context.Context) ([]store.Job, error) {
	jobs, err := m.Store.Unfinished(ctx)
	out := jobs[:0]
	for _, j := range jobs {
		if !j.State.Parked() {
			out = append(out, j)
		}
	}
	return out, err
}

// bootLeft is how long a check waits for a prepared device.
func (m *Manager) bootLeft(d store.Simulator) time.Duration {
	return max(bootLimit-m.now().Sub(d.PreparedAt), bootLimit/2)
}

// keep reports whether d, unused for WarmIdle, stays for the next check: the latest warm device
// does while a check used one within simulators.prepareWithin, if that is set longer than WarmIdle, and
// this Mac has memory to spare.
func (m *Manager) keep(ctx context.Context, tools xcode.Tools, d store.Simulator, all []store.Simulator) bool {
	if m.Settings.PrepareFor() <= WarmIdle || !m.expected(all) {
		return false
	}
	for _, o := range all {
		if o.Warm != "" && lastTouched(o).After(lastTouched(d)) {
			return false
		}
	}
	return tools.Strain(ctx) == ""
}

// expected reports whether a check used a warm device recently enough to expect another.
func (m *Manager) expected(all []store.Simulator) bool {
	last := lastChecked(all)
	return last.Kind != "" && m.now().Sub(last.UsedAt) < m.Settings.PrepareFor()
}

// lastChecked is the device of the last check that used a warm one, retired or not.
func lastChecked(ds []store.Simulator) (last store.Simulator) {
	for _, d := range ds {
		if d.Kind != "" && d.UsedAt.After(last.UsedAt) {
			last = d
		}
	}
	return last
}

// lastTouched is when a check last used d, or the server prepared it.
func lastTouched(d store.Simulator) time.Time {
	if d.PreparedAt.After(d.UsedAt) {
		return d.PreparedAt
	}
	return d.UsedAt
}
