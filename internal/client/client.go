// Package client talks to an eve server (docs/design.md §11). It is used by the CLI on every machine.
package client

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/self-deprecated/eve/internal/api"
	"github.com/self-deprecated/eve/internal/config"
)

// Client is an authenticated API client. An upload must not run alongside other calls.
type Client struct {
	BaseURL string
	Token   string
	HTTP    *http.Client
}

// LocalServer is the server's default loopback address on the build host.
const LocalServer = "http://127.0.0.1:4790"

// LocalOwnerTokenPath is the owner token `eve serve` creates on the build host.
func LocalOwnerTokenPath() string {
	if d := os.Getenv("EVE_DATA_DIR"); d != "" {
		return filepath.Join(d, "token")
	}
	return config.ExpandHome("~/.local/share/eve/token")
}

// TokenPath is where the client keeps its token (0600), next to client.yml.
func TokenPath() string { return filepath.Join(config.ClientDir(), "token") }

// FromConfig builds a client from client.yml and the token file ($EVE_TOKEN overrides).
func FromConfig() (*Client, error) {
	cfg, err := config.LoadClient()
	if err != nil {
		return nil, err
	}
	tok := os.Getenv("EVE_TOKEN")
	if tok == "" {
		if b, err := os.ReadFile(TokenPath()); err == nil {
			tok = strings.TrimSpace(string(b))
		}
	}
	// On the build host itself, with no login: the local server and its owner token.
	if cfg.Server == "" && tok == "" {
		if b, err := os.ReadFile(LocalOwnerTokenPath()); err == nil {
			return New(LocalServer, strings.TrimSpace(string(b))), nil
		}
	}
	if cfg.Server == "" {
		return nil, errors.New("no eve server configured; run `eve login <url>`")
	}
	if tok == "" {
		return nil, fmt.Errorf("no token in %s; run `eve login %s`", TokenPath(), cfg.Server)
	}
	return New(cfg.Server, tok), nil
}

// New returns a client for baseURL.
func New(baseURL, token string) *Client {
	return &Client{BaseURL: strings.TrimRight(baseURL, "/"), Token: token, HTTP: &http.Client{Timeout: 0}}
}

// APIError is a non-2xx response.
type APIError struct {
	Status int
	Code   string
	Msg    string
}

func (e *APIError) Error() string {
	if e.Code != "" {
		return fmt.Sprintf("%s (%s)", e.Msg, e.Code)
	}
	return fmt.Sprintf("HTTP %d: %s", e.Status, e.Msg)
}

// ErrUnreachable wraps connection failures with a hint about the build Mac's state.
type ErrUnreachable struct{ Err error }

func (e *ErrUnreachable) Error() string {
	return fmt.Sprintf("eve server unreachable (%v): is the build Mac on, logged in at the console, and is eve serve running?", e.Err)
}
func (e *ErrUnreachable) Unwrap() error { return e.Err }

func (c *Client) req(ctx context.Context, method, path string, body io.Reader, contentType string) (*http.Response, error) {
	r, err := http.NewRequestWithContext(ctx, method, c.BaseURL+path, body)
	if err != nil {
		return nil, err
	}
	r.Header.Set("Authorization", "Bearer "+c.Token)
	if contentType != "" {
		r.Header.Set("Content-Type", contentType)
	}
	resp, err := c.HTTP.Do(r)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, &ErrUnreachable{err}
	}
	return resp, nil
}

func (c *Client) doJSON(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	ct := ""
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body, ct = bytes.NewReader(b), "application/json"
	}
	cctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	resp, err := c.req(cctx, method, path, body, ct)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	return decode(resp, out)
}

func decode(resp *http.Response, out any) error {
	b, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode >= 300 {
		var e api.ErrorBody
		if json.Unmarshal(b, &e) == nil && e.Error != "" {
			return &APIError{Status: resp.StatusCode, Code: e.Code, Msg: e.Error}
		}
		return &APIError{Status: resp.StatusCode, Msg: strings.TrimSpace(string(b))}
	}
	if out == nil {
		return nil
	}
	if s, ok := out.(*string); ok {
		*s = string(b)
		return nil
	}
	return json.Unmarshal(b, out)
}

