package server

import (
	"archive/tar"
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/self-deprecated/eve/internal/api"
	"github.com/self-deprecated/eve/internal/config"
	"github.com/self-deprecated/eve/internal/queue"
	"github.com/self-deprecated/eve/internal/source"
	"github.com/self-deprecated/eve/internal/store"
)

type memSources struct {
	mu sync.Mutex
	m  map[string][]byte
}

func (s *memSources) Has(sha string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.m[sha]
	return ok
}

func (s *memSources) Put(sha string, r io.Reader) error {
	b, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.m[sha] = b
	s.mu.Unlock()
	return nil
}

func (s *memSources) Rebuild(context.Context, string, string, io.Reader, int64) error {
	return errors.New("not here")
}

type pipe struct{ run func(jc *queue.JobCtx) error }

func (p pipe) Run(jc *queue.JobCtx) error   { return p.run(jc) }
func (p pipe) Watch(jc *queue.JobCtx) error { return nil }

type fixture struct {
	srv   *httptest.Server
	s     *Server
	st    *store.Store
	q     *queue.Queue
	tok   string
	owner string
	sha   string
	dir   string
}

func newFixture(t *testing.T, run func(jc *queue.JobCtx) error) *fixture {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "eve.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	q := queue.New(st, dir, map[api.Verb]queue.Pipeline{api.VerbTestflight: pipe{run}}, nil, nil)
	cfg := &config.Server{DataDir: dir, Team: "T", Apps: map[string]config.App{
		"driver":     {BundleID: "ai.selfdeprecated.driver"},
		"screengate": {BundleID: "ai.selfdeprecated.screengate", AllowExec: true},
	}, Notify: config.Notify{AllowHosts: []string{"*.ts.net"}}}
	srcs := &memSources{m: map[string][]byte{}}
	sha := strings.Repeat("a", 64)
	srcs.m[sha] = []byte("x")
	s := &Server{
		Config: cfg, Store: st, Queue: q, Sources: srcs, Version: "test",
		AllowURL: func(raw string, hosts []string) error {
			if strings.Contains(raw, ".ts.net/") {
				return nil
			}
			return errors.New("host not allowed")
		},
	}
	srv := httptest.NewServer(s.Handler())
	t.Cleanup(srv.Close)
	tok, _ := st.CreateToken(context.Background(), "lattice", false)
	owner, _ := st.CreateToken(context.Background(), "owner", true)
	return &fixture{srv: srv, s: s, st: st, q: q, tok: tok, owner: owner, sha: sha, dir: dir}
}

func (f *fixture) do(t *testing.T, method, path, tok string, body any) (*http.Response, []byte) {
	t.Helper()
	var r io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		r = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, f.srv.URL+path, r)
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp, b
}

func TestAuthRequired(t *testing.T) {
	f := newFixture(t, nil)
	if resp, _ := f.do(t, "GET", "/v1/version", "", nil); resp.StatusCode != 401 {
		t.Fatal(resp.StatusCode)
	}
	if resp, _ := f.do(t, "GET", "/v1/version", "eve_wrong", nil); resp.StatusCode != 401 {
		t.Fatal(resp.StatusCode)
	}
	if resp, _ := f.do(t, "GET", "/v1/version", f.tok, nil); resp.StatusCode != 200 {
		t.Fatal(resp.StatusCode)
	}
}

