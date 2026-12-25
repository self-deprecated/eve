package pipeline

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/self-deprecated/eve/internal/api"
	"github.com/self-deprecated/eve/internal/queue"
	"github.com/self-deprecated/eve/internal/simulator"
	"github.com/self-deprecated/eve/internal/store"
	"github.com/self-deprecated/eve/internal/xcode"
)

// Check builds the app for the Simulator, signed ad hoc, and runs the scheme's tests on a fresh
// Simulator when eve.yml asks for them (docs/design.md §6.5). It never touches App Store Connect or
// the login keychain.
type Check struct{ *Deps }

// NewCheck returns the check pipeline.
func NewCheck(d *Deps) *Check {
	d.defaults()
	return &Check{d}
}

// maxFailures bounds the failing tests a result lists.
const maxFailures = 5

// Run builds, and tests if configured. A restart repeats the whole check.
func (c *Check) Run(jc *queue.JobCtx) error {
	r := c.Reuse.begin(jc.Ctx, jc.Job)
	err := c.run(jc, r)
	r.end(jc.Job) // the job has its result but still holds its slot: nothing slow here
	return err
}

func (c *Check) run(jc *queue.JobCtx, r *checkRun) error {
	if err := jc.EnterWith(api.StatePreparing, "preparing workspace", recordSource); err != nil {
		return err
	}
	ws, done, err := c.prepareIncremental(jc, api.VerbCheck, r.xcode)
	defer done()
	if err != nil {
		return swallow(err)
	}
	spec := xcode.SimSpec{
		Dir: ws.projectDir, Project: ws.project, Scheme: ws.repo.Project.Scheme, XCConfig: ws.xcconfig,
		DerivedData: jc.DerivedData(api.VerbCheck), Job: jc.Job.ID,
	}
	groups, err := ws.repo.Check.TestGroupNames(jc.Job.Request.Options.Tests)
	if err != nil {
		_ = jc.Fail("check.test_groups", err.Error(), "Name groups that eve.yml's check.groups defines, or leave out --tests.", nil)
		return errHandled
	}
	if ws.repo.Check.Test {
		return swallow(c.test(jc, ws, spec, groups, r))
	}
	if err := jc.Enter(api.StateBuilding, "building for the Simulator"); err != nil {
		return err
	}
	if !ws.repo.Check.AllArchs {
		spec.Arch = xcode.HostArch() // a generic destination builds them all; tests build for one device
	}
	ctx, cancel := context.WithTimeout(jc.Ctx, c.CheckTimeout)
	defer cancel()
	if err := c.loggedBuild(ws, func(log io.Writer) error {
		return c.inTime(jc, ctx, ws.tools.SimulatorBuild(ctx, spec, log))
	}); err != nil {
		return swallow(err)
	}
	return jc.Succeed("builds for the Simulator", nil)
}

// Watch is never called: check jobs do not park.
func (c *Check) Watch(*queue.JobCtx) error { return nil }

