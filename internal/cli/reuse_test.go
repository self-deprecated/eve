package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/self-deprecated/eve/internal/api"
	"github.com/self-deprecated/eve/internal/client"
	"github.com/self-deprecated/eve/internal/config"
	"github.com/self-deprecated/eve/internal/queue"
	"github.com/self-deprecated/eve/internal/run"
)

// fakeMac answers like a build Mac's Apple tools.
type fakeMac struct {
	mu                                    sync.Mutex
	developerDir, xcode, runtime, devices string
	summary                               string // xcresulttool's JSON
	noRuntimes                            bool
	booted                                []string // UDID, name
	onTest                                func()
	calls                                 map[string]int
}

const allPassed = `{"result":"Passed","totalTestCount":3,"passedTests":3}`

func newFakeMac() *fakeMac {
	return &fakeMac{
		developerDir: "/Applications/Xcode.app/Contents/Developer", xcode: "Xcode 27.0\nBuild version 27A266a",
		runtime: "24A300", devices: "iPhone 17 Pro", summary: allPassed, calls: map[string]int{},
	}
}

func (m *fakeMac) handle(c run.Cmd) (string, int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	line := filepath.Base(c.Name) + " " + strings.Join(c.Args, " ")
	m.calls[strings.Join(strings.Fields(line)[:min(2, len(strings.Fields(line)))], " ")]++
	switch {
	case strings.HasPrefix(line, "xcode-select"):
		return m.developerDir + "\n", 0, nil
	case strings.HasPrefix(line, "xcodebuild -version"):
		return m.xcode + "\n", 0, nil
	case strings.HasPrefix(line, "xcodebuild test"):
		if m.onTest != nil {
			m.onTest()
		}
		for i, a := range c.Args {
			if a == "-resultBundlePath" {
				_ = os.MkdirAll(c.Args[i+1], 0o755)
				_ = os.WriteFile(filepath.Join(c.Args[i+1], "Info.plist"), []byte("x"), 0o600)
			}
		}
		if strings.Contains(m.summary, `"failedTests":1`) {
			return "** TEST FAILED **\n", 65, nil
		}
	case strings.HasPrefix(line, "xcrun simctl list -j runtimes"):
		if m.noRuntimes {
			return "CoreSimulator busy", 1, nil
		}
		return fmt.Sprintf(`{"runtimes":[{"identifier":"iOS-27-0","platform":"iOS","version":"27.0","buildversion":%q,"isAvailable":true,
			"supportedDeviceTypes":[{"identifier":%q,"name":%q,"productFamily":"iPhone"}]}]}`, m.runtime, m.devices, m.devices), 0, nil
	case strings.HasPrefix(line, "xcrun simctl list"):
		if m.booted == nil {
			return `{"devices":{}}`, 0, nil
		}
		return fmt.Sprintf(`{"devices":{"iOS":[{"udid":%q,"name":%q,"state":"Booted"}]}}`, m.booted[0], m.booted[1]), 0, nil
	case strings.HasPrefix(line, "xcrun simctl create"):
		m.booted = []string{fmt.Sprintf("0825B3D6-A17B-49A1-AC3C-%012d", m.calls["xcrun simctl"]), c.Args[2]}
		return m.booted[0] + "\n", 0, nil
	case strings.HasPrefix(line, "plutil"):
		return `{"app":{"ApplicationType":"User"}}`, 0, nil
	case strings.HasPrefix(line, "xcrun xcresulttool"):
		return m.summary, 0, nil
	}
	return "", 0, nil
}

// gatedRunner is the fake Mac's runner; gate, if set, runs before each command and may take its time.
type gatedRunner struct {
	run.Fake
	mu   sync.Mutex
	gate func(context.Context, run.Cmd) error
}

func (g *gatedRunner) Run(ctx context.Context, c run.Cmd) (run.Result, error) {
	g.mu.Lock()
	gate := g.gate
	g.mu.Unlock()
	if gate != nil {
		if err := gate(ctx, c); err != nil {
			return run.Result{ExitCode: -1}, err
		}
	}
	return g.Fake.Run(ctx, c)
}

