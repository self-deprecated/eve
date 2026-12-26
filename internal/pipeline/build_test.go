package pipeline

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/self-deprecated/eve/internal/api"
	"github.com/self-deprecated/eve/internal/config"
	"github.com/self-deprecated/eve/internal/queue"
	"github.com/self-deprecated/eve/internal/run"
	"github.com/self-deprecated/eve/internal/store"
)

// xcodebuildFake builds nothing but notes, for every xcodebuild, which source files have a time it had not
// seen: what Xcode would compile.
type xcodebuildFake struct {
	seen     map[string]int64
	builds   []string // "<source dir>: <files compiled>", or "clean " before it
	outcomes []func(dir string) (string, int, error)
	tmp      []string // TMPDIR of every build
	preTmp   []string // and of every pre command
}

func (x *xcodebuildFake) handle(c run.Cmd) (string, int, error) {
	if c.Name == "/bin/zsh" {
		x.preTmp = append(x.preTmp, tmpDir(c.Env))
	}
	switch {
	case c.Name == "/usr/bin/xcode-select":
		return "/Applications/Xcode.app/Contents/Developer\n", 0, nil
	case c.Name == "/bin/zsh" && slices.Contains(c.Args, "false"):
		return "", 1, nil
	case c.Name != "/usr/bin/xcodebuild" || c.Args[0] != "build":
		return "", 0, nil
	}
	x.tmp = append(x.tmp, tmpDir(c.Env))
	db := filepath.Join(c.Args[slices.Index(c.Args, "-derivedDataPath")+1], "Build", "Intermediates.noindex", "XCBuildData", "build.db")
	b := ""
	if !fileExists(db) {
		x.seen, b = map[string]int64{}, "clean "
	}
	var compiled []string
	files, _ := filepath.Glob(filepath.Join(c.Dir, "*.swift"))
	for _, f := range files {
		fi, _ := os.Stat(f)
		if x.seen[f] != fi.ModTime().UnixNano() {
			compiled = append(compiled, filepath.Base(f))
		}
		x.seen[f] = fi.ModTime().UnixNano()
	}
	x.builds = append(x.builds, b+filepath.Base(filepath.Dir(c.Dir))+": "+strings.Join(compiled, " "))
	_ = os.MkdirAll(filepath.Dir(db), 0o755)
	_ = os.WriteFile(db, fmt.Append(nil, len(x.builds)), 0o644)
	if len(x.outcomes) == 0 {
		return "", 0, nil
	}
	next := x.outcomes[0]
	x.outcomes = x.outcomes[1:]
	return next(c.Dir)
}

func compileError(file string) func(string) (string, int, error) {
	return func(dir string) (string, int, error) {
		return filepath.Join(dir, file) + ":3:7: error: cannot find 'x' in scope\nThe following build commands failed:\n\tSwiftCompile\n", 65, nil
	}
}

type buildHarness struct {
	t     *testing.T
	q     *queue.Queue
	st    *store.Store
	x     *xcodebuildFake
	cfg   *config.Server
	files map[string]string
}

func newBuildHarness(t *testing.T) *buildHarness {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("builds happen on the build Mac")
	}
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "eve.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	h := &buildHarness{
		t: t, st: st, x: &xcodebuildFake{},
		cfg:   &config.Server{DataDir: dir, Apps: map[string]config.App{"screengate": {BundleID: "x"}}},
		files: map[string]string{"eve.yml": sourceYML, "ScreenGate.xcodeproj": "", "A.swift": "aaaa", "B.swift": "bbbb"},
	}
	d := &Deps{Config: h.cfg, Store: st, Runner: &run.Fake{Handler: h.x.handle}, Sources: &treeSources{files: h.files}}
	h.q = queue.New(st, dir, map[api.Verb]queue.Pipeline{api.VerbCheck: NewCheck(d)}, nil, nil)
	return h
}

// check runs one job in slot 0 and returns it with what each of its builds compiled.
func (h *buildHarness) check() (store.Job, []string) {
	h.t.Helper()
	j, _, err := h.st.CreateJob(context.Background(), store.Job{App: "screengate", Verb: api.VerbCheck, Request: api.JobRequest{
		App: "screengate", Verb: api.VerbCheck, Source: api.JobSource{SHA256: "abc"},
	}})
	if err != nil {
		h.t.Fatal(err)
	}
	before := len(h.x.builds)
	h.q.Exec(context.Background(), j)
	got, _ := h.st.Get(context.Background(), j.ID)
	return got, h.x.builds[before:]
}

