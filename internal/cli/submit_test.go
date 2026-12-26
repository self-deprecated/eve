package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/self-deprecated/eve/internal/api"
	"github.com/self-deprecated/eve/internal/client"
	"github.com/self-deprecated/eve/internal/config"
)

// fakeServer answers the version and apps endpoints only, recording every request.
func fakeServer(t *testing.T, apiLevel int) (*httptest.Server, *[]string) {
	t.Helper()
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.Method+" "+r.URL.Path)
		switch r.URL.Path {
		case "/v1/version":
			_ = json.NewEncoder(w).Encode(api.VersionInfo{Version: "0.1.0", API: apiLevel})
		case "/v1/apps":
			_ = json.NewEncoder(w).Encode([]api.App{{Name: "screengate", Verbs: []api.Verb{api.VerbTestflight, api.VerbCheck}}})
		default:
			http.Error(w, "unexpected", http.StatusTeapot)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &paths
}

func submitIn(t *testing.T, srv *httptest.Server, verb string) error {
	return submitApp(t, srv, "screengate", verb)
}

func submitApp(t *testing.T, srv *httptest.Server, app, verb string) error {
	t.Helper()
	dir := t.TempDir()
	yml := "app: " + app + "\nproject: {xcodeproj: ScreenGate.xcodeproj, scheme: ScreenGate}\n"
	if err := os.WriteFile(filepath.Join(dir, "eve.yml"), []byte(yml), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	t.Setenv("XDG_STATE_HOME", t.TempDir())

	root, env := Root("test")
	env.Out, env.Err = &bytes.Buffer{}, &bytes.Buffer{}
	env.NewClient = func() (*client.Client, error) { return client.New(srv.URL, "tok"), nil }
	root.SetArgs([]string{"submit", verb, "--wait"})
	return root.Execute()
}

func TestSubmitRefusesUnavailableVerbBeforeUploading(t *testing.T) {
	srv, paths := fakeServer(t, api.APILevel)
	err := submitIn(t, srv, "device")
	var ee *ExitError
	if !errors.As(err, &ee) || ee.Code != api.ExitUsage || !strings.Contains(ee.Error(), "available: testflight, check") {
		t.Fatalf("err %v", err)
	}
	if strings.Join(*paths, ", ") != "GET /v1/version, GET /v1/apps" {
		t.Fatalf("requests %v: only the version and apps list may be fetched", *paths)
	}
}

func TestSubmitRefusesAnOlderServerBeforeUploading(t *testing.T) {
	srv, paths := fakeServer(t, 0) // a server from before API levels reports none
	err := submitIn(t, srv, "testflight")
	var ee *ExitError
	if !errors.As(err, &ee) || ee.Code != api.ExitUnavailable || !strings.Contains(ee.Error(), "older than this client (API level 0, needs") {
		t.Fatalf("err %v", err)
	}
	if strings.Join(*paths, ", ") != "GET /v1/version" {
		t.Fatalf("requests %v", *paths)
	}
}

func TestCheckOptions(t *testing.T) {
	off := false
	groups := config.RepoCheck{Test: true, Groups: map[string]config.TestGroup{"default": {}, "ui": {}}}
	for _, c := range []struct {
		name    string
		verb    api.Verb
		check   config.RepoCheck
		exec    config.RepoExec
		command []string
		f       submitFlags
		want    api.JobOptions
		wantErr string
	}{
		{name: "reuse is on by default", verb: api.VerbCheck, want: api.JobOptions{}},
		{name: "eve.yml turns reuse off", verb: api.VerbCheck, check: config.RepoCheck{Reuse: &off}, want: api.JobOptions{NoReuse: true}},
		{name: "--reuse beats eve.yml", verb: api.VerbCheck, check: config.RepoCheck{Reuse: &off}, f: submitFlags{reuse: true}, want: api.JobOptions{}},
		{name: "--no-reuse beats the default", verb: api.VerbCheck, f: submitFlags{noReuse: true}, want: api.JobOptions{NoReuse: true}},
		{
			name: "groups and supersede", verb: api.VerbCheck, check: groups, f: submitFlags{tests: []string{"ui"}, noSupersede: true},
			want: api.JobOptions{Tests: []string{"ui"}, NoSupersede: true},
		},
		{name: "contradiction", verb: api.VerbCheck, f: submitFlags{reuse: true, noReuse: true}, wantErr: "contradict"},
		{name: "unknown group", verb: api.VerbCheck, check: groups, f: submitFlags{tests: []string{"perf"}}, wantErr: `no test group "perf"`},
		{name: "check only", verb: api.VerbTestflight, f: submitFlags{tests: []string{"ui"}}, wantErr: "are for check"},
		{name: "--phone", verb: api.VerbExec, command: []string{"bash", "-c", "whoami"}, f: submitFlags{phone: true}, want: api.JobOptions{Phone: true}},
		{
			name: "eve.yml names a phone script", verb: api.VerbExec, command: []string{"bash", "ios/test-carplay.sh"},
			exec: config.RepoExec{Phone: []string{"ios/test-carplay.sh"}}, want: api.JobOptions{Phone: true},
		},
		{
			name: "a Simulator script", verb: api.VerbExec, command: []string{"bash", "ios/review-capture.sh", "dark"},
			exec: config.RepoExec{Phone: []string{"ios/test-carplay.sh"}}, want: api.JobOptions{},
		},
		{name: "--phone is for exec", verb: api.VerbCheck, f: submitFlags{phone: true}, wantErr: "--phone is for exec"},
	} {
		req := api.JobRequest{Verb: c.verb, Options: api.JobOptions{Command: c.command}}
		err := checkOptions(&req, &config.Repo{Check: c.check, Exec: c.exec}, c.f)
		req.Options.Command = nil
		switch {
		case c.wantErr != "":
			if err == nil || !strings.Contains(err.Error(), c.wantErr) {
				t.Errorf("%s: got %v, want %s", c.name, err, c.wantErr)
			}
		case err != nil || !reflect.DeepEqual(req.Options, c.want):
			t.Errorf("%s: got %+v %v, want %+v", c.name, req.Options, err, c.want)
		}
	}
}

func TestSubmitJudgesAnUnlistedAppByTheOtherAppsEntry(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/version":
			_ = json.NewEncoder(w).Encode(api.VersionInfo{Version: "0.1.0", API: api.APILevel})
		case "/v1/apps":
			_ = json.NewEncoder(w).Encode([]api.App{
				{Name: "screengate", Verbs: []api.Verb{api.VerbTestflight}},
				{Name: api.OtherApps, Verbs: []api.Verb{api.VerbCheck}},
			})
		default:
			http.Error(w, "unexpected", http.StatusTeapot)
		}
	}))
	t.Cleanup(srv.Close)
	var ee *ExitError
	if err := submitApp(t, srv, "newapp", "device"); !errors.As(err, &ee) || ee.Code != api.ExitUsage || !strings.Contains(err.Error(), "available: check") {
		t.Fatalf("an unlisted app gets the other-apps verbs: %v", err)
	}
	if err := submitApp(t, srv, "screengate", "check"); !errors.As(err, &ee) || !strings.Contains(err.Error(), "available: testflight") {
		t.Fatalf("a listed app is judged by its own entry: %v", err)
	}
	if err := submitApp(t, srv, "newapp", "check"); err == nil || strings.Contains(err.Error(), "not configured") || strings.Contains(err.Error(), "not available") {
		t.Fatalf("an unlisted app may submit what other apps can (it then fails at upload here): %v", err)
	}
}

