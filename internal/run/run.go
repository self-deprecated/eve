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
	// OutputDelay is the longest Run waits, after the command exited, for output of a child that
	// outlived it and holds the pipe (default 10 s). It stops sooner once the pipe stays empty.
	OutputDelay time.Duration
}

// quietFor is how long the output pipe must stay empty, after the command exited, before Run
// stops waiting for a surviving child. One still in the command's group (`work &`, a shell's
// `> >(tee log)`) may be about to write something that belongs to the output; one that left the
// group is a daemon. After a cancel the group is killed when the wait ends, so what is left of it
// keeps the whole delay to finish what it does on SIGINT.
func quietFor(ctx context.Context, pgid int, delay time.Duration) time.Duration {
	switch {
	case !groupAlive(pgid):
		return 500 * time.Millisecond
	case ctx.Err() != nil:
		return delay
	}
	return 2 * time.Second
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
	delay := e.OutputDelay
	if delay == 0 {
		delay = 10 * time.Second
	}
	cmd.WaitDelay = delay
	out, err := pipeOutputs(cmd, func() time.Duration { return quietFor(ctx, cmd.Process.Pid, delay) })
	if err != nil {
		return Result{ExitCode: -1}, fmt.Errorf("start %s: %w", c.Name, err)
	}

	start := time.Now()
	if err := cmd.Start(); err != nil {
		out.abort()
		return Result{ExitCode: -1}, fmt.Errorf("start %s: %w", c.Name, err)
	}
	out.start()
	pgid := cmd.Process.Pid
	if c.OnStart != nil {
		c.OnStart(pgid)
	}
	exited, done := make(chan struct{}), make(chan error, 1)
	go func() {
		err := cmd.Wait()
		close(exited)
		giveUp := time.Now().Add(delay)
		if errors.Is(err, exec.ErrWaitDelay) {
			err = nil // the command succeeded; only a surviving child held its input or output
			giveUp = time.Now()
		}
		if outErr := out.finish(giveUp); err == nil {
			err = outErr
		}
		done <- err
	}()

	var waitErr error
	select {
	case waitErr = <-done:
	case <-ctx.Done():
		interruptGroup(pgid)
		waitErr = waitInterrupted(pgid, grace, exited, done)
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

// waitInterrupted waits for an interrupted command and kills its group after grace, or once the
// command exited and all that is left of its group ignores SIGINT: a shell starts `work &` that
// way, so it would hold the output open for the whole delay only to be killed then.
func waitInterrupted(pgid int, grace time.Duration, exited <-chan struct{}, done <-chan error) error {
	kill := time.After(grace)
	var tick <-chan time.Time
	for {
		select {
		case err := <-done:
			return err
		case <-kill:
			killGroup(pgid)
			return <-done
		case <-exited:
			exited = nil
			t := time.NewTicker(100 * time.Millisecond)
			defer t.Stop()
			tick = t.C
		case <-tick:
			if allIgnoreSIGINT(pgid) {
				killGroup(pgid)
				return <-done
			}
		}
	}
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
