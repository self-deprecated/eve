package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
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
	rand    uint32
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
	rig := &deltaRig{t: t, rand: 1, root: t.TempDir(), store: st, sources: source.Store{Dir: filepath.Join(data, "sources")}}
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
	rig.write("Assets/icon.png", rig.noise(100_000)) // incompressible, so that a delta is worthwhile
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
	job, info := r.job(), r.pack()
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
		next   string // for the edit after that, with the server back to normal
	}{
		"a server without deltas": {func(t *testing.T, r *deltaRig) {
			r.intercept = func(w http.ResponseWriter, req *http.Request) bool {
				if req.URL.Path != "/v1/version" {
					return false
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"version": "0.1.0", "api": api.APILevel})
				return true
			}
		}, "PUT", "delta"},
		"a server with another delta format": {func(t *testing.T, r *deltaRig) {
			r.intercept = func(w http.ResponseWriter, req *http.Request) bool {
				if req.URL.Path != "/v1/version" {
					return false
				}
				_ = json.NewEncoder(w).Encode(api.VersionInfo{API: api.APILevel, DeltaFormat: "1-0123456789abcdef"})
				return true
			}
		}, "PUT", "delta"},
		"no manifest": {func(t *testing.T, r *deltaRig) {
			if err := os.Remove(r.manifest()); err != nil {
				t.Fatal(err)
			}
		}, "PUT", "delta"},
		"a corrupt manifest": {func(t *testing.T, r *deltaRig) {
			if err := os.Truncate(r.manifest(), 100); err != nil {
				t.Fatal(err)
			}
		}, "PUT", "delta"},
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
		}, "delta! PUT", "PUT"},
		"the base was pruned": {func(t *testing.T, r *deltaRig) {
			if _, err := r.sources.Prune(-time.Hour); err != nil {
				t.Fatal(err)
			}
		}, "delta! PUT", "delta"},
		"the base was pruned while the delta was arriving": {func(t *testing.T, r *deltaRig) {
			r.intercept = func(w http.ResponseWriter, req *http.Request) bool {
				if isDelta(req) {
					req.Body = &onRead{ReadCloser: req.Body, do: func() { _, _ = r.sources.Prune(-time.Hour) }}
				}
				return false
			}
		}, "delta! PUT", "delta"},
		"the server is too busy": {func(t *testing.T, r *deltaRig) {
			r.intercept = func(w http.ResponseWriter, req *http.Request) bool {
				if isDelta(req) {
					w.WriteHeader(http.StatusServiceUnavailable)
					_ = json.NewEncoder(w).Encode(api.ErrorBody{Error: "not now", Code: "busy"})
				}
				return isDelta(req)
			}
		}, "PUT", "delta"},
		"a proxy loses the server for a moment": {func(t *testing.T, r *deltaRig) {
			lost := false
			r.intercept = func(w http.ResponseWriter, req *http.Request) bool {
				if !isDelta(req) || lost {
					return false
				}
				lost = true
				w.WriteHeader(http.StatusBadGateway)
				return true
			}
		}, "delta", "delta"},
		"the stored base is damaged": {func(t *testing.T, r *deltaRig) {
			m, err := source.LoadManifest(r.manifest())
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Truncate(r.sources.Path(m.SHA256), 50_000); err != nil {
				t.Fatal(err)
			}
		}, "delta! PUT", "PUT"},
		"the connection drops during every delta": {func(t *testing.T, r *deltaRig) {
			r.intercept = func(_ http.ResponseWriter, req *http.Request) bool {
				if isDelta(req) {
					panic(http.ErrAbortHandler)
				}
				return false
			}
		}, "PUT", "PUT"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newDeltaRig(t)
			r.want(r.submit(), "PUT")
			c.before(t, r)
			r.write("Sources/App.swift", "import SwiftUI // edited\n")
			r.want(r.submit(), c.want)
			r.intercept = nil
			r.write("Sources/App.swift", "import SwiftUI // edited again\n")
			r.want(r.submit(), c.next)
		})
	}
}

// A delta refused for a reason that would recur isn't tried again for a day, however many uploads
// come between.
func TestRefusedDeltasRest(t *testing.T) {
	r := newDeltaRig(t)
	r.want(r.submit(), "PUT")
	m, err := source.LoadManifest(r.manifest())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(r.sources.Path(m.SHA256), 50_000); err != nil {
		t.Fatal(err)
	}
	for i, want := range []string{"delta! PUT", "PUT", "PUT"} {
		r.write("Sources/App.swift", fmt.Sprintf("edit %d\n", i))
		r.want(r.submit(), want)
	}
	if m, err = source.LoadManifest(r.manifest()); err != nil {
		t.Fatal(err)
	}
	m.Refused = m.Refused.Add(-deltaRest)
	if err := m.Save(r.manifest()); err != nil {
		t.Fatal(err)
	}
	r.write("Sources/App.swift", "a day later\n")
	r.want(r.submit(), "delta")
}

