package xcode_test

import (
	"bytes"
	"context"
	"io"
	"os"
	"os/user"
	"path/filepath"
	"testing"
	"time"

	"github.com/self-deprecated/eve/internal/redact"
	"github.com/self-deprecated/eve/internal/run"
	"github.com/self-deprecated/eve/internal/xcode"
)

// eve's own code, options and child environment, against the real xcodebuild.
func TestExp(t *testing.T) {
	home, _ := os.UserHomeDir()
	u, _ := user.Current()
	dev, err := xcode.DeveloperDir(context.Background(), run.Exec{})
	if err != nil {
		t.Fatal(err)
	}
	for _, team := range []string{"", "ABCDE12345"} {
		dir := filepath.Join(home, ".local/share/eve/jobs/j_exp"+team)
		tmp := filepath.Join(dir, "tmp")
		_ = os.MkdirAll(tmp, 0o700)
		env := xcode.ChildEnv(xcode.EnvSpec{Home: home, User: u.Username, TmpDir: tmp, DeveloperDir: dev})
		t.Logf("env %q", env)
		opts := filepath.Join(dir, "ExportOptions.plist")
		_ = os.WriteFile(opts, xcode.ExportOptionsPlist(xcode.ExportSpec{Destination: "upload", Team: team, InternalOnly: true, UploadSymbols: true}), 0o600)
		var raw, red bytes.Buffer
		w := redact.New(redact.Options{Home: home}).Writer(&red)
		started := time.Now()
		tools := xcode.Tools{Runner: run.Exec{}, Env: env}
		err := tools.Export(context.Background(), os.Getenv("EXP_ARCHIVE"), opts, filepath.Join(dir, "export"), nil, io.MultiWriter(w, &raw))
		_ = w.Close()
		t.Logf("team=%q err=%v proven raw=%v redacted=%v\nRAW\n%s\nREDACTED\n%s", team, err, xcode.ExportNeverUploaded(raw.Bytes(), started), xcode.ExportNeverUploaded(red.Bytes(), started), raw.String(), red.String())
		in, _ := filepath.Glob(tmp + "/*")
		t.Logf("in TMPDIR: %q", in)
	}
}