// test runs the scheme's tests on the warm Simulator for the device type and runtime: all of
// them, or each named group in order ("default" first), stopping after the first group that
// fails.
func (c *Check) test(jc *queue.JobCtx, ws *workspace, spec xcode.SimSpec, groups []string, r *checkRun) error {
	if err := jc.Enter(api.StateTesting, "getting a Simulator"); err != nil {
		return err
	}
	runtimes, err := ws.tools.Runtimes(jc.Ctx)
	if err != nil {
		return c.simErr(jc, err)
	}
	runtime, deviceType, err := xcode.PickSimulator(runtimes, ws.repo.Check.Simulator)
	if err != nil {
		return c.simErr(jc, err)
	}
	r.onSimulator(runtimes, ws.repo.Check.Simulator)
	lifecycle := simulator.Manager{Store: c.Store, DataDir: c.Config.DataDir, Settings: c.Config.Simulators, Now: c.Now}
	lifecycle.EnsureCache(jc.Ctx, ws.tools, runtimes, runtime, jc.Note)
	id, got, err := lifecycle.Warm(jc.Ctx, ws.tools, deviceType, runtime, jc.Job.ID)
	if err != nil {
		if missing, lookErr := ws.tools.DyldCacheMissing(jc.Ctx, runtimes, runtime); lookErr == nil && missing {
			return c.simErr(jc, err, runtime)
		}
		return c.simErr(jc, err)
	}
	sim := simLabel(deviceType, runtime)
	jc.Note(got + "; building and testing on " + sim)
	// A failure the code does not explain may have left the device broken: the next check
	// gets a new one rather than inherit it.
	defer func() {
		if f := jc.Job.Result.Failure; jc.Job.State.Terminal() && f != nil && !codeFailure(f.Class) {
			lifecycle.Retire(jc.Ctx, ws.tools, id, jc.Job.ID)
		}
	}()

	spec.SimulatorID = id
	logPath := jc.LogPath("test")
	ctx, cancel := context.WithTimeout(jc.Ctx, c.CheckTimeout)
	defer cancel()
	runs := groups
	if len(runs) == 0 {
		runs = []string{""} // the scheme's tests, unselected
	}
	var tests *api.Tests
	var testErr, sumErr error
	var logFrom int64
	var notRun []string
	r.whole = true
	for i, group := range runs {
		gspec := spec
		gspec.ResultBundle = filepath.Join(jc.Dir, "Tests.xcresult")
		if group != "" {
			g := ws.repo.Check.Groups[group]
			gspec.TestPlan, gspec.OnlyTesting, gspec.SkipTesting = g.Plan, g.Only, g.Skip
			gspec.ResultBundle = filepath.Join(jc.Dir, "Tests-"+group+".xcresult")
			if i > 0 {
				jc.Note("testing group " + group)
			}
		}
		logFrom, testErr = c.build(ws, logPath, func(log io.Writer) error {
			_ = os.RemoveAll(gspec.ResultBundle)
			if group != "" {
				_, _ = fmt.Fprintf(log, "\n=== eve: test group %s ===\n", group)
			}
			return c.inTime(jc, ctx, ws.tools.Test(ctx, gspec, log))
		})
		if errors.Is(jc.Ctx.Err(), context.Canceled) {
			return jc.Ctx.Err() // the next check's reset stops whatever was left running
		}
		if errors.Is(testErr, errHandled) {
			return errHandled
		}
		var sum xcode.TestSummary
		sum, sumErr = xcode.TestSummary{}, errors.New("no result bundle")
		if fileExists(filepath.Join(gspec.ResultBundle, "Info.plist")) {
			sum, sumErr = ws.tools.ReadTestSummary(jc.Ctx, gspec.ResultBundle)
		}
		if sumErr == nil {
			tests = addTests(tests, testsFrom(sum, sim))
			r.whole = r.whole && sum.TotalTestCount > sum.SkippedTests
			if group != "" {
				tests.Groups = append(tests.Groups, group)
			}
		}
		if testErr != nil || sumErr != nil || (tests != nil && tests.Failed > 0) {
			notRun = runs[i+1:]
			break
		}
	}
	if tests != nil {
		tests.NotRun = notRun
		if err := jc.Update(func(j *store.Job) { j.Result.Tests = tests }); err != nil {
			return err
		}
	}
	switch {
	case tests != nil && tests.Failed > 0:
		return jc.FailWith(testFailure(jc.Job.ID, tests), nil)
	case testErr != nil:
		// The tests did not compile, did not start, or crashed the runner.
		c.failFrom(jc, "test", api.StateTesting, readFrom(logPath, logFrom), testErr, ws.app)
		return errHandled
	case sumErr != nil:
		_ = jc.Fail("test.no_results", "the tests ran but left no readable result bundle: "+sumErr.Error(),
			"eve logs "+jc.Job.ID+" --phase test", nil)
		return errHandled
	}
	msg := fmt.Sprintf("%d tests passed", tests.Passed)
	if tests.Skipped > 0 {
		msg += fmt.Sprintf(", %d skipped", tests.Skipped)
	}
	if len(tests.Groups) > 0 {
		msg += " (" + strings.Join(tests.Groups, ", ") + ")"
	}
	return jc.Succeed(msg, nil)
}

// inTime returns err, an xcodebuild's under ctx, unless ctx ran out of CheckTimeout: then it fails
// the job and returns errHandled. A hung xcodebuild otherwise keeps its slot until someone notices.
func (c *Check) inTime(jc *queue.JobCtx, ctx context.Context, err error) error {
	if err == nil || jc.Ctx.Err() != nil || !errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return err
	}
	_ = jc.Fail("check.timeout", fmt.Sprintf("the check ran longer than %s and was stopped", c.CheckTimeout),
		"Resubmit once: xcodebuild or the Simulator may have hung. If it happens again, a test is waiting forever (eve logs "+jc.Job.ID+").", nil)
	return errHandled
}

