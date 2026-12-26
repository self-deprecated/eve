package xcode

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/self-deprecated/eve/internal/run"
)

func TestDyldCacheMissingOnlyOnPositiveEvidence(t *testing.T) {
	const id = "com.apple.CoreSimulator.SimRuntime.iOS-26-5"
	touch := func(path ...string) {
		t.Helper()
		p := filepath.Join(path...)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for name, c := range map[string]struct {
		version, build string // of the runtime
		macOS          string
		files          func(caches, root string)
		noRoot         bool
		missing, fails bool
	}{
		"built for this macOS": {files: func(c, _ string) { touch(c, "25G342", id+".23F77", "dyld_sim_shared_cache_arm64") }},
		"macOS was updated":    {files: func(c, _ string) { touch(c, "25F80", id+".23F77", "dyld_sim_shared_cache_arm64") }, missing: true},
		"another build of the runtime": {files: func(c, _ string) {
			touch(c, "25G342", id+".23F70", "dyld_sim_shared_cache_arm64")
		}, missing: true},
		"only the log of a failed build": {files: func(c, _ string) {
			touch(c, "25G342", id+".23F77", "update_dyld_sim_shared_cache-stderr.txt")
		}, missing: true},
		"inside the runtime":          {files: func(_, r string) { touch(r, dyldCacheInside, "dyld_sim_shared_cache_arm64") }},
		"iOS 27 carries its own":      {version: "27.0"},
		"runtime not mounted":         {noRoot: true, fails: true},
		"simctl gives no build":       {build: "-", fails: true},
		"sw_vers gives no build":      {macOS: "-", fails: true},
		"cache folder is not one":     {files: func(c, _ string) { touch(c, "25G342", id+".23F77") }, fails: true},
		"runtime no longer installed": {version: "gone", fails: true},
	} {
		t.Run(name, func(t *testing.T) {
			caches, root := t.TempDir(), t.TempDir()
			old := DyldCaches
			DyldCaches = caches
			defer func() { DyldCaches = old }()
			if c.files != nil {
				c.files(caches, root)
			}
			r := SimRuntime{Identifier: id, Platform: "iOS", Version: "26.5", BuildVersion: "23F77", IsAvailable: true, Root: root}
			if c.version != "" {
				r.Version = c.version
			}
			if c.build == "-" {
				r.BuildVersion = ""
			}
			if c.noRoot {
				r.Root = filepath.Join(root, "gone")
			}
			runtimes := []SimRuntime{r}
			if c.version == "gone" {
				runtimes = nil
			}
			f := &run.Fake{Handler: func(run.Cmd) (string, int, error) {
				if c.macOS == "-" {
					return "", 1, nil
				}
				return "25G342\n", 0, nil
			}}
			missing, err := Tools{Runner: f}.DyldCacheMissing(context.Background(), runtimes, id)
			if missing != c.missing || (err != nil) != c.fails {
				t.Fatalf("missing %v, err %v", missing, err)
			}
		})
	}
}
