package client

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/self-deprecated/eve/internal/source"
)

// fault is what a connection does once `after` bytes were written (never, if negative).
type fault struct {
	after  int
	silent bool          // block instead of breaking, like a link that just went away
	pace   time.Duration // per write, from the start
}

// link is the client's end of a connection with a fault.
type link struct {
	net.Conn
	fault
	once   sync.Once
	closed chan struct{}
}

func (l *link) Write(p []byte) (int, error) {
	time.Sleep(l.pace)
	if l.after < 0 || len(p) <= l.after {
		if l.after >= 0 {
			l.after -= len(p)
		}
		return l.Conn.Write(p)
	}
	n, _ := l.Conn.Write(p[:l.after])
	l.after = 0
	if l.silent {
		<-l.closed
	}
	_ = l.Close()
	return n, errors.New("connection reset")
}

func (l *link) NetConn() net.Conn { return l.Conn }

func (l *link) Close() error {
	l.once.Do(func() { close(l.closed) })
	return l.Conn.Close()
}

// pipes is a listener for in-memory connections, which a synctest bubble can wait on.
type pipes struct {
	conns  chan net.Conn
	closed chan struct{}
	once   sync.Once
}

func (p *pipes) Accept() (net.Conn, error) {
	select {
	case c := <-p.conns:
		return c, nil
	case <-p.closed:
		return nil, net.ErrClosed
	}
}
func (p *pipes) Close() error   { p.once.Do(func() { close(p.closed) }); return nil }
func (p *pipes) Addr() net.Addr { return &net.TCPAddr{} }

const uploadSize = 1 << 20

// uploadRig is a server that keeps one source, reached over links that go wrong.
type uploadRig struct {
	size   int // of the archive, if not uploadSize
	wrap   func(net.Conn) net.Conn
	client *Client
	puts   int
	has    bool
	dies   bool // refuse connections after the first failure
	quiet  bool // after the first upload, accept connections but let nothing through
	// put answers the nth PUT (from 1) once its body arrived, in place of storing it.
	put     func(n int, w http.ResponseWriter, r *http.Request) bool
	retries []error
}

// run calls f in a bubble; links are the connections that carry a body, in order, then good ones.
func (u *uploadRig) run(t *testing.T, links []fault, f func(t *testing.T)) {
	synctest.Test(t, func(t *testing.T) {
		ln := &pipes{conns: make(chan net.Conn), closed: make(chan struct{})}
		srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodHead {
				if !u.has {
					w.WriteHeader(http.StatusNotFound)
				}
				return
			}
			u.puts++
			n := u.puts
			if b, err := io.ReadAll(r.Body); err != nil || len(b) != u.bytes() {
				return
			}
			if u.put != nil && u.put(n, w, r) {
				return
			}
			u.has = true
			w.WriteHeader(http.StatusCreated)
		})}
		go func() { _ = srv.Serve(ln) }()
		tr := &http.Transport{DisableKeepAlives: true, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			if u.dies && len(u.retries) > 0 {
				return nil, errors.New("connection refused")
			}
			near, far := net.Pipe()
			ln.conns <- far
			l := &link{Conn: near, fault: fault{after: -1}, closed: make(chan struct{})}
			if u.puts < len(links) && !u.heading(ctx) {
				l.fault = links[u.puts]
			}
			if u.quiet && u.puts > 0 {
				l.fault = fault{silent: true}
			}
			if u.wrap != nil {
				return u.wrap(l), nil
			}
			return l, nil
		}}
		u.client = &Client{BaseURL: "http://eve", HTTP: &http.Client{Transport: tr}}
		f(t)
		_ = srv.Close()
	})
}

// heading reports whether the dial is for the HEAD, the only call with a deadline.
func (u *uploadRig) heading(ctx context.Context) bool { _, ok := ctx.Deadline(); return ok }

func (u *uploadRig) bytes() int { return cmp.Or(u.size, uploadSize) }

func (u *uploadRig) upload(ctx context.Context) error {
	return u.client.Upload("abc").Whole(ctx, bytes.NewReader(make([]byte, u.bytes())), int64(u.bytes()),
		func(err error, _ time.Duration) { u.retries = append(u.retries, err) })
}

