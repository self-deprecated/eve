package pipeline

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/self-deprecated/eve/internal/api"
	"github.com/self-deprecated/eve/internal/asc"
	"github.com/self-deprecated/eve/internal/classify"
	"github.com/self-deprecated/eve/internal/config"
	"github.com/self-deprecated/eve/internal/redact"
	"github.com/self-deprecated/eve/internal/run"
	"github.com/self-deprecated/eve/internal/store"
)

// These tests run deliveries that fail in every way we know, with the real App Store Connect
// client and classifier, on a virtual clock. exportLogs holds what xcodebuild really printed.
const exportLogs = "../xcode/testdata/exports"

// export is one scripted run of xcodebuild -exportArchive.
type export struct {
	fixture string // directory under exportLogs
	console string // instead of the fixture's, or added to it
	log     string // added to the distribution log
	takes   time.Duration
	exit    int
	lands   time.Duration // if set, the upload lands and Apple shows it this long after the export
	refused bool          // Apple shows the upload as failed
	old     bool          // the distribution log is from before the export
	gone    bool          // the distribution log was removed
}

// apple is App Store Connect: it knows the uploads that landed and counts requests.
type apple struct {
	requests  int
	landed    []time.Time // when each landed upload becomes visible
	refused   bool
	downFrom  time.Time
	downUntil time.Time
}

func (a *apple) RoundTrip(r *http.Request) (*http.Response, error) {
	a.requests++
	time.Sleep(300 * time.Millisecond)
	now := time.Now()
	if !now.Before(a.downFrom) && now.Before(a.downUntil) {
		return nil, &os.SyscallError{Syscall: "connect", Err: syscall.ENETUNREACH}
	}
	body := `{"data":[]}`
	seen := len(a.landed) > 0 && !now.Before(a.landed[0])
	switch {
	case strings.HasSuffix(r.URL.Path, "/builds") && seen:
		body = fmt.Sprintf(`{"data":[{"type":"builds","id":"b1","attributes":{"version":%q,"processingState":"PROCESSING"}}]}`, r.URL.Query().Get("filter[version]"))
	case strings.HasSuffix(r.URL.Path, "/buildUploads") && a.refused:
		body = `{"data":[{"type":"buildUploads","id":"u1","attributes":{"state":{"state":"FAILED","errors":[{"code":"90000","description":"refused"}]}}}]}`
	}
	return &http.Response{
		StatusCode: 200, Status: "200 OK", Header: http.Header{"Content-Type": {"application/json"}},
		Body: io.NopCloser(strings.NewReader(body)), Request: r,
	}, nil
}

type realClassifier struct{}

func (realClassifier) Classify(phase api.State, log []byte, exit int, facts map[string]string) (*api.Failure, *api.Human) {
	v := classify.Diagnose(classify.Input{Phase: phase, Log: log, ExitCode: exit, Context: facts})
	return v.Failure, v.Human
}

func (realClassifier) IsDuplicateUpload(log []byte) bool { return classify.IsDuplicateUpload(log) }

// appSecret is a job's secret that also turns up in the path of the distribution log.
const appSecret = "Kiosk App"

func tmpDir(env []string) string {
	for _, kv := range env {
		if dir, ok := strings.CutPrefix(kv, "TMPDIR="); ok {
			return dir
		}
	}
	return ""
}

// deliveryRunner answers like Apple's tools, taking time and dying with its context.
type deliveryRunner struct {
	t       *testing.T
	sim     *xcodeSim
	apple   *apple
	scripts []export // one per attempt; the last repeats
	exports int
	uploads int // how many times a build was handed to Apple
}

var bundlePath = regexp.MustCompile(`"[^"\n]*\.xcdistributionlogs"`)

