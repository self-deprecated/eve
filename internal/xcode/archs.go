package xcode

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"runtime"
)

// HostArch is the architecture to build for the Simulator when only one is needed: the build Mac's
// own, which is what its Simulators run. It is "" (every architecture) on an Intel Mac.
func HostArch() string { return hostArch(runtime.GOARCH) }

func hostArch(goarch string) string {
	if goarch == "arm64" {
		return "arm64"
	}
	return ""
}

// SimulatorBuild runs a Simulator build. One for a single architecture (s.Arch) that some target
// excludes runs again for every architecture, whatever it ended with: a target with nothing to
// compile may "succeed".
func (t Tools) SimulatorBuild(ctx context.Context, s SimSpec, log io.Writer) error {
	if s.Arch != "" {
		w := &archWatch{w: log}
		err := t.simulatorBuild(ctx, s, w)
		if !w.seen || ctx.Err() != nil {
			return err
		}
		_, _ = fmt.Fprintf(log, "\n=== eve: a target excludes %s; building for every architecture ===\n", s.Arch)
		s.Arch = ""
	}
	return t.simulatorBuild(ctx, s, log)
}

// archTrouble is what xcodebuild prints when a target excludes the architecture asked for. A library
// without it that the project does not exclude fails a build for every architecture too, so its
// linker errors are not here.
var archTrouble = [][]byte{
	[]byte("None of the architectures in ARCHS"),
	[]byte("No architectures to compile for"),
}

// archWatch passes a log on and notes whether it has any of archTrouble.
type archWatch struct {
	w    io.Writer
	tail []byte // the end of what was written, in case a message is split between writes
	seen bool
}

func (a *archWatch) Write(p []byte) (int, error) {
	if !a.seen {
		buf := append(a.tail, p...)
		for _, m := range archTrouble {
			a.seen = a.seen || bytes.Contains(buf, m)
		}
		a.tail = append([]byte(nil), buf[max(0, len(buf)-100):]...)
	}
	return a.w.Write(p)
}
