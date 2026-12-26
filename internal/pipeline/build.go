package pipeline

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/self-deprecated/eve/internal/api"
	"github.com/self-deprecated/eve/internal/config"
	"github.com/self-deprecated/eve/internal/incremental"
	"github.com/self-deprecated/eve/internal/queue"
	"github.com/self-deprecated/eve/internal/store"
	"github.com/self-deprecated/eve/internal/xcode"
)

// prepareIncremental is prepare for a verb whose builds may reuse earlier ones: the source goes to
// the directory that belongs to the derived data instead of the job's own (docs/design.md §5.6).
// The caller calls done once nothing needs the source any more.
func (d *Deps) prepareIncremental(jc *queue.JobCtx, verb api.Verb, sel xcode.Selected) (ws *workspace, done func(), err error) {
	done = func() {}
	derived := jc.DerivedData(verb)
	if !d.Config.IncrementalFor(jc.Job.App) {
		if err := incremental.Remove(derived); err != nil {
			return nil, done, err
		}
		ws, err = d.prepareAt(jc, sel, nil)
		return ws, done, err
	}
	tree, err := incremental.Open(jc.Ctx, derived)
	if err != nil {
		return nil, done, fmt.Errorf("opening the source directory of %s: %w", filepath.Base(derived), err)
	}
	tree.Checkout = jc.Job.Workspace
	ws, err = d.prepareAt(jc, sel, tree)
	return ws, tree.Close, err
}

// build runs one xcodebuild that builds, logging to path. If it relied on earlier builds and the
// build itself fails, it runs once more without them, unless the errors are plainly the new code's.
// from is where the last run's output starts in the log. An xcodebuild that returns errHandled has
// ended the job, so nothing runs after it.
func (d *Deps) build(ws *workspace, path string, xcodebuild func(io.Writer) error) (from int64, err error) {
	t := ws.tree
	if t == nil {
		return 0, d.writeLog(ws, path, xcodebuild)
	}
	plan, err := t.Ready(ws.inputs, d.Now())
	if err != nil {
		return 0, err
	}
	if plan.Files > 0 {
		ws.jc.Note(plan.String())
	}
	ws.useTempDir()
	start := logSize(path)
	err = d.writeLog(ws, path, xcodebuild)
	ended, failing := d.built(ws, path, start, err)
	if err == nil || errors.Is(err, errHandled) || !t.Incremental() || ws.jc.Ctx.Err() != nil || ended && failing == nil {
		return 0, err
	}
	again := "compiling every source file again"
	how := t.Recheck(failing)
	switch how {
	case incremental.Believe:
		d.noteBuild(ws, "Built incrementally. Every error is in a file that is new, changed or already failing, so eve did not build again without the last builds' output; if the failure returns, it will.")
		return 0, err
	case incremental.Clean:
		again = "building again from clean derived data"
	}
	ws.jc.Note("the incremental build failed; " + again)
	if cerr := t.Again(how, d.Now()); cerr != nil {
		return 0, cerr
	}
	ws.useTempDir()
	from = logSize(path)
	err = d.writeLog(ws, path, func(log io.Writer) error {
		_, _ = fmt.Fprintf(log, "\n=== eve: the incremental build failed; %s ===\n", again)
		return xcodebuild(log)
	})
	_, failing = d.built(ws, path, from, err)
	switch {
	case ws.jc.Ctx.Err() != nil, errors.Is(err, errHandled):
	case failing != nil:
		d.noteBuild(ws, "The incremental build failed, and so did "+again+".")
	default:
		d.noteBuild(ws, "The incremental build failed, but "+again+" worked: the failure was eve's or Xcode's, not the code's. incremental: false in server.yml turns incremental builds off.")
	}
	return from, err
}

// useTempDir gives the commands from here on the temporary directory that belongs to the derived
// data. If there is none they keep the job's, which works too but makes Xcode redo more.
func (ws *workspace) useTempDir() {
	dir := ws.tree.TempDir()
	if dir == "" {
		return
	}
	env := slices.DeleteFunc(slices.Clone(ws.env), func(kv string) bool { return strings.HasPrefix(kv, "TMPDIR=") })
	ws.env = append(env, "TMPDIR="+dir)
	ws.tools.Env = ws.env
}

// built records the end of an xcodebuild whose output starts at from. ended says that it ran to
// its end; failing is nil unless building failed, and else has the source files with errors.
func (d *Deps) built(ws *workspace, path string, from int64, err error) (ended bool, failing []string) {
	var ee *xcode.ExitError
	if ws.jc.Ctx.Err() != nil || err != nil && !errors.As(err, &ee) || ee != nil && ee.ExitCode >= 128 {
		return false, []string{} // cancelled, never started or killed: nothing to rely on
	}
	if ee != nil {
		if out := readFrom(path, from); bytes.Contains(out, buildCommandsFailed) {
			failing = filesWithErrors(out)
		}
	}
	// If this can't be recorded, the next build starts over.
	_ = ws.tree.Built(failing == nil, failing, d.Now())
	return true, failing
}

// buildCommandsFailed is how xcodebuild ends when building failed, as opposed to a test, or
// something it noticed before building anything (an unknown scheme, a missing profile).
var buildCommandsFailed = []byte("The following build commands failed:")

var errorLine = regexp.MustCompile(`(?m)^([/~][^:\n]+):\d+:(?:\d+:)? (?:fatal )?error: `)

// filesWithErrors lists the files a build log, in which the home directory is ~, has compiler
// errors in; never nil.
func filesWithErrors(log []byte) []string {
	files := []string{}
	for _, m := range errorLine.FindAllSubmatch(log, -1) {
		if f := config.ExpandHome(string(m[1])); !slices.Contains(files, f) {
			files = append(files, f)
		}
	}
	return files
}

// loggedBuild is logged for the build phase.
func (d *Deps) loggedBuild(ws *workspace, xcodebuild func(io.Writer) error) error {
	path := ws.jc.LogPath("build")
	from, err := d.build(ws, path, xcodebuild)
	if err == nil {
		return nil
	}
	if errors.Is(err, errHandled) {
		return err
	}
	if errors.Is(ws.jc.Ctx.Err(), context.Canceled) {
		return ws.jc.Ctx.Err()
	}
	d.failFrom(ws.jc, "build", api.StateBuilding, readFrom(path, from), err, ws.app)
	return errHandled
}

func (d *Deps) noteBuild(ws *workspace, detail string) {
	_ = ws.jc.Update(func(j *store.Job) {
		j.Result.Notes = append(j.Result.Notes, api.Note{Kind: "incremental", Detail: detail})
	})
}

func logSize(path string) int64 {
	fi, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return fi.Size()
}

func readFrom(path string, from int64) []byte {
	b, _ := os.ReadFile(path)
	return b[min(from, int64(len(b))):]
}
