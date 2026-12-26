package notify

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/self-deprecated/eve/internal/api"
)

// model is a random set of rows whose receivers behave by script: what the n-th attempt at a row
// does depends on the seed, the row and n only, so a serial and a concurrent run can be compared.
// It is the Outbox and the receivers, and checks every send and every recorded outcome.
type model struct {
	*fakeOutbox
	t    *testing.T
	seed uint64

	mu      sync.Mutex
	down    bool                // crashed: nothing is recorded any more
	sending map[string]int64    // the row being sent, by host
	sent    map[int64]int       // sends by row
	lost    map[int64]bool      // rows with an outcome a crash lost: still due, though already sent
	failed  map[int64]time.Time // when the latest attempt ended, by row
}

func (m *model) roll(id int64, attempt int, what string) uint64 {
	h := fnv.New64a()
	_, _ = fmt.Fprint(h, m.seed, id, attempt, what)
	return rand.New(rand.NewPCG(h.Sum64(), 0)).Uint64()
}

// answer scripts one attempt: how long it takes and its HTTP status; 0 never answers, -1 refuses.
func (m *model) answer(id int64, attempt int) (time.Duration, int) {
	latency := time.Duration(m.roll(id, attempt, "latency")%3000) * time.Millisecond
	switch row := m.roll(id, 0, "row") % 10; {
	case row == 0:
		return latency, 503 // for good: retried until MaxAge
	case row == 1 && attempt == 3:
		return latency, 404 // permanent
	case row < 5 && attempt < 5:
		return latency, []int{0, -1, 429, 500}[m.roll(id, attempt, "failure")%4]
	}
	return latency, 200
}

func (m *model) RoundTrip(r *http.Request) (*http.Response, error) {
	id, _ := strconv.ParseInt(r.Header.Get("X-Eve-Delivery"), 10, 64)
	row, host := m.get(id), r.URL.Host
	m.mu.Lock()
	if other, busy := m.sending[host]; busy {
		m.t.Errorf("row %d sent to %s during row %d", id, host, other)
	}
	if row.delivered || row.exhausted || row.next.After(time.Now()) {
		m.t.Errorf("row %d sent while not due: %+v", id, row)
	}
	for _, o := range m.snapshot() {
		if hostOf(o.Target.Address) == "http://"+host && !m.lost[o.ID] && !o.delivered && !o.exhausted && o.next.Before(row.next) {
			m.t.Errorf("row %d (due %v) sent before row %d (due %v)", id, row.next, o.ID, o.next)
		}
	}
	m.sending[host] = id
	m.sent[id]++
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		delete(m.sending, host)
		m.failed[id] = time.Now()
		m.mu.Unlock()
	}()
	wait, status := m.answer(id, row.Attempts+1)
	if status == 0 {
		wait = time.Hour
	}
	select {
	case <-r.Context().Done():
		return nil, r.Context().Err()
	case <-time.After(wait):
	}
	if status < 0 {
		return nil, errors.New("connection refused")
	}
	return &http.Response{StatusCode: status, Body: http.NoBody}, nil
}

var errDown = errors.New("crashed")

func (m *model) setDown(down bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.down = down
}

func (m *model) snapshot() []fakeRow {
	m.fakeOutbox.mu.Lock()
	defer m.fakeOutbox.mu.Unlock()
	out := make([]fakeRow, 0, len(m.rows))
	for _, r := range m.rows {
		out = append(out, *r)
	}
	return out
}

// record runs f unless the server is down, in which case the attempt's outcome is lost.
func (m *model) record(id int64, f func() error) error {
	m.mu.Lock()
	down := m.down
	if down {
		m.lost[id] = true
	}
	m.mu.Unlock()
	if down {
		return errDown
	}
	return f()
}

func (m *model) Delivered(ctx context.Context, id int64) error {
	return m.record(id, func() error { return m.fakeOutbox.Delivered(ctx, id) })
}

func (m *model) Retry(ctx context.Context, id int64, attempt int, next time.Time, msg string) error {
	return m.record(id, func() error {
		m.mu.Lock()
		at := m.failed[id]
		m.mu.Unlock()
		want, deadline := at.Add(Backoff(attempt)), m.get(id).CreatedAt.Add(MaxAge)
		if want.After(deadline) {
			want = deadline
		}
		if !next.Equal(want) || !at.Before(deadline) {
			m.t.Errorf("row %d attempt %d failed at %v: next %v, want %v", id, attempt, at, next, want)
		}
		return m.fakeOutbox.Retry(ctx, id, attempt, next, msg)
	})
}

