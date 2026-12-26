package client

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"sync"
	"syscall"
	"time"

	"github.com/self-deprecated/eve/internal/source"
)

var ( // variables so tests can lower them
	// sendStall is how long an upload may go without the other end acknowledging a byte. There is no
	// limit on the whole: a first upload on a slow link takes as long as it takes.
	sendStall = 90 * time.Second
	// blindStall replaces it where the kernel doesn't say what was acknowledged (Windows): how long
	// it may go without taking a byte itself. A slow link needs minutes to drain a send buffer.
	blindStall = answerStall
)

const (
	// answerStall is how long the server may take to answer once it has everything: well over the
	// longest it works on a delta.
	answerStall = source.RebuildMaxTime + 90*time.Second
	// checkTimeout is for asking whether the server has an archive.
	checkTimeout = 30 * time.Second
	// maxLost is how much time failed attempts may lose before no further one starts. The last
	// check and attempt come on top, so a submit loses at most MaxLost.
	maxLost = 3 * time.Minute
	// MaxLost bounds the time an Upload spends without progress, all attempts, checks and pauses
	// together.
	MaxLost = maxLost + checkTimeout + answerStall // 6 minutes
)

// retryWaits are the pauses before each retry of a whole upload; they outlast a server restart.
var retryWaits = [...]time.Duration{time.Second, 5 * time.Second, 30 * time.Second}

// ErrStalled means an upload was given up for lack of progress; the connection didn't break.
var ErrStalled = errors.New("no progress")

// Upload gets one source archive to the server, over as many attempts as that takes. It is not for
// concurrent use; the Client is.
type Upload struct {
	c    *Client
	sha  string
	lost time.Duration // in failed attempts since their last progress, in checks and in pauses
	err  error         // the last failure
}

// Upload starts an upload of the archive with this digest.
func (c *Client) Upload(sha string) *Upload { return &Upload{c: c, sha: sha} }

// Has asks whether the server has the archive after all, once an attempt has failed.
func (u *Upload) Has(ctx context.Context) (bool, error) {
	if u.lost > maxLost {
		return false, u.err
	}
	start := time.Now()
	have, err := u.c.HasSource(ctx, u.sha)
	err = failure(err)
	u.lost += time.Since(start)
	if err != nil {
		u.err = err
	}
	return have, err
}

// Delta has the server make the archive out of the source base, which it already has, and a delta
// (source.PackDelta). It doesn't retry.
func (u *Upload) Delta(ctx context.Context, base string, r io.ReaderAt, size int64) error {
	return u.send(ctx, "POST", "/v1/sources/"+u.sha+"/delta?base="+base, r, size)
}

// Whole sends the archive itself. When the connection breaks or stalls it asks whether the server
// has the archive after all and, if not, sends it again, at most three times; onRetry is called
// before each pause.
func (u *Upload) Whole(ctx context.Context, r io.ReaderAt, size int64, onRetry func(err error, wait time.Duration)) error {
	send := func() error { return u.send(ctx, "PUT", "/v1/sources/"+u.sha, r, size) }
	err := send()
	for _, wait := range retryWaits {
		if err == nil || ctx.Err() != nil || answered(err) || u.lost+wait > maxLost {
			return err
		}
		onRetry(err, wait)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
			u.lost += wait
		}
		var have bool
		if have, err = u.Has(ctx); err == nil && !have {
			err = send()
		}
	}
	return err
}

// answered reports whether err is an answer from eve.
func answered(err error) bool {
	var answer *APIError
	return errors.As(err, &answer)
}

// failure tells eve's own answers, which would be the same next time, from a proxy (Tailscale Serve)
// saying that it lost the server behind it: that is a broken connection.
func failure(err error) error {
	var answer *APIError
	if errors.As(err, &answer) && answer.Code == "" && answer.Status >= http.StatusBadGateway && answer.Status <= http.StatusGatewayTimeout {
		return &ErrUnreachable{fmt.Errorf("a proxy answered HTTP %d", answer.Status)}
	}
	return err
}

