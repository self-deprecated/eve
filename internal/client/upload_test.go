package client

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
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
	client *Client
	puts   int
	has    bool
	dies   bool // refuse connections after the first failure
	quiet  bool // from then on, accept connections but let nothing through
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
			if b, err := io.ReadAll(r.Body); err != nil || len(b) != uploadSize {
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
			if u.quiet && len(u.retries) > 0 {
				l.fault = fault{silent: true}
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

func (u *uploadRig) upload(ctx context.Context) error {
	return u.client.PutSource(ctx, "abc", bytes.NewReader(make([]byte, uploadSize)), uploadSize,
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
		"silent halfway":        {links: []fault{silent}, puts: 2, took: 91 * time.Second},
		"no answer":             {setup: func(u *uploadRig) { u.put = noAnswer(false, u) }, puts: 2, took: 181 * time.Second},
		"stored, but no answer": {setup: func(u *uploadRig) { u.put = noAnswer(true, u) }, puts: 1, took: 181 * time.Second},
		"the server never returns": {
			links: []fault{drop}, puts: 1, took: 36 * time.Second, fails: true,
			setup: func(u *uploadRig) { u.dies = true },
		},
		"the server goes silent for good": {
			links: []fault{silent}, puts: 1, took: 216 * time.Second, fails: true,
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

// 300 MB at 1 Mbit/s take 42 minutes, and a busy server may think for two more.
func TestSlowUploadIsNotAStall(t *testing.T) {
	u := &uploadRig{put: func(int, http.ResponseWriter, *http.Request) bool {
		time.Sleep(2 * time.Minute)
		return false
	}}
	u.run(t, []fault{{after: -1, pace: 60 * time.Second}}, func(t *testing.T) {
		start := time.Now()
		if err := u.upload(t.Context()); err != nil || u.puts != 1 {
			t.Fatalf("%v after %d uploads", err, u.puts)
		}
		if took := time.Since(start); took < 20*time.Minute {
			t.Errorf("the link was not slow: %s", took)
		}
	})
}

func TestUploadStopsAtOnce(t *testing.T) {
	for name, at := range map[string]time.Duration{"while sending": time.Second, "between retries": 92*time.Second + 500*time.Millisecond} {
		t.Run(name, func(t *testing.T) {
			u := &uploadRig{}
			// The second attempt drops at 91 s, which starts the 5 s pause.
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

// An HTTP/2 connection blocked in a write can't even be told that the upload was cancelled, so
// nothing may use it again. Real time: the blocked writer holds a mutex, which stops a bubble's clock.
func TestUploadLeavesAStuckHTTP2Connection(t *testing.T) {
	stall, waits := uploadStall, uploadRetryWaits
	uploadStall, uploadRetryWaits = 2*time.Second, []time.Duration{time.Millisecond, time.Millisecond, time.Millisecond}
	t.Cleanup(func() { uploadStall, uploadRetryWaits = stall, waits })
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
	err := c.PutSource(ctx, "abc", bytes.NewReader(make([]byte, uploadSize)), uploadSize, func(error, time.Duration) {})
	if err != nil || !stored.Load() {
		t.Fatalf("error %v, stored %v", err, stored.Load())
	}
}