func TestCreateJobValidation(t *testing.T) {
	f := newFixture(t, nil)
	cases := []struct {
		name string
		tok  string
		req  api.JobRequest
		code string
	}{
		{"unknown app", f.tok, api.JobRequest{App: "nope", Verb: "testflight", Source: api.JobSource{SHA256: f.sha}}, "unknown_app"},
		{"bad verb", f.tok, api.JobRequest{App: "driver", Verb: "ship", Source: api.JobSource{SHA256: f.sha}}, "bad_verb"},
		{"exec not allowed", f.tok, api.JobRequest{App: "driver", Verb: "exec", Source: api.JobSource{SHA256: f.sha}}, "exec_not_allowed"},
		{"verb not implemented", f.tok, api.JobRequest{App: "driver", Verb: "device", Source: api.JobSource{SHA256: f.sha}}, "unsupported_verb"},
		{"exec allowed, not implemented", f.tok, api.JobRequest{App: "screengate", Verb: "exec", Source: api.JobSource{SHA256: f.sha}}, "unsupported_verb"},
		{"no source", f.tok, api.JobRequest{App: "driver", Verb: "testflight"}, "no_source"},
		{"unknown source", f.tok, api.JobRequest{App: "driver", Verb: "testflight", Source: api.JobSource{SHA256: strings.Repeat("b", 64)}}, "unknown_source"},
		{"path needs owner", f.tok, api.JobRequest{App: "driver", Verb: "testflight", Source: api.JobSource{Path: "/Users/jmo/Developer/driver"}}, "path_needs_owner"},
		{"url not allowed", f.tok, api.JobRequest{App: "driver", Verb: "testflight", Source: api.JobSource{SHA256: f.sha}, NotifyURLs: []string{"https://evil.example/x"}}, "notify_url_not_allowed"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			resp, body := f.do(t, "POST", "/v1/jobs", c.tok, c.req)
			var e api.ErrorBody
			_ = json.Unmarshal(body, &e)
			if resp.StatusCode < 400 || e.Code != c.code {
				t.Fatalf("status %d body %s, want code %s", resp.StatusCode, body, c.code)
			}
		})
	}
}

func TestAppsListVerbs(t *testing.T) {
	f := newFixture(t, nil)
	_, body := f.do(t, "GET", "/v1/apps", f.tok, nil)
	var apps []api.App
	if err := json.Unmarshal(body, &apps); err != nil || len(apps) != 2 {
		t.Fatalf("%v %s", err, body)
	}
	// Only testflight has a pipeline here; exec needs one as well as allowExec.
	for _, a := range apps {
		if len(a.Verbs) != 1 || a.Verbs[0] != api.VerbTestflight {
			t.Fatalf("%s verbs %v", a.Name, a.Verbs)
		}
	}
}

func TestCreateJobIdempotentAndRecordsToken(t *testing.T) {
	f := newFixture(t, nil)
	req := api.JobRequest{
		App: "driver", Verb: "testflight", Source: api.JobSource{SHA256: f.sha}, IdempotencyKey: "k1",
		NotifyURLs: []string{"https://quartz.example.ts.net/hook"},
	}
	resp, body := f.do(t, "POST", "/v1/jobs", f.tok, req)
	if resp.StatusCode != 201 {
		t.Fatal(resp.StatusCode, string(body))
	}
	var a api.JobCreated
	_ = json.Unmarshal(body, &a)
	resp, body = f.do(t, "POST", "/v1/jobs", f.tok, req)
	var b api.JobCreated
	_ = json.Unmarshal(body, &b)
	if resp.StatusCode != 200 || !b.Existing || b.ID != a.ID {
		t.Fatalf("retry with the same key must return the job: %d %s", resp.StatusCode, body)
	}
	j, _ := f.st.Get(context.Background(), a.ID)
	if j.TokenName != "lattice" || len(j.Request.NotifyURLs) != 1 {
		t.Fatalf("%+v", j)
	}
	// Owner may build a path in place.
	resp, _ = f.do(t, "POST", "/v1/jobs", f.owner, api.JobRequest{App: "driver", Verb: "testflight", Source: api.JobSource{Path: "/Users/jmo/Developer/driver"}})
	if resp.StatusCode != 201 {
		t.Fatal(resp.StatusCode)
	}
}

