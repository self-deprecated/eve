package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/self-deprecated/eve/internal/api"
	"github.com/self-deprecated/eve/internal/client"
	"github.com/self-deprecated/eve/internal/ledger"
)

// pendingJobs records n submitted jobs, j00 to j<n-1>, in a fresh ledger.
func pendingJobs(t *testing.T, server string, n int) {
	t.Helper()
	t.Setenv("EVE_STATE_DIR", t.TempDir())
	es := make([]ledger.Entry, n)
	for i := range es {
		es[i] = ledger.Entry{
			Server: server, Key: fmt.Sprintf("k%02d", i), ID: fmt.Sprintf("j%02d", i), App: "driver", Verb: api.VerbCheck,
			Submitted: time.Now().Add(time.Duration(i) * time.Second),
		}
	}
	b, _ := json.Marshal(es)
	if err := os.WriteFile(ledger.Default().Path, b, 0o600); err != nil {
		t.Fatal(err)
	}
}

func runPending(ctx context.Context, server string, out io.Writer, args ...string) error {
	root, env := Root("test")
	env.Out, env.Err = out, io.Discard
	env.NewClient = func() (*client.Client, error) { return client.New(server, "tok"), nil }
	root.SetArgs(append([]string{"pending"}, args...))
	return root.ExecuteContext(ctx)
}

// uncollected is the ids still pending, space separated.
func uncollected(t *testing.T) string {
	t.Helper()
	es, err := ledger.Default().Pending()
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, e := range es {
		ids = append(ids, e.ID)
	}
	return strings.Join(ids, " ")
}

func jobServer(t *testing.T, h func(w http.ResponseWriter, r *http.Request, id string)) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h(w, r, strings.TrimPrefix(r.URL.Path, "/v1/jobs/"))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func succeeded(w http.ResponseWriter, id string) {
	_ = json.NewEncoder(w).Encode(api.Result{ID: id, App: "driver", Verb: api.VerbCheck, Outcome: api.StateSucceeded})
}

// countingWriter records each version of the ledger it sees, at every write to stdout and look.
// Versions stay open so that no inode is reused.
type countingWriter struct {
	bytes.Buffer
	t        *testing.T
	versions []*os.File
}

func (w *countingWriter) look() {
	f, err := os.Open(ledger.Default().Path)
	if err != nil {
		w.t.Fatal(err)
	}
	w.t.Cleanup(func() { _ = f.Close() })
	now, _ := f.Stat()
	if n := len(w.versions); n > 0 {
		if was, _ := w.versions[n-1].Stat(); os.SameFile(was, now) {
			return
		}
	}
	w.versions = append(w.versions, f)
}

func (w *countingWriter) Write(p []byte) (int, error) {
	w.look()
	return w.Buffer.Write(p)
}

func TestPendingAsksTogetherAndCollectsInOneWrite(t *testing.T) {
	for _, args := range [][]string{nil, {"--json"}, {"--peek"}} {
		t.Run(strings.Join(args, ""), func(t *testing.T) {
			var running, most, requests atomic.Int32
			srv := jobServer(t, func(w http.ResponseWriter, _ *http.Request, id string) {
				requests.Add(1)
				n := running.Add(1)
				defer running.Add(-1)
				for m := most.Load(); n > m && !most.CompareAndSwap(m, n); m = most.Load() {
				}
				// Later jobs answer first.
				time.Sleep(time.Duration('9'-id[len(id)-1]) * 5 * time.Millisecond)
				switch id {
				case "j03":
					http.Error(w, "no such job", http.StatusNotFound)
				case "j05":
					http.Error(w, "broken", http.StatusInternalServerError)
				default:
					succeeded(w, id)
				}
			})
			pendingJobs(t, srv.URL, 20)
			out := &countingWriter{t: t}
			out.look()
			if err := runPending(t.Context(), srv.URL, out, args...); err != nil {
				t.Fatal(err)
			}
			out.look()
			last := -1
			for i := range 20 {
				at := strings.Index(out.String(), fmt.Sprintf("j%02d", i))
				if at <= last {
					t.Fatalf("j%02d is missing or out of order:\n%s", i, out.String())
				}
				last = at
			}
			if n := most.Load(); n < 2 || n > pendingRequests || requests.Load() != 20 {
				t.Errorf("%d requests, at most %d at once", requests.Load(), n)
			}
			left, writes := "j05", 1
			if len(args) > 0 && args[0] == "--peek" {
				left, writes = uncollected(t), 0
				if strings.Count(left, "j") != 20 {
					t.Errorf("--peek collected: %s left", left)
				}
			}
			if got := uncollected(t); got != left {
				t.Errorf("uncollected %q, want %q", got, left)
			}
			if got := len(out.versions) - 1; got != writes {
				t.Errorf("%d ledger writes, want %d", got, writes)
			}
		})
	}
}

