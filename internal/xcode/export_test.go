package xcode

import (
	"bytes"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

var testBundleRE = regexp.MustCompile(`"[^"\n]*\.xcdistributionlogs"`)

// stage puts a distribution log where console says it is and returns console.
func stage(t *testing.T, console, log []byte) []byte {
	t.Helper()
	bundle := filepath.Join(t.TempDir(), "Demo.xcdistributionlogs")
	if err := os.MkdirAll(bundle, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bundle, "IDEDistribution.verbose.log"), log, 0o644); err != nil {
		t.Fatal(err)
	}
	return testBundleRE.ReplaceAll(console, []byte(`"`+bundle+`"`))
}

func read(t *testing.T, path ...string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(path...))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestExportNeverUploaded(t *testing.T) {
	for name, want := range map[string]bool{
		"no-profiles": true, "missing-profile": true, "no-team": true, "empty-team": true, "nothing-to-sign": true,
		"bad-method":  false, // its log names no failed step
		"no-account":  false, // the step that asks Apple; classified as xcode.account anyway
		"no-accounts": false, // signing, but an account problem as well
	} {
		dir := filepath.Join("testdata", "exports", name)
		started := time.Now().Add(-time.Second) // an export runs for a while before it writes its log
		console := stage(t, read(t, dir, "console.log"), read(t, dir, "IDEDistribution.verbose.log"))
		if got := ExportNeverUploaded(console, started); got != want {
			t.Errorf("%s: %v, want %v", name, got, want)
		}
	}
}

// Every real distribution log the classifier has: the ones that got as far as uploading must
// never count as proof, nor may an error that could pass.
func TestExportNeverUploadedOnRealLogs(t *testing.T) {
	proven := map[string]bool{"env.rsync/driver-distribution": true, "env.rsync/lineage-distribution": true}
	logs, _ := filepath.Glob("../classify/testdata/logs/*/*.log")
	seen := 0
	for _, p := range logs {
		log := read(t, p)
		name := filepath.Base(filepath.Dir(p)) + "/" + strings.TrimSuffix(filepath.Base(p), ".log")
		if !bytes.Contains(log, []byte("Step failed")) && !strings.HasSuffix(name, "-distribution") {
			continue
		}
		seen++
		started := time.Now().Add(-time.Second)
		console := stage(t, []byte("Created bundle at path \"x.xcdistributionlogs\".\n** EXPORT FAILED **\n"), log)
		if got := ExportNeverUploaded(console, started); got != proven[name] {
			t.Errorf("%s: %v, want %v", name, got, proven[name])
		}
	}
	if seen < 12 {
		t.Fatalf("only %d distribution logs", seen)
	}
}

func TestExportNeverUploadedNeedsEveryProof(t *testing.T) {
	started := time.Now().Add(-time.Second)
	dir := filepath.Join("testdata", "exports", "no-profiles")
	console, log := string(read(t, dir, "console.log")), string(read(t, dir, "IDEDistribution.verbose.log"))
	const domain = "IDEProfileLocatorErrorDomain Code=1"
	last := log[strings.LastIndex(log, "Step failed"):]
	cases := map[string][2]string{
		"upload on the console":       {"2026-12-26 08:53:20.000 xcodebuild[1:1] Starting upload\n" + console, log},
		"upload in the log":           {console, log + "2026-12-26 08:53:20 +0000 [MT] Uploading Demo with device token (null)\n"},
		"network error":               {console, "Error Domain=NSURLErrorDomain Code=-1009\n" + log},
		"no result line":              {strings.ReplaceAll(console, "** EXPORT FAILED **", ""), log},
		"two exports in one log":      {console + console, log},
		"log cut before the step":     {console, strings.Replace(log, last, "", 1)},
		"Apple's side failed too":     {console, strings.Replace(log, last, strings.ReplaceAll(last, domain, "DeveloperAPIServiceErrorDomain Code=1"), 1)},
		"signing failed, no reason":   {console, strings.Replace(log, last, "Step failed: <IDEDistributionSigningAssetsStep: 0x1>: Error Domain=X Code=0 \"\"\n", 1)},
		"the upload step failed":      {console, strings.Replace(log, last, "Step failed: <IDEDistributionUploadStep: 0x1>: Error Domain=X Code=0 \"\"\n", 1)},
		"a step we have never seen":   {console, strings.Replace(log, last, "Step failed: <IDEDistributionNewStep: 0x1>: Error Domain=X Code=0 \"\"\n", 1)},
		"another step failed as well": {console, log + "2026-12-26 08:53:20 +0000 [MT] Step failed: <IDEDistributionResultStep: 0x1>: x\n"},
	}
	for name, c := range cases {
		if c[0] == console && c[1] == log {
			t.Fatalf("%s: the case changes nothing", name)
		}
		if ExportNeverUploaded(stage(t, []byte(c[0]), []byte(c[1])), started) {
			t.Errorf("%s: counted as proof", name)
		}
	}
	if !ExportNeverUploaded(stage(t, []byte(console), []byte(log)), started) {
		t.Error("the untouched log must be proof")
	}
	if ExportNeverUploaded([]byte(console), time.Now()) {
		t.Error("counted as proof without the distribution log")
	}
}

func TestExportNeverUploadedIgnoresAnOlderLog(t *testing.T) {
	dir := filepath.Join("testdata", "exports", "missing-profile")
	console := stage(t, read(t, dir, "console.log"), read(t, dir, "IDEDistribution.verbose.log"))
	if ExportNeverUploaded(console, time.Now().Add(time.Minute)) {
		t.Error("a log written before the export began counted as proof")
	}
}