type onRead struct {
	io.ReadCloser
	do func()
}

func (o *onRead) Read(p []byte) (int, error) { o.do(); return o.ReadCloser.Read(p) }

func TestNoDeltaOnTheBuildMac(t *testing.T) {
	t.Setenv("EVE_STATE_DIR", t.TempDir())
	v := api.VersionInfo{DeltaFormat: source.DeltaFormat()}
	for server, want := range map[string]bool{"https://eve.example.ts.net": true, client.LocalServer: false} {
		l := loadLastUpload(server, "w", v)
		if l.send {
			t.Errorf("%s: a delta without a manifest", server)
		}
		if err := (source.Manifest{SHA256: strings.Repeat("a", 64)}).Save(l.path); err != nil {
			t.Fatal(err)
		}
		if got := loadLastUpload(server, "w", v).send; got != want {
			t.Errorf("%s: deltas %v, want %v", server, got, want)
		}
	}
}

// Deltas that fail cost at most an eighth of the archive in all.
func TestFailedDeltasStayWithinTheBudget(t *testing.T) {
	for name, c := range map[string]struct{ size, posts int }{
		"small enough to try twice": {3000, 2},
		"tried once":                {9000, 1},
		"too large":                 {20_000, 0},
	} {
		t.Run(name, func(t *testing.T) {
			r := newDeltaRig(t)
			r.want(r.submit(), "PUT")
			full, posts, sent := r.size, 0, int64(0)
			r.intercept = func(_ http.ResponseWriter, req *http.Request) bool {
				if !strings.HasSuffix(req.URL.Path, "/delta") {
					return false
				}
				posts++
				n, _ := io.Copy(io.Discard, req.Body)
				sent += n
				panic(http.ErrAbortHandler)
			}
			r.write("Assets/new.png", r.noise(c.size))
			r.want(r.submit(), "PUT")
			if posts != c.posts || sent > full/7 { // of the new archive, which is a little larger
				t.Errorf("%d deltas, %d bytes for an archive of %d; want %d deltas", posts, sent, full, c.posts)
			}
		})
	}
}

