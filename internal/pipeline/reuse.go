package pipeline

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/self-deprecated/eve/internal/api"
	"github.com/self-deprecated/eve/internal/config"
	"github.com/self-deprecated/eve/internal/run"
	"github.com/self-deprecated/eve/internal/store"
	"github.com/self-deprecated/eve/internal/xcode"
)

const (
	// ReuseWindow is how long after it finished a passed check may stand in for an identical one.
	ReuseWindow = 24 * time.Hour
	// reuseLookup bounds each look at Xcode and the Simulator runtimes: a submit or a slot waits.
	reuseLookup = 10 * time.Second
)

// Reuse remembers the checks that passed whole, and what they ran with, so an identical check from
// another checkout can end at once (docs/design.md §21.3 step 5). It lives in the server's memory:
// a restart forgets every pass, and no digest of a secret reaches the disk. Whatever cannot be
// determined means no reuse. A nil Reuse remembers nothing.
type Reuse struct {
	Config  *config.Server
	Store   *store.Store
	Runner  run.Runner
	Version string // eve's own
	Now     func() time.Time

	key    [32]byte // of the digests; random per process
	mu     sync.Mutex
	checks map[string]*identical // by store.CheckFingerprint

	// confirming tracks the second looks at passed checks' inputs, which outlive their jobs.
	confirming sync.WaitGroup
	closing    chan struct{} // closed, under mu, by Close
}

// identical is what is known about the checks of one app, tree and test selection.
type identical struct {
	pass      *pass
	submitted map[string]bool // workspaces that asked for it: asking again means to run it again
	failures  int             // runs that did not pass
	touched   time.Time
}

// pass is a check that passed whole.
type pass struct {
	job, workspace string
	simulator      string // eve.yml's check.simulator, to pick the device type again
	in             inputs
	at             time.Time
}

// inputs are digests of what a check's outcome depends on besides its tree and test selection.
type inputs struct {
	host string // eve's version, server.yml, the app's secret values, and Xcode
	sim  string // the Simulator runtime's build and the device type
}

// NewReuse returns an empty memory of passed checks.
func NewReuse(cfg *config.Server, st *store.Store, r run.Runner, version string) *Reuse {
	u := &Reuse{Config: cfg, Store: st, Runner: r, Version: version, Now: time.Now, checks: map[string]*identical{}, closing: make(chan struct{})}
	_, _ = rand.Read(u.key[:])
	return u
}

// Wait returns once every check that has ended is either remembered or not.
func (u *Reuse) Wait() { u.confirming.Wait() }

// Close cancels the looks still under way, whose passes are then not remembered, and waits for them.
func (u *Reuse) Close() {
	u.mu.Lock()
	if !u.closed() {
		close(u.closing)
	}
	u.mu.Unlock()
	u.Wait()
}

func (u *Reuse) closed() bool {
	select {
	case <-u.closing:
		return true
	default:
		return false
	}
}

// Find returns the passed check that can stand in for req, just submitted from workspace. It
// also records the submit: the same workspace asking again is a deliberate rerun.
func (u *Reuse) Find(ctx context.Context, req api.JobRequest, workspace string) (store.Job, bool) {
	fp := store.CheckFingerprint(req)
	if u == nil || fp == "" || workspace == "" {
		return store.Job{}, false
	}
	first := u.submit(fp, workspace)
	p := u.passed(fp)
	if !first || req.Options.NoReuse || p == nil || p.workspace == "" || p.workspace == workspace {
		return store.Job{}, false
	}
	j, err := u.Store.Get(ctx, p.job)
	if err != nil || !passedWhole(j) {
		return store.Job{}, false
	}
	if _, err := os.Stat(filepath.Join(u.Config.DataDir, "jobs", j.ID, "logs", "test.log")); err != nil {
		return store.Job{}, false // nothing left to show for it
	}
	ctx, cancel := context.WithTimeout(ctx, reuseLookup)
	defer cancel()
	// Again after looking: an identical check may have failed meanwhile.
	if now, err := u.inputs(ctx, req.App, p.simulator); err != nil || now != p.in || u.passed(fp) != p {
		return store.Job{}, false
	}
	return j, true
}

// passedWhole reports whether j ran tests, all it was asked for, and passed.
func passedWhole(j store.Job) bool {
	t := j.Result.Tests
	return j.State == api.StateSucceeded && j.Result.Reused == "" &&
		t != nil && t.Passed > 0 && t.Failed == 0 && len(t.NotRun) == 0
}

// entry returns fp's record, creating it; the caller holds u.mu.
func (u *Reuse) entry(fp string) *identical {
	now := u.Now()
	e := u.checks[fp]
	if e == nil {
		for k, old := range u.checks {
			if !within(old.touched, now, 2*ReuseWindow) {
				delete(u.checks, k)
			}
		}
		e = &identical{submitted: map[string]bool{}}
		u.checks[fp] = e
	}
	e.touched = now
	return e
}

func (u *Reuse) submit(fp, workspace string) (first bool) {
	u.mu.Lock()
	defer u.mu.Unlock()
	e := u.entry(fp)
	first = !e.submitted[workspace]
	e.submitted[workspace] = true
	return first
}

// passed returns fp's latest pass while it is fresh.
func (u *Reuse) passed(fp string) *pass {
	u.mu.Lock()
	defer u.mu.Unlock()
	if e := u.checks[fp]; e != nil && e.pass != nil && within(e.pass.at, u.Now(), ReuseWindow) {
		return e.pass
	}
	return nil
}

