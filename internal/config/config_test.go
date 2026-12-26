package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeFile(t *testing.T, dir, name, body string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestLoadServerDefaultsAndOverrides(t *testing.T) {
	dir := t.TempDir()
	p := writeFile(t, dir, "server.yml", `
team: 2559B88H6C
asc: {keyId: K, issuerId: I, keyPath: ~/k.p8}
sizeGuard:
  bundle: {growth: 25%}
apps:
  lineage:
    bundleId: ai.selfdeprecated.lineage
    export: {uploadSymbols: false}
    sizeGuard:
      bundle: {ceiling: 1GB, allowPatterns: ["*.md"]}
  driver:
    bundleId: ai.selfdeprecated.driver
`)
	s, err := LoadServer(p)
	if err != nil {
		t.Fatal(err)
	}
	if s.Listen != "127.0.0.1:4790" || filepath.Base(s.ASC.KeyPath) != "k.p8" || strings.HasPrefix(s.ASC.KeyPath, "~") {
		t.Fatalf("defaults not applied: %+v", s)
	}
	l := s.SizeGuardFor("lineage")
	if l.Bundle.Growth != 25 || l.Bundle.Ceiling != GB || l.Bundle.GrowthMin != 5*MB || len(l.Bundle.AllowPatterns) != 1 {
		t.Fatalf("lineage thresholds: %+v", l.Bundle)
	}
	if time.Duration(l.ConfirmTimeout) != 24*time.Hour {
		t.Fatalf("confirm timeout %v", l.ConfirmTimeout)
	}
	if d := s.SizeGuardFor("driver"); d.Bundle.Ceiling != 300*MB {
		t.Fatalf("driver ceiling %v", d.Bundle.Ceiling)
	}
	if !s.Apps["lineage"].InternalOnly() || s.Apps["lineage"].UploadSymbols() {
		t.Fatal("export defaults wrong")
	}
	if s.Apps["driver"].SigningMode() != SigningXcodeAccount {
		t.Fatal("signing default")
	}
}

func TestServerValidation(t *testing.T) {
	dir := t.TempDir()
	p := writeFile(t, dir, "server.yml", `
listen: 0.0.0.0:4790
apps:
  Bad_Name: {signing: manual, secrets: {X: plain}}
`)
	_, err := LoadServer(p)
	if err == nil {
		t.Fatal("expected errors")
	}
	for _, want := range []string{"team is required", "loopback", "lowercase", "bundleId", "manual signing", "file:<path>"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("missing %q in %v", want, err)
		}
	}
}

func TestUnknownFieldsRejected(t *testing.T) {
	p := writeFile(t, t.TempDir(), "server.yml", "team: T\napps: {}\nbogus: 1\n")
	if _, err := LoadServer(p); err == nil {
		t.Fatal("unknown field accepted")
	}
}

func TestLoadRepo(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "eve.yml", "app: driver\nproject: {dir: ios, xcodegen: project.yml, scheme: Driver}\n")
	r, err := LoadRepo(dir)
	if err != nil {
		t.Fatal(err)
	}
	if r.Device.Configuration != "Debug" || r.Project.Dir != "ios" {
		t.Fatalf("%+v", r)
	}
	sub := filepath.Join(dir, "ios", "Driver")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	root, err := FindRepoRoot(sub)
	if err != nil {
		t.Fatal(err)
	}
	if want, _ := filepath.EvalSymlinks(dir); root != dir && root != want {
		t.Fatalf("root %s", root)
	}
	writeFile(t, dir, "eve.yml", "app: x\nproject: {scheme: S}\n")
	if _, err := LoadRepo(dir); err == nil {
		t.Fatal("missing project kind accepted")
	}
	writeFile(t, dir, "eve.yml", "app: x\nproject: {dir: apps/mobile/ios, xcworkspace: X.xcworkspace, scheme: X}\n")
	if r, err := LoadRepo(dir); err != nil || r.Project.Xcworkspace != "X.xcworkspace" {
		t.Fatalf("workspace: %+v %v", r, err)
	}
	writeFile(t, dir, "eve.yml", "app: x\nproject: {xcodeproj: X.xcodeproj, xcworkspace: X.xcworkspace, scheme: X}\n")
	if _, err := LoadRepo(dir); err == nil {
		t.Fatal("two project kinds accepted")
	}
}

