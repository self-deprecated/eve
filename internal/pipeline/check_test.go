package pipeline

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/self-deprecated/eve/internal/api"
	"github.com/self-deprecated/eve/internal/config"
	"github.com/self-deprecated/eve/internal/queue"
	"github.com/self-deprecated/eve/internal/run"
	"github.com/self-deprecated/eve/internal/simulator"
	"github.com/self-deprecated/eve/internal/store"
	"github.com/self-deprecated/eve/internal/xcode"
)

const (
	simUDID  = "0825B3D6-A17B-49A1-AC3C-0DADB895B9F8"
	simUDID2 = "2A8D25F8-B2D2-4E62-9CCE-A0A0C764B856"
)

// simctlSim answers like simctl, xcodebuild test and xcresulttool.
type simctlSim struct {
	mu              sync.Mutex
	summary         string   // xcresulttool's JSON; "" = the test run wrote no result bundle
	summaries       []string // per xcodebuild test call, in order, instead of summary
	testArgs        [][]string
	testExit        int
	testLog         string
	orphans         []string
	created         []string
	shutdown        []string
	boots           []string
	uninstalled     []string
	resets          []string
	devices         []*fakeDevice // in creation order; the first gets simUDID, the second simUDID2
	bootFailure     string
	resetFailure    bool
	shutdownFailure bool
	onBoot          func()
	onCreate        func()
	onTest          func()
	runtimes        string // instead of runtimesJSON
	updates         int    // dyld shared cache builds
	updateFailure   bool
}

const runtimesJSON = `{"runtimes":[
 {"identifier":"com.apple.CoreSimulator.SimRuntime.iOS-18-0","platform":"iOS","version":"18.0","isAvailable":true,
  "supportedDeviceTypes":[{"identifier":"com.apple.CoreSimulator.SimDeviceType.iPhone-16","name":"iPhone 16","productFamily":"iPhone"}]},
 {"identifier":"com.apple.CoreSimulator.SimRuntime.iOS-26-5","platform":"iOS","version":"26.5","isAvailable":true,
  "supportedDeviceTypes":[
   {"identifier":"com.apple.CoreSimulator.SimDeviceType.iPhone-17-Pro-Max","name":"iPhone 17 Pro Max","productFamily":"iPhone"},
   {"identifier":"com.apple.CoreSimulator.SimDeviceType.iPhone-17-Pro","name":"iPhone 17 Pro","productFamily":"iPhone"},
   {"identifier":"com.apple.CoreSimulator.SimDeviceType.iPad-Pro-13","name":"iPad Pro 13-inch","productFamily":"iPad"},
   {"identifier":"com.apple.CoreSimulator.SimDeviceType.iPhone-11","name":"iPhone 11","productFamily":"iPhone"}]}]}`

type fakeDevice struct{ udid, name, state string }

func (s *simctlSim) device(udid string) *fakeDevice {
	for _, d := range s.devices {
		if d.udid == udid {
			return d
		}
	}
	return &fakeDevice{}
}

// last is the most recently created device.
func (s *simctlSim) last() *fakeDevice {
	if len(s.devices) == 0 {
		return &fakeDevice{}
	}
	return s.devices[len(s.devices)-1]
}