func (d *deliveryRunner) Run(ctx context.Context, c run.Cmd) (run.Result, error) {
	exporting := len(c.Args) > 0 && c.Args[0] == "-exportArchive"
	if !exporting {
		if len(c.Args) > 0 && c.Args[0] == "archive" {
			time.Sleep(200 * time.Second)
		}
		out, code, err := d.sim.handle(c)
		if c.Stdout != nil {
			_, _ = io.WriteString(c.Stdout, out)
		}
		return run.Result{ExitCode: code}, err
	}
	s := d.scripts[min(d.exports, len(d.scripts)-1)]
	d.exports++
	if s.lands > 0 && len(d.apple.landed) > 0 {
		// Apple refuses the same build number twice.
		s = export{console: "ERROR ITMS-90189: Redundant Binary Upload\n** EXPORT FAILED **\n", exit: 70, takes: s.takes}
		d.uploads++
	} else if s.lands > 0 {
		d.uploads++
		d.apple.landed = append(d.apple.landed, time.Now().Add(s.takes+s.lands))
	}
	d.apple.refused = s.refused
	console := s.console
	if s.fixture != "" {
		b, err := os.ReadFile(filepath.Join(exportLogs, s.fixture, "console.log"))
		if err != nil {
			d.t.Error(err)
		}
		verbose, err := os.ReadFile(filepath.Join(exportLogs, s.fixture, "IDEDistribution.verbose.log"))
		if err != nil {
			d.t.Error(err)
		}
		// Under the job's TMPDIR, which is under the home directory: redaction rewrites this path.
		bundle := filepath.Join(tmpDir(c.Env), fmt.Sprintf("%s me@example.com-%d.xcdistributionlogs", appSecret, d.exports))
		file := filepath.Join(bundle, "IDEDistribution.verbose.log")
		if err := errors.Join(os.MkdirAll(bundle, 0o755),
			os.WriteFile(file, append(verbose, s.log...), 0o644)); err != nil {
			d.t.Error(err)
		}
		if s.old {
			_ = os.Chtimes(file, time.Time{}, time.Now().Add(-time.Hour))
		}
		if s.gone {
			_ = os.RemoveAll(bundle)
		}
		console += string(bundlePath.ReplaceAll(b, []byte(`"`+bundle+`"`)))
	}
	select {
	case <-time.After(s.takes):
	case <-ctx.Done():
		return run.Result{ExitCode: -1}, ctx.Err()
	}
	_, _ = io.WriteString(c.Stdout, console)
	return run.Result{ExitCode: s.exit}, nil
}

// delivered is how a delivery went.
type delivered struct {
	state    api.State
	class    string
	after    time.Duration // from the first export's end until the slot was free
	slot     time.Duration
	requests int // to Apple, after the first export
	exports  int
	uploads  int
}

func (d delivered) String() string {
	return fmt.Sprintf("%-10s %-24s after=%-6s slot=%-6s requests=%-3d exports=%d uploads=%d",
		d.state, d.class, d.after.Round(time.Second), d.slot.Round(time.Second), d.requests, d.exports, d.uploads)
}

