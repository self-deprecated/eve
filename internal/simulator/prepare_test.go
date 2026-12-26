package simulator

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/self-deprecated/eve/internal/api"
	"github.com/self-deprecated/eve/internal/config"
	"github.com/self-deprecated/eve/internal/run"
	"github.com/self-deprecated/eve/internal/store"
	"github.com/self-deprecated/eve/internal/xcode"
)

// idleMac is a build Mac on which one check has used a warm device. Boots take 40 s.
type idleMac struct {
	t       *testing.T
	m       *Manager
	st      *store.Store
	tools   xcode.Tools
	mu      sync.Mutex
	devs    map[string]*xcode.SimDevice
	ready   map[string]time.Time
	log     []string // commands that change a device
	power   string
	level   string
	skipped time.Duration
	made    int
	deaf    int // shutdowns that fail
}

const bootTime = 40 * time.Second

func onIdleMac(t *testing.T, do func(x *idleMac)) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		st, err := store.Open(filepath.Join(dir, "eve.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = st.Close() }()
		x := &idleMac{t: t, st: st, devs: map[string]*xcode.SimDevice{}, ready: map[string]time.Time{}, power: "Now drawing from 'AC Power'", level: "1\n8"}
		x.m = &Manager{Store: st, DataDir: dir, Now: func() time.Time { return time.Now().Add(x.skipped) }}
		x.tools = xcode.Tools{Runner: x}
		j := x.job(api.VerbCheck, api.StateTesting)
		if _, _, err := x.m.Warm(context.Background(), x.tools, "iPhone", "iOS", j.ID); err != nil {
			t.Fatal(err)
		}
		x.end(j)
		x.log = nil
		do(x)
	})
}

func (x *idleMac) Run(ctx context.Context, c run.Cmd) (run.Result, error) {
	x.mu.Lock()
	defer x.mu.Unlock()
	switch filepath.Base(c.Name) {
	case "sysctl":
		_, _ = io.WriteString(c.Stdout, x.level+"\n")
		return run.Result{}, nil
	case "pmset":
		_, _ = io.WriteString(c.Stdout, x.power+"\n")
		return run.Result{}, nil
	case "plutil":
		_, _ = io.WriteString(c.Stdout, "{}")
		return run.Result{}, nil
	}
	sub, id := c.Args[1], c.Args[2]
	switch sub {
	case "list":
		ds := []xcode.SimDevice{}
		for _, d := range x.devs {
			ds = append(ds, *d)
		}
		return run.Result{}, json.NewEncoder(c.Stdout).Encode(map[string]any{"devices": map[string]any{"iOS": ds}})
	case "create":
		name := id
		x.made++
		id = "0825B3D6-A17B-49A1-AC3C-00000000000" + string(rune('0'+x.made))
		x.devs[id] = &xcode.SimDevice{UDID: id, Name: name, State: "Shutdown"}
		_, _ = io.WriteString(c.Stdout, id)
	case "shutdown":
		if x.deaf > 0 {
			x.deaf--
			return run.Result{ExitCode: 1}, nil
		}
		x.devs[id].State = "Shutdown"
	case "boot", "bootstatus":
		if x.devs[id].State == "Shutdown" {
			x.devs[id].State, x.ready[id] = "Booted", time.Now().Add(bootTime)
		}
		if sub == "boot" {
			return run.Result{}, nil
		}
		x.log = append(x.log, "bootstatus "+id[35:])
		left := time.Until(x.ready[id])
		x.mu.Unlock()
		defer x.mu.Lock()
		select {
		case <-ctx.Done():
			return run.Result{ExitCode: -1}, ctx.Err()
		case <-time.After(left):
			return run.Result{}, nil
		}
	}
	x.log = append(x.log, sub+" "+id[35:])
	return run.Result{}, nil
}

func (x *idleMac) job(verb api.Verb, state api.State) store.Job {
	x.t.Helper()
	j, _, err := x.st.CreateJob(context.Background(), store.Job{App: "app", Verb: verb})
	if err == nil && state != api.StateQueued {
		_, _, err = x.st.Transition(context.Background(), j.ID, store.Transition{To: state})
	}
	if err != nil {
		x.t.Fatal(err)
	}
	return j
}

func (x *idleMac) end(j store.Job) {
	x.t.Helper()
	if _, _, err := x.st.Transition(context.Background(), j.ID, store.Transition{To: api.StateSucceeded}); err != nil {
		x.t.Fatal(err)
	}
}

