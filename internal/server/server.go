// Package server is eve's HTTP API (docs/design.md §11). It listens on loopback only and is published
// to the tailnet by the svc:eve Tailscale Service. Bearer tokens are the only authorization;
// Tailscale-User-Login is recorded for audit and never trusted (docs/design.md §4.2, §14).
package server

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/self-deprecated/eve/internal/api"
	"github.com/self-deprecated/eve/internal/config"
	"github.com/self-deprecated/eve/internal/queue"
	"github.com/self-deprecated/eve/internal/source"
	"github.com/self-deprecated/eve/internal/store"
)

// Sources stores uploaded source archives by digest.
type Sources interface {
	Has(sha string) bool
	Put(sha string, r io.Reader) error
	Rebuild(ctx context.Context, sha, base string, delta io.Reader, maxBytes int64) error
}

// Server holds the API's dependencies. Optional hooks may be nil.
type Server struct {
	Config  *config.Server
	Store   *store.Store
	Queue   *queue.Queue
	Sources Sources
	Version string
	Log     *slog.Logger

	// AllowURL validates a --notify-url against notify.allowHosts.
	AllowURL func(raw string, allowHosts []string) error
	// SizeDetails returns the full size diff for a job (eve size).
	SizeDetails func(ctx context.Context, j store.Job) (any, error)
	// Builds lists an app's latest App Store Connect builds (eve builds).
	Builds func(ctx context.Context, app string) (any, error)
	// Doctor runs host checks (eve doctor --host).
	Doctor func(ctx context.Context) any
	// ErrorLines filters a log down to its relevant lines (?errors=1).
	ErrorLines func(log []byte, max int) []string
	// MaxUpload caps a source upload (compressed).
	MaxUpload int64
	// Reusable finds a finished check that can stand in for one submitted from workspace
	// (docs/design.md §21.3 step 5).
	Reusable func(ctx context.Context, req api.JobRequest, workspace string) (store.Job, bool)
	// Bridge runs the travel bridge to the phone (eve bridge); nil when unavailable.
	Bridge Bridge
	// Stopping, when closed, ends event streams: they would otherwise hold up a graceful
	// shutdown for all of its deadline. Their clients reconnect with Last-Event-ID.
	Stopping <-chan struct{}
}

// Bridge is the travel bridge (internal/bridge.Manager).
type Bridge interface {
	On(ctx context.Context, d time.Duration, phone string) (api.Bridge, error)
	Off() api.Bridge
	Status() api.Bridge
}

type ctxKey int

const tokenKey ctxKey = 0

// Handler returns the routed, authenticated handler.
func (s *Server) Handler() http.Handler {
	if s.Log == nil {
		s.Log = slog.Default()
	}
	if s.MaxUpload == 0 {
		s.MaxUpload = 1 << 30
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/version", s.version)
	mux.HandleFunc("HEAD /v1/sources/{sha}", s.headSource)
	mux.HandleFunc("PUT /v1/sources/{sha}", s.putSource)
	mux.HandleFunc("POST /v1/sources/{sha}/delta", s.postDelta)
	mux.HandleFunc("POST /v1/jobs", s.createJob)
	mux.HandleFunc("GET /v1/jobs", gzipped(s.listJobs))
	mux.HandleFunc("GET /v1/jobs/{id}", gzipped(s.getJob))
	mux.HandleFunc("GET /v1/jobs/{id}/events", s.events)
	mux.HandleFunc("GET /v1/jobs/{id}/logs", s.listLogs)
	mux.HandleFunc("GET /v1/jobs/{id}/logs/{phase}", gzipped(s.getLog))
	mux.HandleFunc("GET /v1/jobs/{id}/artifacts/{name}", s.getArtifact)
	mux.HandleFunc("GET /v1/jobs/{id}/size", gzipped(s.size))
	mux.HandleFunc("GET /v1/jobs/{id}/deliveries", s.deliveries)
	mux.HandleFunc("POST /v1/jobs/{id}/cancel", s.cancel)
	mux.HandleFunc("POST /v1/jobs/{id}/confirm", s.confirm)
	mux.HandleFunc("POST /v1/jobs/{id}/reject", s.reject)
	mux.HandleFunc("GET /v1/apps", s.apps)
	mux.HandleFunc("GET /v1/apps/{app}/builds", gzipped(s.builds))
	mux.HandleFunc("GET /v1/apps/{app}/source-stats", s.sourceStats)
	mux.HandleFunc("GET /v1/apps/{app}/baseline", s.getBaseline)
	mux.HandleFunc("PUT /v1/apps/{app}/baseline", s.putBaseline)
	mux.HandleFunc("GET /v1/doctor", s.doctor)
	mux.HandleFunc("GET /v1/bridge", s.bridgeStatus)
	mux.HandleFunc("POST /v1/bridge", s.bridgeOn)
	mux.HandleFunc("DELETE /v1/bridge", s.bridgeOff)
	return s.auth(mux)
}

func (s *Server) auth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok || tok == "" {
			writeErr(w, http.StatusUnauthorized, "unauthorized", "missing bearer token; run `eve login`")
			return
		}
		ti, err := s.Store.VerifyToken(r.Context(), tok)
		if err != nil {
			writeErr(w, http.StatusUnauthorized, "unauthorized", "unknown or revoked token")
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), tokenKey, ti)))
	})
}