// Version returns the server's version and API level.
func (c *Client) Version(ctx context.Context) (api.VersionInfo, error) {
	var v api.VersionInfo
	err := c.doJSON(ctx, "GET", "/v1/version", nil, &v)
	return v, err
}

// CheckServer returns the server's version, or fails when the server is older than this client
// needs (api.APILevel).
func (c *Client) CheckServer(ctx context.Context) (api.VersionInfo, error) {
	v, err := c.Version(ctx)
	if err != nil {
		return v, err
	}
	if v.API < api.APILevel {
		return v, fmt.Errorf("the eve server at %s is older than this client (API level %d, needs %d): update it (on the build Mac)", c.BaseURL, v.API, api.APILevel)
	}
	return v, nil
}

// HasSource reports whether the server already has an upload with this digest.
func (c *Client) HasSource(ctx context.Context, sha string) (bool, error) {
	cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	resp, err := c.req(cctx, "HEAD", "/v1/sources/"+sha, nil, "")
	if err != nil {
		if ctx.Err() == nil && cctx.Err() != nil {
			err = &ErrUnreachable{errors.New("no answer for 30s")}
		}
		return false, err
	}
	_ = resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
		return true, nil
	case http.StatusNotFound:
		return false, nil
	}
	return false, &APIError{Status: resp.StatusCode, Msg: "checking source"}
}

var ( // variables so tests can lower them
	// uploadStall is how long an upload may go without the network taking another byte. There is no
	// limit on the whole: a first upload on a slow link takes as long as it takes. The kernel takes
	// bytes in bursts (up to a third of a 4 MB send buffer), so this has to be generous.
	uploadStall = 90 * time.Second
	// answerStall is the same after the last byte was taken. Megabytes may still be in socket
	// buffers then, and the server has yet to hash and sync the archive, or wait for a slot and
	// rebuild it from a delta.
	answerStall = 3 * time.Minute
	// uploadRetryWaits are the pauses before each retry of a whole upload; they outlast a server
	// restart.
	uploadRetryWaits = []time.Duration{time.Second, 5 * time.Second, 30 * time.Second}
)

// PutSource uploads a packed source archive. When the connection breaks or stalls it asks whether
// the server has the archive after all and, if not, sends it again, a few times; onRetry is called
// before each pause.
func (c *Client) PutSource(ctx context.Context, sha string, r io.ReaderAt, size int64, onRetry func(err error, wait time.Duration)) error {
	send := func() error {
		return c.sendZstd(ctx, "PUT", "/v1/sources/"+sha, io.NewSectionReader(r, 0, size), size)
	}
	err := send()
	for _, wait := range uploadRetryWaits {
		if err == nil || ctx.Err() != nil || !brokenOff(err) {
			return err
		}
		onRetry(err, wait)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}
		var have bool
		if have, err = c.HasSource(ctx, sha); err == nil && !have {
			err = send()
		}
	}
	return err
}

// brokenOff reports whether err is a failed connection rather than eve's answer, which would be the
// same next time. A bare gateway error is a proxy (Tailscale Serve) that lost the server behind it.
func brokenOff(err error) bool {
	var answer *APIError
	if !errors.As(err, &answer) {
		return true
	}
	return answer.Code == "" && answer.Status >= http.StatusBadGateway && answer.Status <= http.StatusGatewayTimeout
}

// PostDelta has the server make the source sha out of the source base, which it already has, and
// a delta (source.PackDelta). It doesn't retry.
func (c *Client) PostDelta(ctx context.Context, sha, base string, r io.Reader, size int64) error {
	return c.sendZstd(ctx, "POST", "/v1/sources/"+sha+"/delta?base="+base, r, size)
}

