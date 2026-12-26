package simulator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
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
	runtime string
	built   int    // exit code of building the dyld shared cache
	during  func() // called while it is built
	said    []string
	bg      map[int]bool // process of a device → in the background
	bgFails func(on bool) bool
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
		x := &idleMac{t: t, st: st, devs: map[string]*xcode.SimDevice{}, ready: map[string]time.Time{}, power: "Now drawing from 'AC Power'", level: "1\n8", runtime: `"version":"27.2"`}
		x.m = &Manager{Store: st, DataDir: dir, Now: func() time.Time { return time.Now().Add(x.skipped) }}
		x.tools = xcode.Tools{Runner: x}
		j := x.job(api.VerbCheck, api.StateTesting)
		if _, _, err := x.m.Warm(context.Background(), x.tools, "iPhone", "iOS", j.ID); err != nil {
			t.Fatal(err)
		}
		x.end(j)
		x.log = nil
		x.bg = map[int]bool{}
		old := xcode.Background
		defer func() { xcode.Background = old }()
		xcode.Background = func(pid int, on bool) error {
			x.mu.Lock()
			defer x.mu.Unlock()
			if x.bgFails != nil && x.bgFails(on) {
				return errors.New("not permitted")
			}
			x.bg[pid] = on
			return nil
		}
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
	case "ps": // device n is process n, and has one child, n0
		for id, d := range x.devs {
			if d.State == "Booted" {
				_, _ = fmt.Fprintf(c.Stdout, "%s 1 launchd_sim /Users/me/Devices/%s/data/var/run/launchd_bootstrap.plist\n%s0 %s /iOS/SpringBoard\n", id[35:], id, id[35:], id[35:])
			}
		}
		return run.Result{}, nil
	case "plutil":
		_, _ = io.WriteString(c.Stdout, "{}")
		return run.Result{}, nil
	case "sw_vers":
		_, _ = io.WriteString(c.Stdout, "25G342\n")
		return run.Result{}, nil
	}
	sub, id := c.Args[1], c.Args[2]
	switch sub {
	case "runtime": // dyld_shared_cache update
		x.log = append(x.log, "cache")
		x.mu.Unlock()
		defer x.mu.Lock()
		if x.during != nil {
			x.during()
		}
		time.Sleep(3 * time.Minute)
		if x.built != 0 {
			return run.Result{ExitCode: x.built}, nil
		}
		dir := filepath.Join(xcode.DyldCaches, "25G342", "iOS.23F77")
		return run.Result{}, errors.Join(os.MkdirAll(dir, 0o755), os.WriteFile(filepath.Join(dir, "dyld_sim_shared_cache_arm64"), nil, 0o644))
	case "list":
		if c.Args[3] == "runtimes" {
			_, err := fmt.Fprintf(c.Stdout, `{"runtimes":[{"identifier":"iOS","platform":"iOS","isAvailable":true,%s,"supportedDeviceTypes":[
				{"identifier":"iPhone","name":"iPhone","productFamily":"iPhone"},{"identifier":"iPad","name":"iPad","productFamily":"iPhone"}]}]}`, x.runtime)
			return run.Result{}, err
		}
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
	x.said = nil
	done, err := x.m.WhileIdle(context.Background(), x.tools, func(s string) { x.said = append(x.said, s) })
	if err != nil {
		x.t.Fatal(err)
	}
	return strings.Join(x.said, "; "), done
}

func TestPrepareMakesTheDeviceTheNextCheckWants(t *testing.T) {
	onIdleMac(t, func(x *idleMac) {
		x.gone()
		began := time.Now()
		go func() {
			time.Sleep(bootTime / 2)
			if !x.bg[2] || !x.bg[20] {
				t.Errorf("not booting in the background: %v", x.bg)
			}
		}()
		if note, done := x.prepare(); note == "" || !done || time.Since(began) < settleTime {
			t.Fatalf("%q %v after %v", note, done, time.Since(began))
		}
		if x.bg[2] || x.bg[20] {
			t.Fatalf("left in the background: %v", x.bg)
		}
		ds := x.devices()
		if len(ds) != 2 || ds[0].Warm != "" || ds[1].Warm != "iPhone iOS" || ds[1].Uses != 0 || ds[1].PreparedAt.IsZero() {
			t.Fatalf("%+v", ds)
		}
		x.log = nil
		time.Sleep(idleLimit)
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
				if n := int(id[35] - '0'); x.bg[n] || x.bg[n*10] {
					t.Fatalf("the check has a device in the background: %v", x.bg)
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
		{"no check for 6 hours", func(x *idleMac) { x.skipped = 6 * time.Hour }, true},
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
		if _, err := x.m.WhileIdle(ctx, x.tools, func(string) {}); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal(err)
		}
		x.prepare()
		if ds := x.devices(); len(ds) != 2 || ds[1].Warm == "" || x.devs[ds[1].UDID].State != "Booted" {
			t.Fatalf("%+v", ds)
		}
	})
}

func TestADeviceThatCannotBootInTheBackgroundIsNotPrepared(t *testing.T) {
	onIdleMac(t, func(x *idleMac) {
		x.gone()
		x.bgFails = func(on bool) bool { return on }
		if _, err := x.m.WhileIdle(context.Background(), x.tools, func(string) {}); err == nil {
			t.Fatal("no error")
		}
		if d := x.devices()[1]; d.Warm != "" || !d.Settled || x.devs[d.UDID].State != "Shutdown" {
			t.Fatalf("%+v", d)
		}
	})
}

