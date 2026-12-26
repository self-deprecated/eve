package xcode

import (
	"bytes"
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/self-deprecated/eve/internal/run"
)

func TestSimulatorBuildForOneArchitecture(t *testing.T) {
	if hostArch("amd64") != "" || hostArch("arm64") != "arm64" {
		t.Error("only an Apple silicon Mac builds for one architecture")
	}
	for name, tt := range map[string]struct {
		out    string
		exit   int
		builds int
		fails  bool
	}{
		"builds":              {"** BUILD SUCCEEDED **\n", 0, 1, false},
		"compile error":       {"/a/B.swift:1:1: error: no\n", 65, 1, true},
		"excluded, did fail":  {"error: No architectures to compile for (ARCHS=arm64)\n", 65, 2, false},
		"excluded, succeeded": {"warning: None of the architectures in ARCHS (arm64) are valid.\n", 0, 2, false},
		"Intel-only library":  {"ld: warning: ignoring file 'x.a': found architecture 'x86_64', required architecture 'arm64'\n", 65, 1, true},
	} {
		t.Run(name, func(t *testing.T) {
			f := &run.Fake{Handler: func(c run.Cmd) (string, int, error) {
				if slices.Contains(c.Args, "ARCHS=arm64") {
					return tt.out, tt.exit, nil
				}
				return "** BUILD SUCCEEDED **\n", 0, nil
			}}
			var log bytes.Buffer
			err := Tools{Runner: f}.SimulatorBuild(context.Background(), SimSpec{Scheme: "X", Arch: "arm64"}, &log)
			if (err != nil) != tt.fails || len(f.Calls) != tt.builds {
				t.Fatalf("%v after %d builds", err, len(f.Calls))
			}
			if !strings.HasPrefix(log.String(), tt.out) || strings.Contains(log.String(), "=== eve:") != (tt.builds == 2) {
				t.Fatalf("log %q", log.String())
			}
			if last := f.Calls[len(f.Calls)-1]; slices.Contains(last.Args, "ARCHS=arm64") != (tt.builds == 1) {
				t.Fatalf("last build %v", last.Args)
			}
		})
	}
}

func TestArchWatchSeesASplitMessage(t *testing.T) {
	for i := range len(archTrouble[0]) {
		var out bytes.Buffer
		w := &archWatch{w: &out}
		_, _ = w.Write(append([]byte("noise "), archTrouble[0][:i]...))
		_, _ = w.Write(archTrouble[0][i:])
		if !w.seen || out.String() != "noise "+string(archTrouble[0]) {
			t.Fatalf("split at %d: %v %q", i, w.seen, out.String())
		}
	}
}
