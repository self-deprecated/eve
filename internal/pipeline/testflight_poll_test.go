package pipeline

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/self-deprecated/eve/internal/api"
	"github.com/self-deprecated/eve/internal/asc"
	"github.com/self-deprecated/eve/internal/config"
	"github.com/self-deprecated/eve/internal/queue"
	"github.com/self-deprecated/eve/internal/store"
)

// simClock is virtual time for goroutines started with run: once all of them sleep, it jumps to
// the next one due. Nothing waits for real.
type simClock struct {
	mu     sync.Mutex
	t      time.Time
	awake  int
	asleep []*simSleeper
	wg     sync.WaitGroup
}

type simSleeper struct {
	at time.Time
	ch chan struct{}
}

func (c *simClock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }

func (c *simClock) run(fn func()) {
	c.mu.Lock()
	c.awake++
	c.mu.Unlock()
	c.wg.Go(func() {
		fn()
		c.mu.Lock()
		c.awake--
		c.advance()
		c.mu.Unlock()
	})
}

func (c *simClock) advance() {
	if c.awake > 0 || len(c.asleep) == 0 {
		return
	}
	next := slices.MinFunc(c.asleep, func(a, b *simSleeper) int { return a.at.Compare(b.at) })
	c.asleep = slices.DeleteFunc(c.asleep, func(s *simSleeper) bool { return s == next })
	c.t = next.at
	c.awake++
	close(next.ch)
}

func (c *simClock) sleep(ctx context.Context, d time.Duration) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	c.mu.Lock()
	s := &simSleeper{at: c.t.Add(d), ch: make(chan struct{})}
	c.asleep = append(c.asleep, s)
	c.awake--
	c.advance()
	c.mu.Unlock()
	select {
	case <-s.ch:
	case <-ctx.Done():
		c.mu.Lock()
		if i := slices.Index(c.asleep, s); i >= 0 {
			c.asleep = slices.Delete(c.asleep, i, i+1)
			c.awake++
		}
		c.mu.Unlock()
	}
	return ctx.Err()
}

// simBuild is when Apple gets each build where, by build number.
type simBuild struct{ visible, valid, ready time.Time }

// simApple is App Store Connect behind the real client: a rolling hourly allowance and builds
// that become ready at set times. Every request takes lat (an assumption, not a measurement).
type simApple struct {
	clk    *simClock
	lat    time.Duration
	limit  int
	others int // requests per hour by the key's other users

	mu     sync.Mutex
	builds map[string]simBuild
	at     []time.Time // every request
	looks  []time.Time // build lookups
	// answer, when set, may replace a response: a status other than 0, and headers.
	answer func(now time.Time, h http.Header) int
}