func TestACheckGetsANewDeviceIfThePreparedOneStaysInTheBackground(t *testing.T) {
	onIdleMac(t, func(x *idleMac) {
		x.gone()
		x.bgFails = func(on bool) bool { return !on }
		x.prepare()
		prepared := x.devices()[1].UDID
		id, _, err := x.m.Warm(context.Background(), x.tools, "iPhone", "iOS", x.job(api.VerbCheck, api.StateTesting).ID)
		if err != nil || id == prepared || x.bg[int(id[35]-'0')] {
			t.Fatalf("%s %v, %v", id, err, x.bg)
		}
	})
}

// By default nothing stays booted longer than before devices were prepared.
func TestByDefaultNothingStaysBootedPastWarmIdle(t *testing.T) {
	for _, state := range []string{"used", "prepared"} {
		onIdleMac(t, func(x *idleMac) {
			if state == "prepared" {
				d := x.devices()[0]
				x.m.Retire(context.Background(), x.tools, d.UDID, d.JobID)
				x.skipped = WarmIdle - time.Hour
				x.prepare()
			}
			x.skipped = WarmIdle
			if err := x.m.Sweep(context.Background(), x.tools); err != nil {
				t.Fatal(err)
			}
			for _, d := range x.devs {
				if d.State != "Shutdown" {
					t.Errorf("%s: left booted: %+v", state, d)
				}
			}
			if note, _ := x.prepare(); note != "" {
				t.Errorf("%s: %s", state, note)
			}
		})
	}
}

func TestSweepKeepsOneWarmDeviceForTheNextCheckForADayIfAsked(t *testing.T) {
	day := config.Duration(24 * time.Hour)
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
		x.m.Settings.PrepareWithin = &day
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
		x.m.Settings.PrepareWithin = &day
		x.skipped, x.level = WarmIdle, "4\n8"
		if n := booted(x); n != 0 {
			t.Fatal("kept a device past WarmIdle under memory pressure")
		}
	})
	onIdleMac(t, func(x *idleMac) { // prepared late in the day: it goes when the day is over
		x.m.Settings.PrepareWithin = &day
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

// uncached makes the runtime one that needs a dyld shared cache built on this Mac, and has none.
func (x *idleMac) uncached() {
	old := xcode.DyldCaches
	xcode.DyldCaches = x.t.TempDir()
	x.t.Cleanup(func() { xcode.DyldCaches = old })
	x.runtime = fmt.Sprintf(`"version":"26.5","buildversion":"23F77","runtimeRoot":%q`, filepath.ToSlash(x.t.TempDir()))
}

func TestWhileIdleBuildsTheCacheBeforeItBootsADevice(t *testing.T) {
	onIdleMac(t, func(x *idleMac) {
		x.gone()
		x.uncached()
		if _, done := x.prepare(); !done || !slices.Equal(x.log, []string{"cache", "create 2", "bootstatus 2"}) {
			t.Fatalf("%v, said %q", x.log, x.said)
		}
	})
}

func TestNoDeviceIsBootedAheadWithoutItsCache(t *testing.T) {
	onIdleMac(t, func(x *idleMac) {
		x.gone()
		x.uncached()
		x.built = 1
		for range 2 {
			if _, done := x.prepare(); !done || !slices.Equal(x.log, []string{"cache"}) {
				t.Fatalf("%v, said %q", x.log, x.said)
			}
		}
	})
}

func TestTheCacheIsBuiltWithPreparingOff(t *testing.T) {
	onIdleMac(t, func(x *idleMac) {
		off := config.Duration(0)
		x.m.Settings.PrepareWithin = &off
		x.gone()
		x.uncached()
		if _, done := x.prepare(); !done || !slices.Equal(x.log, []string{"cache"}) {
			t.Fatalf("%v, said %q", x.log, x.said)
		}
	})
}

// A check that comes while the cache is built waits for that build, then boots its own device: no
// second build, and no device beside either.
func TestACheckDuringTheCacheBuildFindsNothingInItsWay(t *testing.T) {
	onIdleMac(t, func(x *idleMac) {
		x.gone()
		x.uncached()
		got := make(chan error, 1)
		x.during = func() {
			j := x.job(api.VerbCheck, api.StateTesting)
			go func() {
				runtimes, err := x.tools.Runtimes(context.Background())
				if err == nil {
					x.m.EnsureCache(context.Background(), x.tools, runtimes, "iOS", func(string) {})
					_, _, err = x.m.Warm(context.Background(), x.tools, "iPhone", "iOS", j.ID)
				}
				got <- err
			}()
		}
		_, done := x.prepare()
		if err := <-got; err != nil || done {
			t.Fatalf("%v, done %v", err, done)
		}
		if n := len(x.devices()); n != 2 || !slices.Equal(x.log, []string{"cache", "create 2", "bootstatus 2"}) {
			t.Fatalf("%d devices, %v", n, x.log)
		}
	})
}

func TestTheNextDeviceIsWhatACheckWouldPickNow(t *testing.T) {
	pro := xcode.SimDeviceType{Identifier: "p17", Name: "iPhone 17 Pro", ProductFamily: "iPhone"}
	air := xcode.SimDeviceType{Identifier: "air", Name: "iPhone Air", ProductFamily: "iPhone"}
	runtimes := []xcode.SimRuntime{
		{Identifier: "iOS-26", Platform: "iOS", Version: "26.5", IsAvailable: true, DeviceTypes: []xcode.SimDeviceType{pro, air}},
		{Identifier: "iOS-27", Platform: "iOS", Version: "27.0", IsAvailable: true, DeviceTypes: []xcode.SimDeviceType{pro, air}},
	}
	for kind, want := range map[string]string{"": "p17 iOS-27", "air iOS-26": "air iOS-27", "gone iOS-26": "p17 iOS-27"} {
		if d, r, err := nextDevice(runtimes, store.Simulator{Kind: kind}); err != nil || d+" "+r != want {
			t.Errorf("after %q: %s %s %v, want %s", kind, d, r, err, want)
		}
	}
}