func TestUploadSurvivesABadLink(t *testing.T) {
	drop, silent := fault{after: uploadSize * 9 / 10}, fault{after: uploadSize / 2, silent: true}
	noAnswer := func(store bool, u *uploadRig) func(int, http.ResponseWriter, *http.Request) bool {
		return func(n int, _ http.ResponseWriter, r *http.Request) bool {
			if n > 1 {
				return false
			}
			u.has = store
			<-r.Context().Done()
			return true
		}
	}
	for name, c := range map[string]struct {
		links []fault
		setup func(u *uploadRig)
		puts  int
		took  time.Duration
		fails bool
	}{
		"dropped once":          {links: []fault{drop}, puts: 2, took: time.Second},
		"dropped three times":   {links: []fault{drop, drop, drop}, puts: 4, took: 36 * time.Second},
		"dropped every time":    {links: []fault{drop, drop, drop, drop}, puts: 4, took: 36 * time.Second, fails: true},
		"silent halfway":        {links: []fault{silent}, puts: 2, took: 151 * time.Second},
		"no answer":             {setup: func(u *uploadRig) { u.put = noAnswer(false, u) }, puts: 2, took: 151 * time.Second},
		"stored, but no answer": {setup: func(u *uploadRig) { u.put = noAnswer(true, u) }, puts: 1, took: 151 * time.Second},
		"the server never returns": {
			links: []fault{drop}, puts: 1, took: 36 * time.Second, fails: true,
			setup: func(u *uploadRig) { u.dies = true },
		},
		"the server goes silent for good": {
			links: []fault{silent}, puts: 1, took: 181 * time.Second, fails: true,
			setup: func(u *uploadRig) { u.quiet = true },
		},
		"a proxy lost the server": {puts: 2, took: time.Second, setup: func(u *uploadRig) {
			u.put = func(n int, w http.ResponseWriter, _ *http.Request) bool {
				if n == 1 {
					w.WriteHeader(http.StatusBadGateway)
				}
				return n == 1
			}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			u := &uploadRig{}
			u.run(t, c.links, func(t *testing.T) {
				if c.setup != nil {
					c.setup(u)
				}
				start := time.Now()
				err := u.upload(t.Context())
				var un *ErrUnreachable
				if c.fails != errors.As(err, &un) || !c.fails && (err != nil || !u.has) {
					t.Fatalf("error %v, stored %v", err, u.has)
				}
				if took := time.Since(start).Truncate(time.Second); u.puts != c.puts || took != c.took {
					t.Errorf("%d uploads in %s, want %d in %s", u.puts, took, c.puts, c.took)
				}
			})
		})
	}
}

func TestUploadIsNotRetriedAfterAnAnswer(t *testing.T) {
	for _, status := range []int{400, 401, 413} {
		u := &uploadRig{put: func(_ int, w http.ResponseWriter, _ *http.Request) bool {
			w.WriteHeader(status)
			return true
		}}
		u.run(t, nil, func(t *testing.T) {
			var refused *APIError
			if err := u.upload(t.Context()); !errors.As(err, &refused) || refused.Status != status || u.puts != 1 {
				t.Errorf("%d: %v after %d uploads", status, err, u.puts)
			}
		})
	}
}

func TestUploadStopsAtOnce(t *testing.T) {
	for name, at := range map[string]time.Duration{"while sending": time.Second, "between retries": 152*time.Second + 500*time.Millisecond} {
		t.Run(name, func(t *testing.T) {
			u := &uploadRig{}
			// The second attempt drops at 151 s, which starts the 5 s pause.
			u.run(t, []fault{{after: 1000, silent: true}, {after: 1000}}, func(t *testing.T) {
				ctx, cancel := context.WithTimeoutCause(t.Context(), at, nil)
				defer cancel()
				start := time.Now()
				err := u.upload(ctx)
				if took := time.Since(start); !errors.Is(err, ctx.Err()) || took != at {
					t.Errorf("%v after %s, want to stop at %s", err, took, at)
				}
			})
		})
	}
}

// kernel is a connection whose writes land in a send buffer that drains at rate bytes a second.
// Like Linux, it lets a blocked writer continue once a third of the buffer is free.
type kernel struct {
	net.Conn
	size, rate int

	mu     sync.Mutex
	queue  []byte
	closed bool
}