func tokenOf(r *http.Request) store.TokenInfo {
	ti, _ := r.Context().Value(tokenKey).(store.TokenInfo)
	return ti
}

func (s *Server) version(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, api.VersionInfo{Version: s.Version, API: api.APILevel, DeltaFormat: source.DeltaFormat()})
}

var shaRe = regexp.MustCompile(`^[0-9a-f]{64}$`)

func (s *Server) headSource(w http.ResponseWriter, r *http.Request) {
	sha := r.PathValue("sha")
	if !shaRe.MatchString(sha) || !s.Sources.Has(sha) {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	w.WriteHeader(http.StatusOK)
}

func (s *Server) putSource(w http.ResponseWriter, r *http.Request) {
	sha := r.PathValue("sha")
	if !shaRe.MatchString(sha) {
		writeErr(w, http.StatusBadRequest, "bad_digest", "digest must be 64 lowercase hex characters")
		return
	}
	if s.Sources.Has(sha) {
		writeJSON(w, http.StatusOK, map[string]string{"sha256": sha})
		return
	}
	body := http.MaxBytesReader(w, r.Body, s.MaxUpload)
	if err := s.Sources.Put(sha, body); err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			writeErr(w, http.StatusRequestEntityTooLarge, "too_large", fmt.Sprintf("source upload exceeds %d bytes", s.MaxUpload))
			return
		}
		writeErr(w, http.StatusBadRequest, "bad_source", err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, map[string]string{"sha256": sha})
}

// postDelta stores the source sha by applying the delta in the body to the stored source ?base=.
// Whatever the refusal, the client sends the whole archive instead.
func (s *Server) postDelta(w http.ResponseWriter, r *http.Request) {
	sha, base := r.PathValue("sha"), r.URL.Query().Get("base")
	if !shaRe.MatchString(sha) || !shaRe.MatchString(base) {
		writeErr(w, http.StatusBadRequest, "bad_digest", "digests must be 64 lowercase hex characters")
		return
	}
	if s.Sources.Has(sha) {
		writeJSON(w, http.StatusOK, map[string]string{"sha256": sha})
		return
	}
	if !s.Sources.Has(base) {
		writeErr(w, http.StatusNotFound, "unknown_base", "the base source is not stored here (any more)")
		return
	}
	// Too large to be a delta: refused before it is received.
	if r.ContentLength > source.MaxDeltaBytes {
		writeErr(w, http.StatusUnprocessableEntity, "bad_delta", fmt.Sprintf("a delta may have at most %d bytes", source.MaxDeltaBytes))
		return
	}
	err := s.Sources.Rebuild(r.Context(), sha, base, http.MaxBytesReader(w, r.Body, s.MaxUpload), s.MaxUpload)
	if err != nil {
		s.Log.Warn("source delta refused", "token", tokenOf(r).Name, "sha", sha, "base", base, "err", err)
	}
	// 404 and 503 pass; on anything else the client gives deltas a rest. That answer never says
	// why: the reason, or the digest that came out instead, could tell the caller about a base it
	// has not seen.
	switch {
	case errors.Is(err, source.ErrBusy):
		writeErr(w, http.StatusServiceUnavailable, "busy", "the server can't rebuild a source now; upload it whole")
		return
	case errors.Is(err, fs.ErrNotExist):
		writeErr(w, http.StatusNotFound, "unknown_base", "the base source is not stored here (any more)")
		return
	case err != nil:
		writeErr(w, http.StatusUnprocessableEntity, "bad_delta", "the delta does not give that source; upload it whole")
		return
	}
	writeJSON(w, http.StatusCreated, map[string]string{"sha256": sha})
}