func (x *idleMac) devices() []store.Simulator {
	x.t.Helper()
	ds, err := x.st.Simulators(context.Background())
	if err != nil {
		x.t.Fatal(err)
	}
	slices.SortFunc(ds, func(a, b store.Simulator) int { return strings.Compare(a.UDID, b.UDID) })
	return ds
}

// gone makes the checks' device disappear, so that the next check would need a new one.
func (x *idleMac) gone() { delete(x.devs, x.devices()[0].UDID) }

func (x *idleMac) prepare() (string, bool) {
	x.t.Helper()
	note, done, err := x.m.Prepare(context.Background(), x.tools)
	if err != nil {
		x.t.Fatal(err)
	}
	return note, done
}

func TestPrepareMakesTheDeviceTheNextCheckWants(t *testing.T) {
	onIdleMac(t, func(x *idleMac) {
		x.gone()
		began := time.Now()
		if note, done := x.prepare(); note == "" || !done || time.Since(began) < settleTime {
			t.Fatalf("%q %v after %v", note, done, time.Since(began))
		}
		ds := x.devices()
		if len(ds) != 2 || ds[0].Warm != "" || ds[1].Warm != "iPhone iOS" || ds[1].Uses != 0 || ds[1].PreparedAt.IsZero() {
			t.Fatalf("%+v", ds)
		}
		x.log = nil
		time.Sleep(bootLimit)
		if note, done := x.prepare(); note != "" || !done || len(x.log) != 0 {
			t.Fatalf("prepared a second: %q %v", note, x.log)
		}
		j := x.job(api.VerbCheck, api.StateTesting)
		began = time.Now()
		id, note, err := x.m.Warm(context.Background(), x.tools, "iPhone", "iOS", j.ID)
		if err != nil || id != ds[1].UDID || time.Since(began) > time.Second || !strings.Contains(note, "prepared") {
			t.Fatalf("%s %q %v after %v", id, note, err, time.Since(began))
		}
		if d := x.devices()[1]; d.Uses != 1 || d.JobID != j.ID || !d.PreparedAt.IsZero() {
			t.Fatalf("%+v", d)
		}
	})
}

func TestACheckTakesOverABootInProgress(t *testing.T) {
	for _, state := range []string{"new", "stopped"} {
		t.Run(state, func(t *testing.T) {
			onIdleMac(t, func(x *idleMac) {
				if state == "new" {
					x.gone()
				} else {
					x.devs[x.devices()[0].UDID].State = "Shutdown"
				}
				var note string
				done := make(chan struct{})
				go func() { note, _ = x.prepare(); close(done) }()
				time.Sleep(20 * time.Second)
				j := x.job(api.VerbCheck, api.StateTesting)
				began := time.Now()
				id, _, err := x.m.Warm(context.Background(), x.tools, "iPhone", "iOS", j.ID)
				if took := time.Since(began); err != nil || took > bootTime-19*time.Second {
					t.Fatalf("waited %v for a boot that had 20 s to go: %v", took, err)
				}
				<-done
				ds := x.devices()
				if d := ds[len(ds)-1]; !strings.Contains(note, "taken over") || d.UDID != id || d.JobID != j.ID || x.devs[id].State != "Booted" {
					t.Fatalf("%q %+v", note, ds)
				}
				if slices.ContainsFunc(x.log, func(s string) bool { return strings.HasPrefix(s, "shutdown") }) {
					t.Fatal(x.log)
				}
			})
		})
	}
}

func TestPreparingMakesWayForAJobThatHasNoUseForIt(t *testing.T) {
	for _, c := range []struct {
		name, state string
		verb        api.Verb
		job         api.State
	}{
		{"exec, new device", "new", api.VerbExec, api.StatePreparing},
		{"exec, stopped device", "stopped", api.VerbExec, api.StatePreparing},
		{"check without tests", "new", api.VerbCheck, api.StateBuilding},
	} {
		t.Run(c.name, func(t *testing.T) {
			onIdleMac(t, func(x *idleMac) {
				if c.state == "new" {
					x.gone()
				} else {
					x.devs[x.devices()[0].UDID].State = "Shutdown"
				}
				var retry bool
				done := make(chan time.Time)
				go func() { _, ok := x.prepare(); retry = !ok; done <- time.Now() }()
				time.Sleep(10 * time.Second)
				began := time.Now()
				x.job(c.verb, c.job)
				if took := (<-done).Sub(began); took > time.Second || !retry {
					t.Fatalf("gave up after %v, to be tried again: %v", took, retry)
				}
				for _, d := range x.devs {
					if d.State != "Shutdown" {
						t.Fatalf("left %+v", d)
					}
				}
				ds := x.devices()
				if d := ds[len(ds)-1]; (d.Warm != "") != (c.state == "stopped") || d.Warm != "" && !d.PreparedAt.IsZero() {
					t.Fatalf("%+v", d)
				}
			})
		})
	}
}

