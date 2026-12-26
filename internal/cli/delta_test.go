package cli

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/self-deprecated/eve/internal/api"
	"github.com/self-deprecated/eve/internal/client"
	"github.com/self-deprecated/eve/internal/config"
	"github.com/self-deprecated/eve/internal/queue"
	"github.com/self-deprecated/eve/internal/server"
	"github.com/self-deprecated/eve/internal/source"
	"github.com/self-deprecated/eve/internal/store"
)

type neverRun struct{}

func (neverRun) Run(*queue.JobCtx) error   { return nil }
func (neverRun) Watch(*queue.JobCtx) error { return nil }

// deltaRig is a checkout and a real server for it, whose jobs stay queued.
type deltaRig struct {
	t       *testing.T
	root    string // the checkout
	store   *store.Store
	sources source.Store
	client  *client.Client

	// intercept, when set, answers a request in the server's place if it returns true.
	intercept func(w http.ResponseWriter, r *http.Request) bool

	mu   sync.Mutex
	sent []string // uploads: "PUT", "delta" or "delta!" (refused)
	size int64    // bytes in the last upload's body
}

type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(s int) { w.status = s; w.ResponseWriter.WriteHeader(s) }

func newDeltaRig(t *testing.T) *deltaRig {
	t.Helper()
	data := t.TempDir()
	st, err := store.Open(filepath.Join(data, "eve.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	tok, err := st.CreateToken(t.Context(), "laptop", false)
	if err != nil {
		t.Fatal(err)
	}
	rig := &deltaRig{t: t, root: t.TempDir(), store: st, sources: source.Store{Dir: filepath.Join(data, "sources")}}
	h := (&server.Server{
		Config:  &config.Server{DataDir: data, Apps: map[string]config.App{"lab": {BundleID: "x.lab"}}},
		Store:   st,
		Queue:   queue.New(st, data, map[api.Verb]queue.Pipeline{api.VerbCheck: neverRun{}}, nil, nil),
		Sources: rig.sources,
	}).Handler()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if rig.intercept != nil && rig.intercept(w, r) {
			return
		}
		sw := &statusWriter{ResponseWriter: w, status: 200}
		h.ServeHTTP(sw, r)
		if strings.HasPrefix(r.URL.Path, "/v1/sources/") && r.Method != http.MethodHead {
			kind := "PUT"
			if r.Method == http.MethodPost {
				kind = "delta"
			}
			if sw.status >= 300 {
				kind += "!"
			}
			rig.mu.Lock()
			rig.sent, rig.size = append(rig.sent, kind), r.ContentLength
			rig.mu.Unlock()
		}
	}))
	t.Cleanup(srv.Close)
	rig.client = client.New(srv.URL, tok)

	rig.write("eve.yml", "app: lab\nproject: {xcodeproj: Lab.xcodeproj, scheme: Lab}\n")
	noise := make([]byte, 0, 100_000)
	for x := uint32(1); len(noise) < cap(noise); { // incompressible, so that a delta is worthwhile
		x ^= x << 13
		x ^= x >> 17
		x ^= x << 5
		noise = append(noise, byte(x))
	}
	rig.write("Assets/icon.png", string(noise))
	rig.write("Sources/App.swift", "import SwiftUI\n")
	rig.write("Sources/Old.swift", "old\n")
	t.Setenv("EVE_STATE_DIR", t.TempDir())
	t.Setenv("EVE_CONFIG_DIR", t.TempDir())
	t.Chdir(rig.root)
	return rig
}

func (r *deltaRig) write(rel, content string) {
	r.t.Helper()
	p := filepath.Join(r.root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		r.t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		r.t.Fatal(err)
	}
}