func (m *model) Exhausted(ctx context.Context, id int64, msg string) error {
	return m.record(id, func() error {
		row := m.get(id)
		_, status := m.answer(id, row.Attempts+1)
		if status != 404 && time.Now().Before(row.CreatedAt.Add(MaxAge)) {
			m.t.Errorf("row %d given up early, after status %d", id, status)
		}
		return m.fakeOutbox.Exhausted(ctx, id, msg)
	})
}

// serialOnce is DeliverOnce as it was before hosts were sent to side by side.
func serialOnce(ctx context.Context, d *Deliverer, m *model) {
	now, rows := time.Now(), m.snapshot()
	slices.SortStableFunc(rows, func(a, b fakeRow) int { return a.next.Compare(b.next) })
	for _, row := range rows {
		if !row.delivered && !row.exhausted && !row.next.After(now) {
			_ = d.handle(ctx, row.Delivery)
		}
	}
}

// play adds rows over ten minutes, delivers for a day and returns every row's end state.
// crashes stops the server at random moments, half the time without recording what it was doing.
func play(t *testing.T, seed uint64, serial, crashes bool) (end []fakeRow, sent map[int64]int) {
	synctest.Test(t, func(t *testing.T) {
		m := &model{
			fakeOutbox: &fakeOutbox{}, t: t, seed: seed,
			sending: map[string]int64{}, sent: map[int64]int{}, lost: map[int64]bool{}, failed: map[int64]time.Time{},
		}
		rng := rand.New(rand.NewPCG(seed, 1))
		d := func() *Deliverer {
			return &Deliverer{
				Outbox: m, HTTP: &http.Client{Transport: m}, BatchSize: 4, Interval: time.Minute,
				Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
			}
		}
		server := d()
		run := func() (stop func()) {
			if !serial {
				return start(server)
			}
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan struct{})
			go func() {
				defer close(done)
				for ctx.Err() == nil {
					serialOnce(ctx, server, m)
					select {
					case <-ctx.Done():
					case <-time.After(time.Minute):
					}
				}
			}()
			return func() { cancel(); <-done }
		}
		stop := run()
		for id := range 40 {
			m.add(Delivery{
				JobID: "j_1", Event: api.NotifySucceeded, CreatedAt: time.Now(), Payload: api.Notification{DeliveryID: fmt.Sprint(id + 1)},
				Target: Target{KindWebhook, fmt.Sprintf("http://h%d/%d", rng.IntN(6), rng.IntN(3))},
			})
			server.Kick()
			time.Sleep(time.Duration(rng.IntN(15000)) * time.Millisecond)
			if crashes && rng.IntN(4) == 0 {
				if rng.IntN(2) == 0 {
					m.setDown(true)
					time.Sleep(time.Duration(rng.IntN(4000)) * time.Millisecond) // sends go out unrecorded
				}
				stop()
				m.setDown(false)
				server = d()
				stop = run()
			}
		}
		time.Sleep(25 * time.Hour)
		stop()
		end, sent = m.snapshot(), m.sent
	})
	return end, sent
}

// Random rows, hosts, latencies and failures must end as they did when everything was sent one by
// one. The model also checks each send and each retry time as it happens.
func TestMatchesSerialDelivery(t *testing.T) {
	for seed := range uint64(12) {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			t.Parallel()
			was, _ := play(t, seed, true, false)
			for _, crashes := range []bool{false, true} {
				got, sent := play(t, seed, false, crashes)
				for i, g := range got {
					w := was[i]
					if g.delivered != w.delivered || g.exhausted != w.exhausted || !g.delivered && !g.exhausted {
						t.Errorf("crashes=%v row %d: delivered %v exhausted %v, serial %v %v", crashes, g.ID, g.delivered, g.exhausted, w.delivered, w.exhausted)
					}
					// How many attempts fit into MaxAge depends on when each poll falls.
					if timedOut := g.exhausted && g.Attempts > 5; !timedOut && g.Attempts != w.Attempts {
						t.Errorf("crashes=%v row %d: %d failed attempts recorded, serial %d", crashes, g.ID, g.Attempts, w.Attempts)
					}
					if n := g.Attempts + 1; sent[g.ID] < n || !crashes && sent[g.ID] != n {
						t.Errorf("crashes=%v row %d: sent %d times for %d recorded attempts", crashes, g.ID, sent[g.ID], n)
					}
				}
			}
		})
	}
}