func TestSourceUpload(t *testing.T) {
	f := newFixture(t, nil)
	sha := strings.Repeat("c", 64)
	if resp, _ := f.do(t, "HEAD", "/v1/sources/"+sha, f.tok, nil); resp.StatusCode != 404 {
		t.Fatal(resp.StatusCode)
	}
	req, _ := http.NewRequest("PUT", f.srv.URL+"/v1/sources/"+sha, strings.NewReader("tarball"))
	req.Header.Set("Authorization", "Bearer "+f.tok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != 201 {
		t.Fatal(err, resp.StatusCode)
	}
	if resp, _ := f.do(t, "HEAD", "/v1/sources/"+sha, f.tok, nil); resp.StatusCode != 200 {
		t.Fatal(resp.StatusCode)
	}
	if resp, _ := f.do(t, "PUT", "/v1/sources/NOTHEX", f.tok, nil); resp.StatusCode != 400 {
		t.Fatal(resp.StatusCode)
	}
}

func TestEventsStreamEndsOnTerminal(t *testing.T) {
	release := make(chan struct{})
	f := newFixture(t, func(jc *queue.JobCtx) error {
		_ = jc.Enter(api.StateArchiving, "archiving")
		<-release
		return jc.Succeed("done", nil)
	})
	_, body := f.do(t, "POST", "/v1/jobs", f.tok, api.JobRequest{App: "driver", Verb: "testflight", Source: api.JobSource{SHA256: f.sha}})
	var c api.JobCreated
	_ = json.Unmarshal(body, &c)
	j, _ := f.st.Get(context.Background(), c.ID)
	go f.q.Exec(context.Background(), j)

	req, _ := http.NewRequest("GET", f.srv.URL+"/v1/jobs/"+c.ID+"/events", nil)
	req.Header.Set("Authorization", "Bearer "+f.tok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	time.AfterFunc(200*time.Millisecond, func() { close(release) })
	var states []string
	sc := bufio.NewScanner(resp.Body)
	deadline := time.After(5 * time.Second)
	lines := make(chan string)
	go func() {
		for sc.Scan() {
			lines <- sc.Text()
		}
		close(lines)
	}()
loop:
	for {
		select {
		case l, ok := <-lines:
			if !ok {
				break loop
			}
			if d, ok := strings.CutPrefix(l, "data: "); ok {
				var ev api.Event
				_ = json.Unmarshal([]byte(d), &ev)
				states = append(states, string(ev.State))
			}
		case <-deadline:
			t.Fatal("stream did not end")
		}
	}
	got := strings.Join(states, ",")
	if !strings.HasPrefix(got, "queued") || !strings.HasSuffix(got, "succeeded") {
		t.Fatalf("events %s", got)
	}
}

func TestConfirmEndpoint(t *testing.T) {
	f := newFixture(t, nil)
	_, body := f.do(t, "POST", "/v1/jobs", f.tok, api.JobRequest{App: "driver", Verb: "testflight", Source: api.JobSource{SHA256: f.sha}})
	var c api.JobCreated
	_ = json.Unmarshal(body, &c)
	if resp, _ := f.do(t, "POST", "/v1/jobs/"+c.ID+"/confirm", f.tok, map[string]string{"reason": "x"}); resp.StatusCode != 409 {
		t.Fatal("confirm of a queued job must conflict", resp.StatusCode)
	}
	_, _, _ = f.st.Transition(context.Background(), c.ID, store.Transition{To: api.StateAwaitingConfirmation})
	if resp, _ := f.do(t, "POST", "/v1/jobs/"+c.ID+"/confirm", f.tok, map[string]string{}); resp.StatusCode != 409 {
		t.Fatal("confirm without reason must be refused", resp.StatusCode)
	}
	resp, body := f.do(t, "POST", "/v1/jobs/"+c.ID+"/confirm", f.tok, map[string]string{"reason": "added videos"})
	var r api.Result
	_ = json.Unmarshal(body, &r)
	if resp.StatusCode != 200 || r.Outcome != api.StateQueued {
		t.Fatal(resp.StatusCode, string(body))
	}
}

func TestLogTailAndTraversal(t *testing.T) {
	f := newFixture(t, nil)
	if resp, _ := f.do(t, "GET", "/v1/jobs/nope/logs/archiving", f.tok, nil); resp.StatusCode != 404 {
		t.Fatal(resp.StatusCode)
	}
	_, body := f.do(t, "POST", "/v1/jobs", f.tok, api.JobRequest{App: "driver", Verb: "testflight", Source: api.JobSource{SHA256: f.sha}})
	var c api.JobCreated
	_ = json.Unmarshal(body, &c)
	if resp, _ := f.do(t, "GET", "/v1/jobs/"+c.ID+"/logs/..%2F..%2Feve.db", f.tok, nil); resp.StatusCode == 200 {
		t.Fatal("traversal served a file")
	}
}

func TestDirectoryArtifactIsATarOfItsFiles(t *testing.T) {
	f := newFixture(t, nil)
	_, body := f.do(t, "POST", "/v1/jobs", f.tok, api.JobRequest{App: "driver", Verb: "testflight", Source: api.JobSource{SHA256: f.sha}})
	var c api.JobCreated
	_ = json.Unmarshal(body, &c)
	dir := filepath.Join(f.dir, "jobs", c.ID, "artifacts")
	_ = os.MkdirAll(filepath.Join(dir, "current", "dark"), 0o755)
	_ = os.WriteFile(filepath.Join(dir, "current", "01-home.png"), []byte("png"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "current", "dark", "01-home.png"), []byte("dark"), 0o644)
	_ = os.Symlink("/etc/passwd", filepath.Join(dir, "current", "passwd"))
	_ = os.Symlink("/etc", filepath.Join(dir, "etc"))

	resp, b := f.do(t, "GET", "/v1/jobs/"+c.ID+"/artifacts/current", f.tok, nil)
	if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "application/x-tar" {
		t.Fatalf("%d %s", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	var names []string
	tr := tar.NewReader(bytes.NewReader(b))
	for {
		h, err := tr.Next()
		if err != nil {
			break
		}
		names = append(names, h.Name)
	}
	if strings.Join(names, " ") != "01-home.png dark/ dark/01-home.png" {
		t.Fatalf("tar entries %v: regular files and directories only", names)
	}
	if resp, _ := f.do(t, "GET", "/v1/jobs/"+c.ID+"/artifacts/etc", f.tok, nil); resp.StatusCode != 404 {
		t.Fatalf("a symlinked artifact was served: %d", resp.StatusCode)
	}
}

type fakeBridge struct {
	on    bool
	d     time.Duration
	phone string
}

func (b *fakeBridge) On(_ context.Context, d time.Duration, phone string) (api.Bridge, error) {
	if phone == "nowhere" {
		return api.Bridge{}, errors.New("can't find the phone")
	}
	b.on, b.d, b.phone = true, d, phone
	return b.Status(), nil
}

func (b *fakeBridge) Off() api.Bridge { b.on = false; return b.Status() }

func (b *fakeBridge) Status() api.Bridge {
	return api.Bridge{On: b.on, Phone: b.phone, Reachable: b.on}
}

func TestBridgeEndpoints(t *testing.T) {
	f := newFixture(t, nil)
	if resp, _ := f.do(t, "GET", "/v1/bridge", f.tok, nil); resp.StatusCode != http.StatusNotImplemented {
		t.Fatalf("without a bridge: %d, want 501", resp.StatusCode)
	}
	b := &fakeBridge{}
	f.s.Bridge = b
	for _, body := range []any{map[string]string{"for": "soon"}, map[string]string{"for": "-1h"}, map[string]string{}} {
		if resp, _ := f.do(t, "POST", "/v1/bridge", f.tok, body); resp.StatusCode != http.StatusBadRequest {
			t.Errorf("POST %v: %d, want 400", body, resp.StatusCode)
		}
	}
	if resp, body := f.do(t, "POST", "/v1/bridge", f.tok, api.BridgeRequest{For: "2h", Phone: " nowhere "}); resp.StatusCode != http.StatusConflict || !strings.Contains(string(body), "can't find the phone") {
		t.Errorf("failing on: %d %s", resp.StatusCode, body)
	}
	resp, body := f.do(t, "POST", "/v1/bridge", f.tok, api.BridgeRequest{For: "2h", Phone: "iphone183"})
	var got api.Bridge
	if resp.StatusCode != http.StatusOK || json.Unmarshal(body, &got) != nil || !got.On || b.d != 2*time.Hour || b.phone != "iphone183" {
		t.Fatalf("on: %d %s (bridge %+v)", resp.StatusCode, body, b)
	}
	if resp, body := f.do(t, "DELETE", "/v1/bridge", f.tok, nil); resp.StatusCode != http.StatusOK || b.on || strings.Contains(string(body), `"on": true`) {
		t.Errorf("off: %d %s", resp.StatusCode, body)
	}
}

func TestChecksSupersedeAndJoinByWorkspace(t *testing.T) {
	f := newFixture(t, nil)
	f.q.Pipelines[api.VerbCheck] = pipe{func(jc *queue.JobCtx) error { return nil }}
	submit := func(tok, workspace string, opts api.JobOptions) api.JobCreated {
		t.Helper()
		resp, body := f.do(t, "POST", "/v1/jobs", tok, api.JobRequest{
			App: "driver", Verb: api.VerbCheck, IdempotencyKey: store.NewKey(), Options: opts,
			Source: api.JobSource{SHA256: f.sha, Workspace: workspace, WorkspaceLabel: workspace},
		})
		if resp.StatusCode/100 != 2 {
			t.Fatalf("%d %s", resp.StatusCode, body)
		}
		var c api.JobCreated
		_ = json.Unmarshal(body, &c)
		return c
	}
	ctx := context.Background()

	a := submit(f.tok, "one", api.JobOptions{})
	b := submit(f.tok, "one", api.JobOptions{})
	if b.Existing || len(b.Superseded) != 1 || b.Superseded[0] != a.ID {
		t.Fatalf("a newer check from the same workspace replaces its queued one: %+v", b)
	}
	old, _ := f.st.Get(ctx, a.ID)
	if old.State != api.StateCancelled || old.Result.SupersededBy != b.ID {
		t.Fatalf("superseded job: %s %+v", old.State, old.Result)
	}

	joined := submit(f.tok, "two", api.JobOptions{})
	if !joined.Existing || !joined.Joined || joined.ID != b.ID || len(joined.Superseded) != 0 {
		t.Fatalf("another workspace's identical check joins: %+v", joined)
	}
	if c := submit(f.owner, "one", api.JobOptions{}); !c.Joined || c.ID != b.ID {
		t.Fatalf("workspaces are per token: the owner's \"one\" is another checkout, so it joins: %+v", c)
	}
	c := submit(f.tok, "one", api.JobOptions{})
	if len(c.Superseded) != 0 {
		t.Fatalf("a job another workspace joined is never superseded: %+v", c)
	}
	if d := submit(f.tok, "three", api.JobOptions{Tests: []string{"ui"}}); d.Joined {
		t.Fatalf("other test groups are another check: %+v", d)
	}
	if e := submit(f.tok, "four", api.JobOptions{NoReuse: true}); e.Joined {
		t.Fatalf("--no-reuse never joins: %+v", e)
	}
	g := submit(f.tok, "one", api.JobOptions{NoSupersede: true})
	if len(g.Superseded) != 0 {
		t.Fatalf("--no-supersede keeps the older ones: %+v", g)
	}
	if kept, _ := f.st.Get(ctx, c.ID); kept.State != api.StateQueued {
		t.Fatalf("--no-supersede cancelled %s", c.ID)
	}

	// Checkout "five" has a queued check, then moves to the tree "two" is already checking.
	five := submit(f.tok, "five", api.JobOptions{Tests: []string{"perf"}})
	moved := submit(f.tok, "five", api.JobOptions{})
	if !moved.Joined || len(moved.Superseded) != 1 || moved.Superseded[0] != five.ID {
		t.Fatalf("joining still replaces this checkout's older queued check: %+v", moved)
	}
	// A retry with the same idempotency key changes nothing.
	resp, body := f.do(t, "POST", "/v1/jobs", f.tok, api.JobRequest{
		App: "driver", Verb: api.VerbCheck, IdempotencyKey: c.IdempotencyKey,
		Source: api.JobSource{SHA256: f.sha, Workspace: "one"},
	})
	var retry api.JobCreated
	_ = json.Unmarshal(body, &retry)
	if resp.StatusCode != http.StatusOK || retry.ID != c.ID || len(retry.Superseded) != 0 {
		t.Fatalf("retry: %d %+v", resp.StatusCode, retry)
	}
}

func TestOtherAppsBuildWithoutAServerYMLEntry(t *testing.T) {
	f := newFixture(t, nil)
	submit := func(app string) (int, []byte) {
		resp, body := f.do(t, "POST", "/v1/jobs", f.tok, api.JobRequest{App: app, Verb: api.VerbTestflight, Source: api.JobSource{SHA256: f.sha}})
		return resp.StatusCode, body
	}
	if code, body := submit("newapp"); code != http.StatusBadRequest || !strings.Contains(string(body), "unknown_app") {
		t.Fatalf("unlisted apps are refused by default: %d %s", code, body)
	}

	f.s.Config.OtherApps = config.OtherApps{Allow: true, App: config.App{BundleID: "ai.example.{app}"}}
	if code, body := submit("newapp"); code != http.StatusCreated {
		t.Fatalf("otherApps.allow builds any app: %d %s", code, body)
	}
	if code, _ := submit("Not_An_App"); code != http.StatusBadRequest {
		t.Fatal("an unlisted name must still be a valid app name")
	}
	if resp, body := f.do(t, "POST", "/v1/jobs", f.tok, api.JobRequest{
		App: "newapp", Verb: api.VerbExec, Source: api.JobSource{SHA256: f.sha},
		Options: api.JobOptions{Command: []string{"true"}},
	}); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("exec still needs allowExec: %d %s", resp.StatusCode, body)
	}

	_, body := f.do(t, "GET", "/v1/apps", f.tok, nil)
	var apps []api.App
	_ = json.Unmarshal(body, &apps)
	last := apps[len(apps)-1]
	if last.Name != api.OtherApps || last.BundleID != "ai.example.{app}" || len(last.Verbs) == 0 || apps[0].Name == api.OtherApps {
		t.Fatalf("GET /v1/apps lists other apps last: %+v", apps)
	}
}

// A stream on a quiet job answers at once, and ends without a terminal event when the server
// stops.
func TestEventsStreamOpensAtOnceAndEndsOnStop(t *testing.T) {
	f := newFixture(t, nil)
	stopping := make(chan struct{})
	f.s.Stopping = stopping
	_, body := f.do(t, "POST", "/v1/jobs", f.tok, api.JobRequest{App: "driver", Verb: "testflight", Source: api.JobSource{SHA256: f.sha}})
	var c api.JobCreated
	_ = json.Unmarshal(body, &c)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second) // before the first heartbeat
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", f.srv.URL+"/v1/jobs/"+c.ID+"/events", nil)
	req.Header.Set("Authorization", "Bearer "+f.tok)
	req.Header.Set("Last-Event-ID", "999") // nothing to replay
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal("no headers on a quiet job:", err)
	}
	defer func() { _ = resp.Body.Close() }()
	close(stopping)
	if b, err := io.ReadAll(resp.Body); err != nil || len(b) != 0 {
		t.Fatalf("stream after stop: %q %v", b, err)
	}
}

func TestSourceDelta(t *testing.T) {
	f := newFixture(t, nil)
	sources := source.Store{Dir: filepath.Join(f.dir, "sources")}
	f.s.Sources = sources
	post := func(sha, base, tok string, delta []byte) (int, string) {
		t.Helper()
		req, _ := http.NewRequest("POST", f.srv.URL+"/v1/sources/"+sha+"/delta?base="+base, bytes.NewReader(delta))
		req.Header.Set("Authorization", "Bearer "+tok)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}

	if _, b := f.do(t, "GET", "/v1/version", f.tok, nil); !strings.Contains(string(b), `"deltaFormat": "`+source.DeltaFormat()+`"`) {
		t.Errorf("the server doesn't say it takes deltas: %s", b)
	}
	root := t.TempDir()
	pack := func(content string) (source.PackInfo, []byte) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(root, "a"), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		var buf bytes.Buffer
		info, err := source.Pack(root, []source.File{{Rel: "a"}}, &buf)
		if err != nil {
			t.Fatal(err)
		}
		return info, buf.Bytes()
	}
	base, archive := pack("one")
	if err := sources.Put(base.SHA256, bytes.NewReader(archive)); err != nil {
		t.Fatal(err)
	}
	next, _ := pack("two")
	var delta bytes.Buffer
	if err := source.PackDelta(root, base.Entries, next.Entries, &delta, 1<<20); err != nil {
		t.Fatal(err)
	}
	other := strings.Repeat("b", 64)

	if code, _ := post(next.SHA256, base.SHA256, "eve_wrong", delta.Bytes()); code != 401 {
		t.Errorf("bad token: %d", code)
	}
	if code, _ := post("../x", base.SHA256, f.tok, delta.Bytes()); code == 200 || code == 201 {
		t.Errorf("bad digest: %d", code)
	}
	if code, _ := post(next.SHA256, "..%2Fx", f.tok, delta.Bytes()); code != 400 {
		t.Errorf("bad base: %d", code)
	}
	if code, b := post(next.SHA256, other, f.tok, delta.Bytes()); code != 404 || !strings.Contains(b, "unknown_base") {
		t.Errorf("unknown base: %d %s", code, b)
	}
	// A refusal gives nothing away about the base: not the digest that came out, nor the reason.
	code, refusal := post(other, base.SHA256, f.tok, delta.Bytes())
	if code != 422 || strings.Contains(refusal, next.SHA256) {
		t.Errorf("wrong digest: %d %s", code, refusal)
	}
	if code, b := post(other, base.SHA256, f.tok, []byte("garbage")); code != 422 || b != refusal {
		t.Errorf("garbage: %d %s", code, b)
	}
	sources.Free = func(string) (uint64, bool) { return 0, true }
	f.s.Sources = sources
	if code, b := post(next.SHA256, base.SHA256, f.tok, delta.Bytes()); code != 503 || !strings.Contains(b, "busy") {
		t.Errorf("no disk left: %d %s", code, b)
	}
	sources.Free = nil
	f.s.Sources = sources
	f.s.MaxUpload = 10
	if code, _ := post(next.SHA256, base.SHA256, f.tok, delta.Bytes()); code != 422 {
		t.Errorf("over the upload cap: %d", code)
	}
	f.s.MaxUpload = 1 << 20
	if sources.Has(next.SHA256) || sources.Has(other) {
		t.Fatal("a refused delta was stored")
	}
	if code, b := post(next.SHA256, base.SHA256, f.tok, delta.Bytes()); code != 201 || !sources.Has(next.SHA256) {
		t.Errorf("delta: %d %s", code, b)
	}
	if code, _ := post(next.SHA256, base.SHA256, f.tok, delta.Bytes()); code != 200 {
		t.Errorf("already stored: %d", code)
	}
}
