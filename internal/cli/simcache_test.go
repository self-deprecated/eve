package cli

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/self-deprecated/eve/internal/run"
	"github.com/self-deprecated/eve/internal/xcode"
)

func TestDoctorReportsTheSimulatorCache(t *testing.T) {
	const id = "com.apple.CoreSimulator.SimRuntime.iOS-26-5"
	old := xcode.DyldCaches
	xcode.DyldCaches = t.TempDir()
	defer func() { xcode.DyldCaches = old }()
	list, code := `{"runtimes":[{"identifier":"`+id+`","platform":"iOS","version":"26.5","buildversion":"23F77","isAvailable":true,"runtimeRoot":"`+filepath.ToSlash(t.TempDir())+`",
		"supportedDeviceTypes":[{"identifier":"iPhone-17-Pro","name":"iPhone 17 Pro","productFamily":"iPhone"}]}]}`, 0
	s := &System{runner: &run.Fake{Handler: func(c run.Cmd) (string, int, error) {
		if c.Name == "/usr/bin/sw_vers" {
			return "25G342\n", 0, nil
		}
		return list, code, nil
	}}}
	want := func(status, detail string) {
		t.Helper()
		if _, got, d := s.simulatorCache(context.Background()); got != status || !strings.Contains(d, detail) {
			t.Fatalf("got %s %q, want %s %q", got, d, status, detail)
		}
	}
	want("warn", "xcrun simctl runtime dyld_shared_cache update "+id)
	dir := filepath.Join(xcode.DyldCaches, "25G342", id+".23F77")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "dyld_sim_shared_cache_arm64"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	want("ok", id)
	code = 1
	want("warn", "not known")
}