func (c *Client) sendZstd(ctx context.Context, method, path string, r io.Reader, size int64) error {
	sctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	stall := func(d time.Duration, what string) *time.Timer {
		return time.AfterFunc(d, func() { cancel(fmt.Errorf("%s for %s", what, d)) })
	}
	body := &uploadBody{
		r: r, left: size,
		sending:   stall(uploadStall, "the upload made no progress"),
		answering: stall(answerStall, "everything was sent, but no answer came"),
	}
	body.answering.Stop()
	defer body.sending.Stop()
	defer body.answering.Stop()

	req, err := http.NewRequestWithContext(sctx, method, c.BaseURL+path, body)
	if err != nil {
		return err
	}
	req.ContentLength = size
	req.Header.Set("Authorization", "Bearer "+c.Token)
	req.Header.Set("Content-Type", "application/zstd")
	resp, err := c.HTTP.Do(req)
	if err == nil {
		defer func() { _ = resp.Body.Close() }()
		err = decode(resp, nil)
	}
	var answer *APIError
	if err == nil || errors.As(err, &answer) {
		return err
	}
	c.reconnect()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if sctx.Err() != nil {
		err = context.Cause(sctx)
	}
	return &ErrUnreachable{err}
}

// uploadBody restarts the stall timers whenever the transport comes for more, which it does once
// the network has taken what it had.
type uploadBody struct {
	r                  io.Reader
	left               int64
	sending, answering *time.Timer
}

func (b *uploadBody) Read(p []byte) (int, error) {
	n, err := b.r.Read(p)
	b.left -= int64(n)
	if b.left > 0 {
		b.sending.Reset(uploadStall)
	} else {
		b.sending.Stop()
		b.answering.Reset(answerStall)
	}
	return n, err
}

// reconnect makes the next request open a new connection. Closing idle ones is not enough: an
// HTTP/2 connection stuck in the middle of an upload isn't idle, and would be used again.
func (c *Client) reconnect() {
	t, ok := c.HTTP.Transport.(*http.Transport)
	if c.HTTP.Transport == nil {
		t, ok = http.DefaultTransport.(*http.Transport)
	}
	if !ok {
		return
	}
	h := *c.HTTP
	h.Transport = t.Clone()
	c.HTTP = &h
	t.CloseIdleConnections()
}

// Submit creates a job.
func (c *Client) Submit(ctx context.Context, req api.JobRequest) (api.JobCreated, error) {
	var out api.JobCreated
	err := c.doJSON(ctx, "POST", "/v1/jobs", req, &out)
	return out, err
}

// Job returns a job's result document.
func (c *Client) Job(ctx context.Context, id string) (api.Result, error) {
	var r api.Result
	err := c.doJSON(ctx, "GET", "/v1/jobs/"+url.PathEscape(id), nil, &r)
	return r, err
}

// Jobs lists jobs.
func (c *Client) Jobs(ctx context.Context, app string, limit int) ([]api.Result, error) {
	q := url.Values{}
	if app != "" {
		q.Set("app", app)
	}
	if limit > 0 {
		q.Set("limit", strconv.Itoa(limit))
	}
	var out []api.Result
	err := c.doJSON(ctx, "GET", "/v1/jobs?"+q.Encode(), nil, &out)
	return out, err
}

// Log returns a phase's log; errorsOnly asks the server for the relevant lines only.
func (c *Client) Log(ctx context.Context, id, phase string, errorsOnly bool, tail int) (string, error) {
	q := url.Values{}
	if errorsOnly {
		q.Set("errors", "1")
	}
	if tail > 0 {
		q.Set("tail", strconv.Itoa(tail))
	}
	var s string
	err := c.doJSON(ctx, "GET", "/v1/jobs/"+url.PathEscape(id)+"/logs/"+url.PathEscape(phase)+"?"+q.Encode(), nil, &s)
	return s, err
}

// Artifact opens one of an exec job's artifacts. A directory (a name ending in "/") arrives as a
// tar stream. The caller closes the body.
func (c *Client) Artifact(ctx context.Context, id, name string) (io.ReadCloser, error) {
	resp, err := c.req(ctx, "GET", "/v1/jobs/"+url.PathEscape(id)+"/artifacts/"+url.PathEscape(strings.TrimSuffix(name, "/")), nil, "")
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 300 {
		defer func() { _ = resp.Body.Close() }()
		return nil, decode(resp, nil)
	}
	return resp.Body, nil
}

// Logs lists the phases that have logs.
func (c *Client) Logs(ctx context.Context, id string) ([]string, error) {
	var out []string
	err := c.doJSON(ctx, "GET", "/v1/jobs/"+url.PathEscape(id)+"/logs", nil, &out)
	return out, err
}

