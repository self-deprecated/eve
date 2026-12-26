package queue

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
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
	"github.com/self-deprecated/eve/internal/simulator"
	"github.com/self-deprecated/eve/internal/store"
	"github.com/self-deprecated/eve/internal/xcode"
)

// slowSims is a fake CoreSimulator whose commands take as long as on a real Mac: devices boot in
// the background, share the machine while they do, and take longest the first time.
type slowSims struct {
	mu      sync.Mutex
	devs    map[string]*slowSim
	users   map[string]string // device → job testing on it
	next    int
	strain  bool
	boots   int // boot commands
	bad     []string
	observe func() // called before each command
}

type slowSim struct {
	xcode.SimDevice
	booted bool          // ever
	left   time.Duration // of the boot in progress
	bg     bool          // in the background band, where it boots at a third of the pace and slows no other
}

func (w *slowSims) wrong(format string, args ...any) {
	w.bad = append(w.bad, fmt.Sprintf(format, args...))
}

func (w *slowSims) Run(ctx context.Context, c run.Cmd) (run.Result, error) {
	w.observe()
	pause := func(d time.Duration) bool {
		select {
		case <-ctx.Done():
			return false
		case <-time.After(d):
			return true
		}
	}
	stopped := run.Result{ExitCode: -1}
	switch filepath.Base(c.Name) {
	case "plutil":
		_, _ = io.WriteString(c.Stdout, "{}")
		return run.Result{}, nil
	case "pmset":
		return run.Result{}, nil
	case "ps":
		w.mu.Lock()
		defer w.mu.Unlock()
		for id, d := range w.devs {
			if d.State == "Booted" {
				_, _ = fmt.Fprintf(c.Stdout, "%d 1 launchd_sim /Devices/%s/data\n", simPid(id), id)
			}
		}
		return run.Result{}, nil
	case "sysctl":
		w.mu.Lock()
		defer w.mu.Unlock()
		_, _ = io.WriteString(c.Stdout, map[bool]string{false: "1\n", true: "2\n"}[w.strain])
		return run.Result{}, nil
	}
	sub := c.Args[1]
	if cost := map[string]time.Duration{"create": 400 * time.Millisecond, "shutdown": 2 * time.Second}[sub]; !pause(max(cost, 200*time.Millisecond)) {
		return stopped, ctx.Err()
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	switch sub {
	case "list":
		if c.Args[3] == "runtimes" {
			_, _ = io.WriteString(c.Stdout, `{"runtimes":[{"identifier":"iOS","platform":"iOS","version":"27.2","isAvailable":true,"supportedDeviceTypes":[
				{"identifier":"iPhone","name":"iPhone","productFamily":"iPhone"},{"identifier":"iPad","name":"iPad","productFamily":"iPhone"}]}]}`)
			return run.Result{}, nil
		}
		ds := []xcode.SimDevice{}
		for _, d := range w.devs {
			ds = append(ds, d.SimDevice)
		}
		_ = json.NewEncoder(c.Stdout).Encode(map[string]any{"devices": map[string]any{"iOS": ds}})
		return run.Result{}, nil
	case "create":
		w.next++
		id := fmt.Sprintf("0825B3D6-A17B-49A1-AC3C-%012X", w.next)
		w.devs[id] = &slowSim{SimDevice: xcode.SimDevice{UDID: id, Name: c.Args[2], State: "Shutdown"}}
		_, _ = io.WriteString(c.Stdout, id+"\n")
		return run.Result{}, nil
	}
	d := w.devs[c.Args[2]]
	if d == nil {
		return run.Result{ExitCode: 1}, nil
	}
	switch sub {
	case "shutdown", "delete":
		if job := w.users[d.UDID]; job != "" {
			w.wrong("%s %s while job %s used it", sub, d.UDID, job)
		}
		if d.State = "Shutdown"; sub == "delete" {
			delete(w.devs, d.UDID)
		}
	case "boot", "bootstatus":
		if d.State == "Shutdown" {
			w.boots++
			d.State, d.left, d.bg = "Booted", 15*time.Second, false // new processes
			if !d.booted {
				d.left = 28 * time.Second
			}
		}
		for sub == "bootstatus" && d.left > 0 && d.State == "Booted" { // whoever waits moves it on
			w.mu.Unlock()
			ok := pause(100 * time.Millisecond)
			w.mu.Lock()
			if !ok {
				return stopped, ctx.Err()
			}
		}
		if sub == "bootstatus" && d.State != "Booted" {
			return run.Result{ExitCode: 1}, nil
		}
	default: // listapps, privacy, keychain
		if d.State != "Booted" || d.left > 0 {
			return run.Result{ExitCode: 1}, nil
		}
	}
	return run.Result{}, nil
}

// simPid is the process of a device; 1 is launchd, the parent of all.
func simPid(id string) (n int) { _, _ = fmt.Sscanf(id[24:], "%X", &n); return 100 + n }

func (w *slowSims) background(pid int, on bool) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	for id, d := range w.devs {
		if simPid(id) == pid {
			d.bg = on
		}
	}
	return nil
}