func TestEventsModeSaysAJobIsWaitingForThePhone(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/events") {
			_ = json.NewEncoder(w).Encode(api.Result{ID: "j1", Outcome: api.StateSucceeded})
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		for i, ev := range []api.Event{
			{State: api.StateQueued, Message: "queued"},
			{State: api.StateBuilding, Message: "building"},
			{State: api.StateQueued, Message: "built; waiting for the phone"},
			{State: api.StateSucceeded, Message: "installed"},
		} {
			ev.Seq, ev.Kind = int64(i+1), api.EventTransition
			b, _ := json.Marshal(ev)
			_, _ = w.Write([]byte("data: " + string(b) + "\n\n"))
		}
	}))
	t.Cleanup(srv.Close)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	root, env := Root("test")
	var out bytes.Buffer
	env.Out, env.Err = &out, &bytes.Buffer{}
	env.NewClient = func() (*client.Client, error) { return client.New(srv.URL, "tok"), nil }
	root.SetArgs([]string{"wait", "j1", "--events"})
	if err := root.Execute(); err != nil {
		t.Fatal(err)
	}
	if lines := strings.Split(strings.TrimSpace(out.String()), "\n"); len(lines) != 4 || lines[1] != "eve j1 queued: built; waiting for the phone" {
		t.Fatalf("%q", lines)
	}
}
