package run

import (
	"os/exec"
	"time"
)

// On Windows, where only the client runs, os/exec copies the output and waits up to
// Exec.OutputDelay for its end: a pipe there cannot be asked whether it is empty.

type outputs struct{}

func pipeOutputs(*exec.Cmd, func() time.Duration) (*outputs, error) { return &outputs{}, nil }

func (*outputs) abort()                 {}
func (*outputs) start()                 {}
func (*outputs) finish(time.Time) error { return nil }