// turn moves the boots in progress on, until ctx ends.
func (w *slowSims) turn(ctx context.Context) {
	const step = 100 * time.Millisecond
	for ctx.Err() == nil {
		w.mu.Lock()
		n, normal := 0, 0
		for _, d := range w.devs {
			if d.State == "Booted" && d.left > 0 {
				if n++; !d.bg {
					normal++
				}
			}
		}
		for _, d := range w.devs {
			if d.State != "Booted" || d.left <= 0 {
				continue
			}
			pace := step / 3 / time.Duration(n) // in the background
			if !d.bg {
				pace = step / time.Duration(normal)
			}
			if d.left -= pace; d.left <= 0 {
				d.booted = true
			}
		}
		w.mu.Unlock()
		time.Sleep(step)
	}
}

// happening is one thing that befalls a server at a time.
type happening struct {
	at   time.Duration
	what string // check, plain (a check without tests), exec, run (`eve run check`), cancel, restart, borrow, skip, strain
	kind string // device type of a check
	n    int    // how long a job works, or time skipped
	bad  bool   // the check ends so that its device is retired; the Mac restarts, not only the server
}

// story is a random schedule: bursts of jobs, minutes of quiet, and hours skipped in between.
func story(r *rand.Rand) (hs []happening) {
	var at time.Duration
	for len(hs) < 18 {
		at += time.Duration(r.IntN(9000)) * time.Millisecond
		if r.IntN(3) == 0 {
			at += time.Duration(r.IntN(150)) * time.Second
		}
		h := happening{at: at, kind: "iPhone", n: 1 + r.IntN(40), bad: r.IntN(4) == 0}
		if r.IntN(5) == 0 {
			h.kind = "iPad"
		}
		switch k := r.IntN(20); {
		case k < 9:
			h.what = "check"
		case k < 14:
			h.what = []string{"plain", "exec", "run", "cancel", "restart"}[k-9]
		case k < 15:
			h.what = "borrow"
		case k < 16:
			h.what = "strain"
		default: // quiet long enough for everything to end, then hours pass at once
			at += 6 * time.Minute
			h.at, h.what, h.n = at, "skip", []int{1, 7, 13, 30}[r.IntN(4)]
			at += time.Duration(r.IntN(240)) * time.Second
		}
		hs = append(hs, h)
	}
	return hs
}

type outcome struct {
	got   []time.Duration // per job: from its submit until it had its device or was cancelled; zero if neither
	boots int             // commands while no job was active
	late  int             // such boots more than PrepareFor after the last check
	bad   []string
}