func (h *buildHarness) expect(state api.State, builds ...string) store.Job {
	h.t.Helper()
	j, got := h.check()
	if j.State != state || !slices.Equal(got, builds) {
		h.t.Fatalf("%s %+v, built %q; want %s, %q", j.State, j.Result.Failure, got, state, builds)
	}
	return j
}

func TestChecksCompileOnlyWhatChanged(t *testing.T) {
	h := newBuildHarness(t)
	h.expect(api.StateSucceeded, "clean check.work: A.swift B.swift")
	h.expect(api.StateSucceeded, "check.work: ")
	h.files["A.swift"] = "AAAA"
	j := h.expect(api.StateSucceeded, "check.work: A.swift")
	if m := eventMessages(t, h.st, j.ID); !slices.Contains(m, "building incrementally: 1 of 4 source files are new or changed since the last build here") {
		t.Fatalf("events %q", m)
	}
	if dirExists(filepath.Join(h.q.DataDir, "jobs", j.ID, "src")) {
		t.Fatal("a second copy of the source")
	}
	h.files["eve.yml"] = sourceYML + "pre: ['false']\n"
	h.expect(api.StateFailed) // before building: the derived data still matches the last tree
	h.files["eve.yml"] = sourceYML
	h.expect(api.StateSucceeded, "check.work: ")
	h.cfg.Apps["screengate"] = config.App{BundleID: "y"}
	h.expect(api.StateSucceeded, "clean check.work: A.swift B.swift")
}

// TestXcodebuildKeepsItsTempDir: with another TMPDIR Xcode resolves every package and plans the build
// again. Commands from eve.yml still get the job's own.
func TestXcodebuildKeepsItsTempDir(t *testing.T) {
	h := newBuildHarness(t)
	h.files["eve.yml"] = sourceYML + "pre: ['true']\n"
	h.expect(api.StateSucceeded, "clean check.work: A.swift B.swift")
	h.files["A.swift"] = "AAAA"
	j := h.expect(api.StateSucceeded, "check.work: A.swift")
	work := filepath.Join(h.q.DataDir, "derived", "screengate", "check.work", "tmp")
	if a, b := h.x.tmp[0], h.x.tmp[1]; a != b || filepath.Dir(a) != work {
		t.Errorf("%q then %q, want one in %s", a, b, work)
	}
	if want := filepath.Join(h.q.DataDir, "jobs", j.ID, "tmp"); h.x.preTmp[1] != want {
		t.Errorf("pre got %q, want %q", h.x.preTmp[1], want)
	}
	// The build that checks a failed one starts over.
	h.x.outcomes = append(h.x.outcomes, compileError("B.swift"))
	h.expect(api.StateSucceeded, "check.work: ", "check.work: A.swift B.swift")
	if a, b := h.x.tmp[2], h.x.tmp[3]; a != h.x.tmp[1] || b == a || filepath.Dir(b) != work {
		t.Errorf("%q, then again with %q", a, b)
	}
	off := false
	h.cfg.Incremental = &off
	j, _ = h.check()
	if want := filepath.Join(h.q.DataDir, "jobs", j.ID, "tmp"); h.x.tmp[4] != want {
		t.Errorf("not incremental: %q, want %q", h.x.tmp[4], want)
	}
}

func TestIncrementalBuildsCanBeTurnedOff(t *testing.T) {
	h := newBuildHarness(t)
	h.expect(api.StateSucceeded, "clean check.work: A.swift B.swift")
	off := false
	h.cfg.Incremental = &off
	j, got := h.check()
	if want := j.ID + ": A.swift B.swift"; !slices.Equal(got, []string{want}) {
		t.Fatalf("built %q, want %q", got, want)
	}
	if dirExists(filepath.Join(h.q.DataDir, "derived", "screengate", "check.work")) {
		t.Fatal("the unused source directory was kept")
	}
	h.cfg.Incremental = nil
	h.expect(api.StateSucceeded, "clean check.work: A.swift B.swift")
}

func TestAnUnfinishedBuildIsNotReliedOn(t *testing.T) {
	for name, end := range map[string]func(string) (string, int, error){
		"cancelled": func(string) (string, int, error) { return "", -1, context.Canceled },
		"killed":    func(string) (string, int, error) { return "", 137, nil },
	} {
		t.Run(name, func(t *testing.T) {
			h := newBuildHarness(t)
			h.x.outcomes = append(h.x.outcomes, end)
			h.expect(api.StateFailed, "clean check.work: A.swift B.swift")
			h.expect(api.StateSucceeded, "check.work: A.swift B.swift")
			h.expect(api.StateSucceeded, "check.work: ")
		})
	}
}

