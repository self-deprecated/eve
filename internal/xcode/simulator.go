package xcode

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/self-deprecated/eve/internal/run"
)

// SimSpec describes a Simulator build or test run (docs/design.md §6.5). Both are Debug builds signed
// ad hoc ("Sign to Run Locally"): no team, account or login keychain is involved, but the app
// keeps its entitlements. Fully unsigned (CODE_SIGNING_ALLOWED=NO) apps lose them, and the
// Simulator's keychain refuses them.
type SimSpec struct {
	Dir          string // the project's directory
	Project      string // .xcodeproj or .xcworkspace, relative to Dir
	Scheme       string
	DerivedData  string
	XCConfig     string
	Job          string // see jobSetting
	Arch         string // builds only: the one architecture to build; "" for all of them
	SimulatorID  string // test runs only
	ResultBundle string // test runs only
	// Test selection (test runs only): a test plan, and test identifiers to run only or skip.
	TestPlan    string
	OnlyTesting []string
	SkipTesting []string
}

// SimBuildArgs returns xcodebuild's arguments for a Simulator build.
func SimBuildArgs(s SimSpec) []string {
	args := []string{
		"build", projectFlag(s.Project), s.Project, "-scheme", s.Scheme, "-configuration", "Debug",
		"-destination", "generic/platform=iOS Simulator",
	}
	if s.Arch != "" {
		args = append(args, "ARCHS="+s.Arch)
	}
	return append(args, s.common()...)
}

// TestArgs returns xcodebuild's arguments for running the scheme's tests on one Simulator.
func TestArgs(s SimSpec) []string {
	args := []string{
		"test", projectFlag(s.Project), s.Project, "-scheme", s.Scheme, "-configuration", "Debug",
		"-destination", "platform=iOS Simulator,id=" + s.SimulatorID, "-destination-timeout", "120",
		"-resultBundlePath", s.ResultBundle, "-parallel-testing-enabled", "NO",
		// On any failure xcodebuild otherwise sysdiagnoses the Simulator for up to ten minutes;
		// the result bundle and the log say what failed.
		"-collect-test-diagnostics", "never",
	}
	if s.TestPlan != "" {
		args = append(args, "-testPlan", s.TestPlan)
	}
	for _, id := range s.OnlyTesting {
		args = append(args, "-only-testing:"+id)
	}
	for _, id := range s.SkipTesting {
		args = append(args, "-skip-testing:"+id)
	}
	return append(args, s.common()...)
}

func (s SimSpec) common() []string {
	var args []string
	if s.DerivedData != "" {
		args = append(args, "-derivedDataPath", s.DerivedData)
	}
	if s.XCConfig != "" {
		args = append(args, "-xcconfig", s.XCConfig)
	}
	args = append(args, AdHocSigning...)
	return append(args, jobSetting(s.Job)...)
}

// jobSetting names the job in a build setting, which script phases see in their environment. A
// script whose environment changed runs again. Without it, one that declares outputs but not every
// file it reads would be skipped, and leave the last job's output, when builds share a source path.
func jobSetting(job string) []string {
	if job == "" {
		return nil
	}
	return []string{"EVE_JOB=" + job}
}

// AdHocSigning signs Simulator builds locally, overriding the project's team and profiles.
var AdHocSigning = []string{"CODE_SIGN_IDENTITY=-", "CODE_SIGN_STYLE=Manual", "DEVELOPMENT_TEAM=", "PROVISIONING_PROFILE_SPECIFIER="}

func (t Tools) simulatorBuild(ctx context.Context, s SimSpec, log io.Writer) error {
	return t.must(ctx, run.Cmd{Name: "/usr/bin/xcodebuild", Args: SimBuildArgs(s), Dir: s.Dir, Env: t.Env, Stdout: log, Stderr: log}, "xcodebuild build")
}

// Test runs the scheme's tests on s.SimulatorID, writing s.ResultBundle.
func (t Tools) Test(ctx context.Context, s SimSpec, log io.Writer) error {
	return t.must(ctx, run.Cmd{Name: "/usr/bin/xcodebuild", Args: TestArgs(s), Dir: s.Dir, Env: t.Env, Stdout: log, Stderr: log}, "xcodebuild test")
}

