package client

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func logServer(t *testing.T, idle time.Duration, h http.HandlerFunc) *Client {
	t.Helper()
	old := logIdle
	logIdle = idle
	srv := httptest.NewServer(h)
	t.Cleanup(func() { srv.CloseClientConnections(); srv.Close(); logIdle = old })
	return New(srv.URL, "tok")
}

type writerFunc func(p []byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

func TestLogIsNotTruncated(t *testing.T) {
	const size = 33 << 20 // decode stops at 32 MiB
	c := logServer(t, time.Minute, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(make([]byte, size))
	})
	n := 0
	err := c.Log(context.Background(), writerFunc(func(p []byte) (int, error) { n += len(p); return len(p), nil }), "j", "p", false, 0)
	if err != nil || n != size {
		t.Fatalf("%d bytes of %d, err %v", n, size, err)
	}
}

func TestLogCutShortIsAnError(t *testing.T) {
	part := func(w http.ResponseWriter) {
		_, _ = io.WriteString(w, "part")
		w.(http.Flusher).Flush()
	}
	for name, tc := range map[string]struct {
		idle time.Duration
		want string // written before the error
		h    http.HandlerFunc
	}{
		"dropped, length known": {time.Minute, "part", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Length", "100")
			part(w)
			panic(http.ErrAbortHandler)
		}},
		"dropped, chunked": {time.Minute, "part", func(w http.ResponseWriter, _ *http.Request) {
			part(w)
			panic(http.ErrAbortHandler)
		}},
		"stalled in the body": {time.Second, "part", func(w http.ResponseWriter, r *http.Request) {
			part(w)
			<-r.Context().Done()
		}},
		"stalled before the headers": {time.Second, "", func(_ http.ResponseWriter, r *http.Request) {
			<-r.Context().Done()
		}},
	} {
		t.Run(name, func(t *testing.T) {
			c := logServer(t, tc.idle, tc.h)
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			var out bytes.Buffer
			err := c.Log(ctx, &out, "j", "p", false, 0)
			var un *ErrUnreachable
			if !errors.As(err, &un) || out.String() != tc.want {
				t.Fatalf("wrote %q, err %v", out.String(), err)
			}
			if tc.idle == time.Second && !strings.Contains(err.Error(), "no data for 1s") {
				t.Fatalf("a stall should say so: %v", err)
			}
		})
	}
}

// Only silence from the server ends a log: not its total time, nor output that is read slowly.
func TestLogMayTakeLongerThanTheIdleTimeout(t *testing.T) {
	c := logServer(t, 2*time.Second, func(w http.ResponseWriter, _ *http.Request) {
		for range 10 {
			_, _ = io.WriteString(w, "line\n")
			w.(http.Flusher).Flush()
			time.Sleep(250 * time.Millisecond)
		}
	})
	var out bytes.Buffer
	if err := c.Log(context.Background(), &out, "j", "p", false, 0); err != nil || out.Len() != 50 {
		t.Fatalf("slow server: %d bytes, err %v", out.Len(), err)
	}
	out.Reset()
	paused := false
	err := c.Log(context.Background(), writerFunc(func(p []byte) (int, error) {
		if !paused {
			paused = true
			time.Sleep(2500 * time.Millisecond)
		}
		return out.Write(p)
	}), "j", "p", false, 0)
	if err != nil || out.Len() != 50 {
		t.Fatalf("slow output: %d bytes, err %v", out.Len(), err)
	}
}

func TestLogReportsAFailedWriteAsItsOwn(t *testing.T) {
	c := logServer(t, time.Minute, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "line\n") })
	full := errors.New("disk full")
	err := c.Log(context.Background(), writerFunc(func([]byte) (int, error) { return 0, full }), "j", "p", false, 0)
	var un *ErrUnreachable
	if !errors.Is(err, full) || errors.As(err, &un) {
		t.Fatal(err)
	}
}
