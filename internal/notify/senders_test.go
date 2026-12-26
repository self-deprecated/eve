package notify

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/self-deprecated/eve/internal/api"
)

// hooks answers webhook requests in memory, so tests can run in synctest's virtual time. Hosts
// starting with "dead" never answer, "bad" ones fail at once, others take delay.
type hooks struct {
	t     *testing.T
	delay time.Duration

	mu     sync.Mutex
	active map[string]int
	peak   int
	got    map[string][]string    // delivery ids by host, in order of arrival
	at     map[string][]time.Time // when they arrived
}

func (h *hooks) RoundTrip(r *http.Request) (*http.Response, error) {
	host := r.URL.Host
	h.mu.Lock()
	h.active[host]++
	if h.active[host] > 1 {
		h.t.Errorf("two senders at once for %s", host)
	}
	n := 0
	for _, a := range h.active {
		n += a
	}
	h.peak = max(h.peak, n)
	h.got[host] = append(h.got[host], r.Header.Get("X-Eve-Delivery"))
	h.at[host] = append(h.at[host], time.Now())
	h.mu.Unlock()
	defer func() {
		h.mu.Lock()
		h.active[host]--
		h.mu.Unlock()
	}()
	if strings.HasPrefix(host, "dead") {
		<-r.Context().Done()
		return nil, r.Context().Err()
	}
	if strings.HasPrefix(host, "bad") {
		return nil, errors.New("connection refused")
	}
	time.Sleep(h.delay)
	return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
}

func (h *hooks) ids(host string) []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.got[host])
}

// firstAfter is how long after start host was first reached.
func (h *hooks) firstAfter(host string, start time.Time) time.Duration {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.at[host]) == 0 {
		h.t.Fatalf("%s was never reached", host)
	}
	return h.at[host][0].Sub(start)
}

func sendersRig(t *testing.T) (*Deliverer, *fakeOutbox, *hooks) {
	h := &hooks{t: t, active: map[string]int{}, got: map[string][]string{}, at: map[string][]time.Time{}}
	ob := &fakeOutbox{}
	return &Deliverer{Outbox: ob, HTTP: &http.Client{Transport: h}, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}, ob, h
}

func addTo(ob *fakeOutbox, host string, attempts int) *fakeRow {
	return ob.add(Delivery{
		JobID: "j_1", Event: api.NotifySucceeded, Target: Target{KindWebhook, "http://" + host + "/"},
		Attempts: attempts, CreatedAt: time.Now(),
	})
}

// start runs d until the returned stop, which waits for Run to return.
func start(d *Deliverer) (stop func()) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = d.Run(ctx); close(done) }()
	return func() { cancel(); <-done }
}

func TestDeadHostsDoNotDelayOthers(t *testing.T) {
	for _, tc := range []struct {
		name        string
		hosts, rows int
		prefix      string
		within      time.Duration
	}{
		{"five deliveries ahead", 1, 5, "dead", 0},
		{"more than a batch ahead", 1, 120, "dead", 0},
		{"many dead hosts", maxAttempts - 1, 5, "dead", 0},
		// Each waiting host gets its turn after one attempt, not after a dead host's whole backlog.
		{"more dead hosts than attempts at once", 3 * maxAttempts, 10, "dead", 4 * WebhookTimeout},
		{"refusing host", 1, 120, "bad", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				d, ob, h := sendersRig(t)
				for range tc.rows {
					for i := range tc.hosts {
						addTo(ob, fmt.Sprintf("%s%d", tc.prefix, i), 0)
					}
				}
				time.Sleep(time.Millisecond)
				addTo(ob, "ok", 0)
				began := time.Now()
				stop := start(d)
				time.Sleep(time.Minute + time.Second)
				// A row added while the dead hosts are being tried must not wait either.
				addTo(ob, "ok2", 0)
				began2 := time.Now()
				d.Kick()
				time.Sleep(time.Minute)
				stop()
				if got := h.firstAfter("ok", began); got > tc.within {
					t.Errorf("healthy host reached after %v, want within %v", got, tc.within)
				}
				if got := h.firstAfter("ok2", began2); got > tc.within {
					t.Errorf("later healthy host reached after %v, want within %v", got, tc.within)
				}
				if h.peak > maxAttempts {
					t.Errorf("%d attempts at once, want at most %d", h.peak, maxAttempts)
				}
			})
		})
	}
}