// testRuns is how many times xcodebuild test ran.
func (m *fakeMac) testRuns() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.calls["xcodebuild test"]
}

// buildMac is a whole eve server, worker included, on a fake Mac, with checkouts to submit from.
type buildMac struct {
	*System
	mac    *fakeMac
	runner *gatedRunner
	cfg    *config.Server
	url    string
	token  string
	stop   func()
	secret string
}

const reuseYML = "app: driver\nproject: {xcodeproj: Driver.xcodeproj, scheme: Driver}\n"

func newBuildMac(t *testing.T) *buildMac {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("EVE_CONFIG_DIR", t.TempDir())
	secret := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(secret, []byte("hunter2"), 0o600); err != nil {
		t.Fatal(err)
	}
	b := &buildMac{mac: newFakeMac(), secret: secret, cfg: &config.Server{
		DataDir: t.TempDir(), Team: "T", Slots: 1,
		Apps: map[string]config.App{"driver": {BundleID: "d", Secrets: map[string]string{"API_KEY": "file:" + secret}}},
	}}
	b.start(t)
	t.Cleanup(func() { b.stop() })
	return b
}

func (b *buildMac) start(t *testing.T) {
	t.Helper()
	b.runner = &gatedRunner{Fake: run.Fake{Handler: b.mac.handle}}
	sys, err := assemble(b.cfg, "0.1.0+abc1234", slog.New(slog.NewTextHandler(io.Discard, nil)), b.runner)
	if err != nil {
		t.Fatal(err)
	}
	b.System = sys
	if b.token, err = sys.Store.CreateToken(context.Background(), "laptop", false); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(sys.Server.Handler())
	b.url = srv.URL
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = sys.Queue.Run(ctx) }()
	b.stop = func() { cancel(); <-done; srv.Close(); sys.Close() }
}

// checkout makes a git repository whose tree is the same for the same eve.yml.
func checkout(t *testing.T, yml string) string {
	t.Helper()
	dir := t.TempDir()
	_ = os.MkdirAll(filepath.Join(dir, "Driver.xcodeproj"), 0o755)
	for name, s := range map[string]string{"eve.yml": yml, "Driver.xcodeproj/project.pbxproj": "p", "App.swift": "let a = 1\n"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	git(t, dir, "init", "-q")
	git(t, dir, "add", ".")
	git(t, dir, "commit", "-qm", "one")
	return dir
}

func git(t *testing.T, dir string, args ...string) {
	t.Helper()
	c := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@t", "-c", "commit.gpgsign=false"}, args...)...)
	c.Dir = dir
	if out, err := c.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v %s", args, err, out)
	}
}

// check submits dir, waits for the result and until the server is done with the job.
func (b *buildMac) check(t *testing.T, dir string, args ...string) (int, api.Result) {
	t.Helper()
	code, r := b.submit(t, dir, args...)
	b.idle(t)
	b.Reuse.Wait()
	return code, r
}

// submit submits dir with the real CLI, waits, and returns the exit code and result.
func (b *buildMac) submit(t *testing.T, dir string, args ...string) (int, api.Result) {
	t.Helper()
	t.Chdir(dir)
	root, env := Root("test")
	var out, errOut bytes.Buffer
	env.Out, env.Err = &out, &errOut
	env.NewClient = func() (*client.Client, error) { return client.New(b.url, b.token), nil }
	root.SetArgs(append([]string{"submit", "check", "--wait", "--json"}, args...))
	code := 0
	if err := root.Execute(); err != nil {
		code = 1
		var ee *ExitError
		if errors.As(err, &ee) {
			code = ee.Code
		}
	}
	var r api.Result
	if err := json.Unmarshal(out.Bytes(), &r); err != nil {
		t.Fatalf("%v: %s %s", err, out.String(), errOut.String())
	}
	return code, r
}