// Size returns the full size report.
func (c *Client) Size(ctx context.Context, id string) (json.RawMessage, error) {
	var out json.RawMessage
	err := c.doJSON(ctx, "GET", "/v1/jobs/"+url.PathEscape(id)+"/size", nil, &out)
	return out, err
}

// Deliveries lists a job's notification deliveries.
func (c *Client) Deliveries(ctx context.Context, id string) (json.RawMessage, error) {
	var out json.RawMessage
	err := c.doJSON(ctx, "GET", "/v1/jobs/"+url.PathEscape(id)+"/deliveries", nil, &out)
	return out, err
}

// Cancel cancels a job.
func (c *Client) Cancel(ctx context.Context, id string, force bool) (api.Result, error) {
	path := "/v1/jobs/" + url.PathEscape(id) + "/cancel"
	if force {
		path += "?force=1"
	}
	var r api.Result
	err := c.doJSON(ctx, "POST", path, nil, &r)
	return r, err
}

// Confirm accepts a size-guard pause.
func (c *Client) Confirm(ctx context.Context, id, reason string) (api.Result, error) {
	var r api.Result
	err := c.doJSON(ctx, "POST", "/v1/jobs/"+url.PathEscape(id)+"/confirm", map[string]string{"reason": reason}, &r)
	return r, err
}

// Reject refuses a size-guard pause.
func (c *Client) Reject(ctx context.Context, id string) (api.Result, error) {
	var r api.Result
	err := c.doJSON(ctx, "POST", "/v1/jobs/"+url.PathEscape(id)+"/reject", nil, &r)
	return r, err
}

// SourceStats returns the app's last accepted source stats (nil if none).
func (c *Client) SourceStats(ctx context.Context, app string) (*api.SourceStats, error) {
	var out *api.SourceStats
	err := c.doJSON(ctx, "GET", "/v1/apps/"+url.PathEscape(app)+"/source-stats", nil, &out)
	return out, err
}

// Apps lists the apps the server is configured for and what it can run for each.
func (c *Client) Apps(ctx context.Context) ([]api.App, error) {
	var out []api.App
	err := c.doJSON(ctx, "GET", "/v1/apps", nil, &out)
	return out, err
}

// Bridge reports the travel bridge.
func (c *Client) Bridge(ctx context.Context) (api.Bridge, error) {
	var b api.Bridge
	err := c.doJSON(ctx, "GET", "/v1/bridge", nil, &b)
	return b, err
}

// BridgeOn starts or extends the travel bridge; the server checks the phone answers through it.
func (c *Client) BridgeOn(ctx context.Context, req api.BridgeRequest) (api.Bridge, error) {
	var b api.Bridge
	err := c.doJSON(ctx, "POST", "/v1/bridge", req, &b)
	return b, err
}

// BridgeOff stops the travel bridge.
func (c *Client) BridgeOff(ctx context.Context) (api.Bridge, error) {
	var b api.Bridge
	err := c.doJSON(ctx, "DELETE", "/v1/bridge", nil, &b)
	return b, err
}

// Raw performs a GET and returns the JSON body (apps, builds, baseline, doctor).
func (c *Client) Raw(ctx context.Context, path string) (json.RawMessage, error) {
	var out json.RawMessage
	err := c.doJSON(ctx, "GET", path, nil, &out)
	return out, err
}

// PutJSON performs a PUT with a JSON body.
func (c *Client) PutJSON(ctx context.Context, path string, in any) (json.RawMessage, error) {
	var out json.RawMessage
	err := c.doJSON(ctx, "PUT", path, in, &out)
	return out, err
}

// WaitOptions configures Wait.
type WaitOptions struct {
	// OnEvent sees every event (replayed history first, then live events).
	OnEvent func(api.Event)
	// OnReconnect is called before each reconnection attempt with the error that ended the
	// previous connection and the delay before the next try.
	OnReconnect func(err error, delay time.Duration)
}