// submit runs `eve submit check`, checks that the server ended up with exactly this tree, and
// returns the uploads it took.
func (r *deltaRig) submit() string {
	r.t.Helper()
	r.mu.Lock()
	r.sent, r.size = nil, 0
	r.mu.Unlock()
	cmd, env := Root("test")
	var out bytes.Buffer
	env.Out, env.Err = &out, io.Discard
	env.NewClient = func() (*client.Client, error) { return r.client, nil }
	cmd.SetArgs([]string{"submit", "check", "--json"})
	if err := cmd.Execute(); err != nil {
		r.t.Fatal(err)
	}
	var created api.JobCreated
	if err := json.Unmarshal(out.Bytes(), &created); err != nil {
		r.t.Fatal(err)
	}
	job, err := r.store.Get(r.t.Context(), created.ID)
	if err != nil {
		r.t.Fatal(err)
	}
	list, err := source.List(r.root, nil)
	if err != nil {
		r.t.Fatal(err)
	}
	info, err := source.Pack(r.root, list.Files, io.Discard)
	if err != nil {
		r.t.Fatal(err)
	}
	if job.SourceSHA != info.SHA256 || !r.sources.Has(info.SHA256) {
		r.t.Fatalf("the job builds %s, the tree is %s", job.SourceSHA, info.SHA256)
	}
	if !reflect.DeepEqual(job.Request.Source.Stats, info.Stats) {
		r.t.Fatalf("the job reports %+v; the whole tree has %+v", job.Request.Source.Stats, info.Stats)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return strings.Join(r.sent, " ")
}

func (r *deltaRig) want(got, want string) {
	r.t.Helper()
	if got != want {
		r.t.Fatalf("uploads %q, want %q", got, want)
	}
}

func (r *deltaRig) manifest() string {
	r.t.Helper()
	files, _ := filepath.Glob(filepath.Join(config.StateDir(), "uploads", "*"))
	if len(files) != 1 {
		r.t.Fatalf("want one manifest, got %v", files)
	}
	return files[0]
}

func TestSubmitUploadsOnlyWhatChanged(t *testing.T) {
	r := newDeltaRig(t)
	r.want(r.submit(), "PUT")
	if r.size < 100_000 {
		t.Fatalf("the first upload is only %d bytes", r.size)
	}
	r.want(r.submit(), "") // the same tree

	r.write("Sources/App.swift", "import SwiftUI // edited\n")
	r.want(r.submit(), "delta")
	if r.size > 1000 {
		t.Errorf("a one-line edit took %d bytes", r.size)
	}
	// The next delta builds on the last tree, not on the first.
	if err := os.Remove(filepath.Join(r.root, "Sources", "Old.swift")); err != nil {
		t.Fatal(err)
	}
	r.write("Sources/New.swift", "new\n")
	r.want(r.submit(), "delta")

	// Nearly everything changed: a delta would save nothing.
	b, err := os.ReadFile(filepath.Join(r.root, "Assets", "icon.png"))
	if err != nil {
		t.Fatal(err)
	}
	r.write("Assets/icon.png", "x"+string(b))
	r.want(r.submit(), "PUT")
}

func TestSubmitFallsBackToAWholeUpload(t *testing.T) {
	isDelta := func(req *http.Request) bool { return strings.HasSuffix(req.URL.Path, "/delta") }
	for name, c := range map[string]struct {
		before func(t *testing.T, r *deltaRig)
		want   string
	}{
		"a server without deltas": {func(t *testing.T, r *deltaRig) {
			r.intercept = func(w http.ResponseWriter, req *http.Request) bool {
				if req.URL.Path != "/v1/version" {
					return false
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"version": "0.1.0", "api": api.APILevel})
				return true
			}
		}, "PUT"},
		"a server with another delta format": {func(t *testing.T, r *deltaRig) {
			r.intercept = func(w http.ResponseWriter, req *http.Request) bool {
				if req.URL.Path != "/v1/version" {
					return false
				}
				_ = json.NewEncoder(w).Encode(api.VersionInfo{API: api.APILevel, SourceDelta: api.SourceDelta + 1})
				return true
			}
		}, "PUT"},
		"no manifest": {func(t *testing.T, r *deltaRig) {
			if err := os.Remove(r.manifest()); err != nil {
				t.Fatal(err)
			}
		}, "PUT"},
		"a corrupt manifest": {func(t *testing.T, r *deltaRig) {
			if err := os.Truncate(r.manifest(), 100); err != nil {
				t.Fatal(err)
			}
		}, "PUT"},
		"a manifest that is wrong about the base": {func(t *testing.T, r *deltaRig) {
			m, err := source.LoadManifest(r.manifest())
			if err != nil {
				t.Fatal(err)
			}
			for i, e := range m.Entries {
				if e.Rel == "Sources/Old.swift" {
					m.Entries = append(m.Entries[:i], m.Entries[i+1:]...)
					break
				}
			}
			if err := os.Remove(filepath.Join(r.root, "Sources", "Old.swift")); err != nil {
				t.Fatal(err)
			}
			if err := m.Save(r.manifest()); err != nil {
				t.Fatal(err)
			}
		}, "delta! PUT"},
		"the base was pruned": {func(t *testing.T, r *deltaRig) {
			if _, err := r.sources.Prune(-time.Hour); err != nil {
				t.Fatal(err)
			}
		}, "delta! PUT"},
		"the base was pruned while the delta was arriving": {func(t *testing.T, r *deltaRig) {
			r.intercept = func(w http.ResponseWriter, req *http.Request) bool {
				if isDelta(req) {
					req.Body = &onRead{ReadCloser: req.Body, do: func() { _, _ = r.sources.Prune(-time.Hour) }}
				}
				return false
			}
		}, "delta! PUT"},
		"the stored base is damaged": {func(t *testing.T, r *deltaRig) {
			m, err := source.LoadManifest(r.manifest())
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Truncate(r.sources.Path(m.SHA256), 50_000); err != nil {
				t.Fatal(err)
			}
		}, "delta! PUT"},
		"the connection drops during every delta": {func(t *testing.T, r *deltaRig) {
			r.intercept = func(_ http.ResponseWriter, req *http.Request) bool {
				if isDelta(req) {
					panic(http.ErrAbortHandler)
				}
				return false
			}
		}, "PUT"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newDeltaRig(t)
			r.want(r.submit(), "PUT")
			c.before(t, r)
			r.write("Sources/App.swift", "import SwiftUI // edited\n")
			r.want(r.submit(), c.want)
			// Whatever happened, the next edit is a delta again if the server can.
			r.intercept = nil
			r.write("Sources/App.swift", "import SwiftUI // edited again\n")
			r.want(r.submit(), "delta")
		})
	}
}