// idle waits until the worker has let go of the last job, which it does after the job's end.
func (b *buildMac) idle(t *testing.T) {
	t.Helper()
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if unlock, err := queue.Lock(b.cfg.DataDir, false); err == nil {
			unlock()
			_, _ = b.Store.Queued(context.Background())
			return
		}
	}
	t.Fatal("the worker never went idle")
}

const testedYML = reuseYML + "check: {test: true}\n"

func TestAnIdenticalCheckIsReusedAcrossCheckouts(t *testing.T) {
	b := newBuildMac(t)
	one, two, three := checkout(t, testedYML), checkout(t, testedYML), checkout(t, testedYML)
	_, first := b.check(t, one)
	if first.Outcome != api.StateSucceeded || first.Reused != "" || first.Tests == nil {
		t.Fatalf("%+v", first)
	}

	code, r := b.check(t, two)
	if code != api.ExitOK || r.Outcome != api.StateSucceeded || r.Reused != first.ID || r.ID == first.ID || b.mac.testRuns() != 1 {
		t.Fatalf("exit %d, %d test runs, %+v", code, b.mac.testRuns(), r)
	}
	// What a client that doesn't know "reused" shows: no counts it could take for this job's.
	if r.Tests != nil || len(r.Notes) != 1 || !strings.Contains(r.Notes[0].Detail, "Tests were not rerun. "+first.ID+" passed 3 tests") {
		t.Fatalf("the result must say plainly what happened: %+v", r)
	}
	if out := FormatResult(r) + FormatJobs([]api.Result{r}); strings.Count(out, "not rerun") != 2 || r.Source.SHA256 == "" {
		t.Fatalf("%s", out)
	}

	// A commit that leaves the tree alone changes nothing, and reuse names the original run.
	git(t, three, "commit", "-q", "--allow-empty", "-m", "nothing")
	if _, r = b.check(t, three); r.Reused != first.ID {
		t.Fatalf("%+v", r)
	}
	// Asking again from a checkout that already asked means to run it, whoever's pass it was.
	for i, dir := range []string{one, two, three} {
		if _, r = b.check(t, dir); r.Reused != "" || r.Tests == nil || b.mac.testRuns() != 2+i {
			t.Fatalf("a resubmit from the same checkout is a rerun: %+v", r)
		}
	}
	if _, r = b.check(t, checkout(t, testedYML), "--no-reuse"); r.Reused != "" || b.mac.testRuns() != 5 {
		t.Fatalf("--no-reuse always runs: %+v", r)
	}
}

