package simulator

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/self-deprecated/eve/internal/run"
	"github.com/self-deprecated/eve/internal/xcode"
)

const cacheRuntime = "com.apple.CoreSimulator.SimRuntime.iOS-26-5"

// cacheMac is a Mac with iOS 26.5 and no dyld shared cache for it; update runs for each build.
type cacheMac struct {
	mu      sync.Mutex
	updates int
	said    []string
	update  func(ctx context.Context) int // exit code; nil: builds the cache
	list    string
}

func (c *cacheMac) say(s string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.said = append(c.said, s)
}

func newCacheMac(t *testing.T) (*cacheMac, xcode.Tools, []xcode.SimRuntime) {
	t.Helper()
	caches, root := t.TempDir(), t.TempDir()
	old := xcode.DyldCaches
	xcode.DyldCaches = caches
	t.Cleanup(func() { xcode.DyldCaches = old })
	c := &cacheMac{list: `{"runtimes":[{"identifier":"` + cacheRuntime + `","platform":"iOS","version":"26.5","buildversion":"23F77",
		"isAvailable":true,"runtimeRoot":"` + filepath.ToSlash(root) + `","supportedDeviceTypes":[{"identifier":"iPhone-17-Pro","name":"iPhone 17 Pro","productFamily":"iPhone"}]}]}`}
	runner := runnerFunc(func(ctx context.Context, cmd run.Cmd) (run.Result, error) {
		line := cmd.Name + " " + strings.Join(cmd.Args, " ")
		switch {
		case strings.HasPrefix(line, "/usr/bin/sw_vers"):
			_, _ = cmd.Stdout.Write([]byte("25G342\n"))
		case strings.Contains(line, "simctl list -j runtimes"):
			_, _ = cmd.Stdout.Write([]byte(c.list))
		case strings.HasSuffix(line, "simctl runtime dyld_shared_cache update "+cacheRuntime):
			c.mu.Lock()
			c.updates++
			c.mu.Unlock()
			if c.update != nil {
				return run.Result{ExitCode: c.update(ctx)}, ctx.Err()
			}
			dir := filepath.Join(caches, "25G342", cacheRuntime+".23F77")
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return run.Result{}, err
			}
			return run.Result{}, os.WriteFile(filepath.Join(dir, "dyld_sim_shared_cache_arm64"), nil, 0o644)
		default:
			t.Errorf("unexpected command: %s", line)
		}
		return run.Result{}, nil
	})
	tools := xcode.Tools{Runner: runner}
	runtimes, err := tools.Runtimes(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return c, tools, runtimes
}

func TestAMissingCacheIsBuiltOnceForChecksSideBySide(t *testing.T) {
	c, tools, runtimes := newCacheMac(t)
	m := &Manager{DataDir: t.TempDir()}
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() { m.EnsureCache(context.Background(), tools, runtimes, cacheRuntime, c.say) })
	}
	wg.Wait()
	if c.updates != 1 {
		t.Fatalf("%d builds, want 1", c.updates)
	}
	c.said = nil
	m.EnsureCache(context.Background(), tools, runtimes, cacheRuntime, c.say)
	if c.updates != 1 || len(c.said) != 0 {
		t.Fatalf("a present cache must be left alone in silence: %d builds, said %q", c.updates, c.said)
	}
}

func TestAFailedCacheBuildIsNotRepeated(t *testing.T) {
	c, tools, runtimes := newCacheMac(t)
	c.update = func(context.Context) int { return 1 }
	m := &Manager{DataDir: t.TempDir()}
	for range 3 {
		m.EnsureCache(context.Background(), tools, runtimes, cacheRuntime, c.say)
	}
	if c.updates != 1 || len(c.said) != 2 || !strings.Contains(c.said[1], "going on without") {
		t.Fatalf("%d builds, said %q", c.updates, c.said)
	}
}

func TestACancelledCacheBuildIsTriedAgain(t *testing.T) {
	c, tools, runtimes := newCacheMac(t)
	ctx, cancel := context.WithCancel(context.Background())
	c.update = func(context.Context) int { cancel(); return 1 }
	m := &Manager{DataDir: t.TempDir()}
	m.EnsureCache(ctx, tools, runtimes, cacheRuntime, c.say)
	c.update = nil
	m.EnsureCache(context.Background(), tools, runtimes, cacheRuntime, c.say)
	if c.updates != 2 {
		t.Fatalf("%d builds, want the cancelled one and another", c.updates)
	}
}

func TestAnUnknownCacheStateChangesNothing(t *testing.T) {
	c, tools, runtimes := newCacheMac(t)
	runtimes[0].Root += "/gone"
	(&Manager{DataDir: t.TempDir()}).EnsureCache(context.Background(), tools, runtimes, cacheRuntime, c.say)
	if c.updates != 0 || len(c.said) != 0 {
		t.Fatalf("%d builds, said %q", c.updates, c.said)
	}
}

func TestTheCacheIsBuiltAheadOnlyWhenIdleAndOfUse(t *testing.T) {
	c, tools, _ := newCacheMac(t)
	r := newRig(t) // its job is testing
	if done, _ := r.m.WhileIdle(context.Background(), tools, c.say); done || c.updates != 0 {
		t.Fatalf("built beside a running job: %d", c.updates)
	}
	r.end(t)
	if done, err := r.m.WhileIdle(context.Background(), tools, c.say); !done || err != nil || c.updates != 1 {
		t.Fatalf("%d builds once idle, want 1", c.updates)
	}
}
