package xcode

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/self-deprecated/eve/internal/run"
)

// DyldCaches is where CoreSimulator keeps the dyld shared caches it builds on this Mac, as
// <macOS build>/<runtime>.<runtime build>/dyld_sim_shared_cache_*. A variable for tests.
var DyldCaches = "/Library/Developer/CoreSimulator/Caches/dyld"

// dyldCacheInside is where a runtime keeps the cache it ships with (iOS 27 and later).
const dyldCacheInside = "System/Library/Caches/com.apple.dyld"

// DyldCacheMissing reports whether the runtime named id needs a dyld shared cache built on this
// Mac and has none, as after a macOS update or for a runtime just installed. Without it every
// Simulator process loads iOS's libraries for itself: booting takes minutes and gigabytes more,
// and does not build it. An error means that it can't be told. It costs one short command.
func (t Tools) DyldCacheMissing(ctx context.Context, runtimes []SimRuntime, id string) (bool, error) {
	var out bytes.Buffer
	needed := false
	for _, r := range runtimes {
		if r.Identifier != id || !r.IsAvailable {
			continue
		}
		if r.Platform != "iOS" || !versionLess(r.Version, "27") {
			return false, nil
		}
		if r.Root == "" || r.BuildVersion == "" {
			return false, fmt.Errorf("simctl does not say where %s is", id)
		}
		if _, err := os.Stat(r.Root); err != nil {
			return false, err
		}
		if out.Len() == 0 {
			res, err := t.Runner.Run(ctx, run.Cmd{Name: "/usr/bin/sw_vers", Args: []string{"-buildVersion"}, Env: t.Env, Stdout: &out})
			if err != nil {
				return false, err
			}
			if res.ExitCode != 0 || strings.TrimSpace(out.String()) == "" {
				return false, errors.New("sw_vers does not say which macOS this is")
			}
		}
		host := filepath.Join(DyldCaches, strings.TrimSpace(out.String()), id+"."+r.BuildVersion)
		for _, dir := range []string{filepath.Join(r.Root, dyldCacheInside), host} {
			if has, err := hasDyldCache(dir); has || err != nil {
				return false, err
			}
		}
		needed = true
	}
	if !needed {
		return false, fmt.Errorf("%s is not installed", id)
	}
	return true, nil
}

func hasDyldCache(dir string) (bool, error) {
	files, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return false, err
	}
	for _, f := range files {
		if strings.HasPrefix(f.Name(), "dyld_sim_shared_cache_") {
			return true, nil
		}
	}
	return false, nil
}

// UpdateDyldCache builds the dyld shared cache of one runtime if it is missing, which takes
// minutes of most cores and about 4 GB of disk.
func (t Tools) UpdateDyldCache(ctx context.Context, id string) error {
	return t.simctl(ctx, nil, "runtime", "dyld_shared_cache", "update", id)
}
