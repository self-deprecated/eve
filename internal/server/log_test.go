package server

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/self-deprecated/eve/internal/api"
	"github.com/self-deprecated/eve/internal/store"
)

// logFixture is a job with one log, "archiving"; it returns the log's file and URL path.
func logFixture(t *testing.T, content []byte) (f *fixture, file, url string) {
	t.Helper()
	f = newFixture(t, nil)
	j, _, err := f.st.CreateJob(context.Background(), store.Job{App: "driver", Verb: api.VerbTestflight})
	if err != nil {
		t.Fatal(err)
	}
	file = filepath.Join(f.dir, "jobs", j.ID, "logs", "archiving.log")
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, content, 0o644); err != nil {
		t.Fatal(err)
	}
	return f, file, "/v1/jobs/" + j.ID + "/logs/archiving"
}

// scannedTail is what ?tail=n has always answered, for lines a Scanner can hold.
func scannedTail(b []byte, n int) string {
	sc := bufio.NewScanner(bytes.NewReader(b))
	sc.Buffer(nil, 4<<20)
	var lines []string
	for sc.Scan() {
		lines = append(lines, sc.Text())
	}
	return strings.Join(lines[max(0, len(lines)-n):], "\n") + "\n"
}

func TestLogIsServedWholeOrByItsLastLines(t *testing.T) {
	block := strings.Repeat("x", 64<<10-1)
	logs := map[string]string{
		"empty": "", "newline": "\n", "blank lines": "a\n\n\n", "short": "a\nb\nc\nd\n",
		"no final newline": "a\nb\nc", "crlf": "a\r\nb\r\r\nc\r\n", "final cr": "a\nb\r", "lone cr": "a\rb\nc\n",
		"invalid utf-8": "ok\n\xff\xfe\x80\nend\n", "cr on a block's end": "a\n" + block + "\r\nb\n" + block[1:] + "\r\r\n",
		"newline on a block's start": "a\n" + block + "\n", "long lines": strings.Repeat(block+block+"\n", 3),
	}
	rng := rand.New(rand.NewSource(1))
	var mixed strings.Builder
	for mixed.Len() < 300<<10 {
		mixed.WriteString(strings.Repeat("y", rng.Intn(400)) + []string{"\n", "\r\n", "\r", "\n\n"}[rng.Intn(4)])
	}
	logs["mixed"] = mixed.String()
	f, file, url := logFixture(t, nil)
	for name, log := range logs {
		if err := os.WriteFile(file, []byte(log), 0o644); err != nil {
			t.Fatal(err)
		}
		if resp, got := f.do(t, "GET", url, f.tok, nil); resp.StatusCode != 200 || string(got) != log {
			t.Errorf("%s: whole log: status %d, %d bytes, want %d", name, resp.StatusCode, len(got), len(log))
		}
		for _, n := range []int{1, 2, 3, 500, 1 << 30} {
			if _, got := f.do(t, "GET", url+"?tail="+strconv.Itoa(n), f.tok, nil); string(got) != scannedTail([]byte(log), n) {
				t.Errorf("%s: tail=%d: %d bytes, want %d", name, n, len(got), len(scannedTail([]byte(log), n)))
			}
		}
	}
}

func TestLogTailAfterAVeryLongLine(t *testing.T) {
	long := strings.Repeat("x", 5<<20)
	f, _, url := logFixture(t, []byte("first\n"+long+"\none\ntwo\n"))
	for n, want := range map[int]string{2: "one\ntwo\n", 3: long + "\none\ntwo\n"} {
		if _, got := f.do(t, "GET", url+"?tail="+strconv.Itoa(n), f.tok, nil); string(got) != want {
			t.Errorf("tail=%d: %d bytes, want %d", n, len(got), len(want))
		}
	}
}

// hookWriter discards a response, calling hook before its first write.
type hookWriter struct {
	http.ResponseWriter
	hook func()
	n    int64
}

func (w *hookWriter) Write(p []byte) (int, error) {
	if w.hook != nil {
		w.hook()
		w.hook = nil
	}
	w.n += int64(len(p))
	return len(p), nil
}

func (f *fixture) serve(url string, hook func()) *hookWriter {
	req := httptest.NewRequest("GET", url, nil)
	req.Header.Set("Authorization", "Bearer "+f.tok)
	w := &hookWriter{ResponseWriter: httptest.NewRecorder(), hook: hook}
	f.s.Handler().ServeHTTP(w, req)
	return w
}

func TestLogStillBeingWrittenIsServedAsItWas(t *testing.T) {
	log := bytes.Repeat([]byte("line\n"), 100<<10)
	f, file, url := logFixture(t, log)
	appendMore := func() {
		a, err := os.OpenFile(file, os.O_APPEND|os.O_WRONLY, 0)
		if err != nil {
			t.Error(err)
			return
		}
		_, _ = a.Write(log)
		_ = a.Close()
	}
	w := f.serve(url, appendMore)
	if w.n != int64(len(log)) || w.Header().Get("Content-Length") != strconv.Itoa(len(log)) {
		t.Errorf("whole log: %d bytes, declared %s, want %d", w.n, w.Header().Get("Content-Length"), len(log))
	}
	if w := f.serve(url+"?tail=50000", appendMore); w.n != 50000*5 {
		t.Errorf("tail: %d bytes, want %d", w.n, 50000*5)
	}
}

func TestLogIsNotHeldInMemory(t *testing.T) {
	f, _, url := logFixture(t, bytes.Repeat([]byte("a line of a log\n"), 1<<20)) // 16 MB
	for _, q := range []string{"", "?tail=100"} {
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		f.serve(url+q, nil)
		runtime.ReadMemStats(&after)
		if got := after.TotalAlloc - before.TotalAlloc; got > 2<<20 {
			t.Errorf("GET log%s allocated %d bytes for a 16 MB log", q, got)
		}
	}
}

func TestLogFileIsClosedWhenTheClientLeaves(t *testing.T) {
	if _, err := os.Stat("/proc/self/fd"); err != nil {
		t.Skip("needs /proc")
	}
	f, file, url := logFixture(t, bytes.Repeat([]byte("a line of a log\n"), 1<<20))
	open := func() (n int) {
		fds, _ := os.ReadDir("/proc/self/fd")
		for _, fd := range fds {
			if to, _ := os.Readlink("/proc/self/fd/" + fd.Name()); to == file {
				n++
			}
		}
		return n
	}
	for _, q := range []string{"", "?tail=1000000"} {
		req, _ := http.NewRequest("GET", f.srv.URL+url+q, nil)
		req.Header.Set("Authorization", "Bearer "+f.tok)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.CopyN(io.Discard, resp.Body, 1000); err != nil {
			t.Fatal(err)
		}
		if open() != 1 {
			t.Errorf("log%s: %d open files while streaming, want 1", q, open())
		}
		_ = resp.Body.Close()
		for end := time.Now().Add(20 * time.Second); open() > 0; time.Sleep(10 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatalf("log%s: file still open after the client left", q)
			}
		}
	}
}