func (s *Server) createJob(w http.ResponseWriter, r *http.Request) {
	var req api.JobRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	ti := tokenOf(r)
	app, ok := s.Config.AppFor(req.App)
	switch {
	case !ok:
		writeErr(w, http.StatusBadRequest, "unknown_app", fmt.Sprintf("app %q is not configured on the server (server.yml apps, or otherApps.allow)", req.App))
		return
	case !req.Verb.Valid():
		writeErr(w, http.StatusBadRequest, "bad_verb", fmt.Sprintf("unknown verb %q", req.Verb))
		return
	case req.Verb == api.VerbExec && !app.AllowExec:
		writeErr(w, http.StatusForbidden, "exec_not_allowed", fmt.Sprintf("app %s does not allow exec (allowExec in server.yml)", req.App))
		return
	case s.Queue.Pipelines[req.Verb] == nil:
		writeErr(w, http.StatusBadRequest, "unsupported_verb", fmt.Sprintf("%s is not available on this server yet", req.Verb))
		return
	case req.Source.SHA256 == "" && req.Source.Path == "":
		writeErr(w, http.StatusBadRequest, "no_source", "a job needs an uploaded source (sha256) or a path")
		return
	case req.Source.SHA256 != "" && !s.Sources.Has(req.Source.SHA256):
		writeErr(w, http.StatusBadRequest, "unknown_source", "upload the source first (PUT /v1/sources/{sha256})")
		return
	case req.Source.Path != "" && !ti.Owner:
		writeErr(w, http.StatusForbidden, "path_needs_owner", "building a path in place needs the owner token on the build Mac")
		return
	}
	if req.Source.Path != "" && !filepath.IsAbs(req.Source.Path) {
		writeErr(w, http.StatusBadRequest, "bad_path", "path must be absolute")
		return
	}
	for _, u := range req.NotifyURLs {
		if s.AllowURL == nil {
			writeErr(w, http.StatusBadRequest, "notify_url_disabled", "webhook notifications are not configured")
			return
		}
		if err := s.AllowURL(u, s.Config.Notify.AllowHosts); err != nil {
			writeErr(w, http.StatusBadRequest, "notify_url_not_allowed", err.Error())
			return
		}
	}
	workspace := ""
	if req.Source.Workspace != "" {
		workspace = ti.Name + "/" + req.Source.Workspace
	}
	var passed store.Job
	reuse := false
	if s.Reusable != nil && req.Verb == api.VerbCheck {
		passed, reuse = s.Reusable(r.Context(), req, workspace)
	}
	fp := fingerprint(req)
	if reuse {
		fp = "" // about to end: a checkout that wants a run must not join it
	}
	j, existing, err := s.Store.CreateJob(r.Context(), store.Job{
		App: req.App, Verb: req.Verb, SourceSHA: req.Source.SHA256, IdempotencyKey: req.IdempotencyKey,
		Request: req, TokenName: ti.Name, Requester: r.Header.Get("Tailscale-User-Login"),
		Workspace: workspace, Fingerprint: fp,
	})
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "store", err.Error())
		return
	}
	created := api.JobCreated{ID: j.ID, IdempotencyKey: j.IdempotencyKey, Existing: existing, Joined: j.Joined, State: j.State}
	// A new check, or one that joined another checkout's job, replaces this checkout's older
	// queued checks; a retry with the same idempotency key changes nothing.
	if (!existing || j.Joined) && req.Verb == api.VerbCheck && !req.Options.NoSupersede {
		older, err := s.Store.Supersedable(r.Context(), req.App, workspace, j.ID)
		if err != nil {
			s.Log.Error("supersede", "job", j.ID, "err", err)
		}
		for _, o := range older {
			if err := s.Queue.Supersede(r.Context(), o.ID, j.ID); err == nil {
				created.Superseded = append(created.Superseded, o.ID)
			} else if !errors.Is(err, store.ErrStateChanged) {
				s.Log.Error("supersede", "job", o.ID, "by", j.ID, "err", err)
			}
		}
	}
	if !existing && reuse {
		// If the worker took the job first, it simply runs.
		switch done, err := s.Queue.Reuse(r.Context(), j.ID, passed); {
		case err == nil:
			created.State, created.Reused = done.State, passed.ID
		case !errors.Is(err, store.ErrStateChanged):
			s.Log.Error("reuse", "job", j.ID, "of", passed.ID, "err", err)
		}
	}
	if !existing && created.Reused == "" {
		s.Queue.Kick()
	}
	status := http.StatusCreated
	if existing {
		status = http.StatusOK
	}
	writeJSON(w, status, created)
}

