package server

import (
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/klauspost/compress/gzip"
)

const (
	// gzipMin is the smallest body worth compressing; less fits in one packet anyway.
	gzipMin = 1 << 10
	// gzipHold is how long the encoder may keep a slow body's bytes to itself, well under the
	// client's idle timeout.
	gzipHold = 5 * time.Second
	// gzipMax caps the bodies compressed at once, and so the CPU and memory taken from builds.
	gzipMax = 4
)

// gzipWriters holds the idle encoders; when none is left, a body goes out as it is.
var gzipWriters = func() chan *gzip.Writer {
	c := make(chan *gzip.Writer, gzipMax)
	for range gzipMax {
		z, _ := gzip.NewWriterLevel(nil, gzip.BestSpeed)
		c <- z
	}
	return c
}()

// gzipped compresses h's JSON or plain text for clients that accept gzip. It wraps single routes,
// not the whole mux: event streams must not be buffered, artifacts need Range and are mostly
// compressed already, and deliveries may show webhook URLs, which are kept out of compressed bodies.
func gzipped(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Add("Vary", "Accept-Encoding")
		if r.Method != http.MethodGet || !acceptsGzip(r) || toLoopback(r) {
			h(w, r)
			return
		}
		g := &gzipWriter{ResponseWriter: w}
		defer g.cut()
		h(g, r)
		// Not deferred: after a panic the gzip trailer would make a cut body look whole.
		g.finish()
	}
}

// toLoopback reports whether r was addressed to this machine, where compressing only costs time.
// Tailscale Serve keeps the Host the client used; a proxy that does not gets a plain body.
func toLoopback(r *http.Request) bool {
	host := r.Host
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	return strings.EqualFold(host, "localhost") || net.ParseIP(strings.Trim(host, "[]")).IsLoopback()
}

func acceptsGzip(r *http.Request) bool {
	for _, e := range strings.Split(strings.Join(r.Header.Values("Accept-Encoding"), ","), ",") {
		name, params, _ := strings.Cut(e, ";")
		if !strings.EqualFold(strings.TrimSpace(name), "gzip") {
			continue
		}
		k, v, ok := strings.Cut(params, "=")
		if !ok || !strings.EqualFold(strings.TrimSpace(k), "q") {
			return true
		}
		q, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
		return err == nil && q > 0
	}
	return false
}

// gzipWriter holds the status and the first bytes back until it knows whether to compress.
type gzipWriter struct {
	http.ResponseWriter
	status   int
	started  bool
	held     []byte
	z        *gzip.Writer // nil when the body goes out as it is
	flushed  time.Time
	declared string // the handler's Content-Length, dropped when compressing
	n        int64  // body bytes compressed
}

func (g *gzipWriter) WriteHeader(status int) {
	if g.status == 0 {
		g.status = status
	}
}

func (g *gzipWriter) Write(p []byte) (int, error) {
	if !g.started {
		if len(g.held)+len(p) < gzipMin {
			g.held = append(g.held, p...)
			return len(p), nil
		}
		if err := g.start(true); err != nil {
			return 0, err
		}
	}
	return g.write(p)
}

func (g *gzipWriter) write(p []byte) (int, error) {
	if g.z == nil {
		return g.ResponseWriter.Write(p)
	}
	n, err := g.z.Write(p)
	if err != nil {
		return n, err
	}
	g.n += int64(n)
	if time.Since(g.flushed) > gzipHold {
		if err := g.z.Flush(); err != nil {
			return n, err
		}
		_ = http.NewResponseController(g.ResponseWriter).Flush()
		g.flushed = time.Now()
	}
	return n, nil
}

// start sends the headers and what was held; big says the body reached gzipMin.
func (g *gzipWriter) start(big bool) error {
	g.started = true
	h := g.Header()
	ct := h.Get("Content-Type")
	if big && h.Get("Content-Encoding") == "" && (strings.HasPrefix(ct, "application/json") || strings.HasPrefix(ct, "text/plain")) {
		select {
		case g.z = <-gzipWriters:
			g.z.Reset(g.ResponseWriter)
			g.flushed = time.Now()
			g.declared = h.Get("Content-Length")
			h.Del("Content-Length")
			h.Set("Content-Encoding", "gzip")
		default:
		}
	}
	if g.status != 0 {
		g.ResponseWriter.WriteHeader(g.status)
	}
	if len(g.held) == 0 {
		return nil
	}
	_, err := g.write(g.held)
	return err
}

// finish ends the body. One shorter than its handler declared gets no gzip trailer but a dropped
// connection, as net/http does for a plain body, so the client sees the cut.
func (g *gzipWriter) finish() {
	if !g.started {
		_ = g.start(false)
	}
	if g.z == nil {
		return
	}
	if g.declared != "" && g.declared != strconv.FormatInt(g.n, 10) || g.z.Close() != nil {
		panic(http.ErrAbortHandler)
	}
	g.release()
}

// cut runs when finish did not end the body: it sends what the encoder still holds, so the client
// gets the part that was read, but no trailer.
func (g *gzipWriter) cut() {
	if g.z != nil {
		_ = g.z.Flush()
		_ = http.NewResponseController(g.ResponseWriter).Flush()
		g.release()
	}
}

// release puts the encoder back, letting go of the connection.
func (g *gzipWriter) release() {
	g.z.Reset(nil)
	gzipWriters <- g.z
	g.z = nil
}