func (s *simctlSim) handle(c run.Cmd) (string, int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	a := c.Args
	switch {
	case c.Name == "/usr/bin/xcode-select":
		return "/Applications/Xcode.app/Contents/Developer\n", 0, nil
	case c.Name == "/usr/bin/sw_vers":
		return "25G342\n", 0, nil
	case c.Name == "/usr/bin/xcrun" && a[0] == "simctl":
		switch a[1] {
		case "runtime":
			s.updates++
			if s.updateFailure {
				return "cancelled", 1, nil
			}
		case "list":
			if a[3] == "runtimes" {
				if s.runtimes != "" {
					return s.runtimes, 0, nil
				}
				return runtimesJSON, 0, nil
			}
			var ds []string
			for _, o := range s.orphans {
				ds = append(ds, `{"udid":"`+o+`","name":"eve-j_old"}`)
			}
			for _, d := range s.devices {
				ds = append(ds, `{"udid":"`+d.udid+`","name":"`+d.name+`","state":"`+d.state+`"}`)
			}
			return `{"devices":{"iOS-26-5":[{"udid":"KEEP","name":"My iPhone","state":"Booted"}` + strings.Repeat(",", min(len(ds), 1)) + strings.Join(ds, ",") + `]}}`, 0, nil
		case "create":
			s.created = append(s.created, a[2]+" "+a[3]+" "+a[4])
			udid := []string{simUDID, simUDID2}[len(s.devices)]
			s.devices = append(s.devices, &fakeDevice{udid: udid, name: a[2], state: "Shutdown"})
			if s.onCreate != nil {
				s.onCreate()
			}
			return udid + "\n", 0, nil
		case "boot", "bootstatus":
			if s.onBoot != nil {
				s.onBoot()
			}
			if a[1] == "boot" {
				s.boots = append(s.boots, a[2])
			}
			s.device(a[2]).state = "Booted"
			if s.bootFailure == a[1] {
				return "boot failed", 1, nil
			}
		case "listapps":
			return "{ ... }", 0, nil
		case "uninstall":
			s.uninstalled = append(s.uninstalled, a[2]+" "+a[3])
		case "privacy", "keychain":
			s.resets = append(s.resets, a[1]+" "+a[2])
			if s.resetFailure {
				return "unable to reset", 1, nil
			}
		case "shutdown":
			s.shutdown = append(s.shutdown, a[2])
			if s.shutdownFailure {
				return "CoreSimulator busy", 1, nil
			}
			s.device(a[2]).state = "Shutdown"
		case "delete", "erase":
			panic("must never erase/delete Simulator data")
		}
		return "", 0, nil
	case c.Name == "/usr/bin/xcodebuild" && a[0] == "test":
		if s.onTest != nil {
			s.onTest()
		}
		s.testArgs = append(s.testArgs, a)
		if len(s.summaries) > 0 {
			s.summary, s.summaries = s.summaries[0], s.summaries[1:]
		}
		if s.summary != "" {
			for i, x := range a {
				if x == "-resultBundlePath" {
					_ = os.MkdirAll(a[i+1], 0o755)
					_ = os.WriteFile(filepath.Join(a[i+1], "Info.plist"), []byte("x"), 0o644)
				}
			}
		}
		return s.testLog, s.testExit, nil
	case c.Name == "/usr/bin/plutil":
		return `{"ai.selfdeprecated.lineage":{"ApplicationType":"User"},"com.apple.Preferences":{"ApplicationType":"System"}}`, 0, nil
	case c.Name == "/usr/bin/xcrun" && a[0] == "xcresulttool":
		return s.summary, 0, nil
	}
	return "", 0, nil
}

func newCheckHarness(t *testing.T, eveYML string, sim *simctlSim) (*queue.Queue, *store.Store, *run.Fake, store.Job) {
	return newCheckHarnessWith(t, eveYML, sim, api.JobOptions{})
}

func newCheckHarnessWith(t *testing.T, eveYML string, sim *simctlSim, opts api.JobOptions, configure ...func(*config.Server)) (*queue.Queue, *store.Store, *run.Fake, store.Job) {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "eve.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	repo := filepath.Join(dir, "lineage")
	_ = os.MkdirAll(filepath.Join(repo, "Lineage.xcodeproj"), 0o755)
	_ = os.WriteFile(filepath.Join(repo, "eve.yml"), []byte(eveYML), 0o644)
	cfg := &config.Server{DataDir: dir, Apps: map[string]config.App{"lineage": {BundleID: "ai.selfdeprecated.lineage"}}}
	for _, c := range configure {
		c(cfg)
	}
	f := &run.Fake{Handler: sim.handle}
	d := &Deps{Config: cfg, Store: st, Runner: f, Sources: fakeSources{}, Classifier: fakeClassifier{}}
	q := queue.New(st, dir, map[api.Verb]queue.Pipeline{api.VerbCheck: NewCheck(d)}, nil, nil)
	j, _, err := st.CreateJob(context.Background(), store.Job{App: "lineage", Verb: api.VerbCheck, Request: api.JobRequest{
		App: "lineage", Verb: api.VerbCheck, Source: api.JobSource{Path: repo, Commit: "abc1234", WorkspaceLabel: "lineage"}, Options: opts,
	}})
	if err != nil {
		t.Fatal(err)
	}
	return q, st, f, j
}

const lineageYML = "app: lineage\nproject: {xcodeproj: Lineage.xcodeproj, scheme: Lineage}\n"

func TestCheckBuildsForTheSimulatorSignedAdHoc(t *testing.T) {
	sim := &simctlSim{}
	q, st, f, j := newCheckHarness(t, lineageYML, sim)
	q.Exec(context.Background(), j)
	got, _ := st.Get(context.Background(), j.ID)
	if got.State != api.StateSucceeded || got.Result.Tests != nil || got.Result.Source.Commit != "abc1234" {
		t.Fatalf("%s %+v", got.State, got.Result)
	}
	c, err := f.Find("xcodebuild build")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(c.Args, "generic/platform=iOS Simulator") || !slices.Contains(c.Args, "CODE_SIGN_IDENTITY=-") {
		t.Fatalf("not an ad-hoc signed Simulator build: %v", c.Args)
	}
	if _, err := f.Find("simctl"); err == nil {
		t.Fatal("a build-only check must not create a Simulator")
	}
}