func (k *kernel) Write(p []byte) (int, error) {
	full := false
	for {
		k.mu.Lock()
		switch {
		case k.closed:
			k.mu.Unlock()
			return 0, net.ErrClosed
		case len(k.queue)+len(p) <= k.size && (!full || len(k.queue) <= k.size*2/3):
			k.queue = append(k.queue, p...)
			k.mu.Unlock()
			return len(p), nil
		}
		k.mu.Unlock()
		full = true
		time.Sleep(5 * time.Second)
	}
}

func (k *kernel) drain() {
	for {
		time.Sleep(5 * time.Second)
		k.mu.Lock()
		b := bytes.Clone(k.queue[:min(5*k.rate, len(k.queue))])
		k.queue = k.queue[len(b):]
		closed := k.closed
		k.mu.Unlock()
		if closed {
			return
		}
		if _, err := k.Conn.Write(b); err != nil {
			return
		}
	}
}

func (k *kernel) Close() error {
	k.mu.Lock()
	k.closed = true
	k.mu.Unlock()
	return k.Conn.Close()
}

func (k *kernel) unacked() int {
	k.mu.Lock()
	defer k.mu.Unlock()
	return len(k.queue)
}

// At 64 kbit/s the largest send buffer Linux uses, 4 MB, takes three minutes to let another byte in
// and nine to drain at the end. The server then takes as long as a rebuild may. Elsewhere there is less
// to spare.
func TestSlowUploadIsNotAStall(t *testing.T) {
	const slow = 64_000 / 8
	for name, c := range map[string]struct {
		buffer, size int
		measured     bool
		thinks       time.Duration
	}{
		"the kernel says what was acknowledged": {4 << 20, 9 << 20, true, source.RebuildMaxTime + 10*time.Second},
		"it doesn't":                            {1 << 20, 3 << 20, false, 15 * time.Second},
	} {
		t.Run(name, func(t *testing.T) {
			if c.measured {
				real := unacked
				unacked = func(conn net.Conn) int { return conn.(*kernel).unacked() }
				t.Cleanup(func() { unacked = real })
			}
			u := &uploadRig{size: c.size, put: func(int, http.ResponseWriter, *http.Request) bool {
				time.Sleep(c.thinks)
				return false
			}}
			u.wrap = func(conn net.Conn) net.Conn {
				k := &kernel{Conn: conn, size: c.buffer, rate: slow}
				go k.drain()
				return k
			}
			u.run(t, nil, func(t *testing.T) {
				start := time.Now()
				if err := u.upload(t.Context()); err != nil || u.puts != 1 || len(u.retries) > 0 {
					t.Fatalf("%v after %d uploads, %v", err, u.puts, u.retries)
				}
				if took, least := time.Since(start), time.Duration(c.size/slow)*time.Second; took < least {
					t.Errorf("the link was not slow: %s, want %s", took, least)
				}
			})
		})
	}
}

// Whatever goes wrong, and however late in an attempt, the time without progress is bounded.
func TestLostTimeIsBounded(t *testing.T) {
	for name, c := range map[string]struct {
		links []fault
		quiet bool
		put   func(int, http.ResponseWriter, *http.Request) bool
	}{
		"every upload stalls":  {links: slices.Repeat([]fault{{after: 1000, silent: true}}, 9)},
		"no answer ever comes": {put: func(_ int, _ http.ResponseWriter, r *http.Request) bool { <-r.Context().Done(); return true }},
		"nothing answers":      {links: []fault{{after: 1000, silent: true}}, quiet: true},
		"every answer is lost just in time": {put: func(int, http.ResponseWriter, *http.Request) bool {
			time.Sleep(answerStall - 2*time.Second)
			panic(http.ErrAbortHandler)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			u := &uploadRig{quiet: c.quiet, put: c.put}
			u.run(t, c.links, func(t *testing.T) {
				start := time.Now()
				up, body := u.client.Upload("abc"), bytes.NewReader(make([]byte, uploadSize))
				onRetry := func(err error, _ time.Duration) { u.retries = append(u.retries, err) }
				// As submit does: a delta, a check, another delta, and then the whole archive.
				for range 2 {
					if err := up.Delta(t.Context(), "base", body, uploadSize); err == nil {
						t.Fatal("the delta got through")
					}
					_, _ = up.Has(t.Context())
				}
				var un *ErrUnreachable
				if err := up.Whole(t.Context(), body, uploadSize, onRetry); !errors.As(err, &un) {
					t.Errorf("error %v, want unreachable", err)
				}
				if took := time.Since(start); took > MaxLost+time.Second*4 || took < 2*time.Minute { // a second's tick per attempt
					t.Errorf("took %s, want at most %s", took, MaxLost)
				}
			})
		})
	}
}

