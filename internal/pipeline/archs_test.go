package pipeline

import (
	"context"
	"slices"
	"testing"

	"github.com/self-deprecated/eve/internal/api"
	"github.com/self-deprecated/eve/internal/xcode"
)

func TestOnlyChecksWithoutTestsPickAnArchitecture(t *testing.T) {
	for yml, want := range map[string]bool{
		"":                          xcode.HostArch() != "",
		"check: {allArchs: true}\n": false,
		"check: {test: true}\n":     false,
	} {
		sim := &simctlSim{summary: `{"result":"Passed","totalTestCount":1,"passedTests":1}`}
		q, st, f, j := newCheckHarness(t, lineageYML+yml, sim)
		q.Exec(context.Background(), j)
		if got, _ := st.Get(context.Background(), j.ID); got.State != api.StateSucceeded {
			t.Fatalf("%q: %s %+v", yml, got.State, got.Result.Failure)
		}
		c, err := f.Find(" -scheme ") // the build, not xcodebuild -version
		if err != nil {
			t.Fatal(err)
		}
		if got := slices.Contains(c.Args, "ARCHS=arm64"); got != want {
			t.Errorf("%q: ARCHS=arm64 %v, want %v", yml, got, want)
		}
	}
}