func TestCheckRunsTestsOnANewWarmSimulator(t *testing.T) {
	sim := &simctlSim{orphans: []string{"ORPHAN-1"}, summary: `{"result":"Passed","totalTestCount":75,"passedTests":74,"skippedTests":1,"failedTests":0,"testFailures":[]}`}
	q, st, f, j := newCheckHarness(t, lineageYML+"check: {test: true}\n", sim)
	q.Exec(context.Background(), j)
	got, _ := st.Get(context.Background(), j.ID)
	if got.State != api.StateSucceeded {
		t.Fatalf("%s %+v", got.State, got.Result.Failure)
	}
	tests := got.Result.Tests
	if tests == nil || tests.Passed != 74 || tests.Skipped != 1 || tests.Total != 75 || tests.Simulator != "iPhone 17 Pro, iOS 26.5" {
		t.Fatalf("tests: %+v", tests)
	}
	if len(sim.created) != 1 || sim.created[0] != "eve-warm-"+j.ID+" com.apple.CoreSimulator.SimDeviceType.iPhone-17-Pro com.apple.CoreSimulator.SimRuntime.iOS-26-5" {
		t.Fatalf("created: %v", sim.created)
	}
	if len(sim.shutdown) != 0 || len(sim.resets) != 0 {
		t.Fatalf("a new warm device stays booted and needs no reset: shutdown %v resets %v", sim.shutdown, sim.resets)
	}
	ds, _ := st.Simulators(context.Background())
	if len(ds) != 1 || ds[0].Warm != "com.apple.CoreSimulator.SimDeviceType.iPhone-17-Pro com.apple.CoreSimulator.SimRuntime.iOS-26-5" ||
		ds[0].Uses != 1 || ds[0].Settled || !ds[0].ReleasedAt.IsZero() {
		t.Fatalf("registry: %+v", ds)
	}
	c, _ := f.Find("xcodebuild test")
	if !slices.Contains(c.Args, "platform=iOS Simulator,id="+simUDID) || !slices.Contains(c.Args, "CODE_SIGN_IDENTITY=-") ||
		!strings.Contains(c.String(), "-collect-test-diagnostics never") {
		t.Fatalf("test args: %v", c.Args)
	}
}