// The kernel's own numbers, on whatever system this runs.
func TestUnackedBytes(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	near, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = near.Close() }()
	far, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = far.Close() }()

	_ = near.SetWriteDeadline(time.Now().Add(2 * time.Second)) // until both buffers are full
	taken, chunk := 0, make([]byte, 32<<10)
	for err == nil {
		var n int
		n, err = near.Write(chunk)
		taken += n
	}
	queued := unacked(near)
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		// The buffer must drain within answerStall at 64 kbit/s.
		if most := int(answerStall/time.Second) * 8000; queued != -1 || taken > most {
			t.Fatalf("%d bytes queued; the kernel took %d, want at most %d", queued, taken, most)
		}
		return
	}
	if queued <= 0 || queued > taken {
		t.Fatalf("%d bytes queued of %d taken", queued, taken)
	}
	if _, err := io.CopyN(io.Discard, far, int64(taken)); err != nil {
		t.Fatal(err)
	}
	for range 500 {
		if unacked(near) == 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Errorf("%d bytes still queued after everything was read", unacked(near))
}

// Submits share a Client: one losing its connection must not disturb the others' requests.
func TestClientIsSafeBesideAnUpload(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			panic(http.ErrAbortHandler)
		}
		_, _ = io.WriteString(w, "{}")
	}))
	defer srv.Close()
	c := New(srv.URL, "tok")
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for range 20 {
				if err := c.Upload("abc").Delta(t.Context(), "base", bytes.NewReader([]byte("x")), 1); err == nil {
					t.Error("the upload was not cut off")
				}
			}
		})
		wg.Go(func() {
			for range 50 {
				if _, err := c.Version(t.Context()); err != nil {
					t.Error(err)
				}
			}
		})
	}
	wg.Wait()
}

// An HTTP/2 connection blocked in a write can't even be told that the upload was cancelled, so
// nothing may use it again.
func TestUploadLeavesAStuckHTTP2Connection(t *testing.T) {
	send, blind, real := sendStall, blindStall, unacked
	sendStall, blindStall = 3*time.Second, 3*time.Second
	t.Cleanup(func() { sendStall, blindStall, unacked = send, blind, real })
	t.Run("as this system does it", testStuckHTTP2)
	unacked = func(net.Conn) int { return -1 }
	t.Run("without the kernel's numbers", testStuckHTTP2)
}

func testStuckHTTP2(t *testing.T) {
	var stored atomic.Bool
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor != 2 {
			t.Errorf("not HTTP/2: %s", r.Proto)
		}
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if n, err := io.Copy(io.Discard, r.Body); err == nil && n == uploadSize {
			stored.Store(true)
		}
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	t.Cleanup(srv.Close) // after the stuck connection is closed
	hc := srv.Client()
	var dials atomic.Int32
	hc.Transport.(*http.Transport).DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		conn, err := (&net.Dialer{}).DialContext(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		l := &link{Conn: conn, fault: fault{after: -1}, closed: make(chan struct{})}
		if dials.Add(1) == 1 {
			l.fault = fault{after: 100_000, silent: true}
			t.Cleanup(func() { _ = l.Close() })
		}
		return l, nil
	}
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	c := &Client{BaseURL: srv.URL, HTTP: hc}
	start := time.Now()
	var history []string
	err := c.Upload("abc").Whole(ctx, bytes.NewReader(make([]byte, uploadSize)), uploadSize, func(err error, _ time.Duration) {
		history = append(history, fmt.Sprintf("%s: %v", time.Since(start), err))
	})
	if err != nil || !stored.Load() {
		t.Fatalf("error %v after %s, stored %v, %d connections, retries %q", err, time.Since(start), stored.Load(), dials.Load(), history)
	}
}
