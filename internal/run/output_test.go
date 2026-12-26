//go:build unix

package run

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// daemon leaves the command's process group and keeps its output open, as Gradle's daemon does.
const daemon = `perl -e 'setpgrp(0,0); open(F, ">", "ready"); close(F); sleep 30' & while [ ! -e ready ]; do sleep 0.02; done; `

// sh runs script in its own directory and stops what it left behind when the test ends.
func sh(t *testing.T, e Exec, script string, c Cmd) (Result, time.Duration, error) {
	t.Helper()
	c.Name, c.Args, c.Env, c.Dir = "sh", []string{"-c", script}, hostPath(), t.TempDir()
	begin := time.Now()
	res, err := e.Run(context.Background(), c)
	took := time.Since(begin)
	t.Cleanup(func() { killGroup(res.Pgid) })
	return res, took, err
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(b []byte) (int, error) { return f(b) }

func TestExecStopsWaitingForAQuietChild(t *testing.T) {
	for name, script := range map[string]string{
		"daemon":        daemon + "echo hi; exit 3",
		"in the group":  "sleep 30 & echo hi; exit 3",
		"holds stderr":  "sleep 30 >/dev/null & echo hi; exit 3",
		"holds stdin":   "sleep 30 >/dev/null 2>&1 & echo hi; exit 3",
		"no child left": "echo hi; exit 3",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var out, errOut bytes.Buffer
			res, took, err := sh(t, Exec{OutputDelay: time.Minute}, script, Cmd{Stdin: strings.NewReader("x"), Stdout: &out, Stderr: &errOut})
			if err != nil || res.ExitCode != 3 || out.String() != "hi\n" || errOut.Len() > 0 {
				t.Fatalf("exit %d, err %v, output %q %q", res.ExitCode, err, out.String(), errOut.String())
			}
			if took > 20*time.Second {
				t.Fatalf("waited %s", took)
			}
		})
	}
}

// What the command wrote before it exited is kept even when nothing can be read until long after
// both the quiet time and OutputDelay have passed.
func TestExecKeepsAllItsOutput(t *testing.T) {
	for name, tail := range map[string]string{"alone": "", "with a daemon": daemon, "with a chatty child": "(while echo x; do sleep 0.01; done) 2>/dev/null & "} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var out bytes.Buffer
			slow := writerFunc(func(b []byte) (int, error) {
				time.Sleep(700 * time.Millisecond)
				return out.Write(b)
			})
			_, _, err := sh(t, Exec{OutputDelay: 100 * time.Millisecond}, tail+"head -c 150000 /dev/zero | tr '\\0' z; echo THE-END", Cmd{Stdout: slow, Stderr: slow})
			if n := strings.Count(out.String(), "z"); err != nil || n != 150000 || !strings.Contains(out.String(), "THE-END\n") {
				t.Fatalf("err %v, %d of 150000 bytes, end seen: %v", err, n, strings.Contains(out.String(), "THE-END"))
			}
		})
	}
}

func TestExecKeepsManyMegabytes(t *testing.T) {
	t.Parallel()
	n := 0
	_, _, err := sh(t, Exec{}, daemon+"head -c 52428800 /dev/zero", Cmd{Stdout: writerFunc(func(b []byte) (int, error) { n += len(b); return len(b), nil })})
	if err != nil || n != 52428800 {
		t.Fatalf("err %v, %d bytes", err, n)
	}
}

func TestExecKeepsALateLineOfItsGroup(t *testing.T) {
	t.Parallel()
	var out bytes.Buffer
	_, _, err := sh(t, Exec{}, "(sleep 0.7; echo late) & echo hi", Cmd{Stdout: &out})
	if err != nil || out.String() != "hi\nlate\n" {
		t.Fatalf("err %v, output %q", err, out.String())
	}
}

func TestExecBoundsAChattyChild(t *testing.T) {
	t.Parallel()
	var out bytes.Buffer
	_, took, err := sh(t, Exec{OutputDelay: time.Second}, "(while echo x; do sleep 0.05; done) 2>/dev/null & echo hi", Cmd{Stdout: &out})
	if err != nil || took < 900*time.Millisecond || took > 10*time.Second {
		t.Fatalf("err %v after %s", err, took)
	}
}

// Returning early must not break the pipe of a child that was free to write until OutputDelay.
func TestExecLeavesASurvivorItsPipe(t *testing.T) {
	t.Parallel()
	mark := filepath.Join(t.TempDir(), "mark")
	var out bytes.Buffer
	_, took, err := sh(t, Exec{}, `perl -e 'setpgrp(0,0); open(R, ">", "ready"); close(R); sleep 3; $| = 1; print "late\n"; open(F, ">", $ARGV[0])' '`+mark+`' & while [ ! -e ready ]; do sleep 0.02; done; echo hi`, Cmd{Stdout: &out})
	if err != nil || out.String() != "hi\n" {
		t.Fatalf("err %v, output %q", err, out.String())
	}
	if took > 2900*time.Millisecond {
		t.Skipf("Run took %s: the machine is too busy to tell", took)
	}
	for end := time.Now().Add(20 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		if _, err := os.Stat(mark); err == nil {
			return
		}
		if time.Now().After(end) {
			t.Fatal("the child died writing its output")
		}
	}
}