func TestReuseNeedsEveryInputUnchanged(t *testing.T) {
	const grouped = reuseYML + "check: {test: true, groups: {default: {only: [A]}, ui: {only: [B]}}}\n"
	day := 24 * time.Hour
	after := func(d time.Duration) func(*testing.T, *buildMac) {
		return func(_ *testing.T, b *buildMac) { b.Reuse.Now = func() time.Time { return time.Now().Add(d) } }
	}
	mac := func(f func(*fakeMac)) func(*testing.T, *buildMac) {
		return func(_ *testing.T, b *buildMac) { b.mac.mu.Lock(); defer b.mac.mu.Unlock(); f(b.mac) }
	}
	for _, c := range []struct {
		name   string
		change func(*testing.T, *buildMac)
		yml    string // the second checkout's, if another
		args   []string
		reused bool
	}{
		{name: "nothing", reused: true},
		{name: "tree", yml: grouped + "# x\n"},
		{name: "test selection", args: []string{"--tests", "ui"}},
		{name: "Xcode build", change: mac(func(m *fakeMac) { m.xcode = "Xcode 27.0\nBuild version 27A266b" })},
		{name: "Xcode build unknown", change: mac(func(m *fakeMac) { m.xcode = "Xcode 27.0" })},
		{name: "selected Xcode", change: mac(func(m *fakeMac) { m.developerDir = "/Applications/Xcode-beta.app/Contents/Developer" })},
		{name: "Simulator runtime build", change: mac(func(m *fakeMac) { m.runtime = "24A301" })},
		{name: "Simulator runtime build unknown", change: mac(func(m *fakeMac) { m.runtime = "" })},
		{name: "device type", change: mac(func(m *fakeMac) { m.devices = "iPhone 18 Pro" })},
		{name: "server config", change: func(_ *testing.T, b *buildMac) { b.cfg.Path = []string{"/opt/node/bin"} }},
		{name: "secret value", change: func(t *testing.T, b *buildMac) {
			if err := os.WriteFile(b.secret, []byte("hunter3"), 0o600); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "eve version", change: func(_ *testing.T, b *buildMac) { b.Reuse.Version = "0.1.0+def5678" }},
		{name: "eve version unknown", change: func(_ *testing.T, b *buildMac) { b.Reuse.Version = "0.1.0+unknown" }},
		{name: "23 h later", change: after(day - time.Hour), reused: true},
		{name: "24 h later", change: after(day + time.Second)},
		{name: "clock set back", change: after(-time.Hour)},
		{name: "job directory pruned", change: func(t *testing.T, b *buildMac) {
			if err := os.RemoveAll(filepath.Join(b.cfg.DataDir, "jobs")); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "server restarted", change: func(t *testing.T, b *buildMac) { b.stop(); b.start(t) }},
	} {
		t.Run(c.name, func(t *testing.T) {
			b := newBuildMac(t)
			_, first := b.check(t, checkout(t, grouped))
			if first.Outcome != api.StateSucceeded {
				t.Fatalf("%+v", first)
			}
			if c.change != nil {
				c.change(t, b)
			}
			yml := grouped
			if c.yml != "" {
				yml = c.yml
			}
			_, r := b.check(t, checkout(t, yml), c.args...)
			if r.Outcome != api.StateSucceeded || (r.Reused == first.ID) != c.reused || (r.Tests == nil) != c.reused {
				t.Fatalf("want reused %v: %+v", c.reused, r)
			}
		})
	}
}

func TestReuseWithUnreadableInputsRunsTheCheck(t *testing.T) {
	for name, spoil := range map[string]func(*buildMac){
		"secret":   func(b *buildMac) { _ = os.Remove(b.secret) },
		"runtimes": func(b *buildMac) { b.mac.mu.Lock(); b.mac.noRuntimes = true; b.mac.mu.Unlock() },
	} {
		b := newBuildMac(t)
		b.check(t, checkout(t, testedYML))
		spoil(b)
		if _, r := b.check(t, checkout(t, testedYML)); r.Outcome != api.StateFailed || r.Reused != "" {
			t.Fatalf("%s: %+v", name, r)
		}
	}
}

func TestOnlyAWholePassIsReused(t *testing.T) {
	for _, c := range []struct {
		name, yml, summary string
		during             func(*buildMac)
		args               []string
	}{
		{name: "build only", yml: reuseYML},
		{name: "every test skipped", yml: testedYML, summary: `{"result":"Skipped","totalTestCount":3,"skippedTests":3}`},
		{name: "no tests", yml: testedYML, summary: `{"result":"unknown"}`},
		{name: "failed", yml: testedYML, summary: `{"result":"Failed","totalTestCount":3,"passedTests":2,"failedTests":1}`},
		{name: "Xcode changed meanwhile", yml: testedYML, during: func(b *buildMac) { b.mac.xcode = "Xcode 27.0\nBuild version 27A1" }},
	} {
		t.Run(c.name, func(t *testing.T) {
			b := newBuildMac(t)
			if c.summary != "" {
				b.mac.summary = c.summary
			}
			if c.during != nil {
				b.mac.onTest = func() { c.during(b) }
			}
			_, first := b.check(t, checkout(t, c.yml))
			if _, r := b.check(t, checkout(t, c.yml)); r.Reused != "" || r.Outcome != first.Outcome {
				t.Fatalf("%+v", r)
			}
		})
	}
}

func TestReuseEndsWithTheOriginalRunAndWithAFailure(t *testing.T) {
	b := newBuildMac(t)
	_, first := b.check(t, checkout(t, testedYML))
	b.Reuse.Now = func() time.Time { return time.Now().Add(23 * time.Hour) }
	if _, r := b.check(t, checkout(t, testedYML)); r.Reused != first.ID {
		t.Fatalf("%+v", r)
	}
	b.Reuse.Now = func() time.Time { return time.Now().Add(25 * time.Hour) }
	_, second := b.check(t, checkout(t, testedYML))
	if second.Reused != "" || b.mac.testRuns() != 2 {
		t.Fatalf("a reused result must not extend the original's 24 h: %+v", second)
	}
	// The same tree then fails (a flaky test): its earlier pass proves nothing any more.
	b.mac.mu.Lock()
	b.mac.summary = `{"result":"Failed","totalTestCount":3,"passedTests":2,"failedTests":1}`
	b.mac.mu.Unlock()
	if code, r := b.check(t, checkout(t, testedYML), "--no-reuse"); code != api.ExitFailed || r.Reused != "" {
		t.Fatalf("%d %+v", code, r)
	}
	b.mac.mu.Lock()
	b.mac.summary = allPassed
	b.mac.mu.Unlock()
	if _, r := b.check(t, checkout(t, testedYML)); r.Reused != "" || r.Tests == nil {
		t.Fatalf("%+v", r)
	}
}

func TestTwoSubmitsAtOnce(t *testing.T) {
	b := newBuildMac(t)
	_, first := b.check(t, checkout(t, testedYML))
	stored, err := b.Store.Get(context.Background(), first.ID)
	if err != nil {
		t.Fatal(err)
	}
	// Twice from one checkout, and once each from two others.
	var wg sync.WaitGroup
	var mu sync.Mutex
	reused := map[string]int{}
	for _, ws := range []string{"twice", "twice", "x", "y"} {
		wg.Go(func() {
			req := stored.Request
			req.IdempotencyKey, req.Source.Workspace = "", ws
			c, err := client.New(b.url, b.token).Submit(context.Background(), req)
			if err != nil {
				t.Error(err)
				return
			}
			r, err := client.New(b.url, b.token).Wait(context.Background(), c.ID, client.WaitOptions{})
			if err != nil || !r.Outcome.Terminal() || c.Reused != "" && (c.Reused != first.ID || c.State != api.StateSucceeded || r.Reused != first.ID) {
				t.Errorf("%v %+v %+v", err, c, r)
			}
			if j, _ := b.Store.Get(context.Background(), c.ID); c.Reused != "" && j.Fingerprint != "" {
				t.Error("nobody may join a check that is about to be reused")
			}
			mu.Lock()
			defer mu.Unlock()
			if c.Reused != "" {
				reused[ws]++
			}
		})
	}
	wg.Wait()
	if reused["twice"] > 1 || reused["x"] != 1 || reused["y"] != 1 {
		t.Fatalf("reused: %v", reused)
	}
}

// holdSecondLook makes the first look at Xcode after a test run hang until release is called or
// the look is cancelled, as a slow xcodebuild does; held is closed once it hangs, over once it ends.
func (b *buildMac) holdSecondLook(t *testing.T) (held, over chan struct{}, release func()) {
	t.Helper()
	held, over = make(chan struct{}), make(chan struct{})
	released := make(chan struct{})
	var tested, hung bool
	b.runner.mu.Lock()
	defer b.runner.mu.Unlock()
	b.runner.gate = func(ctx context.Context, c run.Cmd) error {
		b.runner.mu.Lock()
		if len(c.Args) > 0 && c.Args[0] == "test" {
			tested = true
		}
		hang := tested && !hung && len(c.Args) > 0 && c.Args[0] == "-version"
		hung = hung || hang
		b.runner.mu.Unlock()
		if !hang {
			return nil
		}
		close(held)
		defer close(over)
		select {
		case <-released:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	release = sync.OnceFunc(func() { close(released) })
	t.Cleanup(release)
	return held, over, release
}

func TestASlowSecondLookHoldsUpNothing(t *testing.T) {
	b := newBuildMac(t) // one slot
	held, over, release := b.holdSecondLook(t)
	_, first := b.submit(t, checkout(t, testedYML))
	<-held
	b.idle(t)
	select {
	case <-over:
		t.Fatal("the slot stayed busy until the look at the inputs gave up")
	default:
	}

	// An identical check does not count on a pass that isn't confirmed, and an unrelated one runs.
	_, second := b.submit(t, checkout(t, testedYML))
	_, other := b.submit(t, checkout(t, testedYML+"# other\n"))
	if first.Outcome != api.StateSucceeded || second.Tests == nil || second.Reused != "" || other.Tests == nil || b.mac.testRuns() != 3 {
		t.Fatalf("%+v %+v %+v", first, second, other)
	}
	b.idle(t)
	release()
	b.Reuse.Wait()
	if _, r := b.check(t, checkout(t, testedYML)); r.Reused != first.ID && r.Reused != second.ID {
		t.Fatalf("once confirmed, a pass is reused: %+v", r)
	}
}

func TestWhatHappensDuringTheSecondLookCounts(t *testing.T) {
	for name, meanwhile := range map[string]func(*testing.T, *buildMac){
		"an identical check fails": func(t *testing.T, b *buildMac) {
			b.mac.mu.Lock()
			b.mac.summary = `{"result":"Failed","totalTestCount":3,"passedTests":2,"failedTests":1}`
			b.mac.mu.Unlock()
			if code, r := b.submit(t, checkout(t, testedYML)); code != api.ExitFailed {
				t.Fatalf("%d %+v", code, r)
			}
			b.idle(t)
			b.mac.mu.Lock()
			b.mac.summary = allPassed
			b.mac.mu.Unlock()
		},
		"Xcode changes": func(_ *testing.T, b *buildMac) {
			b.mac.mu.Lock()
			b.mac.xcode = "Xcode 27.0\nBuild version 27A1"
			b.mac.mu.Unlock()
		},
	} {
		t.Run(name, func(t *testing.T) {
			b := newBuildMac(t)
			held, _, release := b.holdSecondLook(t)
			b.submit(t, checkout(t, testedYML))
			<-held
			meanwhile(t, b)
			release()
			b.Reuse.Wait()
			if _, r := b.check(t, checkout(t, testedYML)); r.Reused != "" || r.Tests == nil {
				t.Fatalf("%+v", r)
			}
		})
	}
}

func TestShutdownCancelsTheSecondLook(t *testing.T) {
	b := newBuildMac(t)
	held, _, _ := b.holdSecondLook(t)

	_, first := b.submit(t, checkout(t, testedYML))
	<-held
	b.stop() // returns although nobody releases the look
	b.start(t)
	if _, r := b.check(t, checkout(t, testedYML)); r.Reused != "" || first.Outcome != api.StateSucceeded {
		t.Fatalf("%+v", r)
	}
}

func TestACheckReadsXcodeOnceBeforeAndOnceAfter(t *testing.T) {
	b := newBuildMac(t)
	pinned := testedYML + "xcode: \"27\"\n"
	if _, r := b.check(t, checkout(t, pinned)); r.Outcome != api.StateSucceeded {
		t.Fatalf("%+v", r)
	}
	b.mac.mu.Lock()
	defer b.mac.mu.Unlock()
	if v, s := b.mac.calls["xcodebuild -version"], b.mac.calls["xcode-select -p"]; v != 2 || s != 2 {
		t.Fatalf("xcodebuild -version ran %d times, xcode-select %d", v, s)
	}
}
