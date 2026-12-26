package server

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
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

// raw makes a request whose response is not decompressed.
func (f *fixture) raw(t *testing.T, method, path string, h http.Header) (*http.Response, []byte) {
	t.Helper()
	req, _ := http.NewRequest(method, f.srv.URL+path, nil)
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
				err := client.New(base, "tok").Log(context.Background(), &out, "j", "p", false, 0)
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

// The real route: the log shrinks between being measured and being read.
func TestCompressedLogThatShrinksIsCut(t *testing.T) {
	f, file, path := logFixture(t, bytes.Repeat([]byte("line\n"), 100<<10))
	req := httptest.NewRequest("GET", path, nil)
	req.Header.Set("Authorization", "Bearer "+f.tok)
	req.Header.Set("Accept-Encoding", "gzip")
	w := &hookWriter{ResponseWriter: httptest.NewRecorder(), hook: func() { _ = os.Truncate(file, 200<<10) }}
	defer func() {
		if p := recover(); p != http.ErrAbortHandler {
			t.Errorf("recovered %v, want http.ErrAbortHandler", p)
		}
	}()
	f.s.Handler().ServeHTTP(w, req)
}

// A body that trickles in still reaches the client now and then, or its idle timeout would fire.
func TestGzipDoesNotHoldASlowBody(t *testing.T) {
	w := httptest.NewRecorder()
	w.Header().Set("Content-Type", "text/plain")
	g := &gzipWriter{ResponseWriter: w}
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
		if n, err := io.Copy(io.Discard, z); !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Errorf("%s: %d bytes decoded, err %v", name, n, err)
		}
	}
}