func TestServerToolPath(t *testing.T) {
	dir := t.TempDir()
	s, err := LoadServer(writeFile(t, dir, "server.yml", "team: T\npath: [/nix/store/n-nodejs/bin, /opt/homebrew/bin]\n"))
	if err != nil {
		t.Fatal(err)
	}
	if len(s.Path) != 2 || s.Path[0] != "/nix/store/n-nodejs/bin" {
		t.Fatalf("path: %v", s.Path)
	}
	for _, bad := range []string{"[bin]", "['/a:/b']"} {
		if _, err := LoadServer(writeFile(t, dir, "server.yml", "team: T\npath: "+bad+"\n")); err == nil || !strings.Contains(err.Error(), "absolute") {
			t.Errorf("path %s: %v", bad, err)
		}
	}
}

func TestParseBytes(t *testing.T) {
	for in, want := range map[string]Bytes{"20MB": 20 * MB, "1.5 GB": 1500 * MB, "512": 512, "5mb": 5 * MB} {
		got, err := ParseBytes(in)
		if err != nil || got != want {
			t.Errorf("%q: got %v %v", in, got, err)
		}
	}
	if _, err := ParseBytes("lots"); err == nil {
		t.Error("accepted garbage")
	}
}

func TestResolveSecret(t *testing.T) {
	p := writeFile(t, t.TempDir(), "s", "  hunter2\n")
	if v, err := ResolveSecret("file:" + p); err != nil || v != "hunter2" {
		t.Fatalf("%q %v", v, err)
	}
	t.Setenv("EVE_T", "x")
	if v, _ := ResolveSecret("env:EVE_T"); v != "x" {
		t.Fatal(v)
	}
	if _, err := ResolveSecret("plain"); err == nil {
		t.Fatal("plain accepted")
	}
}

func TestEveServerOverridesWithoutClientFile(t *testing.T) {
	t.Setenv("EVE_CONFIG_DIR", t.TempDir())
	t.Setenv("EVE_SERVER", "http://127.0.0.1:4791")
	c, err := LoadClient()
	if err != nil || c.Server != "http://127.0.0.1:4791" {
		t.Fatalf("%+v %v", c, err)
	}
}

func TestServerAllowExecAppliesToEveryApp(t *testing.T) {
	p := writeFile(t, t.TempDir(), "server.yml", `
team: T
allowExec: true
apps:
  lineage: {bundleId: ai.selfdeprecated.lineage}
  driver: {bundleId: ai.selfdeprecated.driver, allowExec: true}
`)
	s, err := LoadServer(p)
	if err != nil {
		t.Fatal(err)
	}
	for name, a := range s.Apps {
		if !a.AllowExec {
			t.Fatalf("%s: allowExec not applied", name)
		}
	}
}