// fingerprint is what another workspace's check must match to join this one rather than run
// again: the same app, uploaded tree and test groups (docs/design.md §21). Empty means never
// join: other verbs, in-place path builds, and --no-reuse.
func fingerprint(req api.JobRequest) string {
	if req.Options.NoReuse {
		return ""
	}
	return store.CheckFingerprint(req)
}

func (s *Server) listJobs(w http.ResponseWriter, r *http.Request) {
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	jobs, err := s.Store.List(r.Context(), store.Filter{App: r.URL.Query().Get("app"), State: api.State(r.URL.Query().Get("state")), Limit: limit})
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "store", err.Error())
		return
	}
	out := make([]api.Result, 0, len(jobs))
	for _, j := range jobs {
		out = append(out, j.Result)
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) job(w http.ResponseWriter, r *http.Request) (store.Job, bool) {
	j, err := s.Store.Get(r.Context(), r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) {
		writeErr(w, http.StatusNotFound, "not_found", "no such job")
		return j, false
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "store", err.Error())
		return j, false
	}
	return j, true
}

func (s *Server) getJob(w http.ResponseWriter, r *http.Request) {
	if j, ok := s.job(w, r); ok {
		writeJSON(w, http.StatusOK, j.Result)
	}
}

// events streams a job's events as SSE: replay after Last-Event-ID (or ?after=), then follow.
// The stream ends after a terminal event; awaiting_confirmation is sent and the stream stays open.
func (s *Server) events(w http.ResponseWriter, r *http.Request) {
	j, ok := s.job(w, r)
	if !ok {
		return
	}
	fl, ok := w.(http.Flusher)
	if !ok {
		writeErr(w, http.StatusInternalServerError, "no_streaming", "streaming unsupported")
		return
	}
	after, _ := strconv.ParseInt(r.Header.Get("Last-Event-ID"), 10, 64)
	if v := r.URL.Query().Get("after"); v != "" {
		after, _ = strconv.ParseInt(v, 10, 64)
	}
	// Subscribe before replaying so nothing committed in between is missed.
	live, stop := s.Queue.Hub.Subscribe(j.ID)
	defer stop()
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	fl.Flush() // a client on a quiet job learns it is connected now, not at the first heartbeat

	send := func(ev api.Event) bool {
		b, _ := json.Marshal(ev)
		_, _ = fmt.Fprintf(w, "id: %d\nevent: %s\ndata: %s\n\n", ev.Seq, ev.Kind, b)
		fl.Flush()
		after = ev.Seq
		return ev.State.Terminal() && ev.Kind == api.EventTransition
	}
	// drain sends every committed event after the cursor, in order, from the store. Hub
	// messages only wake it up: publication order across concurrent transitions is not commit
	// order, so events are never taken from the hub itself.
	drain := func() (done bool, ok bool) {
		evs, err := s.Store.Events(r.Context(), j.ID, after)
		if err != nil {
			return false, false
		}
		for _, ev := range evs {
			if send(ev) {
				return true, true
			}
		}
		return false, true
	}
	if done, ok := drain(); done || !ok {
		return
	}
	heartbeat := time.NewTicker(15 * time.Second)
	defer heartbeat.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-s.Stopping:
			return
		case _, open := <-live:
			if !open {
				return // fell behind; the client reconnects with Last-Event-ID
			}
			if done, ok := drain(); done || !ok {
				return
			}
		case <-heartbeat.C:
			_, _ = fmt.Fprint(w, ": heartbeat\n\n")
			fl.Flush()
		}
	}
}

func (s *Server) jobDir(id string) string { return filepath.Join(s.Config.DataDir, "jobs", id) }