func TestExecReportsAFailedWriter(t *testing.T) {
	t.Parallel()
	full := errors.New("disk full")
	var calls atomic.Int32
	_, took, err := sh(t, Exec{}, "echo one; sleep 0.2", Cmd{Stdout: writerFunc(func([]byte) (int, error) { calls.Add(1); return 0, full })})
	if !errors.Is(err, full) || calls.Load() != 1 || took > 8*time.Second {
		t.Fatalf("err %v after %d writes, %s", err, calls.Load(), took)
	}
}

func TestExecKeepsStdoutAndStderrInOrder(t *testing.T) {
	t.Parallel()
	var out bytes.Buffer
	_, _, err := sh(t, Exec{}, "for i in 1 2 3; do echo o$i; echo e$i >&2; done", Cmd{Stdout: &out, Stderr: &out})
	if err != nil || out.String() != "o1\ne1\no2\ne2\no3\ne3\n" {
		t.Fatalf("err %v, output %q", err, out.String())
	}
}

func TestExecCancelledWhileWaitingForAChildStopsIt(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	res, err := Exec{Grace: 300 * time.Millisecond}.Run(ctx, Cmd{
		Name: "sh", Args: []string{"-c", "(while echo x; do sleep 0.05; done) & exit 0"}, Env: hostPath(),
		Stdout: writerFunc(func(b []byte) (int, error) { time.AfterFunc(300*time.Millisecond, cancel); return len(b), nil }),
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err %v", err)
	}
	for end := time.Now().Add(10 * time.Second); GroupAlive(res.Pgid); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("the child survived cancellation")
		}
	}
}

// cancelled runs script, cancels it once it printed "ready", and says how long Run then took.
func cancelled(t *testing.T, e Exec, script string) (out string, took time.Duration) {
	t.Helper()
	// Commands inherit an ignored SIGINT, which a test run in the background has; a caught one
	// is reset.
	caught := make(chan os.Signal, 1)
	signal.Notify(caught, os.Interrupt)
	defer signal.Stop(caught)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var b bytes.Buffer
	var at time.Time
	res, err := e.Run(ctx, Cmd{
		Name: "sh", Args: []string{"-c", script}, Env: hostPath(), Dir: t.TempDir(),
		Stdout: writerFunc(func(p []byte) (int, error) {
			if at.IsZero() && bytes.Contains(p, []byte("ready")) {
				at = time.Now()
				cancel()
			}
			return b.Write(p)
		}),
	})
	took = time.Since(at)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err %v", err)
	}
	for end := time.Now().Add(10 * time.Second); GroupAlive(res.Pgid); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("part of the group survived cancellation")
		}
	}
	return b.String(), took
}

func TestExecCancelDoesNotWaitForAChildThatIgnoresSIGINT(t *testing.T) {
	t.Parallel()
	if _, took := cancelled(t, Exec{Grace: time.Minute, OutputDelay: time.Minute}, "sleep 300 & sleep 0.5; echo ready; wait"); took > 20*time.Second {
		t.Fatalf("took %s", took)
	}
}

// The command is gone at once; its child needs longer than any quiet time to clean up, beside one
// that ignores SIGINT.
func TestExecCancelLeavesAnObedientChildItsGrace(t *testing.T) {
	t.Parallel()
	out, _ := cancelled(t, Exec{Grace: time.Minute, OutputDelay: time.Minute}, "sleep 300 & sleep 0.5; "+
		`perl -e '$SIG{INT} = sub { sleep 3; $| = 1; print "cleaned up\n"; exit }; $| = 1; print "ready\n"; sleep 60 while 1' & wait`)
	if !strings.Contains(out, "cleaned up") {
		t.Fatalf("killed while cleaning up; output %q", out)
	}
}

func TestExecClosesItsPipes(t *testing.T) {
	fds := func() int { n, _ := os.ReadDir("/dev/fd"); return len(n) }
	var out, errOut bytes.Buffer
	_, _ = Exec{}.Run(context.Background(), Cmd{Name: "true", Env: hostPath(), Stdout: &out, Stderr: &errOut}) // opens the poller
	before := fds()
	for range 20 {
		if _, err := (Exec{}).Run(context.Background(), Cmd{Name: "/does/not/exist", Stdout: &out, Stderr: &errOut}); err == nil {
			t.Fatal("no error for a missing command")
		}
		if _, err := (Exec{}).Run(context.Background(), Cmd{Name: "true", Env: hostPath(), Stdout: &out, Stderr: &errOut}); err != nil {
			t.Fatal(err)
		}
	}
	if after := fds(); after > before+5 {
		t.Fatalf("%d files open, %d before", after, before)
	}
}