// codeFailure says whether a failure class is the code's own (a compile error, a failing test),
// which leaves the Simulator fine for the next check.
func codeFailure(class string) bool {
	return strings.HasPrefix(class, "build.") || strings.HasPrefix(class, "tests.") || class == "test.failed"
}

// writeLog runs fn with a redacting log file at path, without classifying a failure.
func (d *Deps) writeLog(ws *workspace, path string, fn func(io.Writer) error) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	w := d.RedactLog(f, ws.secrets)
	runErr := fn(w)
	_ = w.Close()
	_ = f.Close()
	return runErr
}

// simErr fails the job. uncached names the runtime if it has no dyld shared cache.
func (c *Check) simErr(jc *queue.JobCtx, err error, uncached ...string) error {
	if errors.Is(jc.Ctx.Err(), context.Canceled) {
		return jc.Ctx.Err()
	}
	hint := "Check the Simulator runtimes on the build Mac (`xcrun simctl list runtimes`); eve.yml's check.simulator names a device type."
	if strings.Contains(err.Error(), "bootstatus") {
		// Seen when the build Mac was out of memory: first-boot data migration never finished.
		hint = "The Simulator never finished booting. The build Mac may be short of memory or CoreSimulator stuck; " +
			"ask the user to check the Mac, then resubmit."
		if len(uncached) > 0 {
			hint = "The Simulator never finished booting: its runtime has no dyld shared cache on the build Mac, as after a macOS update. " +
				"Ask the user to run `xcrun simctl runtime dyld_shared_cache update " + uncached[0] + "` there (a few minutes), then resubmit."
		}
	}
	_ = jc.Fail("simulator.unavailable", "could not get a Simulator: "+err.Error(), hint, nil)
	return errHandled
}

func testsFrom(s xcode.TestSummary, sim string) *api.Tests {
	t := &api.Tests{
		Passed: s.PassedTests, Failed: s.FailedTests, Skipped: s.SkippedTests,
		ExpectedFailures: s.ExpectedFailures, Total: s.TotalTestCount, Simulator: sim,
	}
	for _, f := range s.TestFailures {
		if len(t.Failures) == maxFailures {
			break
		}
		name := f.TestIdentifier
		if name == "" {
			name = strings.Trim(f.TargetName+"/"+f.TestName, "/")
		}
		t.Failures = append(t.Failures, api.TestFailure{Test: name, Message: oneLine(f.FailureText, 300)})
	}
	return t
}

// addTests adds one group's counts and first failures to the total so far.
func addTests(total, t *api.Tests) *api.Tests {
	if total == nil {
		return t
	}
	total.Passed += t.Passed
	total.Failed += t.Failed
	total.Skipped += t.Skipped
	total.ExpectedFailures += t.ExpectedFailures
	total.Total += t.Total
	for _, f := range t.Failures {
		if len(total.Failures) < maxFailures {
			total.Failures = append(total.Failures, f)
		}
	}
	return total
}

func testFailure(id string, t *api.Tests) *api.Failure {
	f := &api.Failure{
		Class: "test.failed", By: "rules",
		Summary: fmt.Sprintf("%d of %d tests failed", t.Failed, t.Total),
		Hint:    "Fix the code or the test, then resubmit. tests.failures has the first failures.",
		Log:     "eve logs " + id + " --phase test --errors",
	}
	if len(t.Failures) > 0 {
		first := t.Failures[0]
		f.Summary += "; first: " + first.Test
		if first.Message != "" {
			f.Summary += ": " + first.Message
		}
		for _, x := range t.Failures {
			f.Excerpt = append(f.Excerpt, x.Test+": "+x.Message)
		}
	}
	f.Summary = oneLine(f.Summary, 400)
	return f
}

// simLabel turns identifiers into "iPhone 17 Pro, iOS 26.5".
func simLabel(deviceType, runtime string) string {
	d := strings.ReplaceAll(strings.TrimPrefix(deviceType, "com.apple.CoreSimulator.SimDeviceType."), "-", " ")
	r := strings.TrimPrefix(runtime, "com.apple.CoreSimulator.SimRuntime.")
	if os, ver, ok := strings.Cut(r, "-"); ok {
		r = os + " " + strings.ReplaceAll(ver, "-", ".")
	}
	return d + ", " + r
}

func oneLine(s string, max int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > max {
		s = s[:max] + "…"
	}
	return s
}

// recordSource copies the request's source description into the result.
func recordSource(j *store.Job) {
	j.RecordSource()
}
