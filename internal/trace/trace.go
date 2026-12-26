// Package trace (experiment only) appends one JSON line per span to $EVE_TRACE.
package trace

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

var (
	mu  sync.Mutex
	out *os.File
	src = "client"
)

func init() {
	if p := os.Getenv("EVE_TRACE"); p != "" {
		out, _ = os.OpenFile(p, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	}
	for _, a := range os.Args {
		if a == "serve" {
			src = "server"
		}
	}
	Point("process", "main")
}

// Proto reports whether $EVE_PROTO names a throwaway prototype.
func Proto(n string) bool { return strings.Contains(os.Getenv("EVE_PROTO"), n) }

func On() bool { return out != nil }

func sec(t time.Time) float64 { return float64(t.UnixMicro()) / 1e6 }

// Emit writes one span.
func Emit(kind, name string, from, to time.Time, extra map[string]any) {
	if out == nil {
		return
	}
	m := map[string]any{"src": src, "pid": os.Getpid(), "kind": kind, "name": name, "t0": sec(from), "t1": sec(to)}
	for k, v := range extra {
		m[k] = v
	}
	b, _ := json.Marshal(m)
	mu.Lock()
	_, _ = out.Write(append(b, '\n'))
	mu.Unlock()
}

func Point(kind, name string) { n := time.Now(); Emit(kind, name, n, n, nil) }

// Span is used as defer trace.Span("step", "x")().
func Span(kind, name string) func() {
	t := time.Now()
	return func() { Emit(kind, name, t, time.Now(), nil) }
}

// Exited blocks until pid has exited, without reaping it.
func Exited(pid int) time.Time {
	nowait := uintptr(0x20) // darwin
	if _, err := os.Stat("/proc/self"); err == nil {
		nowait = 0x1000000
	}
	var info [256]byte
	for {
		_, _, e := syscall.Syscall6(syscall.SYS_WAITID, 1, uintptr(pid), uintptr(unsafe.Pointer(&info[0])), 4|nowait, 0, 0)
		if e != syscall.EINTR {
			return time.Now()
		}
	}
}

var mark = regexp.MustCompile(`^(Command line|Resolve Package Graph|Resolved source|Fetching|Updating|Checking out|Cloning|Creating working|Computed|Computing|Prepare packages|ComputeTarget|CreateBuild|SendProject|Build description|ClangStatCache|Testing started|Test Suite '(All|Selected)|\*\* |Test session|\s+Executed|note: Using|Writing result|\d{4}-\d\d-\d\d .*(IDE|xcodebuild))`)

// Lines passes output on and emits the lines that follow a silence, and the milestones.
type Lines struct {
	W           io.Writer
	Cmd         string
	First, Last time.Time
	began       time.Time
	N           int
	prev        string
	buf         []byte
	marks       int
}

func NewLines(w io.Writer, cmd string) *Lines {
	n := time.Now()
	return &Lines{W: w, Cmd: cmd, Last: n, began: n}
}

func (l *Lines) Write(p []byte) (int, error) {
	now := time.Now()
	if l.First.IsZero() {
		l.First = now
	}
	quiet := now.Sub(l.Last) > 200*time.Millisecond
	l.buf = append(l.buf, p...)
	for {
		i := bytes.IndexByte(l.buf, '\n')
		if i < 0 {
			break
		}
		s := string(l.buf[:i])
		l.buf = l.buf[i+1:]
		if strings.TrimSpace(s) == "" {
			continue
		}
		l.N++
		if quiet || (mark.MatchString(s) && l.marks < 80) {
			if !quiet {
				l.marks++
			}
			Emit("line", cut(s), l.Last, now, map[string]any{"after": cut(l.prev), "cmd": l.Cmd})
			quiet = false
			l.Last = now
		}
		l.prev = s
	}
	l.Last = now
	return l.W.Write(p)
}

func cut(s string) string {
	if len(s) > 160 {
		s = s[:160]
	}
	return s
}

// Transport times each request up to its response headers.
type Transport struct{ T http.RoundTripper }

func (t Transport) RoundTrip(r *http.Request) (*http.Response, error) {
	defer Span("http", r.Method+" "+r.URL.Path)()
	return t.T.RoundTrip(r)
}
