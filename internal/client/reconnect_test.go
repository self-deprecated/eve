package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/self-deprecated/eve/internal/api"
	"github.com/self-deprecated/eve/internal/faultnet"
)

// serve runs h on an in-memory network inside the current synctest bubble until the test ends.
func serve(t *testing.T, h http.HandlerFunc, http2 bool) (*Client, *faultnet.Net) {
	n := new(faultnet.Net)
	var p http.Protocols
	p.SetHTTP1(!http2)
	p.SetUnencryptedHTTP2(http2)
	srv := &http.Server{Handler: h, Protocols: &p}
	ln := n.Listen()
	go func() { _ = srv.Serve(ln) }()
	tr := &http.Transport{DialContext: n.Dial, Protocols: &p}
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
				var n *faultnet.Net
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
					n.Silence()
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

// A proxy that buffers heartbeats makes a healthy stream look silent. It may cost a reconnect
// every ten minutes, not every 45 s, whether it holds everything or lets a batch through at times.
func TestWaitToleratesBufferingProxy(t *testing.T) {
	for _, every := range []time.Duration{2 * time.Hour, 2 * time.Minute} {
		t.Run(every.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var streams atomic.Int32
				done := make(chan struct{})
				c, n := serve(t, func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path == "/v1/jobs/j1" {
						writeResult(w)
						return
					}
					streams.Add(1)
					sse(w, running(1))
					tick := time.NewTicker(15 * time.Second)
					defer tick.Stop()
					for {
						select {
						case <-r.Context().Done():
							return
						case <-tick.C:
							beat(w)
						case <-done:
							sse(w, succeeded(2))
							return
						}
					}
				}, false)
				n.Hold()
				go func() {
					for range int(2 * time.Hour / every) {
						time.Sleep(every)
						n.Release()
						n.Hold()
					}
					close(done)
					time.Sleep(time.Second)
					n.Release()
				}()
				r, err := c.Wait(t.Context(), "j1", WaitOptions{})
				if err != nil || r.Outcome != api.StateSucceeded {
					t.Fatalf("%v %v", r.Outcome, err)
				}
				want := int32(2 * time.Hour / unprovenLimit)
				if every < unprovenLimit {
					want = 1
				}
				if got := streams.Load(); got > want {
					t.Errorf("%d streams in two hours, want at most %d", got, want)
				}
			})
		})
	}
}

// A suspended client: the server's bytes pile up, then the timers and the bytes come due at once.
func TestWaitSurvivesSuspension(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var n *faultnet.Net
		var c *Client
		var woke time.Time
		c, n = serve(t, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v1/jobs/j1" {
				writeResult(w)
				return
			}
			if r.Header.Get("Last-Event-ID") == "" {
				sse(w, running(1))
				for range 4 {
					time.Sleep(15 * time.Second)
					beat(w)
				}
				n.Hold()
				time.AfterFunc(8*time.Hour, func() { woke = time.Now(); n.Release() })
			}
			sse(w, running(2))
			sse(w, succeeded(3))
		}, false)
		var seen []int64
		r, err := c.Wait(t.Context(), "j1", WaitOptions{OnEvent: func(ev api.Event) { seen = append(seen, ev.Seq) }})
		if err != nil || r.Outcome != api.StateSucceeded || !slices.Equal(seen, []int64{1, 2, 3}) {
			t.Fatalf("%v %v events %v", r.Outcome, err, seen)
		}
		if took := time.Since(woke); took > 2*time.Minute {
			t.Errorf("finished %s after waking", took)
		}
	})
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
				time.Sleep(healthyAfter)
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
		if len(delays) != 6 || slices.Max(delays) > 2*quickRetry {
			t.Errorf("delays %v", delays)
		}
		if took := time.Since(finished); took > 4*quickRetry {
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
		if perMinute[0] > 6+quickRetries || slices.Max(perMinute[1:]) > 2 {
			t.Errorf("requests per minute %v", perMinute)
		}
	})
}

// After the quick retries no delay is shorter than 1 s, 2 s, 4 s … 30 s.
func TestBackoffIsJitteredAndBounded(t *testing.T) {
	differ := false
	var a, b backoff
	for i := range 12 {
		want := quickRetry
		if i >= quickRetries {
			want = min(time.Second<<(i-quickRetries), maxRetry)
		}
		x, y := a.next(), b.next()
		differ = differ || x != y
		if x < want || x > want*5/4 {
			t.Errorf("delay %d is %s, want within [%s, %s]", i, x, want, want*5/4)
		}
	}
	if !differ {
		t.Error("two clients back off in step")
	}
}