// nextCheck queues another check of the same source.
func nextCheck(t *testing.T, st *store.Store, j store.Job) store.Job {
	t.Helper()
	n, _, err := st.CreateJob(context.Background(), store.Job{App: j.App, Verb: j.Verb, Request: j.Request})
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func eventMessages(t *testing.T, st *store.Store, id string) []string {
	t.Helper()
	es, err := st.Events(context.Background(), id, 0)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range es {
		out = append(out, e.Message)
	}
	return out
}

func TestCheckResetsAndReusesTheWarmSimulator(t *testing.T) {
	sim := &simctlSim{summary: `{"result":"Passed","totalTestCount":1,"passedTests":1}`}
	q, st, _, j := newCheckHarness(t, lineageYML+"check: {test: true}\n", sim)
	q.Exec(context.Background(), j)
	j2 := nextCheck(t, st, j)
	q.Exec(context.Background(), j2)
	got, _ := st.Get(context.Background(), j2.ID)
	if got.State != api.StateSucceeded {
		t.Fatalf("%s %+v", got.State, got.Result.Failure)
	}
	if len(sim.created) != 1 || !slices.Equal(sim.boots, []string{simUDID}) || len(sim.shutdown) != 0 {
		t.Fatalf("the second check must reuse the booted device: created %v boots %v shutdown %v", sim.created, sim.boots, sim.shutdown)
	}
	if !slices.Equal(sim.uninstalled, []string{simUDID + " ai.selfdeprecated.lineage"}) ||
		!slices.Equal(sim.resets, []string{"privacy " + simUDID, "keychain " + simUDID}) {
		t.Fatalf("reset: uninstalled %v resets %v", sim.uninstalled, sim.resets)
	}
	ds, _ := st.Simulators(context.Background())
	if len(ds) != 1 || ds[0].Uses != 2 || ds[0].JobID != j2.ID {
		t.Fatalf("registry: %+v", ds)
	}
	if len(sim.testArgs) != 2 || !slices.Contains(sim.testArgs[1], "platform=iOS Simulator,id="+simUDID) {
		t.Fatalf("test runs: %v", sim.testArgs)
	}
	notes := strings.Join(eventMessages(t, st, j2.ID), "\n")
	if !strings.Contains(notes, "reset the warm Simulator (check 2 on it)") {
		t.Fatalf("events: %s", notes)
	}
}

func TestCheckDoesNotShareAWarmSimulatorWithACheckStillRunning(t *testing.T) {
	sim := &simctlSim{summary: `{"result":"Passed","totalTestCount":1,"passedTests":1}`}
	q, st, _, j := newCheckHarness(t, lineageYML+"check: {test: true}\n", sim)
	q.Exec(context.Background(), j)
	// Another slot's check now has the warm device and is still running.
	running := nextCheck(t, st, j)
	if _, _, err := st.Transition(context.Background(), running.ID, store.Transition{To: api.StateTesting}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.UseWarmSimulator(context.Background(), simUDID, running.ID, time.Now()); err != nil {
		t.Fatal(err)
	}
	j3 := nextCheck(t, st, j)
	q.Exec(context.Background(), j3)
	got, _ := st.Get(context.Background(), j3.ID)
	if got.State != api.StateSucceeded {
		t.Fatalf("%s %+v", got.State, got.Result.Failure)
	}
	if len(sim.created) != 2 || len(sim.resets) != 0 || len(sim.shutdown) != 0 {
		t.Fatalf("the check must get a warm device of its own: created %v resets %v shutdown %v", sim.created, sim.resets, sim.shutdown)
	}
	if len(sim.testArgs) != 2 || !slices.Contains(sim.testArgs[1], "platform=iOS Simulator,id="+simUDID2) {
		t.Fatalf("test runs: %v", sim.testArgs)
	}
	ds, _ := st.Simulators(context.Background())
	if len(ds) != 2 || ds[0].Warm == "" || ds[1].Warm == "" {
		t.Fatalf("both stay warm for later checks: %+v", ds)
	}
}

func TestCheckReplacesAWarmSimulatorItCannotReuse(t *testing.T) {
	for _, c := range []struct {
		name  string
		spoil func(*simctlSim, *store.Store, store.Job)
	}{
		{"reset fails", func(s *simctlSim, _ *store.Store, _ store.Job) { s.resetFailure = true }},
		{"renamed", func(s *simctlSim, _ *store.Store, _ store.Job) { s.devices[0].name = "My test phone" }},
		{"worn", func(_ *simctlSim, st *store.Store, j store.Job) {
			for range simulator.WarmUses - 1 {
				_, _ = st.UseWarmSimulator(context.Background(), simUDID, j.ID, time.Now())
			}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			sim := &simctlSim{summary: `{"result":"Passed","totalTestCount":1,"passedTests":1}`}
			q, st, _, j := newCheckHarness(t, lineageYML+"check: {test: true}\n", sim)
			q.Exec(context.Background(), j)
			c.spoil(sim, st, j)
			j2 := nextCheck(t, st, j) // a new device needs no reset, so a failing reset only hits the old one
			q.Exec(context.Background(), j2)
			got, _ := st.Get(context.Background(), j2.ID)
			if got.State != api.StateSucceeded || len(sim.created) != 2 || sim.last().udid != simUDID2 || sim.last().state != "Booted" {
				t.Fatalf("%s %+v created %v", got.State, got.Result.Failure, sim.created)
			}
			ds, _ := st.Simulators(context.Background())
			warm := 0
			for _, d := range ds {
				if d.Warm != "" {
					warm++
					if d.UDID != simUDID2 {
						t.Fatalf("the replacement must be the warm device: %+v", ds)
					}
				} else if d.UDID != simUDID || d.ReleasedAt.IsZero() {
					t.Fatalf("the old device must be released for cleanup: %+v", d)
				}
			}
			if warm != 1 {
				t.Fatalf("one warm device per device type and runtime: %+v", ds)
			}
			if c.name != "renamed" && !slices.Contains(sim.shutdown, simUDID) {
				t.Fatalf("the old device must shut down: %v", sim.shutdown)
			}
			if c.name == "renamed" && len(sim.shutdown) != 0 {
				t.Fatalf("a renamed device is no longer provably eve's: %v", sim.shutdown)
			}
		})
	}
}

func TestCheckReportsTheFirstFailingTests(t *testing.T) {
	sim := &simctlSim{testExit: 65, testLog: "** TEST FAILED **\n", summary: `{"result":"Failed","totalTestCount":3,"passedTests":1,"failedTests":2,
		"testFailures":[
		 {"testName":"testOnboarding()","targetName":"LineageUITests","testIdentifierString":"LineageUITests/testOnboarding()",
		  "failureText":"XCTAssertTrue failed - \"Continue\" button\n  not found"},
		 {"testName":"testSync()","targetName":"LineageTests","failureText":"timed out"}]}`}
	q, st, _, j := newCheckHarness(t, lineageYML+"check: {test: true, simulator: iPhone 11}\n", sim)
	q.Exec(context.Background(), j)
	got, _ := st.Get(context.Background(), j.ID)
	f := got.Result.Failure
	if got.State != api.StateFailed || f == nil || f.Class != "test.failed" {
		t.Fatalf("%s %+v", got.State, f)
	}
	want := `2 of 3 tests failed; first: LineageUITests/testOnboarding(): XCTAssertTrue failed - "Continue" button not found`
	if f.Summary != want || len(f.Excerpt) != 2 || f.Excerpt[1] != "LineageTests/testSync(): timed out" {
		t.Fatalf("summary %q excerpt %q", f.Summary, f.Excerpt)
	}
	if got.Result.Tests == nil || got.Result.Tests.Failed != 2 || got.Result.Tests.Simulator != "iPhone 11, iOS 26.5" {
		t.Fatalf("tests: %+v", got.Result.Tests)
	}
	if len(sim.shutdown) != 0 {
		t.Fatal("a failing test leaves the warm Simulator fine for the next check", sim.shutdown)
	}
}

func TestCheckTestsThatNeverRanAreClassifiedFromTheLog(t *testing.T) {
	sim := &simctlSim{testExit: 65, testLog: "error: cannot find 'Foo' in scope\n** TEST FAILED **\n"}
	q, st, _, j := newCheckHarness(t, lineageYML+"check: {test: true}\n", sim)
	q.Exec(context.Background(), j)
	got, _ := st.Get(context.Background(), j.ID)
	if got.State != api.StateFailed || got.Result.Failure == nil || got.Result.Failure.Class != "unknown" || got.Result.Tests != nil {
		t.Fatalf("%s %+v", got.State, got.Result)
	}
	ds, _ := st.Simulators(context.Background())
	if !strings.Contains(got.Result.Failure.Log, "--phase test") || !slices.Contains(sim.shutdown, simUDID) || len(ds) != 1 || ds[0].Warm != "" {
		t.Fatalf("a failure the code does not explain retires the warm device: %+v %v %+v", got.Result.Failure, sim.shutdown, ds)
	}
}

func TestCheckUnknownSimulatorIsReported(t *testing.T) {
	q, st, _, j := newCheckHarness(t, lineageYML+"check: {test: true, simulator: iPhone 99}\n", &simctlSim{})
	q.Exec(context.Background(), j)
	got, _ := st.Get(context.Background(), j.ID)
	if f := got.Result.Failure; f == nil || f.Class != "simulator.unavailable" || !strings.Contains(f.Summary, `"iPhone 99"`) {
		t.Fatalf("%+v", got.Result.Failure)
	}
}

func TestCheckRegistersTheWarmSimulatorBeforeBoot(t *testing.T) {
	sim := &simctlSim{summary: `{"result":"Passed","totalTestCount":1,"passedTests":1}`}
	q, st, _, j := newCheckHarness(t, lineageYML+"check: {test: true}\n", sim)
	assertLeased := func() {
		ds, err := st.Simulators(context.Background())
		if err != nil || len(ds) != 1 || ds[0].UDID != simUDID || ds[0].JobID != j.ID || !ds[0].ReleasedAt.IsZero() {
			t.Fatalf("missing lease before/during use: %+v %v", ds, err)
		}
	}
	sim.onBoot, sim.onTest = assertLeased, assertLeased
	q.Exec(context.Background(), j)
	ds, _ := st.Simulators(context.Background())
	if len(ds) != 1 || ds[0].Settled || ds[0].Warm == "" {
		t.Fatalf("the warm device must stay registered and booted: %+v", ds)
	}
	got, _ := st.Get(context.Background(), j.ID)
	if got.Pgid != 0 {
		t.Fatal("cleanup overwrote terminal process group", got.Pgid)
	}
}

func TestCheckCleansUpAfterPartialBootFailure(t *testing.T) {
	for _, phase := range []string{"boot", "bootstatus"} {
		t.Run(phase, func(t *testing.T) {
			sim := &simctlSim{bootFailure: phase}
			q, st, _, j := newCheckHarness(t, lineageYML+"check: {test: true}\n", sim)
			q.Exec(context.Background(), j)
			got, _ := st.Get(context.Background(), j.ID)
			if got.State != api.StateFailed || got.Result.Failure.Class != "simulator.unavailable" || !slices.Equal(sim.shutdown, []string{simUDID}) {
				t.Fatalf("%+v shutdown=%v", got.Result, sim.shutdown)
			}
		})
	}
}

func TestCheckKeepsTheWarmSimulatorWhenCancelledOrServerStops(t *testing.T) {
	for _, byUser := range []bool{false, true} {
		t.Run(map[bool]string{true: "user cancel", false: "server stop"}[byUser], func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			sim := &simctlSim{}
			q, st, _, j := newCheckHarness(t, lineageYML+"check: {test: true}\n", sim)
			sim.onTest = func() {
				if byUser {
					if _, err := q.Cancel(ctx, j.ID, false); err != nil {
						t.Fatal(err)
					}
				} else {
					cancel()
				}
			}
			q.Exec(ctx, j)
			got, _ := st.Get(context.Background(), j.ID)
			ds, _ := st.Simulators(context.Background())
			if len(sim.shutdown) != 0 || len(ds) != 1 || ds[0].Warm == "" {
				t.Fatalf("the next check's reset deals with what a cancelled run left: shutdown %v %+v", sim.shutdown, ds)
			}
			if byUser && got.State != api.StateCancelled {
				t.Fatal(got.State)
			}
			if !byUser && got.State.Terminal() {
				t.Fatal("server stop must leave job for recovery", got.State)
			}
		})
	}
}

func TestCheckStopsAHungTestRunAndRetiresItsSimulator(t *testing.T) {
	sim := &simctlSim{testExit: 65}
	q, st, _, j := newCheckHarness(t, lineageYML+"check: {test: true}\n", sim)
	check := q.Pipelines[api.VerbCheck].(*Check)
	check.CheckTimeout = 50 * time.Millisecond
	sim.onTest = func() { time.Sleep(2 * check.CheckTimeout) }
	q.Exec(context.Background(), j)
	got, _ := st.Get(context.Background(), j.ID)
	if got.State != api.StateFailed || got.Result.Failure == nil || got.Result.Failure.Class != "check.timeout" {
		t.Fatalf("%s %+v", got.State, got.Result.Failure)
	}
	if ds, _ := st.Simulators(context.Background()); len(ds) != 1 || ds[0].Warm != "" {
		t.Fatalf("the next check must not inherit the Simulator it hung on: %+v", ds)
	}
}

func TestCheckStopsAHungBuild(t *testing.T) {
	q, st, f, j := newCheckHarness(t, lineageYML, &simctlSim{})
	check := q.Pipelines[api.VerbCheck].(*Check)
	check.CheckTimeout = 50 * time.Millisecond
	handle := f.Handler
	f.Handler = func(c run.Cmd) (string, int, error) {
		if c.Name == "/usr/bin/xcodebuild" && c.Args[0] == "build" {
			time.Sleep(2 * check.CheckTimeout)
			return "", 65, nil
		}
		return handle(c)
	}
	q.Exec(context.Background(), j)
	got, _ := st.Get(context.Background(), j.ID)
	if got.State != api.StateFailed || got.Result.Failure == nil || got.Result.Failure.Class != "check.timeout" {
		t.Fatalf("%s %+v", got.State, got.Result.Failure)
	}
}

func TestCheckNeverBootsWhenOwnershipCannotBeRecorded(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sim := &simctlSim{onCreate: cancel}
	q, st, f, j := newCheckHarness(t, lineageYML+"check: {test: true}\n", sim)
	q.Exec(ctx, j)
	if _, err := f.Find("simctl boot"); err == nil {
		t.Fatal("device booted without durable ownership")
	}
	ds, err := st.Simulators(context.Background())
	if err != nil || len(ds) != 0 || sim.last().state != "Shutdown" || len(sim.shutdown) != 0 {
		t.Fatalf("unregistered device must stay stopped: %+v %s %v", ds, sim.last().state, err)
	}
}

// An Expo app has no Xcode project until pre generates it: eve.yml names the workspace that
// `expo prebuild` and `pod install` produce, and the server's tool path supplies node and pod.
func TestCheckBuildsTheWorkspacePreGenerates(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "eve.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	repo := filepath.Join(dir, "approve-al")
	_ = os.MkdirAll(filepath.Join(repo, "apps", "mobile"), 0o755)
	_ = os.WriteFile(filepath.Join(repo, "eve.yml"), []byte(`app: approveal
project: {dir: apps/mobile/ios, xcworkspace: ApproveAL.xcworkspace, scheme: ApproveAL}
pre:
  - cd apps/mobile && expo prebuild --platform ios --no-install && cd ios && pod install
`), 0o644)
	cfg := &config.Server{
		DataDir: dir, Path: []string{"/nix/node/bin", "/nix/cocoapods/bin"},
		Apps: map[string]config.App{"approveal": {BundleID: "ai.selfdeprecated.approveal"}},
	}
	sim := &simctlSim{}
	f := &run.Fake{Handler: func(c run.Cmd) (string, int, error) {
		if c.Name == "/bin/zsh" {
			_ = os.MkdirAll(filepath.Join(c.Dir, "apps", "mobile", "ios", "ApproveAL.xcworkspace"), 0o755)
		}
		return sim.handle(c)
	}}
	d := &Deps{Config: cfg, Store: st, Runner: f, Sources: fakeSources{}, Classifier: fakeClassifier{}}
	q := queue.New(st, dir, map[api.Verb]queue.Pipeline{api.VerbCheck: NewCheck(d)}, nil, nil)
	j, _, err := st.CreateJob(context.Background(), store.Job{App: "approveal", Verb: api.VerbCheck, Request: api.JobRequest{
		App: "approveal", Verb: api.VerbCheck, Source: api.JobSource{Path: repo},
	}})
	if err != nil {
		t.Fatal(err)
	}
	q.Exec(context.Background(), j)
	got, _ := st.Get(context.Background(), j.ID)
	if got.State != api.StateSucceeded {
		t.Fatalf("%s %+v", got.State, got.Result.Failure)
	}
	path := "PATH=/usr/bin:/bin:/usr/sbin:/sbin:/nix/node/bin:/nix/cocoapods/bin"
	pre, _ := f.Find("pod install")
	build, err := f.Find("xcodebuild build")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(pre.Env, path) || !slices.Contains(build.Env, path) {
		t.Fatalf("tool path missing: pre %v, build %v", pre.Env, build.Env)
	}
	if !strings.Contains(build.String(), "-workspace ApproveAL.xcworkspace -scheme ApproveAL") || !strings.HasSuffix(build.Dir, filepath.Join("apps", "mobile", "ios")) {
		t.Fatalf("not a workspace build in the project dir: %s in %s", build.String(), build.Dir)
	}
}

const groupsYML = lineageYML + "check:\n  test: true\n  groups:\n    default: {only: [LineageTests]}\n    ui: {plan: UI, skip: [LineageUITests/Slow]}\n    perf: {only: [LineagePerfTests]}\n"

func TestCheckRunsTheDefaultGroupThenTheRequestedOnes(t *testing.T) {
	sim := &simctlSim{summaries: []string{
		`{"result":"Passed","totalTestCount":40,"passedTests":40}`,
		`{"result":"Passed","totalTestCount":5,"passedTests":4,"skippedTests":1}`,
	}}
	q, st, _, j := newCheckHarnessWith(t, groupsYML, sim, api.JobOptions{Tests: []string{"ui"}})
	q.Exec(context.Background(), j)
	got, _ := st.Get(context.Background(), j.ID)
	if got.State != api.StateSucceeded {
		t.Fatalf("%s %+v", got.State, got.Result.Failure)
	}
	tests := got.Result.Tests
	if tests.Passed != 44 || tests.Skipped != 1 || tests.Total != 45 || !slices.Equal(tests.Groups, []string{"default", "ui"}) || tests.NotRun != nil {
		t.Fatalf("tests: %+v", tests)
	}
	if got.Result.Source.Workspace != "lineage" {
		t.Fatalf("source: %+v", got.Result.Source)
	}
	if len(sim.testArgs) != 2 || len(sim.created) != 1 {
		t.Fatalf("two groups on one Simulator: %d runs, %v", len(sim.testArgs), sim.created)
	}
	first, second := strings.Join(sim.testArgs[0], " "), strings.Join(sim.testArgs[1], " ")
	if !strings.Contains(first, "-only-testing:LineageTests") || strings.Contains(first, "-testPlan") || !strings.Contains(first, "Tests-default.xcresult") {
		t.Fatalf("default group: %s", first)
	}
	if !strings.Contains(second, "-testPlan UI") || !strings.Contains(second, "-skip-testing:LineageUITests/Slow") || !strings.Contains(second, "Tests-ui.xcresult") {
		t.Fatalf("ui group: %s", second)
	}
	log, _ := os.ReadFile(filepath.Join(q.DataDir, "jobs", j.ID, "logs", "test.log"))
	if !strings.Contains(string(log), "=== eve: test group ui ===") {
		t.Fatalf("the log marks each group: %q", log)
	}
}

func TestCheckStopsAfterTheFirstFailingGroup(t *testing.T) {
	sim := &simctlSim{testExit: 65, summaries: []string{
		`{"result":"Failed","totalTestCount":2,"passedTests":1,"failedTests":1,"testFailures":[{"testName":"testSum()","targetName":"LineageTests","failureText":"1 != 2"}]}`,
	}}
	q, st, _, j := newCheckHarnessWith(t, groupsYML, sim, api.JobOptions{Tests: []string{"all"}})
	q.Exec(context.Background(), j)
	got, _ := st.Get(context.Background(), j.ID)
	tests := got.Result.Tests
	if got.State != api.StateFailed || got.Result.Failure.Class != "test.failed" || tests == nil ||
		!slices.Equal(tests.Groups, []string{"default"}) || !slices.Equal(tests.NotRun, []string{"perf", "ui"}) {
		t.Fatalf("%s %+v %+v", got.State, got.Result.Failure, tests)
	}
	if len(sim.testArgs) != 1 || len(sim.shutdown) != 0 {
		t.Fatalf("later groups must not run: %d runs, shutdown %v", len(sim.testArgs), sim.shutdown)
	}
}

func TestCheckRefusesAnUnknownTestGroup(t *testing.T) {
	sim := &simctlSim{}
	q, st, _, j := newCheckHarnessWith(t, groupsYML, sim, api.JobOptions{Tests: []string{"nightly"}})
	q.Exec(context.Background(), j)
	got, _ := st.Get(context.Background(), j.ID)
	if f := got.Result.Failure; got.State != api.StateFailed || f == nil || f.Class != "check.test_groups" || !strings.Contains(f.Summary, `"nightly"`) {
		t.Fatalf("%s %+v", got.State, got.Result.Failure)
	}
	if len(sim.created) != 0 {
		t.Fatal("nothing may run for an unknown group")
	}
}

func TestCheckBuildsAnAppServerYMLDoesNotList(t *testing.T) {
	unlisted := func(cfg *config.Server) {
		cfg.Apps, cfg.OtherApps = nil, config.OtherApps{Allow: true, App: config.App{BundleID: "ai.selfdeprecated.{app}"}}
	}
	q, st, _, j := newCheckHarnessWith(t, lineageYML, &simctlSim{}, api.JobOptions{}, unlisted)
	q.Exec(context.Background(), j)
	if got, _ := st.Get(context.Background(), j.ID); got.State != api.StateSucceeded {
		t.Fatalf("%s %+v", got.State, got.Result.Failure)
	}
}

// uncachedMac gives sim's newest runtime a root and no dyld shared cache, and records the events.
func uncachedMac(t *testing.T, sim *simctlSim) {
	t.Helper()
	old := xcode.DyldCaches
	xcode.DyldCaches = t.TempDir()
	t.Cleanup(func() { xcode.DyldCaches = old })
	sim.runtimes = strings.Replace(runtimesJSON, `"version":"26.5",`, `"version":"26.5","buildversion":"23F77","runtimeRoot":"`+filepath.ToSlash(t.TempDir())+`",`, 1)
}

func TestCheckBuildsAMissingDyldCacheBeforeItsSimulator(t *testing.T) {
	for _, fails := range []bool{false, true} {
		sim := &simctlSim{summary: `{"result":"Passed","totalTestCount":3,"passedTests":3}`, updateFailure: fails}
		uncachedMac(t, sim)
		sim.onCreate = func() {
			if sim.updates != 1 {
				t.Errorf("%d cache builds before the device was made, want 1", sim.updates)
			}
		}
		q, st, _, j := newCheckHarness(t, lineageYML+"check: {test: true}\n", sim)
		q.Exec(context.Background(), j)
		got, _ := st.Get(context.Background(), j.ID)
		if got.State != api.StateSucceeded || sim.updates != 1 {
			t.Fatalf("build fails=%v: %s %+v, %d builds", fails, got.State, got.Result, sim.updates)
		}
	}
}

func TestABootThatNeverEndsNamesTheMissingCache(t *testing.T) {
	sim := &simctlSim{bootFailure: "bootstatus", updateFailure: true}
	uncachedMac(t, sim)
	q, st, _, j := newCheckHarness(t, lineageYML+"check: {test: true}\n", sim)
	q.Exec(context.Background(), j)
	got, _ := st.Get(context.Background(), j.ID)
	if f := got.Result.Failure; f == nil || !strings.Contains(f.Hint, "dyld_shared_cache update com.apple.CoreSimulator.SimRuntime.iOS-26-5`") {
		t.Fatalf("%+v", got.Result.Failure)
	}
}
