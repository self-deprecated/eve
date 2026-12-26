package server

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"flag"
	"io"
	"log"
	"math/rand"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/self-deprecated/eve/internal/client"
)

// remoteHost is what a client on another machine asks for; responses to loopback are not compressed.
const remoteHost = "eve.example.ts.net"

// remote is a client that reaches the test server at base by that name.
func remote(base string) *client.Client {
	c := client.New("http://"+remoteHost, "tok")
	c.HTTP.Transport = &http.Transport{DisableKeepAlives: true, DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, strings.TrimPrefix(base, "http://"))
	}}
	return c
}

// raw makes a request whose response is not decompressed.
func (f *fixture) raw(t *testing.T, method, path string, h http.Header) (*http.Response, []byte) {
	t.Helper()
	req, _ := http.NewRequest(method, f.srv.URL+path, nil)
	req.Host = remoteHost
	for k, v := range h {
		req.Header[k] = v
	}
	req.Header.Set("Authorization", "Bearer "+f.tok)
	resp, err := (&http.Client{Transport: &http.Transport{DisableCompression: true, DisableKeepAlives: true}}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp, b
}

func gunzip(t *testing.T, b []byte) string {
	t.Helper()
	z, err := gzip.NewReader(bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	out, err := io.ReadAll(z)
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

func accept(v ...string) http.Header { return http.Header{"Accept-Encoding": v} }

func TestLargeResponsesAreCompressed(t *testing.T) {
	log := strings.Repeat("CompileSwift normal arm64 Sources/App.swift\n", 2000)
	f, _, path := logFixture(t, []byte(log))
	for range 20 {
		f.createJob(t)
	}
	for _, p := range []string{path, path + "?tail=1000", "/v1/jobs?limit=20"} {
		_, plain := f.raw(t, "GET", p, nil)
		resp, b := f.raw(t, "GET", p, accept("br", "deflate, GZIP;q=0.5"))
		if h := resp.Header; h.Get("Content-Encoding") != "gzip" || h.Get("Vary") != "Accept-Encoding" || h.Get("Content-Length") == strconv.Itoa(len(plain)) {
			t.Fatalf("%s: %v", p, h)
		}
		if got := gunzip(t, b); got != string(plain) || len(b)*4 > len(plain) {
			t.Errorf("%s: %d bytes on the wire for %d, %d decoded", p, len(b), len(plain), len(got))
		}
	}
}

func (f *fixture) createJob(t *testing.T) {
	t.Helper()
	if resp, b := f.do(t, "POST", "/v1/jobs", f.tok, map[string]any{"app": "driver", "verb": "testflight", "source": map[string]string{"sha256": f.sha}}); resp.StatusCode != 201 {
		t.Fatal(resp.StatusCode, string(b))
	}
}

func TestResponsesLeftAsTheyAre(t *testing.T) {
	log := bytes.Repeat([]byte("line\n"), 1000)
	f, file, path := logFixture(t, log)
	arts := filepath.Join(filepath.Dir(filepath.Dir(file)), "artifacts")
	if err := os.MkdirAll(filepath.Join(arts, "shots"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"notes.txt", "shots/a.txt"} {
		if err := os.WriteFile(filepath.Join(arts, p), log, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	art := strings.Replace(path, "logs/archiving", "artifacts/", 1)
	gz := accept("gzip")
	for name, tc := range map[string]struct {
		method, path string
		h            http.Header
		status, size int // size -1: any
	}{
		"not asked":     {"GET", path, nil, 200, len(log)},
		"q=0":           {"GET", path, accept("gzip;q=0, identity"), 200, len(log)},
		"q=0.0":         {"GET", path, accept("gzip; Q=0.000"), 200, len(log)},
		"other coding":  {"GET", path, accept("br, xgzip"), 200, len(log)},
		"small body":    {"GET", path + "?tail=100", gz, 200, 500},
		"small error":   {"GET", path + "x", gz, 404, -1},
		"HEAD":          {"HEAD", path, gz, 200, 0},
		"file artifact": {"GET", art + "notes.txt", gz, 200, len(log)},
		"range":         {"GET", art + "notes.txt", http.Header{"Accept-Encoding": {"gzip"}, "Range": {"bytes=5-1504"}}, 206, 1500},
		"directory":     {"GET", art + "shots", gz, 200, -1},
	} {
		resp, b := f.raw(t, tc.method, tc.path, tc.h)
		if resp.StatusCode != tc.status || resp.Header.Get("Content-Encoding") != "" || tc.size >= 0 && len(b) != tc.size {
			t.Errorf("%s: status %d, %d bytes, %v", name, resp.StatusCode, len(b), resp.Header)
		}
		if tc.method == "HEAD" && resp.ContentLength != int64(len(log)) {
			t.Errorf("HEAD: Content-Length %d", resp.ContentLength)
		}
	}
}

func TestGzippedKeepsBodilessAndEncodedResponses(t *testing.T) {
	big := strings.Repeat("x", 4<<10)
	for name, tc := range map[string]struct {
		h      http.HandlerFunc
		status int
		body   string
	}{
		"nothing": {func(http.ResponseWriter, *http.Request) {}, 200, ""},
		"204":     {func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) }, 204, ""},
		"304":     {func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(304) }, 304, ""},
		"encoded": {func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/plain")
			w.Header().Set("Content-Encoding", "zstd")
			_, _ = io.WriteString(w, big)
		}, 200, big},
		"binary": {func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "image/png")
			_, _ = io.WriteString(w, big)
		}, 200, big},
	} {
		w := httptest.NewRecorder()
		r := httptest.NewRequest("GET", "/", nil)
		r.Header.Set("Accept-Encoding", "gzip")
		gzipped(tc.h)(w, r)
		if w.Code != tc.status || w.Body.String() != tc.body || w.Header().Get("Content-Encoding") == "gzip" {
			t.Errorf("%s: status %d, %d bytes, %v", name, w.Code, w.Body.Len(), w.Header())
		}
	}
}

