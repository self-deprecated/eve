// Package run executes external commands for the pipeline. Every command runs in its own process
// group so cancellation and restart recovery can kill the whole tree (docs/design.md §4.1), with an
// explicit environment and never through a shell that reads startup files.
package run

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"syscall"
	"time"

	"github.com/self-deprecated/eve/internal/trace"
)

// Cmd describes one command.
type Cmd struct {
	Name    string
	Args    []string
	Dir     string
	Env     []string // complete environment; nothing is inherited
	Stdin   io.Reader
	Stdout  io.Writer
	Stderr  io.Writer
	Timeout time.Duration // 0 = no timeout beyond the context
	// OnStart is called with the process group id as soon as the process has started.
	OnStart func(pgid int)
}

// String renders the command line for logs.
func (c Cmd) String() string {
	return strings.TrimSpace(c.Name + " " + strings.Join(c.Args, " "))
}

// Result is the outcome of a command that ran.
type Result struct {
	ExitCode int
	Pgid     int
	Duration time.Duration
}

// ErrTimeout is returned when Cmd.Timeout elapsed.
var ErrTimeout = errors.New("command timed out")

// Runner runs commands. Tests use Fake.
type Runner interface {
	Run(ctx context.Context, c Cmd) (Result, error)
}

// Exec is the real Runner.
type Exec struct {
	// Grace is how long a cancelled process group gets after SIGINT before SIGKILL.
	Grace time.Duration
	// OutputDelay bounds how long Run waits for the command's output after it exits (default
	// 10 s). A grandchild that left the process group (xcodebuild's `simctl diagnose` does)
	// can hold the output pipe open long after the command itself is gone.
	OutputDelay time.Duration
}

// Run starts c in a new process group and waits for it. A non-zero exit is reported in
// Result.ExitCode with a nil error; errors mean the command could not run, timed out or was
// cancelled.
func (e Exec) Run(ctx context.Context, c Cmd) (Result, error) {
	grace := e.Grace
	if grace == 0 {
		grace = 20 * time.Second
	}
	if c.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, c.Timeout)
		defer cancel()
	}
	var lines *trace.Lines
	if trace.On() && c.Stdout != nil && c.Stdout == c.Stderr {
		lines = trace.NewLines(c.Stdout, c.Name)
		c.Stdout, c.Stderr = lines, lines
	}
	cmd := exec.Command(c.Name, c.Args...)
	cmd.Dir = c.Dir
	cmd.Env = c.Env
	if cmd.Env == nil {
		cmd.Env = []string{}
	}
	cmd.Stdin = c.Stdin
	cmd.Stdout = c.Stdout
	cmd.Stderr = c.Stderr
	newGroup(cmd)
	cmd.WaitDelay = e.OutputDelay
	if cmd.WaitDelay == 0 {
		cmd.WaitDelay = 10 * time.Second
	}

	start := time.Now()
	if err := cmd.Start(); err != nil {
		return Result{ExitCode: -1}, fmt.Errorf("start %s: %w", c.Name, err)
	}
	pgid := cmd.Process.Pid
	if c.OnStart != nil {
		c.OnStart(pgid)
	}
	done := make(chan error, 1)
	go func() {
		exited := start
		if trace.On() {
			exited = trace.Exited(pgid)
		}
		err := cmd.Wait()
		if trace.On() {
			x := map[string]any{"args": c.Args, "exited": float64(exited.UnixMicro()) / 1e6, "code": exitCode(err), "waitdelay": errors.Is(err, exec.ErrWaitDelay)}
			for _, kv := range c.Env {
				if v, ok := strings.CutPrefix(kv, "TMPDIR="); ok {
					x["tmpdir"] = v
				}
			}
			if ps := cmd.ProcessState; ps != nil {
				x["cpu"] = (ps.UserTime() + ps.SystemTime()).Seconds()
			}
			if lines != nil && !lines.First.IsZero() {
				x["first"], x["last"], x["lines"] = float64(lines.First.UnixMicro())/1e6, float64(lines.Last.UnixMicro())/1e6, lines.N
			}
			trace.Emit("cmd", c.Name, start, time.Now(), x)
		}
		if errors.Is(err, exec.ErrWaitDelay) {
			err = nil // the command succeeded; only an escaped grandchild's output was cut off
		}
		done <- err
	}()

	var waitErr error
	select {
	case waitErr = <-done:
	case <-ctx.Done():
		interruptGroup(pgid)
		select {
		case waitErr = <-done:
		case <-time.After(grace):
			killGroup(pgid)
			waitErr = <-done
		}
		// The leader is gone; make sure nothing else in its group survives.
		killGroup(pgid)
		res := Result{ExitCode: exitCode(waitErr), Pgid: pgid, Duration: time.Since(start)}
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return res, ErrTimeout
		}
		return res, ctx.Err()
	}
	res := Result{ExitCode: exitCode(waitErr), Pgid: pgid, Duration: time.Since(start)}
	var exitErr *exec.ExitError
	if waitErr != nil && !errors.As(waitErr, &exitErr) {
		return res, waitErr
	}
	return res, nil
}

// KillGroup stops a process group that is not a child of this process (an orphan from a
// previous server run): SIGINT, then SIGKILL if anything is still alive after grace.
func KillGroup(pgid int, grace time.Duration) {
	if pgid <= 1 {
		return
	}
	interruptGroup(pgid)
	deadline := time.Now().Add(grace)
	for time.Now().Before(deadline) {
		if !GroupAlive(pgid) {
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
	killGroup(pgid)
}

// GroupAlive reports whether any process in the group still exists.
func GroupAlive(pgid int) bool {
	if pgid <= 1 {
		return false
	}
	return groupAlive(pgid)
}

// OwnedByUs reports whether the process group's leader still belongs to this user (pgids get
// reused).
func OwnedByUs(pgid int) bool { return ownedByUs(pgid) }

func exitCode(err error) int {
	if err == nil {
		return 0
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		if ws, ok := exitErr.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			return 128 + int(ws.Signal())
		}
		return exitErr.ExitCode()
	}
	return -1
}