// Wait follows a job's events until it is terminal or awaiting confirmation and returns the
// final result document. It never gives up while the server is merely unreachable or
// restarting: it reconnects with Last-Event-ID, so events are neither lost nor repeated. It
// stops on answers that will not change (bad token, unknown job) and when ctx ends; everything,
// including the final result fetch, stays within ctx's deadline. On a deadline it returns the
// last state it saw with ctx.Err().
func (c *Client) Wait(ctx context.Context, id string, o WaitOptions) (api.Result, error) {
	var last int64
	lastState := api.State("")
	backoff := time.Second
	for {
		connected := false
		stop, err := c.follow(ctx, id, &last, func(ev api.Event) {
			connected = true
			if ev.Kind == api.EventTransition {
				lastState = ev.State
			}
			if o.OnEvent != nil {
				o.OnEvent(ev)
			}
		})
		if stop {
			r, err := c.finalResult(ctx, id)
			if err != nil {
				return api.Result{ID: id, Outcome: lastState}, err
			}
			// A replayed pause from before an `eve confirm` is history: the job has moved on,
			// so keep following from where the stream stopped.
			if r.Outcome.Terminal() || r.Outcome == api.StateAwaitingConfirmation {
				return r, nil
			}
			continue
		}
		if ctx.Err() != nil {
			return api.Result{ID: id, Outcome: lastState}, ctx.Err()
		}
		if permanent(err) {
			return api.Result{}, err
		}
		if connected {
			backoff = time.Second
		}
		if o.OnReconnect != nil {
			o.OnReconnect(err, backoff)
		}
		select {
		case <-ctx.Done():
			return api.Result{ID: id, Outcome: lastState}, ctx.Err()
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, 30*time.Second)
	}
}

// finalResult fetches the current result document, retrying while the server is unreachable,
// within ctx.
func (c *Client) finalResult(ctx context.Context, id string) (api.Result, error) {
	backoff := time.Second
	for {
		r, err := c.Job(ctx, id)
		if err == nil || permanent(err) {
			return r, err
		}
		if ctx.Err() != nil {
			return r, ctx.Err()
		}
		select {
		case <-ctx.Done():
			return r, ctx.Err()
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, 30*time.Second)
	}
}

// permanent reports whether retrying cannot help: the server answered with a client error
// (401 bad token, 404 unknown job, 400…). Timeouts and rate limits are not permanent.
func permanent(err error) bool {
	var apiErr *APIError
	return errors.As(err, &apiErr) && apiErr.Status >= 400 && apiErr.Status < 500 &&
		apiErr.Status != 408 && apiErr.Status != 429
}

// follow reads one SSE connection. It reports done when a terminal or awaiting_confirmation
// event arrived.
func (c *Client) follow(ctx context.Context, id string, last *int64, onEvent func(api.Event)) (bool, error) {
	r, err := http.NewRequestWithContext(ctx, "GET", c.BaseURL+"/v1/jobs/"+url.PathEscape(id)+"/events", nil)
	if err != nil {
		return false, err
	}
	r.Header.Set("Authorization", "Bearer "+c.Token)
	r.Header.Set("Accept", "text/event-stream")
	if *last > 0 {
		r.Header.Set("Last-Event-ID", strconv.FormatInt(*last, 10))
	}
	resp, err := c.HTTP.Do(r)
	if err != nil {
		return false, &ErrUnreachable{err}
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return false, decode(resp, nil)
	}
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 64<<10), 8<<20)
	var data strings.Builder
	for sc.Scan() {
		line := sc.Text()
		switch {
		case strings.HasPrefix(line, "data: "):
			data.WriteString(strings.TrimPrefix(line, "data: "))
		case line == "" && data.Len() > 0:
			var ev api.Event
			if err := json.Unmarshal([]byte(data.String()), &ev); err == nil {
				*last = ev.Seq
				if onEvent != nil {
					onEvent(ev)
				}
				if ev.Kind == api.EventTransition && (ev.State.Terminal() || ev.State == api.StateAwaitingConfirmation) {
					return true, nil
				}
			}
			data.Reset()
		}
	}
	if err := sc.Err(); err != nil && ctx.Err() == nil {
		return false, &ErrUnreachable{err}
	}
	// The server closes the stream after a terminal event; a clean close without one means the
	// subscriber fell behind or the server restarted: reconnect.
	return false, io.ErrUnexpectedEOF
}
