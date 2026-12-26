package queue

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/self-deprecated/eve/internal/incremental"
)

// Retention (docs/design.md §4.3). A finished job's workspace (repository copy, unpacked upload,
// archive, build products) is only useful while it runs, so it shrinks to what the API still
// serves; the rest goes later. Unfinished jobs are never touched.
const (
	SlimAfter        = 24 * time.Hour      // then keep only logs, artifacts and the size manifest
	DeleteAfter      = 30 * 24 * time.Hour // then delete the job directory (a baseline keeps its manifest)
	SourceRetention  = 7 * 24 * time.Hour  // uploads no unfinished job needs; trees kept for incremental builds
	manifestFile     = "bundle-manifest.json.zst"
	pruneEvery       = time.Hour
	pruneBatch       = 200 // jobs looked up per query, so API requests get the database in between
	sourceUploadExt  = ".tar.zst"
	jobsDir, srcsDir = "jobs", "sources"
)

// keptWhenSlim are the entries of a job directory that outlive its workspace.
var keptWhenSlim = map[string]bool{"logs": true, "artifacts": true, manifestFile: true}

// PruneStats says what one pass removed.
type PruneStats struct {
	Slimmed, Deleted, Sources, Trees int
	Bytes                            int64
}

// Prune applies the retention rules as of now. Job rows are kept forever, so it starts from the
// directories that exist and looks up only their jobs; a directory without a job is left alone.
// It runs beside jobs and submits, slowly while any job runs, and stops between files when ctx
// ends; the next pass does the rest.
func (q *Queue) Prune(ctx context.Context, now time.Time) (st PruneStats, _ error) {
	rm := remover{ctx: ctx, busy: func() bool { return q.busy() > 0 }, since: time.Now()}
	defer func() { st.Bytes += rm.bytes }()
	dirs, _ := os.ReadDir(filepath.Join(q.DataDir, jobsDir))
	for batch := range slices.Chunk(dirs, pruneBatch) {
		ids := make([]string, len(batch))
		for i, d := range batch {
			ids[i] = d.Name()
		}
		finished, err := q.Store.FinishedAt(ctx, ids)
		if err != nil {
			return st, err
		}
		for _, id := range ids {
			at, ok := finished[id]
			if !ok || now.Sub(at) <= SlimAfter {
				continue
			}
			expired, baseline := now.Sub(at) >= DeleteAfter, false
			if expired { // asked for each job, as the API may make any job a baseline meanwhile
				baselines, err := q.Store.BaselineJobs(ctx)
				if err != nil {
					return st, err
				}
				baseline = baselines[id]
			}
			q.pruneJob(&rm, id, expired, baseline, &st)
			if !rm.pace() {
				return st, ctx.Err()
			}
		}
	}
	unfinished, err := q.Store.Unfinished(ctx)
	if err != nil {
		return st, err
	}
	inUse := map[string]bool{}
	for _, j := range unfinished {
		inUse[j.Request.Source.SHA256] = true
	}
	uploads, _ := os.ReadDir(filepath.Join(q.DataDir, srcsDir))
	for _, e := range uploads {
		sha, ok := strings.CutSuffix(e.Name(), sourceUploadExt)
		fi, err := e.Info()
		if !ok || err != nil || inUse[sha] || now.Sub(fi.ModTime()) < SourceRetention {
			continue
		}
		st.Bytes += fi.Size()
		if os.Remove(filepath.Join(q.DataDir, srcsDir, e.Name())) == nil {
			st.Sources++
		}
	}
	trees, n := incremental.Prune(filepath.Join(q.DataDir, "derived"), now, SourceRetention)
	st.Trees, st.Bytes = trees, st.Bytes+n
	return st, nil
}

// pruneJob slims a finished job's directory, or deletes it when expired (a baseline's down to its
// manifest).
func (q *Queue) pruneJob(rm *remover, id string, expired, baseline bool, st *PruneStats) {
	dir := filepath.Join(q.DataDir, jobsDir, id)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return // already gone
	}
	if expired && !baseline {
		if rm.remove(dir) {
			st.Deleted++
		}
		return
	}
	slimmed := false
	for _, e := range entries {
		keep := keptWhenSlim[e.Name()]
		if expired {
			keep = e.Name() == manifestFile
		}
		if !keep && rm.remove(filepath.Join(dir, e.Name())) {
			slimmed = true
		}
	}
	if slimmed && !expired {
		st.Slimmed++
	}
}

// pruneAndLog runs Prune for the worker.
func (q *Queue) pruneAndLog(ctx context.Context) {
	st, err := q.Prune(ctx, time.Now())
	switch {
	case err != nil && ctx.Err() != nil: // shutting down
	case err != nil:
		q.Log.Warn("prune", "err", err)
	case st.Slimmed+st.Deleted+st.Sources+st.Trees > 0:
		q.Log.Info("pruned", "slimmed", st.Slimmed, "deleted", st.Deleted, "sources", st.Sources, "trees", st.Trees, "mb", st.Bytes>>20)
	}
}

// remover deletes trees a file at a time, so that it can stop when ctx ends and leave most of
// the disk to running jobs.
type remover struct {
	ctx   context.Context
	busy  func() bool
	since time.Time // when it last paused
	bytes int64     // of the files removed
}

const (
	pruneSlice = 10 * time.Millisecond // work between looks at whether a job runs
	pruneRest  = 3                     // while one does, rest this many times as long as it worked
)

// pace pauses when it is time to, and reports whether to go on.
func (r *remover) pace() bool {
	if worked := time.Since(r.since); worked >= pruneSlice {
		if r.busy() {
			select {
			case <-r.ctx.Done():
			case <-time.After(pruneRest * worked):
			}
		}
		r.since = time.Now()
	}
	return r.ctx.Err() == nil
}

// remove deletes path and what is in it, following no links, and reports whether it is gone.
func (r *remover) remove(path string) bool {
	if !r.pace() {
		return false
	}
	fi, err := os.Lstat(path)
	if err != nil {
		return os.IsNotExist(err)
	}
	if fi.IsDir() {
		entries, _ := os.ReadDir(path)
		for _, e := range entries {
			if !r.remove(filepath.Join(path, e.Name())) && r.ctx.Err() != nil {
				return false
			}
		}
	}
	if os.Remove(path) != nil {
		return false
	}
	if fi.Mode().IsRegular() {
		r.bytes += fi.Size()
	}
	return true
}