// Whatever the manifest says, the job builds the tree that is there: submit checks that.
func TestNoManifestLeadsToTheWrongTree(t *testing.T) {
	r := newDeltaRig(t)
	r.want(r.submit(), "PUT")
	path := r.manifest()
	read := func() []byte {
		t.Helper()
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	older := read()
	r.write("Sources/App.swift", "two\n")
	r.want(r.submit(), "delta")
	current := read()

	// Another checkout's manifest, for a tree the server also has.
	state, home := os.Getenv("EVE_STATE_DIR"), r.root
	t.Setenv("EVE_STATE_DIR", t.TempDir())
	r.root = t.TempDir()
	r.write("eve.yml", "app: lab\nproject: {xcodeproj: Lab.xcodeproj, scheme: Lab}\n")
	r.write("Sources/App.swift", "another checkout\n")
	r.write("Sources/Extra.swift", "extra\n")
	t.Chdir(r.root)
	r.want(r.submit(), "PUT")
	path = r.manifest()
	others := read()
	t.Setenv("EVE_STATE_DIR", state)
	r.root = home
	t.Chdir(home)
	path = r.manifest()

	edit := func(change func(m *source.Manifest)) []byte {
		t.Helper()
		if err := os.WriteFile(path, current, 0o600); err != nil {
			t.Fatal(err)
		}
		m, err := source.LoadManifest(path)
		if err != nil {
			t.Fatal(err)
		}
		change(&m)
		if err := m.Save(path); err != nil {
			t.Fatal(err)
		}
		return read()
	}
	cases := map[string][]byte{
		"older": older, "another checkout's": others, "empty": nil,
		"no entries": edit(func(m *source.Manifest) { m.Entries = nil }),
		"out of order": edit(func(m *source.Manifest) {
			m.Entries[0], m.Entries[len(m.Entries)-1] = m.Entries[len(m.Entries)-1], m.Entries[0]
		}),
		"an entry twice":     edit(func(m *source.Manifest) { m.Entries = append(m.Entries[:1:1], m.Entries...) }),
		"another's entries":  nil, // below
		"content it had not": edit(func(m *source.Manifest) { m.Entries[len(m.Entries)-1].SHA256[0] ^= 1 }),
	}
	if err := os.WriteFile(path, others, 0o600); err != nil {
		t.Fatal(err)
	}
	foreign, err := source.LoadManifest(path)
	if err != nil {
		t.Fatal(err)
	}
	cases["another's entries"] = edit(func(m *source.Manifest) { m.Entries = foreign.Entries })
	for i := 1; i < 8; i += 2 {
		cases[fmt.Sprintf("cut to %d/8", i)] = current[:len(current)*i/8]
		flipped := bytes.Clone(current)
		flipped[len(flipped)*i/8] ^= 0x10
		cases[fmt.Sprintf("a bit flipped at %d/8", i)] = flipped
	}
	n := 0
	for name, b := range cases {
		if err := os.WriteFile(path, b, 0o600); err != nil {
			t.Fatal(err)
		}
		n++
		r.write("Sources/App.swift", fmt.Sprintf("edit %d\n", n))
		t.Logf("%s: %s", name, r.submit())
	}
}

func TestAFileChangingDuringSubmit(t *testing.T) {
	r := newDeltaRig(t)
	r.want(r.submit(), "PUT")
	r.write("Sources/App.swift", "packed\n")
	packed := ""
	r.intercept = func(_ http.ResponseWriter, req *http.Request) bool {
		if req.Method == http.MethodHead && packed == "" { // sent between packing the tree and the delta
			packed = strings.TrimPrefix(req.URL.Path, "/v1/sources/")
			r.write("Sources/App.swift", "PACKED\n")
		}
		return false
	}
	r.sent = nil
	sha := r.run()
	r.want(strings.Join(r.sent, " "), "PUT") // no delta could give the tree that was packed
	if sha != packed || !r.sources.Has(sha) {
		t.Fatalf("the job builds %s, packed was %s", sha, packed)
	}
	f, err := r.sources.Open(sha)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	dest := filepath.Join(t.TempDir(), "x")
	if err := source.Extract(f, dest, source.Limits{}); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(dest, "Sources", "App.swift")); err != nil || string(b) != "packed\n" {
		t.Errorf("built from %q, %v", b, err)
	}
}

func TestSubmitsSideBySideInOneCheckout(t *testing.T) {
	r := newDeltaRig(t)
	r.want(r.submit(), "PUT")
	for round := range 5 {
		r.write("Sources/App.swift", fmt.Sprintf("round %d\n", round))
		want := r.pack().SHA256
		var wg sync.WaitGroup
		for range 3 {
			wg.Go(func() {
				if sha := r.run(); sha != want {
					t.Errorf("round %d: a job builds %s, the tree is %s", round, sha, want)
				}
			})
		}
		wg.Wait()
		if m, err := source.LoadManifest(r.manifest()); err != nil || m.SHA256 != want {
			t.Fatalf("round %d: the manifest is for %s, %v", round, m.SHA256, err)
		}
	}
}

// run runs `eve submit check` and returns the digest the job builds.
func (r *deltaRig) run() string { return r.job().SourceSHA }

func (r *deltaRig) job() store.Job {
	cmd, env := Root("test")
	var out bytes.Buffer
	env.Out, env.Err = &out, io.Discard
	env.NewClient = func() (*client.Client, error) { return r.client, nil }
	cmd.SetArgs([]string{"submit", "check", "--json"})
	var created api.JobCreated
	if err := errors.Join(cmd.Execute(), json.Unmarshal(out.Bytes(), &created)); err != nil {
		r.t.Error(err)
		return store.Job{}
	}
	job, err := r.store.Get(r.t.Context(), created.ID)
	if err != nil {
		r.t.Error(err)
	}
	return job
}

// pack packs the checkout as it is now.
func (r *deltaRig) pack() source.PackInfo {
	r.t.Helper()
	list, err := source.List(r.root, nil)
	if err != nil {
		r.t.Fatal(err)
	}
	info, err := source.Pack(r.root, list.Files, io.Discard)
	if err != nil {
		r.t.Fatal(err)
	}
	return info
}

// noise is n incompressible bytes, different each time.
func (r *deltaRig) noise(n int) string {
	b := make([]byte, n)
	for i := range b {
		r.rand ^= r.rand << 13
		r.rand ^= r.rand >> 17
		r.rand ^= r.rand << 5
		b[i] = byte(r.rand)
	}
	return string(b)
}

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