type onRead struct {
	io.ReadCloser
	do func()
}

func (o *onRead) Read(p []byte) (int, error) { o.do(); return o.ReadCloser.Read(p) }

func TestSubmitRetriesADroppedDelta(t *testing.T) {
	r := newDeltaRig(t)
	r.want(r.submit(), "PUT")
	drops := 0
	r.intercept = func(_ http.ResponseWriter, req *http.Request) bool {
		if strings.HasSuffix(req.URL.Path, "/delta") && drops == 0 {
			drops++
			_, _ = io.CopyN(io.Discard, req.Body, 20)
			panic(http.ErrAbortHandler)
		}
		return false
	}
	r.write("Sources/App.swift", "import SwiftUI // edited\n")
	r.want(r.submit(), "delta")

	// The server finished the rebuild, but its answer was lost: nothing is sent again.
	lost := false
	r.intercept = func(w http.ResponseWriter, req *http.Request) bool {
		if !strings.HasSuffix(req.URL.Path, "/delta") {
			return false
		}
		if lost {
			t.Error("the delta was sent again")
		}
		lost = true
		sha := strings.Split(req.URL.Path, "/")[3]
		if err := r.sources.Rebuild(req.Context(), sha, req.URL.Query().Get("base"), req.Body, 1<<30); err != nil {
			t.Error(err)
		}
		panic(http.ErrAbortHandler)
	}
	r.write("Sources/App.swift", "import SwiftUI // edited twice\n")
	r.want(r.submit(), "")
}

func TestSubmitRetriesADroppedUpload(t *testing.T) {
	r := newDeltaRig(t)
	drops := 0
	r.intercept = func(_ http.ResponseWriter, req *http.Request) bool {
		if req.Method == http.MethodPut && drops == 0 {
			drops++
			_, _ = io.CopyN(io.Discard, req.Body, 90_000)
			panic(http.ErrAbortHandler)
		}
		return false
	}
	r.want(r.submit(), "PUT")
	if drops != 1 {
		t.Errorf("%d uploads were dropped, want 1", drops)
	}
}