func TestSimulatorLifecycleConfiguration(t *testing.T) {
	for _, tc := range []struct {
		body                   string
		idle, shutdown, delete time.Duration
		invalid                bool
	}{
		{"", 15 * time.Minute, 30 * time.Second, 2 * time.Hour, false},
		{"simulators: {idleTimeout: 0s, shutdownTimeout: 5s}\n", 0, 5 * time.Second, 2 * time.Hour, false},
		{"simulators: {idleTimeout: 45m, protectedDevices: [2A8D25F8-B2D2-4E62-9CCE-A0A0C764B856]}\n", 45 * time.Minute, 30 * time.Second, 2 * time.Hour, false},
		{"simulators: {deleteAfter: 2h}\n", 15 * time.Minute, 30 * time.Second, 2 * time.Hour, false},
		{"simulators: {deleteAfter: 0s}\n", 15 * time.Minute, 30 * time.Second, 0, false},
		{"simulators: {deleteAfter: -1h}\n", 0, 0, 0, true},
		{"simulators: {deleteAfter: never}\n", 0, 0, 0, true},
		{"simulators: {idleTimeout: -1m}\n", 0, 0, 0, true},
		{"simulators: {shutdownTimeout: -1s}\n", 0, 0, 0, true},
		{"simulators: {shutdownTimeout: 1ms}\n", 0, 0, 0, true},
		{"simulators: {shutdownTimeout: 3m}\n", 0, 0, 0, true},
		{"simulators: {protectedDevices: [booted]}\n", 0, 0, 0, true},
		{"simulators: {idleTimeout: yesterday}\n", 0, 0, 0, true},
	} {
		t.Run(tc.body, func(t *testing.T) {
			p := writeFile(t, t.TempDir(), "server.yml", "team: T\napps: {}\n"+tc.body)
			s, err := LoadServer(p)
			if tc.invalid {
				if err == nil {
					t.Fatal("invalid config accepted")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if s.Simulators.IdleAfter() != tc.idle || s.Simulators.ShutdownWithin() != tc.shutdown || s.Simulators.DeleteSettledAfter() != tc.delete {
				t.Fatal(s.Simulators)
			}
		})
	}
}

func TestPrepareWithin(t *testing.T) {
	for _, tc := range []struct {
		body    string
		want    time.Duration
		invalid bool
	}{
		{"", 6 * time.Hour, false},
		{"simulators: {prepareWithin: 24h}\n", 24 * time.Hour, false},
		{"simulators: {prepareWithin: 0s}\n", 0, false},
		{"simulators: {idleTimeout: 0s, deleteAfter: 0s}\n", 0, false}, // nothing would stop the device
		{"simulators: {prepareWithin: -1s}\n", 0, true},
	} {
		s, err := LoadServer(writeFile(t, t.TempDir(), "server.yml", "team: T\napps: {}\n"+tc.body))
		if (err != nil) != tc.invalid || err == nil && s.Simulators.PrepareFor() != tc.want {
			t.Errorf("%q: %v, %v", tc.body, s, err)
		}
	}
}

func TestSlotsAndPhoneHold(t *testing.T) {
	for _, tc := range []struct {
		body    string
		slots   int
		hold    time.Duration
		invalid bool
	}{
		{"", 2, 5 * time.Minute, false},
		{"slots: 1\ndevice: {hold: 0s}\n", 1, 0, false},
		{"slots: 3\ndevice: {hold: 10m}\n", 3, 10 * time.Minute, false},
		{"slots: -1\n", 0, 0, true},
		{"device: {hold: -1m}\n", 0, 0, true},
	} {
		t.Run(tc.body, func(t *testing.T) {
			s, err := LoadServer(writeFile(t, t.TempDir(), "server.yml", "team: T\napps: {}\n"+tc.body))
			if tc.invalid {
				if err == nil {
					t.Fatal("invalid config accepted")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if s.JobSlots() != tc.slots || s.Device.PhoneHold() != tc.hold {
				t.Fatalf("slots %d hold %v", s.JobSlots(), s.Device.PhoneHold())
			}
		})
	}
}

func TestRepoExecPhoneScripts(t *testing.T) {
	e := RepoExec{Phone: []string{"ios/test-carplay.sh", "ios/carplay-hands.sh"}}
	for _, c := range []struct {
		command []string
		want    bool
	}{
		{[]string{"bash", "ios/test-carplay.sh"}, true},
		{[]string{"bash", "-c", "cd ios && bash ../ios/carplay-hands.sh osa 'x'"}, true},
		{[]string{"bash", "ios/review-capture.sh", "dark"}, false},
		{nil, false},
	} {
		if got := e.UsesPhone(c.command); got != c.want {
			t.Errorf("%v: %v", c.command, got)
		}
	}
	if (RepoExec{}).UsesPhone([]string{"bash", "ios/test-carplay.sh"}) {
		t.Error("no phone scripts listed, yet one matched")
	}
}

func TestRepoExecSkipsPrepare(t *testing.T) {
	e := RepoExec{SkipPrepare: []string{"ios/click.sh", "ios/carplay.sh tap", "make shot", ""}}
	for _, c := range []struct {
		command string
		want    bool
	}{
		{"ios/click.sh", true},
		{"./ios/click.sh 10 20", true},
		{"bash ios/click.sh 10 20", true},
		{"/bin/zsh ./ios/click.sh", true},
		{"ios/carplay.sh tap 3", true},
		{"make shot", true},
		{"ios/carplay.sh", false},
		{"ios/carplay.sh build tap", false},
		{"make", false},
		{"ios/test-click.sh", false},
		{"ios/click.sh.old", false},
		{"ios/build.sh ios/click.sh", false}, // another repo script, which may need the project
		{"bash -x ios/click.sh", false},
		{"", false},
	} {
		if got := e.SkipsPrepare(strings.Fields(c.command)); got != c.want {
			t.Errorf("%q: %v", c.command, got)
		}
	}
	if e.SkipsPrepare([]string{"bash", "-c", "ios/build.sh && ios/click.sh"}) {
		t.Error("a shell command line that only mentions a listed script matched")
	}
}

func TestSimulatorBorrowLeaseLimit(t *testing.T) {
	for _, tc := range []struct {
		setting string
		want    time.Duration
		invalid bool
	}{
		{"", time.Hour, false},
		{"maxLeaseDuration: 0s", time.Hour, false},
		{"maxLeaseDuration: 2h", 2 * time.Hour, false},
		{"maxLeaseDuration: 1s", time.Second, false},
		{"maxLeaseDuration: -1m", 0, true},
		{"maxLeaseDuration: 1ms", 0, true},
		{"maxLeaseDuration: forever", 0, true},
	} {
		t.Run(tc.setting, func(t *testing.T) {
			p := writeFile(t, t.TempDir(), "server.yml", "team: T\napps: {}\nsimulators: {"+tc.setting+"}\n")
			s, err := LoadServer(p)
			if tc.invalid {
				if err == nil {
					t.Fatal("invalid cap accepted")
				}
				return
			}
			if err != nil || s.Simulators.LeaseLimit() != tc.want {
				t.Fatal(s, err)
			}
		})
	}
}

func TestRepoTestGroups(t *testing.T) {
	dir := t.TempDir()
	base := "app: driver\nproject: {xcodeproj: Driver.xcodeproj, scheme: Driver}\n"
	writeFile(t, dir, "eve.yml", base+"check:\n  test: true\n  groups:\n    default: {only: [DriverTests]}\n    ui: {only: [DriverUITests]}\n    slow: {plan: Slow}\n")
	r, err := LoadRepo(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		requested []string
		want      string
	}{
		{nil, "default"},
		{[]string{"ui"}, "default ui"},
		{[]string{"default", "slow", "ui", "slow"}, "default slow ui"},
		{[]string{"all"}, "default slow ui"},
		{[]string{"ui", "all"}, "default ui slow"},
	} {
		got, err := r.Check.TestGroupNames(c.requested)
		if err != nil || strings.Join(got, " ") != c.want {
			t.Errorf("%v: got %v %v, want %s", c.requested, got, err, c.want)
		}
	}
	if _, err := r.Check.TestGroupNames([]string{"perf"}); err == nil || !strings.Contains(err.Error(), `no test group "perf"`) || !strings.Contains(err.Error(), "default, slow, ui") {
		t.Errorf("unknown group: %v", err)
	}
	if !r.Check.ReuseOrDefault() {
		t.Error("reuse is on by default")
	}

	none := &Repo{}
	if got, err := none.Check.TestGroupNames(nil); err != nil || got != nil {
		t.Errorf("no groups: %v %v", got, err)
	}
	if _, err := none.Check.TestGroupNames([]string{"ui"}); err == nil {
		t.Error("asking for a group when eve.yml defines none must fail")
	}

	for yml, want := range map[string]string{
		"check:\n  groups:\n    default: {}\n":                            "needs check.test: true",
		"check:\n  test: true\n  groups:\n    ui: {}\n":                   `needs a "default" group`,
		"check:\n  test: true\n  groups:\n    default: {}\n    all: {}\n": `"all" is not a usable group name`,
		"check:\n  test: true\n  groups:\n    default: {}\n    UI: {}\n":  `"UI" is not a usable group name`,
	} {
		writeFile(t, dir, "eve.yml", base+yml)
		if _, err := LoadRepo(dir); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: got %v, want %s", yml, err, want)
		}
	}
	writeFile(t, dir, "eve.yml", base+"check: {reuse: false}\n")
	if r, err := LoadRepo(dir); err != nil || r.Check.ReuseOrDefault() {
		t.Errorf("check.reuse: false: %v %+v", err, r)
	}
}

func TestOtherApps(t *testing.T) {
	dir := t.TempDir()
	s, err := LoadServer(writeFile(t, dir, "server.yml", "team: T\nallowExec: true\n"+
		"apps:\n  driver: {bundleId: ai.example.driver, testflight: {group: Beta}}\n"+
		"otherApps:\n  allow: true\n  bundleId: ai.example.{app}\n  testflight: {group: Internal}\n"))
	if err != nil {
		t.Fatal(err)
	}
	if a, ok := s.AppFor("driver"); !ok || a.BundleID != "ai.example.driver" || a.Testflight.Group != "Beta" {
		t.Fatalf("a listed app keeps its own settings: %+v", a)
	}
	a, ok := s.AppFor("newapp")
	if !ok || a.BundleID != "ai.example.newapp" || a.Testflight.Group != "Internal" || !a.AllowExec || !a.InternalOnly() {
		t.Fatalf("an unlisted app gets otherApps' settings: %+v", a)
	}
	if _, ok := s.AppFor("Bad_Name"); ok {
		t.Fatal("an unlisted name must still be a valid app name")
	}

	s.OtherApps.Allow = false
	if _, ok := s.AppFor("newapp"); ok {
		t.Fatal("without otherApps.allow only listed apps build")
	}

	for yml, want := range map[string]string{
		"otherApps: {allow: true}\n":                                     "otherApps.bundleId is required",
		"otherApps: {allow: true, bundleId: ai.example.one}\n":           "must contain {app}",
		"otherApps: {allow: true, bundleId: \"x.{app}\", signing: no}\n": `otherApps.signing "no"`,
	} {
		if _, err := LoadServer(writeFile(t, dir, "server.yml", "team: T\n"+yml)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: got %v, want %s", yml, err, want)
		}
	}
	if _, err := LoadServer(writeFile(t, dir, "server.yml", "team: T\notherApps: {bundleId: \"x.{app}\"}\n")); err != nil {
		t.Errorf("settings without allow are inert: %v", err)
	}
}

func TestIncrementalFor(t *testing.T) {
	on, off := true, false
	s := Server{Apps: map[string]App{"a": {}, "on": {Incremental: &on}, "off": {Incremental: &off}}}
	if !s.IncrementalFor("a") || !s.IncrementalFor("on") || s.IncrementalFor("off") {
		t.Error("on by default, off per app")
	}
	s.Incremental = &off
	if s.IncrementalFor("a") || !s.IncrementalFor("on") {
		t.Error("an app's own setting wins over the server's")
	}
}

func TestDerivedLimit(t *testing.T) {
	for _, tc := range []struct{ dirs, slots, want int }{{0, 0, 4}, {0, 6, 6}, {1, 0, 2}, {8, 2, 8}} {
		if got := (&Server{DerivedDirs: tc.dirs, Slots: tc.slots}).DerivedLimit(); got != tc.want {
			t.Errorf("derivedDirs %d, slots %d: %d, want %d", tc.dirs, tc.slots, got, tc.want)
		}
	}
	if err := (&Server{DerivedDirs: -1}).Validate(); err == nil || !strings.Contains(err.Error(), "derivedDirs") {
		t.Errorf("a negative limit: %v", err)
	}
}