// The events route sends each event at once, compressed or not asked for.
func TestEventsAreNotCompressedOrHeld(t *testing.T) {
	f, _, path := logFixture(t, nil)
	req, _ := http.NewRequest("GET", f.srv.URL+strings.Replace(path, "logs/archiving", "events", 1), nil)
	req.Host = remoteHost
	req.Header.Set("Authorization", "Bearer "+f.tok)
	req.Header.Set("Accept-Encoding", "gzip")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	resp, err := http.DefaultClient.Do(req.WithContext(ctx))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b := make([]byte, 6)
	if _, err := io.ReadFull(resp.Body, b); err != nil || string(b) != "id: 1\n" || resp.Header.Get("Content-Encoding") != "" {
		t.Fatalf("%q, %v, %v", b, err, resp.Header)
	}
}

// failingLog answers like getLog does when its file fails partway.
func failingLog(declare bool) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		if declare {
			w.Header().Set("Content-Length", "10000000")
		}
		_, _ = io.WriteString(w, strings.Repeat("a line of a log\n", 100<<10))
		if !declare {
			panic(http.ErrAbortHandler)
		}
	}
}

// A log cut short must be an error to eve logs, directly and through a reverse proxy such as
// Tailscale Serve.
func TestCompressedLogCutShortIsAnError(t *testing.T) {
	for name, declare := range map[string]bool{"short of its Content-Length": true, "aborted": false} {
		t.Run(name, func(t *testing.T) {
			var encoded atomic.Value
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer func() { encoded.Store(w.Header().Get("Content-Encoding")) }()
				gzipped(failingLog(declare))(w, r)
			}))
			defer srv.Close()
			u, _ := url.Parse(srv.URL)
			proxy := httptest.NewServer(httputil.NewSingleHostReverseProxy(u))
			defer proxy.Close()
			for _, base := range []string{srv.URL, proxy.URL} {
				var out bytes.Buffer
				err := remote(base).Log(context.Background(), &out, "j", "p", false, 0)
				var un *client.ErrUnreachable
				if !errors.As(err, &un) || !strings.Contains(err.Error(), "cut short") || out.Len() == 0 {
					t.Errorf("wrote %d bytes, err %v", out.Len(), err)
				}
				if encoded.Load() != "gzip" {
					t.Errorf("Content-Encoding %v", encoded.Load())
				}
			}
		})
	}
}

// A body that trickles in still reaches the client now and then, or its idle timeout would fire.
func TestGzipDoesNotHoldASlowBody(t *testing.T) {
	w := httptest.NewRecorder()
	w.Header().Set("Content-Type", "text/plain")
	g := &gzipWriter{ResponseWriter: w}
	defer g.cut()
	line := []byte(strings.Repeat("x", 2<<10) + "\n")
	_, _ = g.Write(line)
	sent := w.Body.Len()
	_, _ = g.Write(line)
	if w.Body.Len() != sent {
		t.Fatal("flushed at once")
	}
	g.flushed = g.flushed.Add(-2 * gzipHold)
	_, _ = g.Write(line)
	z, err := gzip.NewReader(bytes.NewReader(w.Body.Bytes()))
	if err != nil || !w.Flushed {
		t.Fatal(err, w.Flushed)
	}
	if got, _ := io.ReadAll(z); len(got) != 3*len(line) {
		t.Fatalf("%d bytes readable, want %d", len(got), 3*len(line))
	}
	g.finish()
}