// deliverWith runs one job through scripts. tweak, if any, may break things once the first
// export has started; stopAfter restarts the server that long after it did.
func deliverWith(t *testing.T, scripts []export, tweak func(*apple), stopAfter time.Duration) (res delivered) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, _ := x509.MarshalPKCS8PrivateKey(key)
	keyPath := filepath.Join(t.TempDir(), "key.p8")
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t, SizeVerdict{})
		client, err := asc.New(config.ASC{KeyID: "KEY1234567", KeyPath: keyPath})
		if err != nil {
			t.Fatal(err)
		}
		a := &apple{}
		client.HTTP = &http.Client{Transport: a}
		r := &deliveryRunner{t: t, sim: h.sim, apple: a, scripts: scripts}
		h.tf.ASC, h.tf.Runner, h.tf.Classifier = client, r, realClassifier{}
		h.tf.ReconcileWindow, h.tf.ReconcileInterval = 10*time.Minute, 30*time.Second
		// As in production (cli.assemble), with the data directory under the home directory.
		home := filepath.Dir(h.q.DataDir)
		h.tf.RedactLog = func(w io.Writer, secrets []string) io.WriteCloser {
			return redact.New(redact.Options{Home: home, Secrets: append(secrets, appSecret)}).Writer(w)
		}
		app := h.tf.Config.Apps["driver"]
		app.ASCAppID = "app-1"
		h.tf.Config.Apps["driver"] = app

		j := h.submit(t, api.JobOptions{BuildNumber: "42"})
		began := time.Now()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		exportAt := began.Add(200 * time.Second)
		exportEnd := exportAt.Add(scripts[0].takes)
		before := 0
		go func() {
			select {
			case <-time.After(time.Until(exportAt) + 2*time.Second): // the lookup before it takes 300 ms
			case <-ctx.Done():
				return
			}
			before = a.requests
			if tweak != nil {
				tweak(a)
			}
			if stopAfter > 0 {
				time.Sleep(stopAfter)
				cancel()
			}
		}()
		h.q.Exec(ctx, j)
		if stopAfter > 0 {
			// 4242 is the fake process group: don't let Recover look for it.
			_, _ = h.st.Update(t.Context(), j.ID, func(j *store.Job) { j.Pgid = 0 })
			if err := h.q.Recover(t.Context()); err != nil {
				t.Fatal(err)
			}
			h.q.Exec(t.Context(), h.get(t, j.ID))
		}
		got := h.get(t, j.ID)
		if b, err := os.ReadFile(filepath.Join(h.q.DataDir, "jobs", j.ID, "logs", "delivery.log")); err != nil || bytes.Contains(b, []byte(home)) || bytes.Contains(b, []byte(appSecret)) {
			t.Errorf("the stored log is not redacted (%v): %s", err, b)
		}
		res = delivered{
			state: got.State, after: time.Since(exportEnd), slot: time.Since(began),
			requests: a.requests - before, exports: r.exports, uploads: r.uploads,
		}
		if got.Result.Failure != nil {
			res.class = got.Result.Failure.Class
			if len(bytes.TrimSpace([]byte(strings.Join(got.Result.Failure.Excerpt, "")))) == 0 {
				t.Errorf("no excerpt: %+v", got.Result.Failure)
			}
		}
	})
	return res
}

const (
	uploading = "2026-12-26 08:53:20.000 xcodebuild[1:1] Starting upload\n2026-12-26 08:53:22.000 xcodebuild[1:1] Progress 0 %: Uploading to App Store Connect…\n"
	failed    = "** EXPORT FAILED **\n"
	offline   = "error: exportArchive The Internet connection appears to be offline.\n"
)

// Xcode's own log proves these failed before the upload: they are reported at once.
func TestExportThatNeverUploadedFailsAtOnce(t *testing.T) {
	for _, name := range []string{"no-profiles", "missing-profile", "no-team", "empty-team", "nothing-to-sign"} {
		t.Run(name, func(t *testing.T) {
			got := deliverWith(t, []export{{fixture: name, exit: 70, takes: 10 * time.Second}}, nil, 0)
			t.Log(got)
			if got.state != api.StateFailed || got.exports != 1 || got.after > 5*time.Second || got.requests > 2 {
				t.Fatalf("want one export, one look at Apple and a failure at once: %s", got)
			}
		})
	}
}

