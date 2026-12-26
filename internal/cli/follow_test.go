package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/self-deprecated/eve/internal/api"
	"github.com/self-deprecated/eve/internal/client"
	"github.com/self-deprecated/eve/internal/config"
	"github.com/self-deprecated/eve/internal/faultnet"
	"github.com/self-deprecated/eve/internal/queue"
	"github.com/self-deprecated/eve/internal/server"
	"github.com/self-deprecated/eve/internal/store"
)

// fault is something a wait must hide.
type fault int

const (
	faultDrop fault = iota
	faultStall
	faultRestart
	faultKill
	faultSilence
	faultKinds
)

const faultSeeds = 7 // one per ending in runScript

// Whatever happens to the network and the server, `eve wait` prints what an undisturbed wait on
// the same job prints, every event once and in order, and exits with the same code.
func TestWaitUnderFaultsMatchesUndisturbedWait(t *testing.T) {
	t.Setenv("EVE_STATE_DIR", t.TempDir())
	var reconnects atomic.Int32
	t.Run("seed", func(t *testing.T) {
		for seed := range uint64(faultSeeds) {
			t.Run(fmt.Sprint(seed), func(t *testing.T) {
				t.Parallel()
				dir := t.TempDir()
				synctest.Test(t, func(t *testing.T) { reconnects.Add(waitUnderFaults(t, dir, seed)) })
			})
		}
	})
	t.Logf("%d reconnects", reconnects.Load())
	if reconnects.Load() < faultSeeds {
		t.Error("the faults did not bite")
	}
}

func waitUnderFaults(t *testing.T, dir string, seed uint64) int32 {
	ctx, cancel := context.WithTimeout(t.Context(), 24*time.Hour)
	defer cancel()
	st, err := store.Open(filepath.Join(dir, "eve.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	tok, err := st.CreateToken(ctx, "t", false)
	if err != nil {
		t.Fatal(err)
	}
	j, _, err := st.CreateJob(ctx, store.Job{App: "a", Verb: api.VerbCheck, Request: api.JobRequest{App: "a", Verb: api.VerbCheck}})
	if err != nil {
		t.Fatal(err)
	}
	q := queue.New(st, dir, nil, nil, nil)

	// start serves the job on n and returns the two ways to stop: as `eve serve` does on SIGTERM,
	// or at once.
	start := func(n *faultnet.Net) (stop, kill func()) {
		stopping := make(chan struct{})
		s := &server.Server{Config: &config.Server{DataDir: dir}, Store: st, Queue: q, Stopping: stopping}
		srv := &http.Server{Handler: s.Handler()}
		ln := n.Listen()
		go func() { _ = srv.Serve(ln) }()
		return func() {
			close(stopping)
			sctx, c := context.WithTimeout(ctx, 10*time.Second)
			defer c()
			_ = srv.Shutdown(sctx)
			_ = srv.Close()
		}, func() { _ = srv.Close() }
	}
	var good, bad faultnet.Net
	stopGood, _ := start(&good)
	stopBad, killBad := start(&bad)

	type outcome struct {
		out, progress string
		code          int
	}
	var waits sync.WaitGroup
	var reconnects atomic.Int32
	wait := func(n *faultnet.Net, o *outcome, args ...string) {
		waits.Go(func() {
			tr := &http.Transport{DialContext: n.Dial}
			defer tr.CloseIdleConnections()
			var out, progress bytes.Buffer
			root, env := Root("test")
			env.Out, env.Err = &out, &progress
			env.NewClient = func() (*client.Client, error) {
				c := client.New("http://eve", tok)
				c.HTTP = &http.Client{Transport: tr}
				return c, nil
			}
			root.SetArgs(append([]string{"wait", j.ID}, args...))
			err := root.ExecuteContext(ctx)
			var ee *ExitError
			if errors.As(err, &ee) {
				o.code = ee.Code
			} else if err != nil {
				t.Error(err)
			}
			o.out = out.String()
			for l := range strings.Lines(progress.String()) {
				if strings.HasPrefix(l, "eve: connection lost") {
					reconnects.Add(1)
				} else {
					o.progress += l
				}
			}
		})
	}
	var want, got, wantEvents, gotEvents outcome
	wait(&good, &want)
	wait(&good, &wantEvents, "--events")
	wait(&bad, &got)
	wait(&bad, &gotEvents, "--events")

	jobDone := make(chan struct{})
	go func() {
		defer close(jobDone)
		runScript(t, rand.New(rand.NewPCG(seed, 1)), q.NewJobCtx(ctx, j), seed)
	}()
	waited := make(chan struct{})
	go func() { waits.Wait(); close(waited) }()

	rng := rand.New(rand.NewPCG(seed, 2))
	for {
		select {
		case <-waited:
			<-jobDone
			stopGood()
			stopBad()
			if want.code != wantEvents.code || !strings.Contains(wantEvents.out, " result ") {
				t.Fatalf("undisturbed waits: %+v %+v", want, wantEvents)
			}
			if got != want {
				t.Errorf("wait:\n%+v\nundisturbed:\n%+v", got, want)
			}
			if gotEvents != wantEvents {
				t.Errorf("wait --events:\n%+v\nundisturbed:\n%+v", gotEvents, wantEvents)
			}
			return reconnects.Load()
		case <-time.After(pause(rng)):
		}
		switch fault(rng.IntN(int(faultKinds))) {
		case faultDrop:
			bad.Drop()
		case faultSilence:
			bad.Silence()
		case faultStall:
			bad.Hold()
			time.Sleep(pause(rng))
			bad.Release()
		case faultRestart:
			stopBad()
			time.Sleep(pause(rng))
			stopBad, killBad = start(&bad)
		case faultKill:
			killBad()
			time.Sleep(pause(rng))
			stopBad, killBad = start(&bad)
		}
	}
}

// pause is nothing, milliseconds, seconds or minutes, with equal odds.
func pause(rng *rand.Rand) time.Duration {
	switch rng.IntN(4) {
	case 0:
		return 0
	case 1:
		return time.Duration(rng.Int64N(int64(100 * time.Millisecond)))
	case 2:
		return time.Duration(rng.Int64N(int64(20 * time.Second)))
	}
	return time.Duration(rng.Int64N(int64(3 * time.Minute)))
}

// runScript takes the job through random phases and messages to one of the endings.
func runScript(t *testing.T, rng *rand.Rand, jc *queue.JobCtx, seed uint64) {
	phases := []api.State{api.StatePreparing, api.StateBuilding, api.StateTesting, api.StateArchiving}
	for i := range 25 {
		time.Sleep(pause(rng))
		if rng.IntN(2) == 0 {
			jc.Note(fmt.Sprintf("message %d", i))
		} else if err := jc.Enter(phases[rng.IntN(len(phases))], fmt.Sprintf("step %d", i)); err != nil {
			t.Error(err)
		}
	}
	endings := []func() error{
		func() error { return jc.Succeed("done", nil) },
		func() error { return jc.Fail("test.failed", "a test failed", "", nil) },
		func() error { return jc.Fail("asc.rejected", "refused", "", nil, api.StateRejected) },
		func() error { return jc.Fail("device.unavailable", "away", "", nil, api.StateUnavailable) },
		func() error { return jc.Fail("cancelled", "cancelled", "", nil, api.StateCancelled) },
		func() error { return jc.NeedsHuman(api.HumanConnectPhone, "away", "", nil) },
		func() error {
			return jc.Park(api.StateAwaitingConfirmation, time.Now().Add(48*time.Hour), "size guard", nil)
		},
	}
	if err := endings[seed%uint64(len(endings))](); err != nil {
		t.Error(err)
	}
}
