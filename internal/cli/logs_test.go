package cli

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/self-deprecated/eve/internal/api"
	"github.com/self-deprecated/eve/internal/client"
)

func TestLogsExitsUnavailableWhenTheLogIsCutShort(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "line\n")
		w.(http.Flusher).Flush()
		if strings.HasSuffix(r.URL.Path, "/cut") {
			panic(http.ErrAbortHandler)
		}
	}))
	defer srv.Close()
	for phase, want := range map[string]int{"whole": api.ExitOK, "cut": api.ExitUnavailable} {
		var out, errOut bytes.Buffer
		root, env := Root("test")
		env.Out, env.Err = &out, &errOut
		env.NewClient = func() (*client.Client, error) { return client.New(srv.URL, "tok"), nil }
		root.SetArgs([]string{"logs", "j_1", "--phase", phase})
		code := Main(root, env)
		if code != want || out.String() != "line\n" || strings.Contains(errOut.String(), "cut short") != (want != 0) {
			t.Errorf("%s: exit %d, out %q, err %q", phase, code, out.String(), errOut.String())
		}
	}
}