func (a *simApple) RoundTrip(r *http.Request) (*http.Response, error) {
	if err := a.clk.sleep(r.Context(), a.lat); err != nil {
		return nil, err
	}
	now, q := a.clk.now(), r.URL.Query()
	res := func(typ, id string, attrs map[string]any) []any {
		return []any{map[string]any{"type": typ, "id": id, "attributes": attrs}}
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.at = append(a.at, now)
	body := map[string]any{"data": []any{}}
	switch p := r.URL.Path; {
	case p == "/v1/builds":
		a.looks = append(a.looks, now)
		n := q.Get("filter[version]")
		b := a.builds[n]
		if b.visible.IsZero() || now.Before(b.visible) {
			break
		}
		st, beta := "PROCESSING", "PROCESSING"
		if !now.Before(b.valid) {
			st = "VALID"
		}
		if !now.Before(b.ready) {
			beta = "READY_FOR_BETA_TESTING"
		}
		body["data"] = res("builds", "b"+n, map[string]any{"version": n, "processingState": st, "buildAudienceType": "INTERNAL_ONLY"})
		body["included"] = res("buildBetaDetails", "b"+n, map[string]any{"internalBuildState": beta})
	case p == "/v1/betaGroups":
		body["data"] = res("betaGroups", "g1", map[string]any{"name": q.Get("filter[name]"), "isInternalGroup": true})
	case strings.HasSuffix(p, "/betaBuildLocalizations"):
		body["data"] = res("betaBuildLocalizations", "l1", map[string]any{"locale": "en-US"})
	case p == "/v1/betaTesters":
		body["data"] = res("betaTesters", "t1", map[string]any{"email": q.Get("filter[email]"), "state": "ACCEPTED"})
	}
	h := http.Header{}
	if a.limit > 0 {
		i, _ := slices.BinarySearchFunc(a.at, now.Add(-time.Hour), time.Time.Compare)
		h.Set("X-Rate-Limit", fmt.Sprintf("user-hour-lim:%d;user-hour-rem:%d;", a.limit, max(a.limit-a.others-(len(a.at)-i), 0)))
	}
	status := 0
	if a.answer != nil {
		status = a.answer(now, h)
	}
	if status == 0 {
		status = 200
	} else {
		body = map[string]any{"errors": []any{}}
	}
	b, _ := json.Marshal(body)
	return &http.Response{StatusCode: status, Header: h, Body: io.NopCloser(bytes.NewReader(b)), Request: r}, nil
}

type pollSim struct {
	t     *testing.T
	clk   *simClock
	apple *simApple
	st    *store.Store
	q     *queue.Queue
	tf    *Testflight
	mu    sync.Mutex
	n     int
}

var simKey = sync.OnceValue(func() []byte {
	k, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	der, _ := x509.MarshalPKCS8PrivateKey(k)
	return pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
})

func newPollSim(t *testing.T) *pollSim {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "eve.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	key := filepath.Join(dir, "k.p8")
	if err := os.WriteFile(key, simKey(), 0o600); err != nil {
		t.Fatal(err)
	}
	clk := &simClock{t: time.Unix(1_800_000_000, 0)}
	a := &simApple{clk: clk, lat: 300 * time.Millisecond, limit: 3500, builds: map[string]simBuild{}}
	c, err := asc.New(config.ASC{KeyID: "K", IssuerID: "I", KeyPath: key})
	if err != nil {
		t.Fatal(err)
	}
	c.BaseURL, c.HTTP, c.Now = "https://apple.test", &http.Client{Transport: a}, clk.now
	cfg := &config.Server{DataDir: dir, Apps: map[string]config.App{
		"driver": {BundleID: "x.driver", Testflight: config.TestflightConfig{Group: "Driver", Tester: "me@example.com"}},
	}}
	tf := NewTestflight(&Deps{Config: cfg, Store: st, ASC: c, Now: clk.now, Sleep: clk.sleep})
	q := queue.New(st, dir, map[api.Verb]queue.Pipeline{api.VerbTestflight: tf}, nil, nil)
	return &pollSim{t: t, clk: clk, apple: a, st: st, q: q, tf: tf}
}

// park makes a job whose build was just uploaded and that Apple has ready after proc.
func (s *pollSim) park(proc time.Duration) (store.Job, simBuild) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.n++
	j, _, err := s.st.CreateJob(context.Background(), store.Job{App: "driver", Verb: api.VerbTestflight, Request: api.JobRequest{App: "driver", Verb: api.VerbTestflight}})
	if err != nil {
		s.t.Fatal(err)
	}
	number, up := fmt.Sprint(1000+s.n), s.clk.now()
	if err := s.q.NewJobCtx(context.Background(), j).Park(api.StateProcessing, up.Add(s.tf.ProcessingDeadline), "uploaded", func(j *store.Job) {
		j.BuildVersion, j.BuildNumber, j.UploadIntent = "1.0", number, `{"appId":"app1"}`
	}); err != nil {
		s.t.Fatal(err)
	}
	b := simBuild{visible: up.Add(min(45*time.Second, proc/2)), valid: up.Add(proc - min(10*time.Second, proc/4)), ready: up.Add(proc)}
	s.apple.mu.Lock()
	s.apple.builds[number] = b
	s.apple.mu.Unlock()
	return s.job(j.ID), b
}

func (s *pollSim) job(id string) store.Job {
	j, err := s.st.Get(context.Background(), id)
	if err != nil {
		s.t.Error(err)
	}
	return j
}

func (s *pollSim) watch(ctx context.Context, j store.Job) {
	if err := s.tf.Watch(s.q.NewJobCtx(ctx, j)); err != nil {
		s.t.Error(err)
	}
}

// busiest is the most requests in any window of length d.
func busiest(at []time.Time, d time.Duration) int {
	most, from := 0, 0
	for i := range at {
		for at[i].Sub(at[from]) >= d {
			from++
		}
		most = max(most, i-from+1)
	}
	return most
}

// follow watches n jobs parked together, each ready after proc, and returns their delays from
// ready to succeeded.
func (s *pollSim) follow(n int, proc time.Duration) []time.Duration {
	s.t.Helper()
	lags := make([]time.Duration, n)
	s.clk.run(func() { // holds the clock until every job is parked
		for i := range n {
			j, b := s.park(proc)
			s.clk.run(func() {
				s.watch(context.Background(), j)
				lags[i] = s.clk.now().Sub(b.ready)
				if got := s.job(j.ID); got.State != api.StateSucceeded {
					s.t.Errorf("%s %+v", got.State, got.Result.Failure)
				}
			})
		}
	})
	s.clk.wg.Wait()
	return lags
}

func (s *pollSim) notes(id string) (n int) {
	evs, err := s.st.Events(context.Background(), id, 0)
	if err != nil {
		s.t.Fatal(err)
	}
	for _, e := range evs {
		if strings.Contains(e.Message, "lookup failed") {
			n++
		}
	}
	return n
}