// SimulatorPrefix is a display label, never evidence of ownership.
const SimulatorPrefix = "eve-"

// SimDeviceType is a Simulator device type.
type SimDeviceType struct {
	Identifier    string `json:"identifier"`
	Name          string `json:"name"`
	ProductFamily string `json:"productFamily"`
}

// SimRuntime is an installed Simulator runtime.
type SimRuntime struct {
	Identifier string `json:"identifier"`
	Platform   string `json:"platform"`
	Version    string `json:"version"`
	// BuildVersion tells two builds of one version apart (betas); Identifier does not.
	BuildVersion string          `json:"buildversion"`
	Root         string          `json:"runtimeRoot"`
	IsAvailable  bool            `json:"isAvailable"`
	DeviceTypes  []SimDeviceType `json:"supportedDeviceTypes"`
}

// PickSimulator chooses the newest available iOS runtime and an iPhone it supports: the device
// type named want if given, else the newest "Pro" model (iPhone 17 Pro over iPhone 16 Pro Max).
// Xcode 27 can list several runtimes of one version, some for a single special device, in any
// order: see tieBefore.
func PickSimulator(runtimes []SimRuntime, want string) (runtime, deviceType string, err error) {
	var best *SimRuntime
	for i := range runtimes {
		r := &runtimes[i]
		if r.Platform != "iOS" || !r.IsAvailable {
			continue
		}
		if best == nil || versionLess(best.Version, r.Version) || !versionLess(r.Version, best.Version) && tieBefore(r, best, want) {
			best = r
		}
	}
	if best == nil {
		return "", "", fmt.Errorf("no iOS Simulator runtime is installed (Xcode > Settings > Components)")
	}
	pick, score := "", -1
	for _, d := range best.DeviceTypes {
		if d.ProductFamily != "iPhone" {
			continue
		}
		if want != "" {
			if d.Name == want {
				return best.Identifier, d.Identifier, nil
			}
			continue
		}
		if s := iphoneScore(d.Name); s > score {
			pick, score = d.Identifier, s
		}
	}
	if want != "" {
		return "", "", fmt.Errorf("iOS %s has no Simulator device type named %q", best.Version, want)
	}
	if pick == "" {
		return "", "", fmt.Errorf("iOS %s supports no iPhone Simulator", best.Version)
	}
	return best.Identifier, pick, nil
}

// tieBefore reports whether to take a over b, two runtimes of one version: the one that offers the
// wanted device type, then the general one (more device types), then the first by name.
func tieBefore(a, b *SimRuntime, want string) bool {
	offers := func(r *SimRuntime) bool {
		return slices.ContainsFunc(r.DeviceTypes, func(d SimDeviceType) bool { return d.ProductFamily == "iPhone" && d.Name == want })
	}
	if x := offers(a); x != offers(b) {
		return x
	}
	if len(a.DeviceTypes) != len(b.DeviceTypes) {
		return len(a.DeviceTypes) > len(b.DeviceTypes)
	}
	return a.Identifier < b.Identifier
}

var modelNumber = regexp.MustCompile(`^iPhone (\d+)`)

// iphoneScore ranks device types: newest model number first, then plain "Pro", then the rest.
func iphoneScore(name string) int {
	m := modelNumber.FindStringSubmatch(name)
	if m == nil {
		return 0
	}
	n, _ := strconv.Atoi(m[1])
	s := n * 10
	switch strings.TrimPrefix(name, m[0]) {
	case " Pro":
		s += 3
	case "":
		s += 2
	case " Pro Max":
		s++
	}
	return s
}

func versionLess(a, b string) bool {
	pa, pb := strings.Split(a, "."), strings.Split(b, ".")
	for i := 0; i < len(pa) || i < len(pb); i++ {
		var x, y int
		if i < len(pa) {
			x, _ = strconv.Atoi(pa[i])
		}
		if i < len(pb) {
			y, _ = strconv.Atoi(pb[i])
		}
		if x != y {
			return x < y
		}
	}
	return false
}

