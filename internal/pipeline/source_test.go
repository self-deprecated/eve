package pipeline

import (
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"testing"

	"github.com/self-deprecated/eve/internal/api"
	"github.com/self-deprecated/eve/internal/store"
)

// treeSources writes files wherever it is asked to put a source, stopping with err after the
// first when set, as a full disk or a crash would.
type treeSources struct {
	files            map[string]string
	err              error
	extracts, clones int
}

func (s *treeSources) Extract(sha, dest string) error { s.extracts++; return s.write(dest) }
func (s *treeSources) Clone(src, dst string) error    { s.clones++; return s.write(dst) }

func (s *treeSources) write(dir string) error {
	if filepath.Base(dir) == "src" {
		return errors.New("written in place: a crash now would leave a partial src")
	}
	if err := os.Mkdir(dir, 0o755); err != nil { // like Extract and Clone, refuse leftovers
		return err
	}
	for name, body := range s.files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			return err
		}
		if s.err != nil {
			return s.err
		}
	}
	return nil
}

const sourceYML = "app: screengate\nproject: {xcodeproj: ScreenGate.xcodeproj, scheme: ScreenGate}\n"

func sourceJob(t *testing.T, st *store.Store, src api.JobSource) store.Job {
	t.Helper()
	j, _, err := st.CreateJob(context.Background(), store.Job{App: "screengate", Verb: api.VerbExec, Request: api.JobRequest{
		App: "screengate", Verb: api.VerbExec, Options: api.JobOptions{Command: []string{"scripts/screenshots.sh"}}, Source: src,
	}})
	if err != nil {
		t.Fatal(err)
	}
	return j
}

func writeFlat(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func readTree(t *testing.T, dir string) map[string]string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]string{}
	for _, e := range entries {
		b, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		files[e.Name()] = string(b)
	}
	return files
}

func TestPrepareNeverBuildsAPartialSource(t *testing.T) {
	whole := map[string]string{"eve.yml": sourceYML, "ScreenGate.xcodeproj": "", "App.swift": "whole"}
	partial := map[string]string{"eve.yml": sourceYML}
	upload, path := api.JobSource{SHA256: "abc"}, api.JobSource{Path: "/checkout"}
	tests := []struct {
		name             string
		source           api.JobSource
		left             map[string]map[string]string // what an interrupted run left in the job directory
		extracts, clones int
	}{
		{"new upload", upload, nil, 1, 0},
		{"new --path", path, nil, 0, 1},
		{"resumed with its source", upload, map[string]map[string]string{"src": whole}, 0, 0},
		{"upload interrupted", upload, map[string]map[string]string{"src.tmp": partial}, 1, 0},
		{"--path interrupted", path, map[string]map[string]string{"src.tmp": partial}, 0, 1},
		{"older server, copy not started", upload, map[string]map[string]string{"unpacked": whole}, 0, 0},
		{"older server, copy interrupted", upload, map[string]map[string]string{"unpacked": whole, "src": partial}, 0, 0},
		{"older server, unpacking interrupted", upload, map[string]map[string]string{"unpacked.tmp": partial}, 1, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d, q, st, _, _ := newExecHarness(t, true, screenshots(0, 0))
			s := &treeSources{files: whole}
			d.Sources = s
			j := sourceJob(t, st, tt.source)
			dir := filepath.Join(q.DataDir, "jobs", j.ID)
			for name, files := range tt.left {
				writeFlat(t, filepath.Join(dir, name), files)
			}
			q.Exec(context.Background(), j)
			if got, _ := st.Get(context.Background(), j.ID); got.State != api.StateSucceeded {
				t.Errorf("%s %+v", got.State, got.Result.Failure)
			}
			if got := readTree(t, filepath.Join(dir, "src")); !maps.Equal(got, whole) {
				t.Errorf("src = %v, want the whole source", got)
			}
			for _, name := range []string{"src.tmp", "unpacked"} {
				if dirExists(filepath.Join(dir, name)) {
					t.Errorf("%s left behind", name)
				}
			}
			if s.extracts != tt.extracts || s.clones != tt.clones {
				t.Errorf("%d extracts and %d clones, want %d and %d", s.extracts, s.clones, tt.extracts, tt.clones)
			}
		})
	}
}

func TestFailedSourceLeavesNothing(t *testing.T) {
	for name, src := range map[string]api.JobSource{"upload": {SHA256: "abc"}, "--path": {Path: "/checkout"}} {
		t.Run(name, func(t *testing.T) {
			d, q, st, _, _ := newExecHarness(t, true, screenshots(0, 0))
			d.Sources = &treeSources{files: map[string]string{"eve.yml": sourceYML, "App.swift": "x"}, err: errors.New("disk full")}
			j := sourceJob(t, st, src)
			q.Exec(context.Background(), j)
			if got, _ := st.Get(context.Background(), j.ID); got.State != api.StateFailed {
				t.Errorf("job %s, want failed", got.State)
			}
			for _, p := range []string{"src", "src.tmp"} {
				if dirExists(filepath.Join(q.DataDir, "jobs", j.ID, p)) {
					t.Errorf("%s left behind", p)
				}
			}
		})
	}
}
