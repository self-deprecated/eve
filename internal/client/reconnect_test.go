package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/self-deprecated/eve/internal/api"
)

// pipeNet is an in-memory network, so these tests run on synctest's fake clock.
type pipeNet struct {
	accept chan net.Conn
	closed chan struct{}
	once   sync.Once
	mu     sync.Mutex
	conns  []*pipeConn
}

// pipeConn swallows writes once dark, as a dead path does while both ends still think it is open.
type pipeConn struct {
	net.Conn
	dark *atomic.Bool
}

func (c *pipeConn) Write(p []byte) (int, error) {
	if c.dark.Load() {
		return len(p), nil
	}
	return c.Conn.Write(p)
}

func (n *pipeNet) dial(context.Context, string, string) (net.Conn, error) {
	a, b := net.Pipe()
	dark := new(atomic.Bool)
	c := &pipeConn{a, dark}
	n.mu.Lock()
	n.conns = append(n.conns, c)
	n.mu.Unlock()
	n.accept <- &pipeConn{b, dark}
	return c, nil
}

// goDark silences every connection made so far; new ones work.
func (n *pipeNet) goDark() {
	n.mu.Lock()
	defer n.mu.Unlock()
	for _, c := range n.conns {
		c.dark.Store(true)
	}
}

func (n *pipeNet) Accept() (net.Conn, error) {
	select {
	case c := <-n.accept:
		return c, nil
	case <-n.closed:
		return nil, net.ErrClosed
	}
}
func (n *pipeNet) Close() error   { n.once.Do(func() { close(n.closed) }); return nil }
func (n *pipeNet) Addr() net.Addr { return &net.TCPAddr{} }

// serve runs h on a pipeNet inside the current bubble until the test ends.
func serve(t *testing.T, h http.HandlerFunc, http2 bool) (*Client, *pipeNet) {
	n := &pipeNet{accept: make(chan net.Conn), closed: make(chan struct{})}
	var p http.Protocols
	p.SetHTTP1(!http2)
	p.SetUnencryptedHTTP2(http2)
	srv := &http.Server{Handler: h, Protocols: &p}
	go func() { _ = srv.Serve(n) }()
	tr := &http.Transport{DialContext: n.dial, Protocols: &p}
	t.Cleanup(func() {
		tr.CloseIdleConnections()
		_ = srv.Close()
	})
	c := New("http://eve", "tok")
	c.HTTP = &http.Client{Transport: tr}
	return c, n
}

func beat(w http.ResponseWriter) {
	_, _ = fmt.Fprint(w, ": heartbeat\n\n")
	w.(http.Flusher).Flush()
}

func running(seq int64) api.Event {
	return api.Event{Seq: seq, Kind: api.EventTransition, State: api.StateArchiving}
}

func succeeded(seq int64) api.Event {
	return api.Event{Seq: seq, Kind: api.EventTransition, State: api.StateSucceeded}
}

func writeResult(w http.ResponseWriter) {
	_ = json.NewEncoder(w).Encode(api.Result{ID: "j1", Outcome: api.StateSucceeded})
}

// The path dies without closing the connection. Heartbeats keep the stream; three missed ones
// end it, and the terminal event lost on the way arrives once, over a new connection.
func TestWaitLeavesSilentConnection(t *testing.T) {
	for _, http2 := range []bool{false, true} {
		t.Run(fmt.Sprintf("http2=%v", http2), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var n *pipeNet
				var c *Client
				var streams atomic.Int32
				var darkAt time.Time
				c, n = serve(t, func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path == "/v1/jobs/j1" {
						writeResult(w)
						return
					}
					if streams.Add(1) > 1 {
						if got := r.Header.Get("Last-Event-ID"); got != "1" {
							t.Errorf("resumed from %q", got)
						}
						sse(w, succeeded(2))
						return
					}
					sse(w, running(1))
					for range 20 { // five quiet minutes
						time.Sleep(15 * time.Second)
						beat(w)
					}
					synctest.Wait()
					darkAt = time.Now()
					n.goDark()
					sse(w, succeeded(2))
					<-r.Context().Done()
				}, http2)
				ctx, cancel := context.WithTimeout(t.Context(), time.Hour)
				defer cancel()
				var seen []int64
				var lost []error
				r, err := c.Wait(ctx, "j1", WaitOptions{
					OnEvent:     func(ev api.Event) { seen = append(seen, ev.Seq) },
					OnReconnect: func(err error, _ time.Duration) { lost = append(lost, err) },
				})
				if err != nil || r.Outcome != api.StateSucceeded {
					t.Fatalf("%v %v", r.Outcome, err)
				}
				if took := time.Since(darkAt); took < silenceLimit || took > silenceLimit+time.Second {
					t.Errorf("finished %s after the path died", took)
				}
				if len(lost) != 1 || !errors.Is(lost[0], errSilent) || streams.Load() != 2 {
					t.Errorf("reconnects %v, %d streams", lost, streams.Load())
				}
				if !slices.Equal(seen, []int64{1, 2}) {
					t.Errorf("events %v", seen)
				}
			})
		})
	}
}