func TestPreparingKeepsTryingToMakeWay(t *testing.T) {
	onIdleMac(t, func(x *idleMac) {
		x.gone()
		done := make(chan struct{})
		go func() { x.prepare(); close(done) }()
		time.Sleep(5 * time.Second)
		x.deaf = 3
		began := time.Now()
		x.job(api.VerbExec, api.StateRunning)
		<-done
		if d := x.devices()[1]; time.Since(began) > 5*time.Second || !d.Settled || x.devs[d.UDID].State != "Shutdown" {
			t.Fatalf("after %v: %+v", time.Since(began), d)
		}
	})
}

func TestACheckOnAnotherDeviceStopsTheOneBeingPrepared(t *testing.T) {
	onIdleMac(t, func(x *idleMac) {
		x.gone()
		done := make(chan struct{})
		go func() { x.prepare(); close(done) }()
		time.Sleep(10 * time.Second)
		j := x.job(api.VerbCheck, api.StateTesting)
		id, _, err := x.m.Warm(context.Background(), x.tools, "iPad", "iOS", j.ID)
		<-done
		for _, d := range x.devs {
			if err != nil || (d.State == "Booted") != (d.UDID == id) {
				t.Fatalf("%v %+v, the check has %s", err, d, id)
			}
		}
	})
}

func TestPrepareReplacesAWornDeviceBeforeACheckMust(t *testing.T) {
	onIdleMac(t, func(x *idleMac) {
		d := x.devices()[0]
		for range WarmUses - 1 {
			if _, err := x.st.UseWarmSimulator(context.Background(), d.UDID, d.JobID, x.m.now()); err != nil {
				t.Fatal(err)
			}
		}
		x.prepare()
		ds := x.devices()
		if len(ds) != 2 || ds[0].Warm != "" || !ds[0].Settled || ds[1].Uses != 0 || x.devs[ds[1].UDID].State != "Booted" {
			t.Fatalf("%+v", ds)
		}
	})
}

func TestPrepareBootsNothingUnasked(t *testing.T) {
	zero, short := config.Duration(0), config.Duration(time.Hour)
	for _, c := range []struct {
		name string
		do   func(x *idleMac)
		done bool
	}{
		{"off", func(x *idleMac) { x.m.Settings.PrepareWithin = &zero }, true},
		{"cleanup off", func(x *idleMac) { x.m.Settings.IdleTimeout, x.m.Settings.DeleteAfter = &zero, &zero }, true},
		{"no check for a day", func(x *idleMac) { x.skipped = 24 * time.Hour }, true},
		{"no check within the setting", func(x *idleMac) { x.m.Settings.PrepareWithin, x.skipped = &short, time.Hour }, true},
		{"memory pressure", func(x *idleMac) { x.level = "2\n8" }, false},
		{"too few cores", func(x *idleMac) { x.level = "1\n4" }, false},
		{"on battery", func(x *idleMac) { x.power = "Now drawing from 'Battery Power'" }, false},
		{"a job runs", func(x *idleMac) { x.job(api.VerbExec, api.StateRunning) }, false},
		{"another device still to be shut down", func(x *idleMac) {
			d := x.devices()[0]
			x.devs[d.UDID].State = "Booted"
			x.deaf = 1
			x.m.Retire(context.Background(), x.tools, d.UDID, d.JobID)
		}, false},
		{"a job is queued", func(x *idleMac) { x.job(api.VerbCheck, api.StateQueued) }, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			for _, state := range []string{"new", "stopped"} {
				onIdleMac(t, func(x *idleMac) {
					if state == "new" {
						d := x.devices()[0]
						if c.name != "another device still to be shut down" {
							x.m.Retire(context.Background(), x.tools, d.UDID, d.JobID)
						}
						x.log = nil
					} else {
						x.devs[x.devices()[0].UDID].State = "Shutdown"
					}
					c.do(x)
					if note, done := x.prepare(); note != "" || done != c.done || len(x.log) != 0 {
						t.Fatalf("%s: %q done %v, commands %v", state, note, done, x.log)
					}
				})
			}
		})
	}
}

