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
	"testing/synctest"
	"time"

	"github.com/self-deprecated/eve/internal/api"
	"github.com/self-deprecated/eve/internal/asc"
	"github.com/self-deprecated/eve/internal/config"
	"github.com/self-deprecated/eve/internal/queue"
	"github.com/self-deprecated/eve/internal/store"
)

// simApple is App Store Connect behind the real client, on synctest's clock: a rolling hourly
// allowance, and builds that become ready at set times.
type simApple struct {
	lat    time.Duration
	limit  int                                   // 0 sends no X-Rate-Limit
	answer func(at time.Time, h http.Header) int // when set, may replace a response

	mu    sync.Mutex
	ready map[string]time.Time // by build number
	at    []time.Time          // every request
}

func (a *simApple) RoundTrip(r *http.Request) (*http.Response, error) {
	time.Sleep(a.lat)
	now, q := time.Now(), r.URL.Query()
	a.mu.Lock()
	defer a.mu.Unlock()
	a.at = append(a.at, now)
	res := func(typ string, attrs map[string]any) []any {
		return []any{map[string]any{"type": typ, "id": "x", "attributes": attrs}}
	}
	body := map[string]any{"data": []any{}}
	switch p := r.URL.Path; {
	case p == "/v1/builds":
		n := q.Get("filter[version]")
		st, beta := "PROCESSING", "PROCESSING"
		if !now.Before(a.ready[n]) {
			st, beta = "VALID", "READY_FOR_BETA_TESTING"
		}
		body["data"] = res("builds", map[string]any{"version": n, "processingState": st, "buildAudienceType": "INTERNAL_ONLY"})
		body["included"] = res("buildBetaDetails", map[string]any{"internalBuildState": beta})
	case p == "/v1/betaGroups":
		body["data"] = res("betaGroups", map[string]any{"name": q.Get("filter[name]"), "isInternalGroup": true})
	case strings.HasSuffix(p, "/betaBuildLocalizations"):
		body["data"] = res("betaBuildLocalizations", map[string]any{"locale": "en-US"})
	}
	h := http.Header{}
	if a.limit > 0 {
		used := len(a.at) - slices.IndexFunc(a.at, func(t time.Time) bool { return now.Sub(t) < time.Hour })
		h.Set("X-Rate-Limit", fmt.Sprintf("user-hour-lim:%d;user-hour-rem:%d;", a.limit, max(a.limit-used, 0)))
	}
	status := 0
	if a.answer != nil {
		status = a.answer(now, h)
	}
	if status == 0 {
		status = 200
	}
	b, _ := json.Marshal(body)
	return &http.Response{StatusCode: status, Header: h, Body: io.NopCloser(bytes.NewReader(b)), Request: r}, nil
}

type pollSim struct {
	t     *testing.T
	apple *simApple
	st    *store.Store
	q     *queue.Queue
	tf    *Testflight
}

func newPollSim(t *testing.T) *pollSim {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "eve.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	k, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	der, _ := x509.MarshalPKCS8PrivateKey(k)
	key := filepath.Join(dir, "k.p8")
	if err := os.WriteFile(key, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := asc.New(config.ASC{KeyID: "K", IssuerID: "I", KeyPath: key})
	if err != nil {
		t.Fatal(err)
	}
	a := &simApple{lat: 300 * time.Millisecond, limit: 3500, ready: map[string]time.Time{}}
	c.BaseURL, c.HTTP = "https://apple.test", &http.Client{Transport: a}
	cfg := &config.Server{DataDir: dir, Apps: map[string]config.App{
		"driver": {BundleID: "x.driver", Testflight: config.TestflightConfig{Group: "Driver"}},
	}}
	tf := NewTestflight(&Deps{Config: cfg, Store: st, ASC: c})
	return &pollSim{t: t, apple: a, st: st, tf: tf, q: queue.New(st, dir, nil, nil, nil)}
}

// park makes a job whose build Apple has ready after proc.
func (s *pollSim) park(proc time.Duration) store.Job {
	s.t.Helper()
	ctx := context.Background()
	j, _, err := s.st.CreateJob(ctx, store.Job{App: "driver", Verb: api.VerbTestflight, Request: api.JobRequest{App: "driver", Verb: api.VerbTestflight}})
	if err != nil {
		s.t.Fatal(err)
	}
	if err := s.q.NewJobCtx(ctx, j).Park(api.StateProcessing, time.Now().Add(s.tf.ProcessingDeadline), "uploaded", func(k *store.Job) {
		k.BuildVersion, k.BuildNumber, k.UploadIntent = "1.0", j.ID, `{"appId":"app1"}`
	}); err != nil {
		s.t.Fatal(err)
	}
	s.apple.mu.Lock()
	s.apple.ready[j.ID] = time.Now().Add(proc)
	s.apple.mu.Unlock()
	return s.job(j.ID)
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

type polled struct {
	state api.State
	took  time.Duration // from parked to ended
	notes int
}

// poll follows builds that are ready after procs, all parked at once. Without a limit in the
// header there are only the regular polls.
func poll(t *testing.T, limit int, answer func(at time.Duration, h http.Header) int, procs ...time.Duration) (jobs []polled, requests []time.Duration) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		s, start := newPollSim(t), time.Now()
		s.apple.limit = limit
		s.tf.ProcessingDeadline = time.Hour
		if answer != nil {
			s.apple.answer = func(at time.Time, h http.Header) int { return answer(at.Sub(start), h) }
		}
		jobs = make([]polled, len(procs))
		var wg sync.WaitGroup
		for i, p := range procs {
			j := s.park(p)
			wg.Go(func() {
				s.watch(context.Background(), j)
				jobs[i].took = time.Since(start)
				jobs[i].state = s.job(j.ID).State
				evs, _ := s.st.Events(context.Background(), j.ID, 0)
				for _, e := range evs {
					if strings.Contains(e.Message, "lookup failed") {
						jobs[i].notes++
					}
				}
			})
		}
		wg.Wait()
		for _, at := range s.apple.at {
			requests = append(requests, at.Sub(start))
		}
	})
	return jobs, requests
}