func (s *Server) listLogs(w http.ResponseWriter, r *http.Request) {
	j, ok := s.job(w, r)
	if !ok {
		return
	}
	entries, _ := os.ReadDir(filepath.Join(s.jobDir(j.ID), "logs"))
	var phases []string
	for _, e := range entries {
		if name, ok := strings.CutSuffix(e.Name(), ".log"); ok {
			phases = append(phases, name)
		}
	}
	sort.Strings(phases)
	writeJSON(w, http.StatusOK, phases)
}

var nameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,120}$`)

func (s *Server) getLog(w http.ResponseWriter, r *http.Request) {
	j, ok := s.job(w, r)
	if !ok {
		return
	}
	phase := r.PathValue("phase")
	if !nameRe.MatchString(phase) {
		writeErr(w, http.StatusBadRequest, "bad_phase", "invalid phase")
		return
	}
	path := filepath.Join(s.jobDir(j.ID), "logs", phase+".log")
	f, err := os.Open(path)
	if err != nil {
		writeErr(w, http.StatusNotFound, "not_found", "no log for phase "+phase)
		return
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		writeErr(w, http.StatusNotFound, "not_found", "no log for phase "+phase)
		return
	}
	// A log still being written is served up to the size it has now.
	size := fi.Size()
	q := r.URL.Query()
	if q.Get("errors") == "1" && s.ErrorLines != nil {
		b, err := os.ReadFile(path)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "log_unreadable", err.Error())
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = io.WriteString(w, strings.Join(s.ErrorLines(b, 80), "\n")+"\n")
	} else if n, _ := strconv.Atoi(q.Get("tail")); n > 0 {
		off, err := tailOffset(f, size, n)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "log_unreadable", err.Error())
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		if err := copyLines(w, f, off, size); err != nil {
			panic(http.ErrAbortHandler) // drop the connection, so the client sees the cut
		}
	} else {
		// With its length declared, a copy that stops early is an error to the client.
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
		_, _ = io.CopyN(w, f, size)
	}
}

func (s *Server) getArtifact(w http.ResponseWriter, r *http.Request) {
	j, ok := s.job(w, r)
	if !ok {
		return
	}
	name := r.PathValue("name")
	if !nameRe.MatchString(name) {
		writeErr(w, http.StatusBadRequest, "bad_name", "invalid artifact name")
		return
	}
	p := filepath.Join(s.jobDir(j.ID), "artifacts", name)
	fi, err := os.Lstat(p)
	switch {
	case err == nil && fi.Mode().IsRegular():
		http.ServeFile(w, r, p)
	case err == nil && fi.IsDir():
		// A directory goes out as a tar stream of its regular files (docs/design.md §6.6).
		w.Header().Set("Content-Type", "application/x-tar")
		if err := writeTar(w, p); err != nil {
			s.Log.Warn("artifact tar", "job", j.ID, "artifact", name, "err", err)
		}
	default:
		writeErr(w, http.StatusNotFound, "not_found", "no such artifact")
	}
}

// writeTar streams dir's directories and regular files; symlinks and special files are left out.
func writeTar(w io.Writer, dir string) error {
	tw := tar.NewWriter(w)
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || path == dir || !d.IsDir() && !d.Type().IsRegular() {
			return err
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		h, err := tar.FileInfoHeader(fi, "")
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, path)
		h.Name, h.Uname, h.Gname = filepath.ToSlash(rel), "", ""
		if d.IsDir() {
			h.Name += "/"
		}
		if err := tw.WriteHeader(h); err != nil || d.IsDir() {
			return err
		}
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		defer func() { _ = f.Close() }()
		_, err = io.Copy(tw, f)
		return err
	})
	if err != nil {
		return err
	}
	return tw.Close()
}

func (s *Server) size(w http.ResponseWriter, r *http.Request) {
	j, ok := s.job(w, r)
	if !ok {
		return
	}
	if s.SizeDetails == nil {
		writeJSON(w, http.StatusOK, j.Result.Size)
		return
	}
	d, err := s.SizeDetails(r.Context(), j)
	if err != nil {
		writeErr(w, http.StatusNotFound, "no_size", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, d)
}

func (s *Server) deliveries(w http.ResponseWriter, r *http.Request) {
	j, ok := s.job(w, r)
	if !ok {
		return
	}
	rows, err := s.Store.OutboxForJob(r.Context(), j.ID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "store", err.Error())
		return
	}
	type row struct {
		Event, Target, Status, LastError string
		Attempts                         int
	}
	out := make([]row, 0, len(rows))
	for _, d := range rows {
		out = append(out, row{d.Event, d.TargetKind + ":" + d.TargetAddress, d.Status, d.LastError, d.Attempts})
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) cancel(w http.ResponseWriter, r *http.Request) {
	j, err := s.Queue.Cancel(r.Context(), r.PathValue("id"), r.URL.Query().Get("force") == "1")
	s.respondJob(w, j, err)
}

func (s *Server) confirm(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Reason string `json:"reason"`
	}
	_ = json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&body)
	j, err := s.Queue.Confirm(r.Context(), r.PathValue("id"), strings.TrimSpace(body.Reason))
	s.respondJob(w, j, err)
}

func (s *Server) reject(w http.ResponseWriter, r *http.Request) {
	j, err := s.Queue.Reject(r.Context(), r.PathValue("id"))
	s.respondJob(w, j, err)
}

func (s *Server) respondJob(w http.ResponseWriter, j store.Job, err error) {
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeErr(w, http.StatusNotFound, "not_found", "no such job")
	case errors.Is(err, queue.ErrNotCancellable):
		writeErr(w, http.StatusConflict, "delivering", err.Error())
	case err != nil:
		writeErr(w, http.StatusConflict, "conflict", err.Error())
	default:
		writeJSON(w, http.StatusOK, j.Result)
	}
}

func (s *Server) apps(w http.ResponseWriter, r *http.Request) {
	out := []api.App{}
	for name, a := range s.Config.Apps {
		out = append(out, api.App{
			Name: name, BundleID: a.BundleID, Signing: a.SigningMode(), InternalOnly: a.InternalOnly(),
			AllowExec: a.AllowExec, Verbs: s.verbs(a),
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	if o := s.Config.OtherApps; o.Allow {
		// Any other app name: listed last, so clients find named apps first.
		out = append(out, api.App{
			Name: api.OtherApps, BundleID: o.BundleID, Signing: o.SigningMode(), InternalOnly: o.InternalOnly(),
			AllowExec: o.AllowExec, Verbs: s.verbs(o.App),
		})
	}
	writeJSON(w, http.StatusOK, out)
}

// verbs lists what the server can run for app: verbs with a pipeline, exec only with allowExec.
func (s *Server) verbs(app config.App) []api.Verb {
	out := []api.Verb{}
	for _, v := range api.Verbs {
		if s.Queue.Pipelines[v] != nil && (v != api.VerbExec || app.AllowExec) {
			out = append(out, v)
		}
	}
	return out
}

func (s *Server) knownApp(w http.ResponseWriter, r *http.Request) (string, bool) {
	app := r.PathValue("app")
	if _, ok := s.Config.AppFor(app); !ok {
		writeErr(w, http.StatusNotFound, "unknown_app", fmt.Sprintf("app %q is not configured", app))
		return "", false
	}
	return app, true
}

func (s *Server) builds(w http.ResponseWriter, r *http.Request) {
	app, ok := s.knownApp(w, r)
	if !ok {
		return
	}
	if s.Builds == nil {
		writeErr(w, http.StatusNotImplemented, "no_asc", "App Store Connect is not configured")
		return
	}
	b, err := s.Builds(r.Context(), app)
	if err != nil {
		writeErr(w, http.StatusBadGateway, "asc", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, b)
}

func (s *Server) sourceStats(w http.ResponseWriter, r *http.Request) {
	app, ok := s.knownApp(w, r)
	if !ok {
		return
	}
	st, err := s.Store.SourceStats(r.Context(), app)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "store", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, st) // null when there is no accepted source yet
}

func (s *Server) getBaseline(w http.ResponseWriter, r *http.Request) {
	app, ok := s.knownApp(w, r)
	if !ok {
		return
	}
	b, err := s.Store.Baseline(r.Context(), app)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "store", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, b)
}

func (s *Server) putBaseline(w http.ResponseWriter, r *http.Request) {
	app, ok := s.knownApp(w, r)
	if !ok {
		return
	}
	var body struct {
		From string `json:"from"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&body); err != nil || body.From == "" {
		writeErr(w, http.StatusBadRequest, "bad_request", `body must be {"from": "<job id>"}`)
		return
	}
	j, err := s.Store.Get(r.Context(), body.From)
	if err != nil || j.App != app {
		writeErr(w, http.StatusNotFound, "not_found", "no such job for this app")
		return
	}
	manifest := filepath.Join(s.jobDir(j.ID), "bundle-manifest.json.zst")
	if _, err := os.Stat(manifest); err != nil {
		writeErr(w, http.StatusConflict, "no_manifest", "that job has no bundle manifest")
		return
	}
	base := store.Baseline{App: app, JobID: j.ID, BuildNumber: j.BuildNumber, Path: manifest}
	if err := s.Store.SetBaseline(r.Context(), base); err != nil {
		writeErr(w, http.StatusInternalServerError, "store", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, base)
}

