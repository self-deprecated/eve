package queue

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// Retention (docs/design.md §4.3). A finished job's workspace (repository copy, unpacked upload,
// archive, build products) is only useful while it runs, so it shrinks to what the API still
// serves; the rest goes later. Unfinished jobs are never touched.
const (
	SlimAfter        = 24 * time.Hour      // then keep only logs, artifacts and the size manifest
	DeleteAfter      = 30 * 24 * time.Hour // then delete the job directory (a baseline keeps its manifest)
	SourceRetention  = 7 * 24 * time.Hour  // uploads no unfinished job needs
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
	Slimmed, Deleted, Sources int
	Bytes                     int64
}

// Prune applies the retention rules as of now. Job rows are kept forever, so it starts from the
// directories that exist and looks up only their jobs; a directory without a job is left alone.
// It runs beside jobs and submits, and stops between removals when ctx ends.
func (q *Queue) Prune(ctx context.Context, now time.Time) (PruneStats, error) {
	var st PruneStats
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
		baselines, err := q.Store.BaselineJobs(ctx)
		if err != nil {
			return st, err
		}
		for _, id := range ids {
			at, ok := finished[id]
			if !ok || now.Sub(at) <= SlimAfter {
				continue
			}
			if err := ctx.Err(); err != nil {
				return st, err
			}
			q.pruneJob(ctx, id, now.Sub(at) >= DeleteAfter, baselines[id], &st)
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
	return st, nil
}

// pruneJob slims a finished job's directory, or deletes it when expired (a baseline's down to its
// manifest).
func (q *Queue) pruneJob(ctx context.Context, id string, expired, baseline bool, st *PruneStats) {
	dir := filepath.Join(q.DataDir, jobsDir, id)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return // already gone
	}
	if expired && !baseline {
		st.Bytes += size(dir)
		_ = os.RemoveAll(dir)
		st.Deleted++
		return
	}
	slimmed := false
	for _, e := range entries {
		keep := keptWhenSlim[e.Name()]
		if expired {
			keep = e.Name() == manifestFile
		}
		if keep || ctx.Err() != nil {
			continue
		}
		p := filepath.Join(dir, e.Name())
		st.Bytes += size(p)
		_ = os.RemoveAll(p)
		slimmed = true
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
	case st.Slimmed+st.Deleted+st.Sources > 0:
		q.Log.Info("pruned", "slimmed", st.Slimmed, "deleted", st.Deleted, "sources", st.Sources, "mb", st.Bytes>>20)
	}
}

func size(path string) int64 {
	var n int64
	_ = filepath.Walk(path, func(_ string, fi os.FileInfo, err error) error {
		if err == nil && fi.Mode().IsRegular() {
			n += fi.Size()
		}
		return nil
	})
	return n
}