// within reports whether now is at most d after t, by the wall clock and by the monotonic one:
// setting the clock back must not make a pass younger, and the monotonic clock may stop while
// the Mac sleeps.
func within(t, now time.Time, d time.Duration) bool {
	wall := now.Round(0).Sub(t.Round(0))
	return wall >= 0 && wall <= d && now.Sub(t) <= d
}

// checkRun follows one check from its start, to remember it if it passes whole.
type checkRun struct {
	u         *Reuse
	fp        string
	failures  int
	xcode     xcode.Selected // as read before the run; empty if it could not be
	in        inputs         // "" for what could not be determined
	simulator string
	whole     bool // every test group ran at least one test
}

// begin notes what j starts with. The caller runs the check, fills in sim and whole, and calls end.
func (u *Reuse) begin(ctx context.Context, j store.Job) *checkRun {
	r := &checkRun{}
	if u == nil {
		return r
	}
	if r.fp = store.CheckFingerprint(j.Request); r.fp == "" {
		return r
	}
	r.u = u
	u.mu.Lock()
	r.failures = u.entry(r.fp).failures
	u.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, reuseLookup)
	defer cancel()
	r.in.host, r.xcode, _ = u.host(ctx, j.App)
	return r
}

// onSimulator notes the Simulator the tests run on.
func (r *checkRun) onSimulator(runtimes []xcode.SimRuntime, want string) {
	if r.u != nil {
		r.simulator = want
		r.in.sim, _ = r.u.sim(runtimes, want)
	}
}

// end remembers the check if it passed whole on inputs that are still the same, so that none
// changed under it. A check that did not pass forgets an earlier identical pass at once. Looking
// at the inputs again can take seconds, and the job still holds its slot though its result is
// out, so that happens on a goroutine of its own; until it is done, identical checks simply run.
func (r *checkRun) end(j store.Job) {
	u := r.u
	if u == nil {
		return
	}
	if j.State != api.StateSucceeded {
		u.mu.Lock()
		e := u.entry(r.fp)
		e.pass = nil
		e.failures++
		u.mu.Unlock()
		return
	}
	at := u.Now()
	if !r.whole || !passedWhole(j) || r.in.host == "" || r.in.sim == "" {
		return
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if !u.closed() {
		u.confirming.Go(func() { r.confirm(j, at) })
	}
}

// confirm looks at the inputs again and remembers j, which passed whole at the time given, if they
// are what it started with.
func (r *checkRun) confirm(j store.Job, at time.Time) {
	u := r.u
	ctx, cancel := context.WithTimeout(context.Background(), reuseLookup) // the job's own has ended
	defer cancel()
	go func() {
		select {
		case <-u.closing:
			cancel()
		case <-ctx.Done():
		}
	}()
	if now, err := u.inputs(ctx, j.App, r.simulator); err != nil || now != r.in {
		return
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if e := u.entry(r.fp); e.failures == r.failures { // else an identical check failed meanwhile
		e.pass = &pass{job: j.ID, workspace: j.Workspace, simulator: r.simulator, in: r.in, at: at}
	}
}

// inputs determines what a check of app would run with now.
func (u *Reuse) inputs(ctx context.Context, app, simulator string) (inputs, error) {
	host, _, err := u.host(ctx, app)
	if err != nil {
		return inputs{}, err
	}
	runtimes, err := u.tools().Runtimes(ctx)
	if err != nil {
		return inputs{}, err
	}
	sim, err := u.sim(runtimes, simulator)
	return inputs{host: host, sim: sim}, err
}

func (u *Reuse) tools() xcode.Tools {
	home, _ := os.UserHomeDir()
	return xcode.Tools{Runner: u.Runner, Env: xcode.ChildEnv(xcode.EnvSpec{Home: home, User: os.Getenv("USER")})}
}

func (u *Reuse) host(ctx context.Context, app string) (string, xcode.Selected, error) {
	var none xcode.Selected
	// A build without a revision of its own can't be told from another one.
	if v := u.Version; v == "" || v == "dev" || strings.Contains(v, "unknown") || strings.Contains(v, "dirty") {
		return "", none, fmt.Errorf("eve version %q does not identify the build", v)
	}
	a, ok := u.Config.AppFor(app)
	if !ok {
		return "", none, fmt.Errorf("app %s is not configured", app)
	}
	secrets := map[string]string{}
	for k, ref := range a.Secrets {
		v, err := config.ResolveSecret(ref)
		if err != nil {
			return "", none, err
		}
		secrets[k] = v
	}
	sel, err := u.tools().Selected(ctx)
	if err != nil {
		return "", none, err
	}
	if sel.DeveloperDir == "" || !strings.Contains(sel.Version, "Build version ") {
		return "", none, errors.New("the selected Xcode does not say which build it is")
	}
	// All of server.yml, not only what a check is known to read: it seldom changes.
	d, err := u.digest(u.Version, u.Config, app, secrets, sel.DeveloperDir, sel.Version)
	return d, sel, err
}

func (u *Reuse) sim(runtimes []xcode.SimRuntime, want string) (string, error) {
	runtime, deviceType, err := xcode.PickSimulator(runtimes, want)
	if err != nil {
		return "", err
	}
	for _, r := range runtimes {
		if r.Identifier == runtime && r.BuildVersion != "" {
			return u.digest(runtime, r.BuildVersion, deviceType)
		}
	}
	return "", fmt.Errorf("%s does not say which build it is", runtime)
}

// digest is keyed: secrets can be short, and a plain hash of one could be guessed.
func (u *Reuse) digest(parts ...any) (string, error) {
	b, err := json.Marshal(parts)
	if err != nil {
		return "", err
	}
	m := hmac.New(sha256.New, u.key[:])
	m.Write(b)
	return hex.EncodeToString(m.Sum(nil)), nil
}