func (u *Upload) send(ctx context.Context, method, path string, r io.ReaderAt, size int64) error {
	if u.lost > maxLost+checkTimeout {
		return u.err
	}
	sctx, cancel := context.WithCancelCause(ctx)
	p := &progress{r: io.NewSectionReader(r, 0, size), left: size, last: time.Now()}
	var watcher sync.WaitGroup
	watcher.Go(func() { p.watch(sctx, cancel) })
	defer watcher.Wait()
	defer cancel(nil)

	req, err := http.NewRequestWithContext(httptrace.WithClientTrace(sctx, &httptrace.ClientTrace{
		GotConn: func(i httptrace.GotConnInfo) { p.setConn(i.Conn) },
	}), method, u.c.BaseURL+path, p)
	if err != nil {
		return err
	}
	req.ContentLength = size
	req.Header.Set("Authorization", "Bearer "+u.c.Token)
	req.Header.Set("Content-Type", "application/zstd")
	used := u.c.http()
	resp, err := used.Do(req)
	if err == nil {
		defer func() { _ = resp.Body.Close() }()
		err = failure(decode(resp, nil))
	}
	if err == nil || answered(err) {
		return err
	}
	u.c.leave(used)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if sctx.Err() != nil {
		err = context.Cause(sctx)
	}
	u.lost += p.quiet()
	var un *ErrUnreachable
	if !errors.As(err, &un) {
		err = &ErrUnreachable{err}
	}
	u.err = err
	return u.err
}

// progress is an upload's body. It notes when bytes last moved: the transport came for more, or
// the other end acknowledged some.
type progress struct {
	mu     sync.Mutex
	r      io.Reader
	left   int64
	conn   net.Conn
	queued int // bytes the kernel holds that were not acknowledged; -1 if it doesn't say
	last   time.Time
}

func (p *progress) Read(b []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	n, err := p.r.Read(b)
	p.left -= int64(n)
	p.last = time.Now()
	return n, err
}

func (p *progress) setConn(c net.Conn) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.conn = c
}

func (p *progress) quiet() time.Duration {
	p.mu.Lock()
	defer p.mu.Unlock()
	return time.Since(p.last)
}

func (p *progress) watch(ctx context.Context, cancel context.CancelCauseFunc) {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			if err := p.stalled(); err != nil {
				cancel(err)
				return
			}
		}
	}
}

func (p *progress) stalled() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	queued := -1
	if p.conn != nil {
		queued = unacked(p.conn)
	}
	if queued >= 0 && queued < p.queued {
		p.last = time.Now()
	}
	p.queued = queued
	limit, what := sendStall, "nothing more got through"
	switch {
	case p.left == 0 && queued <= 0:
		limit, what = answerStall, "everything was sent, but no answer came"
	case p.conn != nil && queued < 0:
		limit = blindStall
	}
	if time.Since(p.last) < limit {
		return nil
	}
	return fmt.Errorf("%w: %s for %s", ErrStalled, what, limit)
}

// unacked is how many bytes written to conn the other end has not acknowledged, or -1 if unknown.
var unacked = func(conn net.Conn) int { // a variable for tests
	for {
		t, ok := conn.(interface{ NetConn() net.Conn }) // TLS
		if !ok {
			break
		}
		conn = t.NetConn()
	}
	sc, ok := conn.(syscall.Conn)
	if !ok {
		return -1
	}
	raw, err := sc.SyscallConn()
	if err != nil {
		return -1
	}
	n := -1
	if err := raw.Control(func(fd uintptr) { n = sendQueue(fd) }); err != nil {
		return -1
	}
	return n
}

// leave makes later requests open new connections instead of using h's. Closing idle ones is not
// enough: an HTTP/2 connection stuck in the middle of an upload isn't idle, and would be used
// again. Requests already under way on h are not disturbed.
func (c *Client) leave(h *http.Client) {
	t, ok := h.Transport.(*http.Transport)
	if h.Transport == nil {
		t, ok = http.DefaultTransport.(*http.Transport)
	}
	if !ok || c.http() != h { // another upload has replaced it already
		return
	}
	fresh := *h
	fresh.Transport = t.Clone()
	c.fresh.Store(&fresh)
	t.CloseIdleConnections()
}