// Whoever borrows a prepared device may leave apps on it: the next check resets it.
func TestABorrowedPreparedDeviceIsResetForTheNextCheck(t *testing.T) {
	onIdleMac(t, func(x *idleMac) {
		x.gone()
		x.prepare()
		id := x.devices()[1].UDID
		if _, err := x.m.Renew(context.Background(), id, time.Minute); err != nil {
			t.Fatal(err)
		}
		time.Sleep(2 * time.Minute)
		x.log = nil
		got, note, err := x.m.Warm(context.Background(), x.tools, "iPhone", "iOS", x.job(api.VerbCheck, api.StateTesting).ID)
		if err != nil || got != id || !slices.Contains(x.log, "keychain "+id[35:]) {
			t.Fatalf("%s %q %v: %v", got, note, err, x.log)
		}
	})
}

// The build Mac restarted since, and the check is there before the server prepares again.
func TestAPreparedDeviceThatStoppedIsBootedForTheCheck(t *testing.T) {
	onIdleMac(t, func(x *idleMac) {
		x.gone()
		x.prepare()
		id := x.devices()[1].UDID
		x.skipped, x.devs[id].State = time.Hour, "Shutdown"
		got, note, err := x.m.Warm(context.Background(), x.tools, "iPhone", "iOS", x.job(api.VerbCheck, api.StateTesting).ID)
		if err != nil || got != id {
			t.Fatalf("%s %q %v", got, note, err)
		}
	})
}

func TestShutdownLeavesAPreparedDeviceToTheNextServer(t *testing.T) {
	onIdleMac(t, func(x *idleMac) {
		x.gone()
		ctx, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		if _, _, err := x.m.Prepare(ctx, x.tools); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal(err)
		}
		x.prepare()
		if ds := x.devices(); len(ds) != 2 || ds[1].Warm == "" || x.devs[ds[1].UDID].State != "Booted" {
			t.Fatalf("%+v", ds)
		}
	})
}

func TestSweepKeepsOneWarmDeviceForTheNextCheckForADay(t *testing.T) {
	booted := func(x *idleMac) (n int) {
		if err := x.m.Sweep(context.Background(), x.tools); err != nil {
			t.Fatal(err)
		}
		for _, d := range x.devs {
			if d.State == "Booted" {
				n++
			}
		}
		return n
	}
	second := func(x *idleMac) { // two checks ran at once
		a := x.job(api.VerbCheck, api.StateTesting)
		b := x.job(api.VerbCheck, api.StateTesting)
		for _, j := range []store.Job{a, b} {
			if _, _, err := x.m.Warm(context.Background(), x.tools, "iPhone", "iOS", j.ID); err != nil {
				t.Fatal(err)
			}
			time.Sleep(time.Second)
		}
		x.end(a)
		x.end(b)
	}
	onIdleMac(t, func(x *idleMac) {
		second(x)
		for _, c := range []struct {
			after time.Duration
			want  int
		}{{WarmIdle - time.Hour, 2}, {WarmIdle, 1}, {23 * time.Hour, 1}, {24 * time.Hour, 0}} {
			x.skipped = c.after
			if n := booted(x); n != c.want {
				t.Fatalf("%d devices booted after %v, want %d", n, c.after, c.want)
			}
		}
	})
	onIdleMac(t, func(x *idleMac) {
		x.skipped, x.level = WarmIdle, "4\n8"
		if n := booted(x); n != 0 {
			t.Fatal("kept a device past WarmIdle under memory pressure")
		}
	})
	onIdleMac(t, func(x *idleMac) { // prepared late in the day: it goes when the day is over
		d := x.devices()[0]
		x.m.Retire(context.Background(), x.tools, d.UDID, d.JobID)
		x.skipped = 23 * time.Hour
		x.prepare()
		if n := booted(x); n != 1 {
			t.Fatal("stopped the prepared device at once")
		}
		x.skipped = 24 * time.Hour
		if n := booted(x); n != 0 {
			t.Fatal("kept a prepared device for a check that did not come")
		}
	})
}
