package asc

import (
	"cmp"
	"context"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// buildsServer answers /v1/builds like App Store Connect: sorted, at most 200 per page, with a
// next link while builds remain. numbers are in upload order, oldest first. Apple does not
// document how version sorts, so byVersion is the caller's.
func buildsServer(t *testing.T, numbers []string, byVersion func(a, b string) int) *fake {
	t.Helper()
	newest := slices.Clone(numbers)
	slices.Reverse(newest)
	highest := slices.Clone(numbers)
	slices.SortFunc(highest, func(a, b string) int { return byVersion(b, a) })
	var f *fake
	f = newFake(t, func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		sorted := newest
		if q.Get("sort") == "-version" {
			sorted = highest
		}
		limit, _ := strconv.Atoi(q.Get("limit"))
		from, _ := strconv.Atoi(q.Get("cursor"))
		to := min(from+limit, len(sorted))
		data := []any{}
		for _, n := range sorted[from:to] {
			data = append(data, buildJSON("b"+n, n, "VALID", ""))
		}
		doc := map[string]any{"data": data}
		if to < len(sorted) {
			q.Set("cursor", strconv.Itoa(to))
			doc["links"] = map[string]string{"next": f.c.BaseURL + r.URL.Path + "?" + q.Encode()}
		}
		reply(w, 200, doc)
	})
	return f
}

func sequence(from, n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = strconv.Itoa(from + i)
	}
	return out
}

func TestLatestBuildNumberReadsAtMostTwoPages(t *testing.T) {
	const stamp = 202001010000
	outOfOrder := sequence(stamp, 3000)
	outOfOrder[2999], outOfOrder[1500] = outOfOrder[1500], outOfOrder[2999]
	dotted := make([]string, 0, 1000)
	for i := range 1000 {
		dotted = append(dotted, "1."+strconv.Itoa(i))
	}
	for _, tc := range []struct {
		name    string
		numbers []string
		want    string
	}{
		{"none", nil, ""},
		{"1", sequence(stamp, 1), "202001010000"},
		{"200", sequence(stamp, 200), "202001010199"},
		{"201", sequence(stamp, 201), "202001010200"},
		{"3000", sequence(stamp, 3000), "202001012999"},
		{"10001", sequence(stamp, 10001), "202001020000"},
		{"plain counter past a power of ten", sequence(1, 1000), "1000"},
		{"highest uploaded long ago", outOfOrder, "202001012999"},
		{"old build with a far higher number", append([]string{"999912312359"}, sequence(stamp, 3000)...), "999912312359"},
		{"dotted", dotted, "1.999"},
		{"dotted, highest is old", append([]string{"2.0"}, dotted...), "2.0"},
	} {
		for order, byVersion := range map[string]func(a, b string) int{"numeric": CompareBuildNumbers, "text": cmp.Compare[string]} {
			t.Run(tc.name+"/"+order, func(t *testing.T) {
				f := buildsServer(t, tc.numbers, byVersion)
				num, ok, err := f.c.LatestBuildNumber(context.Background(), "app1", "")
				if err != nil || num != tc.want || ok != (tc.want != "") {
					t.Errorf("latest = %q %v %v, want %q", num, ok, err, tc.want)
				}
				if n := f.count("", "/v1/builds"); n > 2 {
					t.Errorf("%d requests", n)
				}
			})
		}
	}
}

// The known gap: with version sorted as text, an old high number is missed once 200 builds sort
// above it and 200 newer ones were uploaded. This pins the limit; it is not a goal.
func TestLatestBuildNumberTextOrderGap(t *testing.T) {
	numbers := append([]string{"20261016145800"}, sequence(300, 700)...)
	for _, tc := range []struct {
		byVersion func(a, b string) int
		want      string
	}{{CompareBuildNumbers, "20261016145800"}, {cmp.Compare[string], "999"}} {
		f := buildsServer(t, numbers, tc.byVersion)
		if num, _, err := f.c.LatestBuildNumber(context.Background(), "app1", ""); err != nil || num != tc.want {
			t.Errorf("latest = %q %v, want %s", num, err, tc.want)
		}
	}
}

func TestLatestBuildNumberQueries(t *testing.T) {
	f := buildsServer(t, sequence(1, 201), CompareBuildNumbers)
	if _, _, err := f.c.LatestBuildNumber(context.Background(), "app1", "0.1.0"); err != nil {
		t.Fatal(err)
	}
	var sorts []string
	for _, c := range f.calls {
		for _, want := range []string{
			"filter%5Bapp%5D=app1",
			"filter%5BpreReleaseVersion.version%5D=0.1.0",
			"filter%5BpreReleaseVersion.platform%5D=IOS",
			"filter%5BprocessingState%5D=PROCESSING%2CFAILED%2CINVALID%2CVALID",
			"limit=200",
		} {
			if !strings.Contains(c.Query, want) {
				t.Errorf("query %s lacks %s", c.Query, want)
			}
		}
		_, sort, _ := strings.Cut(c.Query, "sort=")
		sorts = append(sorts, sort)
	}
	slices.Sort(sorts)
	if !slices.Equal(sorts, []string{"-uploadedDate", "-version"}) {
		t.Errorf("sorts %v", sorts)
	}
}

// The first request is not answered until the second arrives.
func TestLatestBuildNumberAsksAtOnce(t *testing.T) {
	var asked atomic.Int32
	second := make(chan struct{})
	f := newFake(t, func(w http.ResponseWriter, r *http.Request) {
		if asked.Add(1) == 2 {
			close(second)
		}
		select {
		case <-second:
		case <-time.After(10 * time.Second):
			t.Error("the requests are not concurrent")
		}
		reply(w, 200, map[string]any{
			"data":  []any{buildJSON("b1", "9", "VALID", "")},
			"links": map[string]string{"next": "more"},
		})
	})
	if num, _, err := f.c.LatestBuildNumber(context.Background(), "app1", ""); num != "9" || err != nil {
		t.Errorf("latest = %q %v", num, err)
	}
}

func TestLatestBuildNumberOneRequestFails(t *testing.T) {
	for _, failing := range buildNumberSorts {
		for _, more := range []bool{true, false} {
			f := newFake(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Get("sort") == failing {
					reply(w, 503, nil)
					return
				}
				doc := list(buildJSON("b1", "9", "VALID", ""))
				if more {
					doc["links"] = map[string]string{"next": "more"}
				}
				reply(w, 200, doc)
			})
			num, ok, err := f.c.LatestBuildNumber(context.Background(), "app1", "")
			if failing == "-version" && !more {
				// The newest-first page held every build; the other request does not matter.
				if num != "9" || !ok || err != nil {
					t.Errorf("one page, %s fails: %q %v %v", failing, num, ok, err)
				}
				continue
			}
			if num != "" || ok || !errors.Is(err, ErrUnavailable) {
				t.Errorf("more=%v, %s fails: %q %v %v", more, failing, num, ok, err)
			}
		}
	}
}