// smallestGap is the shortest time between consecutive lookups from, to into the run.
func smallestGap(at []time.Time, from, to time.Duration) time.Duration {
	least := time.Duration(1 << 62)
	for i := 1; i < len(at); i++ {
		if d := at[i-1].Sub(at[0]); d >= from && d < to {
			least = min(least, at[i].Sub(at[i-1]))
		}
	}
	return least
}

func TestWatchNoticesReadySoonWithBudget(t *testing.T) {
	for _, proc := range []time.Duration{5 * time.Minute, 25 * time.Minute} {
		s := newPollSim(t)
		// Longest wait 15 s + 10 %, then five requests of 300 ms.
		if lag := s.follow(1, proc)[0]; lag > 19*time.Second {
			t.Errorf("ready after %v: noticed %v later", proc, lag)
		}
		if n := busiest(s.apple.at, time.Hour); n > 160 {
			t.Errorf("ready after %v: %d requests", proc, n)
		}
	}
}

func TestWatchKeepsConservativePaceWithoutBudget(t *testing.T) {
	for name, header := range map[string]string{
		"absent": "", "garbled": "user-hour-lim:many;user-hour-rem:;", "half": "user-hour-lim:3500;",
		"low": "user-hour-lim:3500;user-hour-rem:800;", "spent": "user-hour-lim:3500;user-hour-rem:0;",
	} {
		t.Run(name, func(t *testing.T) {
			s := newPollSim(t)
			s.apple.answer = func(_ time.Time, h http.Header) int { h.Set("X-Rate-Limit", header); return 0 }
			s.follow(1, 30*time.Minute)
			// Skip the first, randomly timed wait.
			if d := smallestGap(s.apple.looks, 31*time.Second, 9*time.Minute); d < 30*time.Second {
				t.Errorf("asked after %v in the first 10 minutes", d)
			}
			if d := smallestGap(s.apple.looks, 11*time.Minute, 29*time.Minute); d < 2*time.Minute {
				t.Errorf("asked after %v later on", d)
			}
		})
	}
}

func TestWatchSpeedsUpWhenBudgetRecovers(t *testing.T) {
	s := newPollSim(t)
	from := s.clk.now()
	s.apple.answer = func(now time.Time, h http.Header) int {
		if now.Sub(from) < 5*time.Minute {
			h.Set("X-Rate-Limit", "user-hour-lim:3500;user-hour-rem:100;")
		}
		return 0
	}
	s.follow(1, 9*time.Minute)
	if d := smallestGap(s.apple.looks, 31*time.Second, 4*time.Minute); d < 30*time.Second {
		t.Errorf("asked after %v while the budget was low", d)
	}
	if d := smallestGap(s.apple.looks, 6*time.Minute, 9*time.Minute); d > 12*time.Second {
		t.Errorf("still %v apart after the budget recovered", d)
	}
}

func TestWatchersShareOneBudgetAndSpreadOut(t *testing.T) {
	s := newPollSim(t)
	s.follow(5, 9*time.Minute)
	var steady []time.Time
	for _, at := range s.apple.looks {
		if d := at.Sub(s.apple.looks[0]); d > 2*time.Minute && d < 8*time.Minute {
			steady = append(steady, at)
		}
	}
	// A quarter of 3500 an hour is 14.6 a minute.
	if n := len(steady); n < 60 || n > 88 {
		t.Errorf("5 watchers made %d lookups in 6 minutes", n)
	}
	if n := busiest(steady, time.Second); n == 5 {
		t.Error("all watchers asked in the same second")
	}

	// Twenty are at the conservative pace: no more than before the budget was read.
	s = newPollSim(t)
	s.follow(20, 9*time.Minute)
	if n := busiest(s.apple.looks, time.Minute); n > 60 {
		t.Errorf("20 watchers made %d lookups in a minute", n)
	}
}

// One refusal holds every watcher back, for as long as Apple says or a minute, then longer.
func TestWatchersAllPauseOn429(t *testing.T) {
	for name, tc := range map[string]struct {
		retryAfter string
		pause      time.Duration
	}{"Retry-After": {"240", 4 * time.Minute}, "no Retry-After": {"", time.Minute}} {
		t.Run(name, func(t *testing.T) {
			s := newPollSim(t)
			from := s.clk.now()
			var refused time.Time
			s.apple.answer = func(now time.Time, h http.Header) int {
				if !refused.IsZero() || now.Sub(from) < 2*time.Minute {
					return 0
				}
				refused = now
				if tc.retryAfter != "" {
					h.Set("Retry-After", tc.retryAfter)
				}
				return http.StatusTooManyRequests
			}
			s.follow(5, 10*time.Minute)
			during := 0
			for _, at := range s.apple.looks {
				// Requests already on their way when the refusal came are fine.
				if d := at.Sub(refused); d > s.apple.lat && d < tc.pause {
					during++
				}
			}
			if refused.IsZero() || during != 0 {
				t.Errorf("%d lookups during the pause", during)
			}
		})
	}
}