// fullAfter fails every write after the first n.
type fullAfter struct{ n int }

func (w *fullAfter) Write(p []byte) (int, error) {
	if w.n--; w.n < 0 {
		return 0, errors.New("stdout closed")
	}
	return len(p), nil
}

func TestPendingCollectsOnlyWhatWasPrinted(t *testing.T) {
	srv := jobServer(t, func(w http.ResponseWriter, _ *http.Request, id string) {
		if id == "j01" || id == "j04" {
			http.Error(w, "no such job", http.StatusNotFound)
			return
		}
		succeeded(w, id)
	})
	pendingJobs(t, srv.URL, 5)
	if err := runPending(t.Context(), srv.URL, &fullAfter{n: 3}); err == nil {
		t.Error("the failed write was not reported")
	}
	if got := uncollected(t); got != "j03 j04" {
		t.Errorf("uncollected %q, want the two not printed", got)
	}
	if err := runPending(t.Context(), srv.URL, &fullAfter{}, "--json"); err == nil {
		t.Error("the failed write was not reported")
	}
	if got := uncollected(t); got != "j03 j04" {
		t.Errorf("uncollected %q after a failed --json write", got)
	}
}

// An entry another eve collected, and one it added, while this one was asking are kept as they are.
func TestPendingKeepsOtherProcessesChanges(t *testing.T) {
	var srv *httptest.Server
	srv = jobServer(t, func(w http.ResponseWriter, _ *http.Request, id string) {
		if id == "j01" {
			lg := ledger.Default()
			_ = lg.Collect(srv.URL, id, api.StateFailed)
			_ = lg.Intend(ledger.Entry{Server: srv.URL, Key: "new"})
			_ = lg.Resolve(srv.URL, "new", "j99")
		}
		succeeded(w, id)
	})
	pendingJobs(t, srv.URL, 3)
	if err := runPending(t.Context(), srv.URL, io.Discard); err != nil {
		t.Fatal(err)
	}
	if got := uncollected(t); got != "j99" {
		t.Errorf("uncollected %q, want the new job", got)
	}
	b, err := os.ReadFile(ledger.Default().Path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"outcome": "failed"`) {
		t.Errorf("the other process's outcome was overwritten:\n%s", b)
	}
}

func TestPendingGivesUpOnADeadServer(t *testing.T) {
	var requests atomic.Int32
	srv := jobServer(t, func(http.ResponseWriter, *http.Request, string) {
		requests.Add(1)
		panic(http.ErrAbortHandler) // drops the connection without an answer
	})
	pendingJobs(t, srv.URL, 50)
	var out bytes.Buffer
	if err := runPending(t.Context(), srv.URL, &out); err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(out.String(), "eve server unreachable"); n != 50 {
		t.Errorf("%d of 50 jobs reported unreachable:\n%s", n, out.String())
	}
	if n := requests.Load(); n >= 2*pendingRequests {
		t.Errorf("%d requests to a dead server", n)
	}
	if n := len(strings.Fields(uncollected(t))); n != 50 {
		t.Errorf("%d jobs left uncollected, want 50", n)
	}
}

func TestPendingInterruptedKeepsWhatItDidNotGet(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	srv := jobServer(t, func(w http.ResponseWriter, r *http.Request, id string) {
		if id == "j00" {
			succeeded(w, id)
			return
		}
		time.AfterFunc(200*time.Millisecond, cancel)
		<-r.Context().Done()
	})
	pendingJobs(t, srv.URL, 20)
	if err := runPending(ctx, srv.URL, io.Discard); err != nil {
		t.Fatal(err)
	}
	if got := strings.Fields(uncollected(t)); len(got) != 19 || got[0] != "j01" {
		t.Errorf("uncollected %v, want all but j00", got)
	}
}