// live plays a story to a server that prepares Simulators for prepare after a check.
func live(t *testing.T, hs []happening, prepare time.Duration) (out outcome) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		open := func() *store.Store {
			st, err := store.Open(filepath.Join(dir, "eve.db"))
			if err != nil {
				t.Fatal(err)
			}
			return st
		}
		st, own := open(), open() // the server's, and `eve run`'s
		defer func() { _ = st.Close(); _ = own.Close() }()
		var mu sync.Mutex
		var skipped time.Duration
		var lastCheck time.Time
		now := func() time.Time {
			mu.Lock()
			defer mu.Unlock()
			return time.Now().Add(skipped)
		}
		out.got = make([]time.Duration, len(hs))
		w := &slowSims{devs: map[string]*slowSim{}, users: map[string]string{}}
		old := xcode.Background
		defer func() { xcode.Background = old }()
		xcode.Background = w.background
		w.observe = func() {
			ds, err := st.Simulators(context.Background())
			if err != nil {
				return
			}
			n := 0
			for _, d := range ds {
				if d.Warm != "" && !d.PreparedAt.IsZero() {
					n++
				}
			}
			if n > 1 {
				w.mu.Lock()
				w.wrong("%d devices prepared at once", n)
				w.mu.Unlock()
			}
		}
		tools := xcode.Tools{Runner: w}
		window, long := config.Duration(prepare), config.Duration(100*time.Hour)
		manager := func(st *store.Store) *simulator.Manager {
			return &simulator.Manager{Store: st, DataDir: dir, Now: now, Settings: config.SimulatorSettings{PrepareWithin: &window, MaxLeaseDuration: long}}
		}
		work := func(m *simulator.Manager) Pipeline {
			return fakePipeline{run: func(jc *JobCtx) error {
				i := jc.Job.Request.Options.Command
				var h happening
				var at int
				_, _ = fmt.Sscan(i[0], &at)
				h = hs[at]
				enter := func(s api.State) {
					_ = jc.Enter(s, "")
					mu.Lock() // orders it before a Cancel, which reads the state
					defer mu.Unlock()
				}
				enter(api.StatePreparing)
				time.Sleep(time.Second + time.Duration(at)*time.Millisecond) // no two jobs ask for a device at once
				if h.what == "plain" || h.what == "exec" {
					enter(map[string]api.State{"plain": api.StateBuilding, "exec": api.StateRunning}[h.what])
					for range h.n {
						select {
						case <-jc.Ctx.Done():
							return jc.Ctx.Err()
						case <-time.After(time.Second):
						}
					}
					return jc.Succeed("ok", nil)
				}
				enter(api.StateTesting)
				mu.Lock()
				lastCheck = time.Now().Add(skipped) // it counts even if it is cancelled meanwhile
				mu.Unlock()
				id, _, err := m.Warm(jc.Ctx, tools, h.kind, "iOS", jc.Job.ID)
				if err != nil {
					return err
				}
				w.mu.Lock()
				if other := w.users[id]; other != "" {
					w.wrong("%s given to %s while %s used it", id, jc.Job.ID, other)
				}
				if d := w.devs[id]; d == nil || d.State != "Booted" || d.left > 0 || d.bg {
					w.wrong("%s given out not booted, or in the background", id)
				}
				w.users[id] = jc.Job.ID
				w.mu.Unlock()
				mu.Lock()
				out.got[at] = time.Since(jc.Job.CreatedAt)
				lastCheck = time.Now().Add(skipped)
				mu.Unlock()
				select {
				case <-jc.Ctx.Done():
				case <-time.After(time.Duration(h.n) * time.Second):
				}
				w.mu.Lock()
				delete(w.users, id)
				w.mu.Unlock()
				if jc.Ctx.Err() != nil {
					return jc.Ctx.Err()
				}
				if h.bad {
					_ = jc.Fail("test.crashed", "", "", nil)
					m.Retire(jc.Ctx, tools, id, jc.Job.ID)
					return nil
				}
				return jc.Succeed("ok", nil)
			}}
		}
		quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
		var q *Queue
		var stop context.CancelFunc
		var done chan struct{}
		serve := func() {
			m := manager(st)
			q = New(st, dir, map[api.Verb]Pipeline{api.VerbCheck: work(m), api.VerbExec: work(m)}, nil, quiet)
			q.Slots = 2
			q.Maintain = func(ctx context.Context) { _ = m.Sweep(ctx, tools) }
			if prepare > 0 {
				q.Prepare = func(ctx context.Context) bool {
					w.mu.Lock()
					before := w.boots
					w.mu.Unlock()
					began := now()
					ok, _ := m.WhileIdle(ctx, tools, func(string) {})
					w.mu.Lock()
					defer w.mu.Unlock()
					mu.Lock()
					defer mu.Unlock()
					if w.boots > before {
						out.boots++
						if lastCheck.IsZero() || began.Sub(lastCheck) >= prepare {
							out.late++
						}
					}
					return ok
				}
			}
			var ctx context.Context
			ctx, stop = context.WithCancel(context.Background())
			done = make(chan struct{})
			go func(q *Queue, done chan struct{}) { _ = q.Run(ctx); close(done) }(q, done)
		}
		world, end := context.WithCancel(context.Background())
		var others sync.WaitGroup
		others.Go(func() { w.turn(world) })
		submit := func(st *store.Store, i int, verb api.Verb) store.Job {
			j, _, err := st.CreateJob(context.Background(), store.Job{App: "app", Verb: verb, Request: api.JobRequest{Options: api.JobOptions{Command: []string{fmt.Sprint(i)}}}})
			if err != nil {
				t.Error(err)
			}
			return j
		}
		began := time.Now()
		serve()
		var last store.Job
		var lastAt int
		for i, h := range hs {
			time.Sleep(time.Until(began.Add(h.at)))
			switch h.what {
			case "check", "plain":
				last, lastAt = submit(st, i, api.VerbCheck), i
				q.Kick()
			case "exec":
				last, lastAt = submit(st, i, api.VerbExec), i
				q.Kick()
			case "run":
				others.Go(func() {
					unlock, err := Lock(dir, false)
					if err != nil {
						return
					}
					defer unlock()
					j := submit(own, i, api.VerbCheck)
					New(own, dir, map[api.Verb]Pipeline{api.VerbCheck: work(manager(own))}, nil, quiet).Exec(context.Background(), j)
				})
			case "cancel":
				if last.ID != "" {
					mu.Lock()
					mu.Unlock() //nolint:staticcheck // see enter
					_, _ = q.Cancel(context.Background(), last.ID, false)
					mu.Lock()
					if out.got[lastAt] == 0 {
						out.got[lastAt] = time.Since(last.CreatedAt)
					}
					mu.Unlock()
				}
			case "restart":
				stop()
				<-done
				if h.bad { // the whole Mac restarts
					w.mu.Lock()
					for _, d := range w.devs {
						d.State = "Shutdown"
					}
					w.mu.Unlock()
				}
				serve()
			case "borrow":
				// The device a check used last, so that it is the same one in both plays.
				var last store.Simulator
				ds, _ := st.Simulators(context.Background())
				for _, d := range ds {
					if d.Warm != "" && d.UsedAt.After(last.UsedAt) {
						last = d
					}
				}
				for range 100 { // while the lifecycle lock is busy
					if last.UDID == "" {
						break
					}
					if _, err := manager(st).Renew(context.Background(), last.UDID, time.Duration(h.n)*time.Minute); err == nil {
						break
					}
					time.Sleep(10 * time.Millisecond)
				}
			case "strain":
				w.mu.Lock()
				w.strain = !w.strain
				w.mu.Unlock()
			case "skip":
				mu.Lock()
				skipped += time.Duration(h.n) * time.Hour
				mu.Unlock()
			}
		}
		// Two days later nothing may be left booted, or known to CoreSimulator but not to eve.
		time.Sleep(10 * time.Minute)
		for range 3 {
			mu.Lock()
			skipped += 48 * time.Hour
			mu.Unlock()
			time.Sleep(3 * time.Minute)
		}
		stop()
		<-done
		end()
		others.Wait()
		w.mu.Lock()
		defer w.mu.Unlock()
		for id, d := range w.devs {
			w.wrong("%s (%s) was never cleaned up: %s", id, d.Name, d.State)
		}
		out.bad = w.bad
	})
	return out
}

