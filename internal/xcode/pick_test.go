package xcode

import (
	"encoding/json"
	"os"
	"slices"
	"testing"
)

// The runtimes a GitHub Mac with Xcode 27.0 lists (simctl's JSON, fields eve does not read left
// out). Two are iOS 27.2; other hosts list those two the other way round.
func TestPickSimulatorAmongRuntimesOfOneVersion(t *testing.T) {
	const runtime, device = "com.apple.CoreSimulator.SimRuntime.", "com.apple.CoreSimulator.SimDeviceType."
	b, err := os.ReadFile("testdata/runtimes-xcode27.json")
	if err != nil {
		t.Fatal(err)
	}
	var v struct {
		Runtimes []SimRuntime `json:"runtimes"`
	}
	if err := json.Unmarshal(b, &v); err != nil {
		t.Fatal(err)
	}
	withoutGeneral := slices.DeleteFunc(slices.Clone(v.Runtimes), func(r SimRuntime) bool { return r.Identifier == runtime+"iOS-27-2" })
	for _, c := range []struct {
		name, want      string
		runtimes        []SimRuntime
		runtime, device string // "" for an error
	}{
		{"default is the general runtime", "", v.Runtimes, "iOS-27-2", "iPhone-18-Pro"},
		{"the wanted type is in the general one", "iPhone 17 Pro", v.Runtimes, "iOS-27-2", "iPhone-17-Pro"},
		{"the wanted type is in the special one", "iPhone Duo", v.Runtimes, "iOS-27-2-iPhone19-4", "iPhone-Duo"},
		{"nobody offers the wanted type", "iPhone 4", v.Runtimes, "", ""},
		{"no tie: the newest, whatever it offers", "", withoutGeneral, "iOS-27-2-iPhone19-4", "iPhone-Duo"},
	} {
		for range 2 {
			r, d, err := PickSimulator(c.runtimes, c.want)
			if c.runtime == "" {
				if err == nil {
					t.Errorf("%s: got %s %s, want an error", c.name, r, d)
				}
			} else if err != nil || r != runtime+c.runtime || d != device+c.device {
				t.Errorf("%s: got %s %s %v", c.name, r, d, err)
			}
			slices.Reverse(c.runtimes)
		}
	}
}