// Rows added to a host while its sender is finishing are sent then, not at the next poll.
func TestRowAddedWhileHostIsBusy(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d, ob, h := sendersRig(t)
		d.Interval = time.Hour
		h.delay = 2 * time.Second
		addTo(ob, "ok", 0)
		stop := start(d)
		time.Sleep(time.Second)
		addTo(ob, "ok", 0)
		d.Kick()
		time.Sleep(4 * time.Second)
		stop()
		if got := h.ids("ok"); !slices.Equal(got, []string{"1", "2"}) {
			t.Errorf("sent %v, want 1 and 2", got)
		}
	})
}

// Kicks and polls during a slow delivery must not send its row again.
func TestSlowDeliveryIsSentOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d, ob, h := sendersRig(t)
		h.delay = 9 * time.Second
		addTo(ob, "slow", 0)
		addTo(ob, "slow", 0)
		stop := start(d)
		for range 25 {
			time.Sleep(time.Second)
			d.Kick()
		}
		stop()
		if got := h.ids("slow"); !slices.Equal(got, []string{"1", "2"}) {
			t.Errorf("sent %v, want 1 and 2 once each", got)
		}
	})
}

func TestOrderWithinHosts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d, ob, h := sendersRig(t)
		h.delay = 30 * time.Millisecond
		want := map[string][]string{}
		for i := range 600 {
			host := fmt.Sprintf("ok%d", i%12)
			want[host] = append(want[host], fmt.Sprint(addTo(ob, host, 0).ID))
		}
		if err := d.DeliverOnce(t.Context()); err != nil {
			t.Fatal(err)
		}
		for host, ids := range want {
			if got := h.ids(host); !slices.Equal(got, ids) {
				t.Errorf("%s got %v, want %v", host, got, ids)
			}
		}
		if h.peak != 12 {
			t.Errorf("%d attempts at once, want one per host", h.peak)
		}
	})
}

// A dead host's early rows are due again before its last one timed out; DeliverOnce must still
// try each once and return.
func TestDeliverOnceTriesEachRowOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d, ob, h := sendersRig(t)
		for range 5 {
			addTo(ob, "dead", 0)
		}
		if err := d.DeliverOnce(t.Context()); err != nil {
			t.Fatal(err)
		}
		if got := h.ids("dead"); !slices.Equal(got, []string{"1", "2", "3", "4", "5"}) {
			t.Errorf("sent %v, want each row once", got)
		}
	})
}

func TestShutdownLeavesRowsDue(t *testing.T) {
	synctest.Test(t, func(t *testing.T) { // which also fails if a goroutine is left
		d, ob, _ := sendersRig(t)
		var rows []*fakeRow
		for i := range 2 * maxAttempts {
			rows = append(rows, addTo(ob, fmt.Sprintf("dead%d", i), 0))
		}
		stop := start(d)
		time.Sleep(time.Second)
		began := time.Now()
		stop()
		if took := time.Since(began); took > 0 {
			t.Errorf("Run took %v to stop", took)
		}
		for _, r := range rows {
			if got := ob.get(r.ID); got.Attempts != 0 || got.delivered || got.exhausted {
				t.Errorf("row %+v", got)
			}
		}
	})
}

// readOnlyOutbox cannot record progress.
type readOnlyOutbox struct{ *fakeOutbox }

func (readOnlyOutbox) Delivered(context.Context, int64) error { return errors.New("disk full") }

func TestUnrecordedDeliveriesDoNotSpin(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d, ob, h := sendersRig(t)
		d.Outbox = readOnlyOutbox{ob}
		addTo(ob, "ok", 0)
		if err := d.DeliverOnce(t.Context()); err == nil || !strings.Contains(err.Error(), "disk full") {
			t.Errorf("err %v", err)
		}
		if n := len(h.ids("ok")); n != 1 {
			t.Errorf("sent %d times, want once", n)
		}
		stop := start(d)
		time.Sleep(12 * time.Second) // polls at 0, 5 and 10 s
		stop()
		if n := len(h.ids("ok")); n != 4 {
			t.Errorf("sent %d times, want once more per poll", n)
		}
	})
}

// The server's callbacks need no locking of their own; the race detector checks that.
func TestCallbacksDoNotOverlap(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d, ob, _ := sendersRig(t)
		failed, exhausted := 0, 0
		d.OnError = func(Delivery, error) { failed++ }
		d.OnExhausted = func(Delivery) { exhausted++ }
		for i := range 20 {
			addTo(ob, fmt.Sprintf("bad%d", i), 0).CreatedAt = time.Now().Add(-MaxAge)
		}
		if err := d.DeliverOnce(t.Context()); err != nil {
			t.Fatal(err)
		}
		if failed != 20 || exhausted != 20 {
			t.Errorf("OnError %d, OnExhausted %d, want 20 each", failed, exhausted)
		}
	})
}