func spread(n int, from, step time.Duration) (procs []time.Duration) {
	for i := range n {
		procs = append(procs, from+time.Duration(i)*step)
	}
	return procs
}

// noLater fails unless every job ends as it does with only the regular polls, and no later.
func noLater(t *testing.T, got, regular []polled) {
	t.Helper()
	for i, g := range got {
		if r := regular[i]; g.state != r.state || g.took > r.took || g.notes > r.notes {
			t.Errorf("job %d: %+v, with only regular polls %+v", i, g, r)
		}
	}
}

func TestEarlyLooks(t *testing.T) {
	for _, n := range []int{1, 20} {
		procs := spread(n, 5*time.Minute+7*time.Second, 77*time.Second)
		got, asked := poll(t, 3500, nil, procs...)
		regular, before := poll(t, 0, nil, procs...)
		noLater(t, got, regular)
		// One early look per twenty requests of the limit.
		if extra := len(asked) - len(before); extra <= 0 || extra > 175 {
			t.Errorf("%d jobs: %d early looks within an hour", n, extra)
		}
	}
	for _, proc := range spread(4, 4*time.Minute, 431*time.Second) {
		if got, _ := poll(t, 3500, nil, proc); got[0].took-proc > 25*time.Second {
			t.Errorf("ready after %v, noticed %v later", proc, got[0].took-proc)
		}
	}
}

// Without a readable allowance, or with less than half of it left, nothing changes.
func TestNoEarlyLooksWithoutAllowance(t *testing.T) {
	procs := spread(3, 5*time.Minute, 7*time.Minute)
	regular, want := poll(t, 0, nil, procs...)
	for _, header := range []string{"garbled", "user-hour-lim:3500;user-hour-rem:1749;", "user-hour-lim:3500;user-hour-rem:0;"} {
		got, asked := poll(t, 3500, func(_ time.Duration, h http.Header) int {
			h.Set("X-Rate-Limit", header)
			return 0
		}, procs...)
		noLater(t, got, regular)
		if len(asked) != len(want) {
			t.Errorf("%q: %d requests, want %d", header, len(asked), len(want))
		}
	}
	// It picks up again once there is allowance.
	_, asked := poll(t, 3500, func(at time.Duration, h http.Header) int {
		if at < 5*time.Minute {
			h.Set("X-Rate-Limit", "user-hour-lim:3500;user-hour-rem:9;")
		}
		return 0
	}, procs...)
	if len(asked) <= len(want) {
		t.Error("no early looks after the allowance recovered")
	}
}

// Refusals and outages cost what they did before, whatever moment they come at.
func TestEarlyLooksDuringTrouble(t *testing.T) {
	procs := spread(4, 4*time.Minute, 4*time.Minute)
	for name, tc := range map[string]struct {
		status int
		after  string
		length time.Duration
	}{
		"429 with Retry-After": {429, "90", time.Minute},
		"429":                  {429, "", 4 * time.Minute},
		"brief 429":            {429, "", 3 * time.Second},
		"brief 502":            {502, "", 3 * time.Second},
		"down for 10 minutes":  {503, "", 10 * time.Minute},
		"down past deadline":   {503, "", 2 * time.Hour},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			for _, from := range spread(2, 3*time.Minute, 17*time.Second) {
				trouble := func(at time.Duration, h http.Header) int {
					if at < from || at > from+tc.length {
						return 0
					}
					if tc.after != "" {
						h.Set("Retry-After", tc.after)
					}
					return tc.status
				}
				got, _ := poll(t, 3500, trouble, procs...)
				regular, _ := poll(t, 0, trouble, procs...)
				noLater(t, got, regular)
			}
		})
	}
}

// A shutdown between looks leaves the job parked; the next server's watcher finishes it.
func TestEarlyLooksResumeAfterRestart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, start := newPollSim(t), time.Now()
		j := s.park(6 * time.Minute)
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		defer cancel()
		s.watch(ctx, j)
		if got := s.job(j.ID); got.State != api.StateProcessing || time.Since(start) != 3*time.Minute {
			t.Fatalf("%s after %v", got.State, time.Since(start))
		}
		s.tf = NewTestflight(s.tf.Deps)
		s.watch(context.Background(), s.job(j.ID))
		if got := s.job(j.ID); got.State != api.StateSucceeded || time.Since(start) > 6*time.Minute+15*time.Second {
			t.Errorf("%s after %v", got.State, time.Since(start))
		}
	})
}