func (t Tools) simctl(ctx context.Context, out io.Writer, args ...string) error {
	var buf bytes.Buffer
	w := io.Writer(&buf)
	if out != nil {
		w = io.MultiWriter(&buf, out)
	}
	res, err := t.Runner.Run(ctx, run.Cmd{Name: "/usr/bin/xcrun", Args: append([]string{"simctl"}, args...), Env: t.Env, Stdout: w, Stderr: &buf, OnStart: t.OnStart})
	if err != nil {
		return fmt.Errorf("simctl %s: %w", args[0], err)
	}
	if res.ExitCode != 0 {
		return fmt.Errorf("simctl %s exited %d: %s", args[0], res.ExitCode, strings.TrimSpace(lastLine(buf.String())))
	}
	return nil
}

// Runtimes lists the installed Simulator runtimes.
func (t Tools) Runtimes(ctx context.Context) ([]SimRuntime, error) {
	var out bytes.Buffer
	if err := t.simctl(ctx, &out, "list", "-j", "runtimes", "available"); err != nil {
		return nil, err
	}
	var v struct {
		Runtimes []SimRuntime `json:"runtimes"`
	}
	if err := json.Unmarshal(out.Bytes(), &v); err != nil {
		return nil, fmt.Errorf("simctl list runtimes: %w", err)
	}
	return v.Runtimes, nil
}

// CreateSimulator creates a stopped device. Persist ownership before booting it.
func (t Tools) CreateSimulator(ctx context.Context, name, deviceType, runtime string) (string, error) {
	var out bytes.Buffer
	if err := t.simctl(ctx, &out, "create", name, deviceType, runtime); err != nil {
		return "", err
	}
	id := strings.TrimSpace(out.String())
	if !udid.MatchString(id) {
		return "", fmt.Errorf("simctl create returned %q, not a Simulator identifier", id)
	}
	return strings.ToUpper(id), nil
}

func (t Tools) BootSimulator(ctx context.Context, id string) error {
	boot, cancel := context.WithTimeout(ctx, 4*time.Minute)
	defer cancel()
	if err := t.simctl(boot, nil, "boot", id); err != nil {
		return err
	}
	if err := t.simctl(boot, nil, "bootstatus", id, "-b"); err != nil {
		return err
	}
	return nil
}

// StartSimulator begins to boot a device; AwaitBoot waits for it.
func (t Tools) StartSimulator(ctx context.Context, id string) error {
	return t.simctl(ctx, nil, "boot", id)
}

// Background moves one of this user's processes, and what it starts from then on, into macOS's
// background band, where any other work goes before it, or out of it. A variable for tests.
var Background = background

// SetSimulatorBackground does that to a whole booted device: to its launchd_sim, which every process
// in it comes from, and to those already there.
func (t Tools) SetSimulatorBackground(ctx context.Context, id string, on bool) error {
	for pass := range 2 { // the second for what was started during the first
		var out bytes.Buffer
		res, err := t.Runner.Run(ctx, run.Cmd{Name: "/bin/ps", Args: []string{"-axwwo", "pid=,ppid=,command="}, Env: t.Env, Stdout: &out, Stderr: io.Discard, Timeout: 30 * time.Second})
		if err != nil {
			return err
		}
		if res.ExitCode != 0 {
			return fmt.Errorf("ps exited %d", res.ExitCode)
		}
		children := map[int][]int{}
		var device []int
		for line := range strings.Lines(out.String()) {
			var pid, parent int
			if n, _ := fmt.Sscan(line, &pid, &parent); n < 2 {
				continue
			}
			children[parent] = append(children[parent], pid)
			if strings.Contains(line, "launchd_sim ") && strings.Contains(line, "/"+id+"/") {
				device = append(device, pid)
			}
		}
		if len(device) == 0 && pass == 0 {
			return fmt.Errorf("found no launchd_sim of Simulator %s", id)
		}
		for i := 0; i < len(device); i++ {
			if err := Background(device[i], on); err != nil {
				return fmt.Errorf("priority of process %d of Simulator %s: %w", device[i], id, err)
			}
			device = append(device, children[device[i]]...)
			delete(children, device[i]) // each process once, whatever ps says
		}
	}
	return nil
}