// Whatever the connection does, the bytes of a cut body must not decode as a whole one.
func TestCutBodyHasNoGzipTrailer(t *testing.T) {
	for name, declare := range map[string]bool{"short of its Content-Length": true, "aborted": false} {
		w := httptest.NewRecorder()
		r := httptest.NewRequest("GET", "/", nil)
		r.Header.Set("Accept-Encoding", "gzip")
		func() {
			defer func() {
				if p := recover(); p != http.ErrAbortHandler {
					t.Errorf("%s: recovered %v, want http.ErrAbortHandler", name, p)
				}
			}()
			gzipped(failingLog(declare))(w, r)
		}()
		z, err := gzip.NewReader(w.Body)
		if err != nil {
			t.Fatal(name, err)
		}
		if n, err := io.Copy(io.Discard, z); !errors.Is(err, io.ErrUnexpectedEOF) || n != 1600<<10 {
			t.Errorf("%s: %d bytes decoded, err %v", name, n, err)
		}
	}
}

// dropConn closes itself after left more bytes were written.
type dropConn struct {
	net.Conn
	left int
}

func (c *dropConn) Write(p []byte) (int, error) {
	if len(p) <= c.left {
		c.left -= len(p)
		return c.Conn.Write(p)
	}
	n, _ := c.Conn.Write(p[:c.left])
	c.left = 0
	_ = c.Close()
	return n, net.ErrClosed
}

type dropListener struct {
	net.Listener
	after atomic.Int64
}

func (l *dropListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return &dropConn{Conn: c, left: int(l.after.Load())}, nil
}

var cuts = flag.Int("cuts", 500, "random cuts to test")

// Whatever cuts a log, wherever: eve logs gets every byte, or an error after a true beginning.
func TestAnyCutOfACompressedLogIsAnError(t *testing.T) {
	const never = 1 << 40
	seed := time.Now().UnixNano()
	rng := rand.New(rand.NewSource(seed))
	var h atomic.Pointer[http.HandlerFunc] // one request at a time
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	drop := &dropListener{Listener: ln}
	var zipped atomic.Int64
	srv := &httptest.Server{Listener: drop, Config: &http.Server{ErrorLog: log.New(io.Discard, "", 0), Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if w.Header().Get("Content-Encoding") == "gzip" {
				zipped.Add(1)
			}
		}()
		gzipped(*h.Load())(w, r)
	})}}
	srv.Start()
	defer srv.Close()
	c := remote(srv.URL)

	outcomes := map[string]int{}
	for i := range *cuts {
		body := make([]byte, rng.Intn(200<<rng.Intn(11)))
		_, _ = rng.Read(body)
		for at := 0; at < len(body); at += 1 + rng.Intn(4<<10) { // stretches of text between the noise
			copy(body[at:], strings.Repeat("a line of a log\n", rng.Intn(300)))
		}
		how := []string{"whole", "short copy", "abort", "panic", "connection drop"}[rng.Intn(5)]
		declare := how == "short copy" || how != "abort" && rng.Intn(2) == 0
		end, most := len(body), 1+rng.Intn(100<<10)
		sizes := rand.New(rand.NewSource(rng.Int63()))
		drop.after.Store(never)
		switch how {
		case "whole":
		case "connection drop":
			drop.after.Store(rng.Int63n(int64(len(body)/(1+rng.Intn(12)) + 400)))
		case "short copy":
			if end == 0 {
				continue
			}
			end = rng.Intn(end)
		default:
			end = rng.Intn(end + 1) // also after the last byte
		}
		handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			if declare {
				w.Header().Set("Content-Length", strconv.Itoa(len(body)))
			}
			for b := body[:end]; len(b) > 0; {
				n := min(len(b), 1+sizes.Intn(most))
				if _, err := w.Write(b[:n]); err != nil {
					return // a handler that ignores what went wrong
				}
				b = b[n:]
			}
			switch how {
			case "abort":
				panic(http.ErrAbortHandler)
			case "panic":
				panic("handler failed")
			}
		})
		h.Store(&handler)
		var out bytes.Buffer
		err := c.Log(context.Background(), &out, "j", "p", false, 0)
		switch whole := bytes.Equal(out.Bytes(), body); {
		case err == nil && !whole:
			t.Fatalf("seed %d, %d, %s: %d bytes of %d and no error", seed, i, how, out.Len(), len(body))
		case err != nil && !bytes.HasPrefix(body, out.Bytes()):
			t.Fatalf("seed %d, %d, %s: wrong bytes before %v", seed, i, how, err)
		case how == "whole" && err != nil:
			t.Fatalf("seed %d, %d: %v", seed, i, err)
		case how != "whole" && how != "connection drop" && err == nil:
			t.Fatalf("seed %d, %d, %s: no error", seed, i, how)
		}
		outcomes[how+map[bool]string{true: ": error", false: ": whole"}[err != nil]]++
	}
	srv.Close() // waits for the handlers
	t.Logf("%d compressed; %v", zipped.Load(), outcomes)
	if zipped.Load() < int64(*cuts/3) || len(gzipWriters) != gzipMax {
		t.Errorf("%d compressed, %d of %d encoders left", zipped.Load(), len(gzipWriters), gzipMax)
	}
}