func (s *Server) doctor(w http.ResponseWriter, r *http.Request) {
	if s.Doctor == nil {
		writeJSON(w, http.StatusOK, map[string]string{"status": "no host checks configured"})
		return
	}
	writeJSON(w, http.StatusOK, s.Doctor(r.Context()))
}

func (s *Server) bridge(w http.ResponseWriter) bool {
	if s.Bridge == nil {
		writeErr(w, http.StatusNotImplemented, "no_bridge", "the travel bridge isn't available on this server")
		return false
	}
	return true
}

func (s *Server) bridgeStatus(w http.ResponseWriter, r *http.Request) {
	if s.bridge(w) {
		writeJSON(w, http.StatusOK, s.Bridge.Status())
	}
}

func (s *Server) bridgeOn(w http.ResponseWriter, r *http.Request) {
	if !s.bridge(w) {
		return
	}
	var req api.BridgeRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	d, err := time.ParseDuration(req.For)
	if err != nil || d <= 0 {
		writeErr(w, http.StatusBadRequest, "bad_duration", `"for" must be a positive duration, e.g. "2h"`)
		return
	}
	b, err := s.Bridge.On(r.Context(), d, strings.TrimSpace(req.Phone))
	if err != nil {
		writeErr(w, http.StatusConflict, "bridge", err.Error())
		return
	}
	s.Log.Info("bridge requested", "token", tokenOf(r).Name, "for", d.String(), "requester", r.Header.Get("Tailscale-User-Login"))
	writeJSON(w, http.StatusOK, b)
}