// TestPreparingNeverDelaysAJob plays random stories twice, to a server that prepares Simulators
// and to one that does not, on the same virtual clock, and compares when each job had its device.
//
// Until preparing has saved a job time, none may have its device later. After that the plays part:
// a check that did not have to boot a device did not add one to the pool either, and when two run
// at once later, the second may have to. So from then on the jobs so far must not have waited
// longer in all.
func TestPreparingNeverDelaysAJob(t *testing.T) {
	const stories = 5
	// A job may meet the lifecycle lock during one short simctl command of a preparation, or the
	// shutdown of a device it cannot use.
	const slack = 2 * time.Second
	var prepared, sooner, later, same int
	var saved time.Duration
	t.Run("stories", func(t *testing.T) {
		for i := range stories {
			// Not in parallel: package simulator counts the checks that wait in the whole process.
			t.Run(fmt.Sprint(i), func(t *testing.T) {
				window := []time.Duration{6 * time.Hour, 24 * time.Hour}[i%2] // the default, and longer
				hs := story(rand.New(rand.NewPCG(uint64(i), 1)))
				with, without := live(t, hs, window), live(t, hs, 0)
				if without.boots > 0 || with.late > 0 {
					t.Errorf("%d boots with preparing off, %d long after the last check", without.boots, with.late)
				}
				for _, b := range slices.Concat(with.bad, without.bad) {
					t.Error(b)
				}
				prepared += with.boots
				var ahead time.Duration
				for j := range hs {
					a, b := with.got[j], without.got[j]
					ahead += b - a
					switch {
					case b > 0 && (a == 0 || a > b+slack && ahead < -slack):
						t.Errorf("job %d (%s) had its device after %v, without preparing %v\n%s", j, hs[j].what, a, b, tell(hs[:j+1]))
					case b > 0 && a > b+slack:
						later++
						saved += b - a
					case b > a+slack:
						sooner++
						saved += b - a
					case b > 0:
						same++
					}
				}
			})
		}
	})
	t.Logf("%d devices prepared; %d jobs had theirs sooner, %d later, %v less waiting in all, %d the same", prepared, sooner, later, saved, same)
	if prepared == 0 || sooner == 0 {
		t.Error("nothing was prepared, or it helped nobody")
	}
}

func tell(hs []happening) string {
	var b strings.Builder
	for _, h := range hs[max(0, len(hs)-8):] {
		_, _ = fmt.Fprintf(&b, "\t%v %s %s %d bad=%v\n", h.at, h.what, h.kind, h.n, h.bad)
	}
	return b.String()
}