func TestResponsesToLoopbackAreNotCompressed(t *testing.T) {
	for host, want := range map[string]bool{
		"127.0.0.1:4790": true, "localhost:4790": true, "LOCALHOST": true, "[::1]:4790": true, "[::1]": true, "127.0.0.1": true,
		"eve.example.ts.net": false, "eve.example.ts.net:443": false, "100.64.0.1:4790": false, "localhost.example.com": false, "": false,
	} {
		if got := toLoopback(&http.Request{Host: host}); got != want {
			t.Errorf("%q: %v", host, got)
		}
	}
	f, _, path := logFixture(t, bytes.Repeat([]byte("line\n"), 1000))
	if resp, b := f.do(t, "GET", path, f.tok, nil); resp.Uncompressed || resp.ContentLength != 5000 || len(b) != 5000 {
		t.Errorf("%d bytes, %v", len(b), resp.Header)
	}
}

// With every encoder taken by a slow reader, the next body goes out whole and plain.
func TestOnlySoManyBodiesAreCompressedAtOnce(t *testing.T) {
	line := strings.Repeat("a line of a log\n", 200)
	started, finish := make(chan bool), make(chan bool)
	h := gzipped(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		w.Header().Set("Content-Length", strconv.Itoa(len(line)))
		_, _ = io.WriteString(w, line)
		started <- true
		<-finish
	})
	r := httptest.NewRequest("GET", "/", nil)
	r.Header.Set("Accept-Encoding", "gzip")
	ws := make([]*httptest.ResponseRecorder, gzipMax+1)
	done := make(chan bool)
	for i := range ws {
		ws[i] = httptest.NewRecorder()
		go func() { h(ws[i], r); done <- true }()
		<-started
	}
	close(finish)
	for range ws {
		<-done
	}
	for i, w := range ws {
		if got := w.Header().Get("Content-Encoding") == "gzip"; got != (i < gzipMax) {
			t.Errorf("body %d compressed: %v", i, got)
		}
	}
	if last := ws[gzipMax]; last.Body.String() != line || last.Header().Get("Content-Length") != strconv.Itoa(len(line)) {
		t.Errorf("plain body: %d bytes, %v", last.Body.Len(), last.Header())
	}
	if len(gzipWriters) != gzipMax {
		t.Errorf("%d of %d encoders left", len(gzipWriters), gzipMax)
	}
}

// What the encoder keeps back is bounded, so a reader on a slow link sees a log arrive steadily.
func TestGzipHoldsLittleOfALogBack(t *testing.T) {
	w := httptest.NewRecorder()
	w.Header().Set("Content-Type", "text/plain")
	g := &gzipWriter{ResponseWriter: w}
	defer g.cut()
	chunk := []byte(strings.Repeat("CompileSwift normal arm64 Sources/App.swift\n", 32<<10/44))
	most := 0
	for i := 1; i <= 40; i++ {
		_, _ = g.Write(chunk)
		n := int64(0)
		if z, err := gzip.NewReader(bytes.NewReader(w.Body.Bytes())); err == nil {
			n, _ = io.Copy(io.Discard, z)
		}
		most = max(most, i*len(chunk)-int(n))
	}
	t.Logf("held back at most %d bytes", most)
	if most > 192<<10 {
		t.Errorf("held back %d bytes", most)
	}
}