func (s *Server) bridgeOff(w http.ResponseWriter, r *http.Request) {
	if s.bridge(w) {
		writeJSON(w, http.StatusOK, s.Bridge.Off())
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
}

func writeErr(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, api.ErrorBody{Error: msg, Code: code})
}

// tailOffset returns where the last n lines of f's first size bytes start, reading backwards.
func tailOffset(f io.ReaderAt, size int64, n int) (int64, error) {
	buf := make([]byte, 64<<10)
	for end := size; end > 0; {
		b := buf[:min(int64(len(buf)), end)]
		start := end - int64(len(b))
		if _, err := f.ReadAt(b, start); err != nil {
			return 0, err
		}
		for i := bytes.LastIndexByte(b, '\n'); i >= 0; i = bytes.LastIndexByte(b[:i], '\n') {
			at := start + int64(i) + 1
			if at == size {
				continue // the log's final newline starts no line
			}
			if n--; n == 0 {
				return at, nil
			}
		}
		end = start
	}
	return 0, nil
}

// copyLines copies f from off to size to w, with CRLF line ends turned into LF and the last line
// always ended. A file that got shorter meanwhile is an error.
func copyLines(w io.Writer, f io.ReaderAt, off, size int64) error {
	buf := make([]byte, 64<<10)
	last := byte(0)
	held := 0 // 1 when buf[0] is a CR held back until the byte after it is known
	for off < size {
		b := buf[:min(int64(len(buf)), int64(held)+size-off)]
		if _, err := f.ReadAt(b[held:], off); err != nil {
			return err
		}
		off += int64(len(b) - held)
		held = 0
		if last = b[len(b)-1]; last == '\r' {
			b, held = b[:len(b)-1], 1
		}
		if bytes.Contains(b, []byte("\r\n")) {
			b = bytes.ReplaceAll(b, []byte("\r\n"), []byte("\n"))
		}
		if _, err := w.Write(b); err != nil {
			return err
		}
		buf[0] = '\r' // read again only when held
	}
	if last != '\n' {
		_, err := w.Write([]byte("\n"))
		return err
	}
	return nil
}