func TestAHungIncrementalBuildIsStoppedOnceAndNotReliedOn(t *testing.T) {
	for _, exit := range []int{65, 143} { // xcodebuild ends itself when told to stop, or is killed
		t.Run(fmt.Sprint(exit), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) { // its clock skips the hour, and a slow disk takes none of it
				h := newBuildHarness(t)
				h.expect(api.StateSucceeded, "clean check.work: A.swift B.swift")
				h.x.outcomes = append(h.x.outcomes, func(string) (string, int, error) {
					time.Sleep(2 * time.Hour)
					return "", exit, nil
				})
				j := h.expect(api.StateFailed, "check.work: ")
				if f := j.Result.Failure; f == nil || f.Class != "check.timeout" || len(j.Result.Notes) != 0 {
					t.Fatalf("%+v %+v", f, j.Result.Notes)
				}
				h.expect(api.StateSucceeded, "check.work: A.swift B.swift")
			})
		})
	}
}

func TestAFailedIncrementalBuildIsCheckedByAFullOne(t *testing.T) {
	note := func(j store.Job) string {
		if len(j.Result.Notes) != 1 || j.Result.Notes[0].Kind != "incremental" {
			return ""
		}
		return j.Result.Notes[0].Detail
	}
	h := newBuildHarness(t)
	h.expect(api.StateSucceeded, "clean check.work: A.swift B.swift")

	// The new code's own error is reported at once ...
	h.files["A.swift"] = "xxxx"
	h.x.outcomes = append(h.x.outcomes, compileError("A.swift"))
	if j := h.expect(api.StateFailed, "check.work: A.swift"); !strings.Contains(note(j), "did not build again") {
		t.Fatalf("%+v", j.Result)
	}
	// ... but not a second time in a row.
	h.x.outcomes = append(h.x.outcomes, compileError("A.swift"), compileError("A.swift"))
	j := h.expect(api.StateFailed, "check.work: ", "check.work: A.swift B.swift")
	if !strings.Contains(note(j), "and so did compiling every source file again") {
		t.Fatalf("%+v", j.Result)
	}
	if n := strings.Count(strings.Join(j.Result.Failure.Excerpt, "\n"), "error:"); n != 1 {
		t.Fatalf("the excerpt has both builds' errors: %q", j.Result.Failure.Excerpt)
	}
	h.files["A.swift"] = "good"
	h.expect(api.StateSucceeded, "check.work: A.swift")

	// An error in a file that did not change may come from stale derived data.
	h.x.outcomes = append(h.x.outcomes, compileError("B.swift"))
	if j := h.expect(api.StateSucceeded, "check.work: ", "check.work: A.swift B.swift"); !strings.Contains(note(j), "not the code's") {
		t.Fatalf("%+v", j.Result)
	}
	// Without an error in the source the derived data itself is in doubt.
	h.x.outcomes = append(h.x.outcomes, func(string) (string, int, error) {
		return "ld: error: x\nThe following build commands failed:\n\tLd\n", 65, nil
	})
	if j := h.expect(api.StateSucceeded, "check.work: ", "clean check.work: A.swift B.swift"); !strings.Contains(note(j), "from clean derived data worked") {
		t.Fatalf("%+v", j.Result)
	}
	// Failing before it built anything says nothing about the derived data.
	h.x.outcomes = append(h.x.outcomes, func(string) (string, int, error) { return "xcodebuild: error: no such scheme\n", 65, nil })
	if j := h.expect(api.StateFailed, "check.work: "); note(j) != "" {
		t.Fatalf("%+v", j.Result)
	}
	h.expect(api.StateSucceeded, "check.work: ")
}

func TestFilesWithErrors(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skip(err)
	}
	log := "/a/B.swift:1:2: warning: w\n/a/B.swift:1:2: error: e\n~/c d/C.m:9: fatal error: f\n/a/B.swift:4:2: error: again\nld: error: x\n  /a/D.swift:1:1: error: quoted\n"
	if got := filesWithErrors([]byte(log)); !slices.Equal(got, []string{"/a/B.swift", home + "/c d/C.m"}) {
		t.Fatalf("%q", got)
	}
	if got := filesWithErrors(nil); got == nil || len(got) != 0 {
		t.Fatalf("%#v", got)
	}
}