// AwaitBoot waits until a device has booted, and boots it if nobody has yet.
func (t Tools) AwaitBoot(ctx context.Context, id string, limit time.Duration) error {
	boot, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	return t.simctl(boot, nil, "bootstatus", id, "-b")
}

// Strain says why this Mac should not carry an idle Simulator now: macOS reports memory pressure,
// or it runs on battery. It is empty if neither holds or neither can be told.
func (t Tools) Strain(ctx context.Context) string {
	ask := func(name string, args ...string) string {
		var out bytes.Buffer
		res, err := t.Runner.Run(ctx, run.Cmd{Name: name, Args: args, Env: t.Env, Stdout: &out, Stderr: io.Discard, Timeout: 10 * time.Second})
		if err != nil || res.ExitCode != 0 {
			return ""
		}
		return out.String()
	}
	// The pressure level is 1 for normal, 2 for a warning, 4 for critical.
	pressure := 0
	_, _ = fmt.Sscan(ask("/usr/sbin/sysctl", "-n", "kern.memorystatus_vm_pressure_level"), &pressure)
	switch {
	case pressure > 1:
		return "memory pressure"
	case strings.Contains(ask("/usr/bin/pmset", "-g", "batt"), "'Battery Power'"):
		return "on battery"
	}
	return ""
}

var udid = regexp.MustCompile(`^[0-9A-Fa-f]{8}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{12}$`)

// ShutdownSimulator preserves the device's installed apps and data.
func (t Tools) ShutdownSimulator(ctx context.Context, id string) error {
	if !udid.MatchString(id) {
		return fmt.Errorf("invalid Simulator UDID %q", id)
	}
	return t.simctl(ctx, nil, "shutdown", id)
}

// DeleteSimulator removes one stopped device and its data. Callers must have proven ownership.
func (t Tools) DeleteSimulator(ctx context.Context, id string) error {
	if !udid.MatchString(id) {
		return fmt.Errorf("invalid Simulator UDID %q", id)
	}
	return t.simctl(ctx, nil, "delete", id)
}

// ResetSimulator readies a booted device for the next check without rebooting it: it
// uninstalls every app iOS did not ship (with their data), then resets privacy permissions and
// the keychain.
func (t Tools) ResetSimulator(ctx context.Context, id string) error {
	if !udid.MatchString(id) {
		return fmt.Errorf("invalid Simulator UDID %q", id)
	}
	apps, err := t.userApps(ctx, id)
	if err != nil {
		return err
	}
	for _, app := range apps {
		if err := t.simctl(ctx, nil, "uninstall", id, app); err != nil {
			return err
		}
	}
	if err := t.simctl(ctx, nil, "privacy", id, "reset", "all"); err != nil {
		return err
	}
	return t.simctl(ctx, nil, "keychain", id, "reset")
}

// userApps lists the bundle ids of the apps installed on a booted device that iOS did not ship.
func (t Tools) userApps(ctx context.Context, id string) ([]string, error) {
	var list bytes.Buffer
	if err := t.simctl(ctx, &list, "listapps", id); err != nil {
		return nil, err
	}
	// listapps prints an old-style property list; plutil turns it into JSON.
	var out, errOut bytes.Buffer
	res, err := t.Runner.Run(ctx, run.Cmd{
		Name: "/usr/bin/plutil", Args: []string{"-convert", "json", "-o", "-", "-"},
		Env: t.Env, Stdin: &list, Stdout: &out, Stderr: &errOut, OnStart: t.OnStart,
	})
	if err != nil {
		return nil, err
	}
	if res.ExitCode != 0 {
		return nil, fmt.Errorf("plutil exited %d: %s", res.ExitCode, strings.TrimSpace(lastLine(errOut.String())))
	}
	return parseUserApps(out.Bytes())
}