// Everything else may have reached Apple, or may work the next time: eve asks for the whole
// window, exports once more, and never uploads twice or loses an upload that landed.
func TestAmbiguousDeliveriesStillReconcile(t *testing.T) {
	const takes = 10 * time.Second
	ok := export{console: uploading + "** EXPORT SUCCEEDED **\n", takes: takes, lands: time.Minute}
	cases := map[string]struct {
		scripts   []export
		tweak     func(*apple)
		stopAfter time.Duration
		state     api.State
		exports   int
		uploads   int
		after     time.Duration // at least
	}{
		"no evidence": {
			scripts: []export{{console: "error: exportArchive Something new\n" + failed, exit: 70, takes: takes}},
			state:   api.StateFailed, exports: 2, after: 20 * time.Minute,
		},
		"log from an earlier export": {
			scripts: []export{{fixture: "missing-profile", exit: 70, takes: takes, old: true}},
			state:   api.StateFailed, exports: 2, after: 20 * time.Minute,
		},
		"log gone": {
			scripts: []export{{fixture: "missing-profile", exit: 70, takes: takes, gone: true}},
			state:   api.StateFailed, exports: 2, after: 20 * time.Minute,
		},
		"no failed step named": {
			scripts: []export{{fixture: "bad-method", exit: 70, takes: takes}},
			state:   api.StateFailed, exports: 2, after: 20 * time.Minute,
		},
		"network drop before the upload": {
			scripts: []export{{
				fixture: "no-profiles", exit: 70, takes: takes,
				log: "2026-12-26 08:53:19 +0000 [MT] Request failed: Error Domain=NSURLErrorDomain Code=-1009 \"offline\"\n",
			}, ok},
			state: api.StateProcessing, exports: 2, uploads: 1, after: 10 * time.Minute,
		},
		"network drop during the upload": {
			scripts: []export{{console: uploading + offline + failed, exit: 70, takes: takes}, ok},
			state:   api.StateProcessing, exports: 2, uploads: 1, after: 10 * time.Minute,
		},
		"network drop after the upload": {
			scripts: []export{{console: uploading + offline + failed, exit: 70, takes: takes, lands: 9 * time.Minute}},
			state:   api.StateProcessing, exports: 1, uploads: 1, after: 9 * time.Minute,
		},
		"landed, seen only after the window": {
			scripts: []export{{console: uploading + offline + failed, exit: 70, takes: takes, lands: 12 * time.Minute}},
			state:   api.StateProcessing, exports: 2, uploads: 2, after: 10 * time.Minute, // Apple refuses the second as a duplicate
		},
		"landed, upload shown only in Xcode's log": {
			scripts: []export{{
				fixture: "no-profiles", exit: 70, takes: takes, lands: 5 * time.Minute,
				log: "2026-12-26 08:53:20 +0000 [MT] Starting upload\n",
			}},
			state: api.StateProcessing, exports: 1, uploads: 1, after: 5 * time.Minute,
		},
		"tool lies, Apple has the build": {
			scripts: []export{{fixture: "no-profiles", exit: 70, takes: takes, lands: time.Nanosecond}},
			state:   api.StateProcessing, exports: 1, uploads: 1,
		},
		"tool lies, Apple refused an upload": {
			scripts: []export{{fixture: "no-profiles", exit: 70, takes: takes, refused: true}, ok},
			state:   api.StateProcessing, exports: 2, uploads: 1,
		},
		"tool killed": {
			scripts: []export{{fixture: "no-profiles", exit: -1, takes: takes, lands: 5 * time.Minute}},
			state:   api.StateProcessing, exports: 1, uploads: 1, after: 5 * time.Minute,
		},
		"Apple unreachable": {
			scripts: []export{{fixture: "no-profiles", exit: 70, takes: takes}},
			tweak:   func(a *apple) { a.downFrom, a.downUntil = time.Now(), time.Now().Add(5*time.Minute) },
			state:   api.StateFailed, exports: 2, after: 20 * time.Minute,
		},
		"restart during the upload, landed": {
			scripts:   []export{{console: uploading, takes: takes, lands: 3 * time.Minute}},
			stopAfter: 5 * time.Second,
			state:     api.StateProcessing, exports: 1, uploads: 1, after: 3 * time.Minute,
		},
		"restart, first upload seen late, second export never uploads": {
			scripts:   []export{{console: uploading, takes: takes, lands: 15 * time.Minute}, {fixture: "no-profiles", exit: 70, takes: takes}},
			stopAfter: 5 * time.Second,
			state:     api.StateProcessing, exports: 2, uploads: 1, after: 14 * time.Minute,
		},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			got := deliverWith(t, c.scripts, c.tweak, c.stopAfter)
			t.Log(got)
			if got.state != c.state || got.exports != c.exports || got.uploads != c.uploads || got.after < c.after {
				t.Fatalf("got %s; want %s, %d exports, %d uploads, after %s or more", got, c.state, c.exports, c.uploads, c.after)
			}
		})
	}
}