func TestWatchBacksOffWhileRefused(t *testing.T) {
	s := newPollSim(t)
	from, refusals := s.clk.now(), 0
	s.apple.answer = func(now time.Time, _ http.Header) int {
		if now.Sub(from) > time.Hour {
			return 0
		}
		refusals++
		return http.StatusTooManyRequests
	}
	s.follow(5, 20*time.Minute)
	// 1, 2, 4 … minutes: a handful of rounds, not one per watcher and poll.
	if refusals > 20 {
		t.Errorf("%d requests while Apple refused them all", refusals)
	}
}

func TestWatchDeadlineDuringPause(t *testing.T) {
	s := newPollSim(t)
	s.tf.ProcessingDeadline = 10 * time.Minute
	s.apple.answer = func(_ time.Time, h http.Header) int {
		h.Set("Retry-After", "3600")
		return http.StatusTooManyRequests
	}
	j, _ := s.park(5 * time.Minute)
	s.clk.run(func() { s.watch(context.Background(), j) })
	s.clk.wg.Wait()
	got := s.job(j.ID)
	if got.State != api.StateFailed || got.Result.Failure.Class != "asc.processing_deadline" || s.clk.now().After(j.DeadlineAt.Add(5*time.Second)) {
		t.Errorf("%s %+v at %v, deadline %v", got.State, got.Result.Failure, s.clk.now(), j.DeadlineAt)
	}
}

func TestWatchRidesOutOutage(t *testing.T) {
	s := newPollSim(t)
	from, during := s.clk.now(), 0
	s.apple.answer = func(now time.Time, h http.Header) int {
		if d := now.Sub(from); d < 2*time.Minute || d > 12*time.Minute {
			return 0
		}
		during++
		h.Del("X-Rate-Limit")
		return http.StatusServiceUnavailable
	}
	j, b := s.park(8 * time.Minute)
	s.clk.run(func() { s.watch(context.Background(), j) })
	s.clk.wg.Wait()
	if got := s.job(j.ID); got.State != api.StateSucceeded {
		t.Fatalf("%s %+v", got.State, got.Result.Failure)
	}
	if n := s.notes(j.ID); n == 0 {
		t.Error("a 10-minute outage left no note")
	}
	if during > 25 { // four tries, then one every 30 s
		t.Errorf("%d requests during the outage", during)
	}
	if late := s.clk.now().Sub(b.ready.Add(4 * time.Minute)); late > 135*time.Second {
		t.Errorf("succeeded %v after Apple came back", late)
	}
}

func TestWatchDoesNotNoteABlip(t *testing.T) {
	s := newPollSim(t)
	n := 0
	s.apple.answer = func(time.Time, http.Header) int {
		if n++; n == 5 || n == 6 {
			return http.StatusBadGateway
		}
		return 0
	}
	j, _ := s.park(5 * time.Minute)
	s.clk.run(func() { s.watch(context.Background(), j) })
	s.clk.wg.Wait()
	if got := s.job(j.ID); got.State != api.StateSucceeded || s.notes(j.ID) != 0 {
		t.Errorf("%s with %d notes", got.State, s.notes(j.ID))
	}
}

// A shutdown leaves the job parked; the next server's watcher finishes it.
func TestWatchResumesAfterRestart(t *testing.T) {
	s := newPollSim(t)
	j, b := s.park(6 * time.Minute)
	ctx, cancel := context.WithCancel(context.Background())
	s.clk.run(func() {
		s.clk.run(func() { s.watch(ctx, j) })
		_ = s.clk.sleep(context.Background(), 3*time.Minute)
		cancel()
	})
	s.clk.wg.Wait()
	mid := s.job(j.ID)
	if mid.State != api.StateProcessing || !mid.DeadlineAt.Equal(j.DeadlineAt) {
		t.Fatalf("after shutdown: %s deadline %v, want %v", mid.State, mid.DeadlineAt, j.DeadlineAt)
	}
	s.tf = NewTestflight(s.tf.Deps)
	s.clk.run(func() { s.watch(context.Background(), mid) })
	s.clk.wg.Wait()
	if got := s.job(j.ID); got.State != api.StateSucceeded {
		t.Fatalf("%s %+v", got.State, got.Result.Failure)
	}
	if lag := s.clk.now().Sub(b.ready); lag > 14*time.Second {
		t.Errorf("noticed %v after ready", lag)
	}
}