// Any bytes are life: an old server's headers that come only with the first heartbeat, and an
// event crawling in over a slow link.
func TestWaitKeepsSlowConnection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, _ := serve(t, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v1/jobs/j1" {
				writeResult(w)
				return
			}
			time.Sleep(15 * time.Second)
			beat(w)
			b, _ := json.Marshal(succeeded(1))
			for _, part := range []string{"da", "ta: ", string(b[:5]), string(b[5:]), "\n", "\n"} {
				time.Sleep(40 * time.Second)
				_, _ = fmt.Fprint(w, part)
				w.(http.Flusher).Flush()
			}
		}, false)
		ctx, cancel := context.WithTimeout(t.Context(), time.Hour)
		defer cancel()
		r, err := c.Wait(ctx, "j1", WaitOptions{OnReconnect: func(err error, _ time.Duration) { t.Errorf("reconnected: %v", err) }})
		if err != nil || r.Outcome != api.StateSucceeded {
			t.Fatalf("%v %v", r.Outcome, err)
		}
	})
}

// Drops during a phase without events must not add up to a long backoff, and neither may a
// result fetch that fails once.
func TestWaitRetriesQuicklyAfterHealthyStream(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var streams, results atomic.Int32
		var finished time.Time
		c, _ := serve(t, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v1/jobs/j1" {
				if results.Add(1) == 1 {
					panic(http.ErrAbortHandler)
				}
				writeResult(w)
				return
			}
			if streams.Add(1) <= 6 {
				w.(http.Flusher).Flush()
				time.Sleep(10 * time.Second)
				finished = time.Now()
				return
			}
			sse(w, succeeded(1))
		}, false)
		ctx, cancel := context.WithTimeout(t.Context(), time.Hour)
		defer cancel()
		var delays []time.Duration
		r, err := c.Wait(ctx, "j1", WaitOptions{OnReconnect: func(_ error, d time.Duration) { delays = append(delays, d) }})
		if err != nil || r.Outcome != api.StateSucceeded {
			t.Fatalf("%v %v", r.Outcome, err)
		}
		if len(delays) != 6 || slices.Max(delays) > firstRetry {
			t.Errorf("delays %v", delays)
		}
		if took := time.Since(finished); took > 2*firstRetry {
			t.Errorf("job done to result: %s", took)
		}
	})
}

// A server that accepts and drops every stream, even one that repeats an old event each time,
// is asked less and less often.
func TestWaitBacksOffFromFailingServer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var perMinute [10]int
		start := time.Now()
		c, _ := serve(t, func(w http.ResponseWriter, _ *http.Request) {
			if m := int(time.Since(start) / time.Minute); m < len(perMinute) {
				perMinute[m]++
			}
			sse(w, running(1))
		}, false)
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Minute)
		defer cancel()
		if _, err := c.Wait(ctx, "j1", WaitOptions{}); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal(err)
		}
		if perMinute[0] > 16 || slices.Max(perMinute[1:]) > 5 {
			t.Errorf("requests per minute %v", perMinute)
		}
	})
}

func TestBackoffIsJitteredAndBounded(t *testing.T) {
	differ := false
	var a, b backoff
	for want := firstRetry; ; want = min(want*2, maxRetry) {
		x, y := a.next(), b.next()
		differ = differ || x != y
		if x < want/2 || x > want {
			t.Fatalf("delay %s, want within [%s, %s]", x, want/2, want)
		}
		if want == maxRetry {
			break
		}
	}
	if !differ {
		t.Error("two clients back off in step")
	}
}
