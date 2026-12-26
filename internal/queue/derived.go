package queue

import (
	"context"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/self-deprecated/eve/internal/api"
	"github.com/self-deprecated/eve/internal/incremental"
	"github.com/self-deprecated/eve/internal/store"
)

// An app and verb have a derived data directory per slot, as jobs that run at once may not share
// one, and up to Queue.DerivedDirs when its checkouts take turns: each then finds what it built
// (docs/design.md §5.6). Those beyond one per slot are extra: a cache that may go at any time.
const (
	// returnsWithin is how recently a checkout must have built for its return to call for an
	// extra directory. Every directory is emptied once a day anyway.
	returnsWithin = 24 * time.Hour
	// extraIdle is how long an extra directory is kept unused.
	extraIdle = 7 * 24 * time.Hour
	// No extra directory is added with less than roomToGrow free on the disk, and with less than
	// lowDisk (where `eve doctor` warns) the extra ones go, least recently used first.
	roomToGrow = 40e9
	lowDisk    = 20e9
)

func (q *Queue) derivedData(app string, verb api.Verb, n int) string {
	dir := filepath.Join(q.DataDir, "derived", app, string(verb))
	if n > 0 {
		dir += "-" + strconv.Itoa(n+1)
	}
	return dir
}

// derivedLimit is how many derived data directories an app and verb may have.
func (q *Queue) derivedLimit() int { return max(q.DerivedDirs, q.Slots, 1) }

// builtLately reports whether j's checkout is known to have built j's app before, and lately.
func (q *Queue) builtLately(ctx context.Context, j store.Job) bool {
	if j.Workspace == "" {
		return false
	}
	ok, err := q.Store.FinishedSince(ctx, j.App, j.Verb, j.Workspace, time.Now().Add(-returnsWithin))
	return err == nil && ok
}

// takeDerivedLocked picks which derived data directory of j's app and verb j builds in, of those no
// running job has: the one that promises the fastest build. That would replace another checkout's
// tree if this one's is gone. If this checkout comes back to the app (builtLately), checkouts are
// taking turns, so it gets a directory that holds nothing of use instead, an extra one if need be,
// or else the least recently used. A new checkout doesn't: it most likely follows one that is done.
// The caller holds q.mu; exec gives the directory back.
func (q *Queue) takeDerivedLocked(j store.Job, builtLately bool) int {
	type choice struct {
		n int
		incremental.Warmth
	}
	best, cold, oldest := choice{n: -1}, choice{n: -1}, choice{n: -1}
	for n := range q.derivedLimit() {
		dir := q.derivedData(j.App, j.Verb, n)
		if by, taken := q.derived[dir]; taken {
			// Its own directory is in use, not gone.
			builtLately = builtLately && by != j.Workspace
			continue
		}
		c := choice{n, incremental.Look(dir, j.Workspace, time.Now())}
		extra := n >= max(q.Slots, 1) && c.Last == 0
		if !extra && (best.n < 0 || c.Better(best.Warmth)) {
			best = c
		}
		if c.Level == incremental.Cold && (cold.n < 0 || c.Better(cold.Warmth)) {
			cold = c
		}
		if c.Level != incremental.Cold && (oldest.n < 0 || c.Last < oldest.Last) {
			oldest = c
		}
	}
	if builtLately && best.Level == incremental.Warm {
		best = oldest
		if cold.n >= 0 && (cold.n < max(q.Slots, 1) || cold.Last > 0 || q.freeDisk() >= roomToGrow) {
			best = cold
		}
	}
	n := max(best.n, 0)
	q.derived[q.derivedData(j.App, j.Verb, n)] = j.Workspace
	return n
}

// freeDisk is the free space in the data directory, 0 if unknown.
func (q *Queue) freeDisk() uint64 {
	if q.FreeDisk == nil {
		return 0
	}
	free, _ := q.FreeDisk(q.DataDir)
	return free
}

// trimDerived removes extra derived data directories: those above the limit or long unused, and,
// while the disk is nearly full, the least recently used. It runs beside jobs, after each one, and
// leaves any directory alone that a job has.
func (q *Queue) trimDerived(ctx context.Context) {
	type extra struct {
		dir  string
		n    int
		last int64
	}
	var extras []extra
	works, _ := filepath.Glob(filepath.Join(q.DataDir, "derived", "*", "*-*"+incremental.WorkExt))
	for _, work := range works {
		dir := strings.TrimSuffix(work, incremental.WorkExt)
		n, err := strconv.Atoi(dir[strings.LastIndex(dir, "-")+1:])
		if err != nil || n <= max(q.Slots, 1) {
			continue
		}
		if w := incremental.Look(dir, "", time.Now()); w.Last > 0 {
			extras = append(extras, extra{dir, n, w.Last})
		}
	}
	slices.SortFunc(extras, func(a, b extra) int { return int(a.last - b.last) })
	for _, e := range extras {
		free := q.freeDisk()
		full := free > 0 && free < lowDisk
		if e.n <= q.derivedLimit() && time.Since(time.Unix(e.last, 0)) < extraIdle && !full {
			continue
		}
		q.mu.Lock()
		_, taken := q.derived[e.dir]
		if !taken && ctx.Err() == nil {
			q.derived[e.dir] = "" // no job takes it meanwhile
		}
		q.mu.Unlock()
		if taken || ctx.Err() != nil {
			continue
		}
		removed, err := incremental.Discard(e.dir)
		q.mu.Lock()
		delete(q.derived, e.dir)
		q.mu.Unlock()
		if err != nil {
			q.Log.Warn("removing derived data", "dir", e.dir, "err", err)
		} else if removed {
			q.Log.Info("removed derived data", "dir", e.dir, "disk nearly full", full)
		}
	}
}
