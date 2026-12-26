package cli

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/self-deprecated/eve/internal/api"
	"github.com/self-deprecated/eve/internal/queue"
	"github.com/self-deprecated/eve/internal/store"
	"github.com/spf13/cobra"
)

// Stopping `eve serve` ends event streams at once, without a terminal event, while an upload
// already under way still completes.
func TestServeStopEndsStreamsNotUploads(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	st, err := store.Open(filepath.Join(dir, "eve.db"))
	if err != nil {
		t.Fatal(err)
	}
	tok, err := st.CreateToken(ctx, "t", false)
	if err != nil {
		t.Fatal(err)
	}
	j, _, err := st.CreateJob(ctx, store.Job{App: "driver", Verb: api.VerbCheck, Request: api.JobRequest{App: "driver", Verb: api.VerbCheck}})
	if err != nil {
		t.Fatal(err)
	}
	_ = st.Close()
	unlock, err := queue.Lock(dir, true) // keeps the job queued
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	yml := filepath.Join(dir, "server.yml")
	conf := fmt.Sprintf("listen: %s\ndataDir: %s\nteam: ABCDE12345\napps:\n  driver: {bundleId: x.driver}\n", addr, dir)
	if err := os.WriteFile(yml, []byte(conf), 0o600); err != nil {
		t.Fatal(err)
	}

	root := &cobra.Command{Use: "eve", SilenceUsage: true}
	AddServerCommands(root, &Env{Out: io.Discard, Err: io.Discard})
	root.SetArgs([]string{"serve", "--config", yml})
	serveCtx, stop := context.WithCancel(ctx)
	defer stop()
	served := make(chan error, 1)
	go func() { served <- root.ExecuteContext(serveCtx) }()

	do := func(method, path string, body io.Reader) (*http.Response, error) {
		r, _ := http.NewRequestWithContext(ctx, method, "http://"+addr+path, body)
		r.Header.Set("Authorization", "Bearer "+tok)
		return http.DefaultClient.Do(r)
	}
	for {
		resp, err := do("GET", "/v1/version", nil)
		if err == nil {
			_ = resp.Body.Close()
			break
		}
		select {
		case err := <-served:
			t.Fatal("serve ended early:", err)
		case <-time.After(20 * time.Millisecond):
		}
	}

	stream, err := do("GET", "/v1/jobs/"+j.ID+"/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stream.Body.Close() }()
	lines := bufio.NewReader(stream.Body)
	if _, err := lines.ReadString('\n'); err != nil { // the queued event: the handler is running
		t.Fatal(err)
	}

	pr, pw := io.Pipe()
	type answer struct {
		status int
		err    error
	}
	uploaded := make(chan answer, 1)
	go func() {
		resp, err := do("PUT", "/v1/sources/2d711642b726b04401627ca9fbac32f5c8530fb1903cc4db02258717921a4881", pr) // sha256("x")
		if err != nil {
			uploaded <- answer{err: err}
			return
		}
		_ = resp.Body.Close()
		uploaded <- answer{status: resp.StatusCode}
	}()
	if _, err := pw.Write([]byte("x")); err != nil {
		t.Fatal(err)
	}
	// The upload's handler is running once its temporary file exists.
	for {
		if found, _ := os.ReadDir(filepath.Join(dir, "sources")); len(found) > 0 {
			break
		}
		if ctx.Err() != nil {
			t.Fatal("the upload never started")
		}
		time.Sleep(5 * time.Millisecond)
	}

	stop()
	rest, err := io.ReadAll(lines) // on failure this ends only with the 10 s shutdown deadline
	if err != nil || strings.Contains(string(rest), `"succeeded"`) || strings.Contains(string(rest), `"interrupted"`) {
		t.Errorf("stream at shutdown: %q %v", rest, err)
	}
	select {
	case a := <-uploaded:
		t.Fatalf("the upload ended with the stream: %+v", a)
	case err := <-served:
		t.Fatal("serve left with an upload under way:", err)
	default:
	}
	_ = pw.Close()
	if a := <-uploaded; a.err != nil || a.status != http.StatusCreated {
		t.Errorf("upload across shutdown: %+v", a)
	}
	if err := <-served; err != nil {
		t.Error(err)
	}
}