func parseUserApps(b []byte) ([]string, error) {
	var apps map[string]struct {
		ApplicationType string `json:"ApplicationType"`
	}
	if err := json.Unmarshal(b, &apps); err != nil {
		return nil, fmt.Errorf("simctl listapps: %w", err)
	}
	var ids []string
	for id, a := range apps {
		if a.ApplicationType == "User" {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	return ids, nil
}

type SimDevice struct {
	UDID  string `json:"udid"`
	Name  string `json:"name"`
	State string `json:"state"`
	// RFC 3339, absent if never booted. Current CoreSimulator reports lastUsedAt, set at boot
	// (not at shutdown); older releases reported lastBootedAt.
	LastUsedAt   string `json:"lastUsedAt,omitempty"`
	LastBootedAt string `json:"lastBootedAt,omitempty"`
}

// LastBoot is the latest boot time the inventory reports; zero if it reports none.
func (d SimDevice) LastBoot() (time.Time, error) {
	var latest time.Time
	for _, s := range []string{d.LastUsedAt, d.LastBootedAt} {
		if s == "" {
			continue
		}
		t, err := time.Parse(time.RFC3339Nano, s)
		if err != nil {
			return time.Time{}, fmt.Errorf("unreadable boot time %q", s)
		}
		if t.After(latest) {
			latest = t
		}
	}
	return latest, nil
}

// Simulators is an inventory, not an ownership or activity heuristic.
func (t Tools) Simulators(ctx context.Context) ([]SimDevice, error) {
	var out bytes.Buffer
	if err := t.simctl(ctx, &out, "list", "-j", "devices"); err != nil {
		return nil, err
	}
	var v struct {
		Devices map[string][]SimDevice `json:"devices"`
	}
	if err := json.Unmarshal(out.Bytes(), &v); err != nil {
		return nil, fmt.Errorf("simctl list devices: %w", err)
	}
	if v.Devices == nil {
		return nil, fmt.Errorf("simctl list devices: missing devices inventory")
	}
	var devices []SimDevice
	for _, ds := range v.Devices {
		devices = append(devices, ds...)
	}
	return devices, nil
}

// TestSummary is the part of `xcresulttool get test-results summary` eve reports.
type TestSummary struct {
	Result           string `json:"result"` // Passed, Failed, Skipped, Expected Failure, unknown
	TotalTestCount   int    `json:"totalTestCount"`
	PassedTests      int    `json:"passedTests"`
	FailedTests      int    `json:"failedTests"`
	SkippedTests     int    `json:"skippedTests"`
	ExpectedFailures int    `json:"expectedFailures"`
	TestFailures     []struct {
		TestName       string `json:"testName"`
		TargetName     string `json:"targetName"`
		FailureText    string `json:"failureText"`
		TestIdentifier string `json:"testIdentifierString"`
	} `json:"testFailures"`
}

// ParseTestSummary decodes xcresulttool's summary JSON.
func ParseTestSummary(b []byte) (TestSummary, error) {
	var s TestSummary
	if err := json.Unmarshal(b, &s); err != nil {
		return s, fmt.Errorf("xcresulttool summary: %w", err)
	}
	return s, nil
}

// ReadTestSummary summarizes a result bundle.
func (t Tools) ReadTestSummary(ctx context.Context, bundle string) (TestSummary, error) {
	var out, errOut bytes.Buffer
	res, err := t.Runner.Run(ctx, run.Cmd{
		Name: "/usr/bin/xcrun", Args: []string{"xcresulttool", "get", "test-results", "summary", "--path", bundle},
		Env: t.Env, Stdout: &out, Stderr: &errOut, OnStart: t.OnStart,
	})
	if err != nil {
		return TestSummary{}, err
	}
	if res.ExitCode != 0 {
		return TestSummary{}, fmt.Errorf("xcresulttool exited %d: %s", res.ExitCode, strings.TrimSpace(lastLine(errOut.String())))
	}
	return ParseTestSummary(out.Bytes())
}

func lastLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.LastIndexByte(s, '\n'); i >= 0 {
		return s[i+1:]
	}
	return s
}
