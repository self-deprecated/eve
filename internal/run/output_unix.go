//go:build unix

package run

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"time"

	"golang.org/x/sys/unix"
)

// output copies one of a command's output pipes to its writer. os/exec would do that too, but
// after the command exits it can only wait for the end of the pipe, which a surviving child
// holds off, or for a fixed time. Reading the pipe here shows when it is empty.
type output struct {
	pr   *os.File
	w    io.Writer
	exit chan time.Time // when to give up at the latest; sent once, after the command exited
	done chan error
	// quiet says how long the pipe must stay empty before a surviving child's output is given up.
	quiet func() time.Duration
}

type outputs struct {
	all []*output
	pws []*os.File
}

// pipeOutputs gives cmd pipes of our own for the writers os/exec would copy to.
func pipeOutputs(cmd *exec.Cmd, quiet func() time.Duration) (*outputs, error) {
	o := &outputs{}
	pipe := func(w io.Writer) (io.Writer, error) {
		if _, ok := w.(*os.File); ok || w == nil {
			return w, nil // the command writes there itself
		}
		pr, pw, err := os.Pipe()
		if err != nil {
			return nil, err
		}
		o.pws = append(o.pws, pw)
		o.all = append(o.all, &output{pr: pr, w: w, exit: make(chan time.Time, 1), done: make(chan error, 1), quiet: quiet})
		return pw, nil
	}
	same := cmd.Stderr != nil && sameWriter(cmd.Stdout, cmd.Stderr)
	var err error
	if cmd.Stdout, err = pipe(cmd.Stdout); err == nil {
		if same {
			cmd.Stderr = cmd.Stdout // one pipe keeps the two in order
		} else {
			cmd.Stderr, err = pipe(cmd.Stderr)
		}
	}
	if err != nil {
		o.abort()
		return nil, err
	}
	return o, nil
}

// sameWriter compares like os/exec: a writer of an uncomparable type equals nothing.
func sameWriter(a, b io.Writer) bool {
	defer func() { _ = recover() }()
	return a == b
}

// abort closes everything when the command did not start.
func (o *outputs) abort() {
	for _, p := range o.pws {
		_ = p.Close()
	}
	for _, p := range o.all {
		_ = p.pr.Close()
	}
}

// start begins copying; the command has its own copies of the write ends.
func (o *outputs) start() {
	for _, p := range o.pws {
		_ = p.Close()
	}
	for _, p := range o.all {
		go p.copy()
	}
}

// finish waits, after the command exited, until its output is written and any surviving child
// has gone quiet or giveUp has passed. It returns the first error of a writer.
func (o *outputs) finish(giveUp time.Time) error {
	for _, p := range o.all {
		p.exit <- giveUp
		_ = p.pr.SetReadDeadline(time.Now()) // wakes a waiting read
	}
	var first error
	for _, p := range o.all {
		if err := <-p.done; err != nil && first == nil {
			first = err
		}
	}
	return first
}

func (o *output) copy() {
	buf := make([]byte, 32<<10)
	for {
		_, more, err := o.next(buf)
		if errors.Is(err, os.ErrDeadlineExceeded) {
			break // the command exited
		}
		if !more {
			_ = o.pr.Close()
			o.done <- err
			return
		}
	}
	giveUp := <-o.exit
	err, open := o.drain(buf, giveUp)
	o.done <- err
	if open {
		// A surviving child may still write: until giveUp it must not get a broken pipe.
		_ = o.pr.SetReadDeadline(giveUp)
		_, _ = io.Copy(io.Discard, o.pr)
	}
	_ = o.pr.Close()
}

// next copies one read of n bytes; more is false at the end of the pipe or on an error.
func (o *output) next(buf []byte) (n int, more bool, err error) {
	n, err = o.pr.Read(buf)
	if n > 0 {
		m, werr := o.w.Write(buf[:n])
		if werr == nil && m != n {
			werr = io.ErrShortWrite
		}
		if werr != nil {
			return n, false, werr
		}
	}
	if err == io.EOF {
		return n, false, nil
	}
	return n, err == nil, err
}

// drain copies what is left after the command exited. What it wrote itself is by then all in the
// pipe, ahead of anything a surviving child writes later, and is copied however long that takes;
// time only limits the wait for more. open reports whether the pipe may still have a writer.
func (o *output) drain(buf []byte, giveUp time.Time) (err error, open bool) {
	owed, known := pending(o.pr)
	since := time.Now() // when the pipe was last seen in use
	for {
		until := giveUp
		if q := since.Add(o.quiet()); known && q.Before(until) {
			until = q
		}
		over := !time.Now().Before(until)
		n, ok := pending(o.pr) // after the clock: only an empty pipe counts as quiet
		known = known && ok
		late := !time.Now().Before(giveUp)
		switch {
		case n > 0 && (owed > 0 || !late):
			_ = o.pr.SetReadDeadline(time.Time{}) // there is something: this read cannot block
		case late || over && known:
			return nil, true
		default:
			_ = o.pr.SetReadDeadline(until)
		}
		read, more, err := o.next(buf)
		switch {
		case errors.Is(err, os.ErrDeadlineExceeded):
			// Look again: something may have come, or the wait may have become longer.
		case !more:
			return err, false
		default:
			owed -= read
			since = time.Now()
		}
	}
}

// pending is how many bytes wait in the pipe.
func pending(f *os.File) (n int, ok bool) {
	c, err := f.SyscallConn()
	if err != nil {
		return 0, false
	}
	if cerr := c.Control(func(fd uintptr) { n, err = unix.IoctlGetInt(int(fd), fionread) }); cerr != nil || err != nil {
		return 0, false
	}
	return n, true
}
