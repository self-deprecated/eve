package simulator

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/self-deprecated/eve/internal/flock"
	"github.com/self-deprecated/eve/internal/xcode"
)

// cacheLimit bounds building a runtime's dyld shared cache, and waiting for another build of it.
const cacheLimit = 10 * time.Minute

// cacheTried holds the runtimes whose cache this process tried to build: a build that did not
// help is not repeated for every check.
var cacheTried sync.Map

// EnsureCache builds the dyld shared cache of the runtime named id if it is positively missing
// (docs/design.md §6.5), once and never two at once; say hears what it is doing. Whatever fails,
// the caller goes on as if there were no such cache.
func (m *Manager) EnsureCache(ctx context.Context, tools xcode.Tools, runtimes []xcode.SimRuntime, id string, say func(string)) {
	look, stop := context.WithTimeout(ctx, 10*time.Second)
	missing, err := tools.DyldCacheMissing(look, runtimes, id)
	stop()
	if _, tried := cacheTried.Load(m.DataDir + id); err != nil || !missing || tried {
		return
	}
	say("the build Mac has no dyld shared cache for " + id + ", as after a macOS update; building it once, which takes a few minutes")
	start := time.Now()
	limited, cancel := context.WithTimeout(ctx, cacheLimit)
	defer cancel()
	if err = m.buildCache(limited, tools, runtimes, id); ctx.Err() != nil {
		return // cancelled, not failed
	}
	cacheTried.Store(m.DataDir+id, true)
	if err != nil {
		say("going on without the dyld shared cache: " + err.Error())
		return
	}
	say(fmt.Sprintf("the dyld shared cache is ready after %s", time.Since(start).Round(time.Second)))
}

func (m *Manager) buildCache(ctx context.Context, tools xcode.Tools, runtimes []xcode.SimRuntime, id string) error {
	f, err := os.OpenFile(filepath.Join(m.DataDir, "dyld-cache.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }() // and unlock
	if err := flock.LockContext(ctx, f); err != nil {
		return err
	}
	if _, tried := cacheTried.Load(m.DataDir + id); tried {
		return errors.New("an attempt to build it just failed")
	}
	if missing, err := tools.DyldCacheMissing(ctx, runtimes, id); err != nil || !missing {
		return err // built while this waited
	}
	return tools.UpdateDyldCache(ctx, id)
}

// EnsureCacheWhileIdle does what EnsureCache does for the newest iOS, before a check needs it, if
// checks use Simulators here at all. It reports false, having done nothing, while a job is queued
// or running.
func (m *Manager) EnsureCacheWhileIdle(ctx context.Context, tools xcode.Tools, say func(string)) bool {
	jobs, err := m.Store.Unfinished(ctx)
	if err != nil {
		return false
	}
	for _, j := range jobs {
		if !j.State.Parked() {
			return false
		}
	}
	if ds, err := m.Store.Simulators(ctx); err != nil || len(ds) == 0 {
		return err == nil
	}
	look, stop := context.WithTimeout(ctx, time.Minute)
	runtimes, err := tools.Runtimes(look)
	stop()
	if err != nil {
		return true
	}
	if id, _, err := xcode.PickSimulator(runtimes, ""); err == nil {
		m.EnsureCache(ctx, tools, runtimes, id, say)
	}
	return true
}
