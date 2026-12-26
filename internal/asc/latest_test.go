package asc

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

type storeBuild struct {
	id, number string
	uploaded   time.Time // zero: Apple sends null
}

// appStore answers /v1/builds like App Store Connect: in the order asked for, a page at a time,
// with a next link while builds remain and the total in meta. Apple does not document the order
// of an unsorted listing or how version sorts; byVersion stands in for both.
type appStore struct {
	*fake
	mu        sync.Mutex
	builds    []storeBuild
	ids       int
	pageSize  int // at most this many per page, whatever the limit asked for
	byVersion func(a, b string) int
	noTotal   bool
	endsAfter int    // listings lack the next link from this build on; 0 for never
	failFrom  int    // requests from this one on fail; 0 for none
	during    func() // runs, locked, after each page
	requests  int
	sorts     []string
	sorted    []storeBuild // the last listing, for sortedKey
	sortedKey string
}

func newAppStore(t *testing.T, byVersion func(a, b string) int, builds ...storeBuild) *appStore {
	t.Helper()
	s := &appStore{pageSize: 200, byVersion: byVersion}
	for _, b := range builds {
		s.add(b.number, b.uploaded)
	}
	s.fake = newFake(t, func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.requests++
		if s.failFrom > 0 && s.requests >= s.failFrom {
			reply(w, 403, appleError("FORBIDDEN", "no"))
			return
		}
		q := r.URL.Query()
		s.sorts = append(s.sorts, q.Get("sort"))
		key := fmt.Sprint(q.Get("sort"), s.ids, len(s.builds)) // changes with every upload or removal
		if s.sortedKey != key {
			s.sortedKey, s.sorted = key, slices.Clone(s.builds)
			slices.SortStableFunc(s.sorted, func(a, b storeBuild) int {
				if q.Get("sort") == "-uploadedDate" {
					return b.uploaded.Compare(a.uploaded)
				}
				return s.byVersion(b.number, a.number)
			})
		}
		sorted := s.sorted
		limit, _ := strconv.Atoi(q.Get("limit"))
		from, _ := strconv.Atoi(q.Get("cursor"))
		from = min(from, len(sorted))
		to := min(from+min(limit, s.pageSize), len(sorted))
		data := []any{}
		for _, b := range sorted[from:to] {
			attrs := map[string]any{"version": b.number, "uploadedDate": nil}
			if !b.uploaded.IsZero() {
				attrs["uploadedDate"] = b.uploaded.Format(time.RFC3339)
			}
			data = append(data, map[string]any{"type": "builds", "id": b.id, "attributes": attrs})
		}
		doc := map[string]any{"data": data}
		if !s.noTotal {
			doc["meta"] = map[string]any{"paging": map[string]any{"total": len(sorted), "limit": limit}}
		}
		if to < len(sorted) && (s.endsAfter == 0 || to < s.endsAfter) {
			q.Set("cursor", strconv.Itoa(to))
			doc["links"] = map[string]string{"next": s.c.BaseURL + r.URL.Path + "?" + q.Encode()}
		}
		if s.during != nil {
			s.during()
		}
		reply(w, 200, doc)
	})
	s.c.MarkDir = t.TempDir()
	return s
}

func (s *appStore) add(number string, uploaded time.Time) {
	s.ids++
	s.builds = append(s.builds, storeBuild{"b" + strconv.Itoa(s.ids), number, uploaded})
}

// lookup returns the latest build number and the requests it took.
func (s *appStore) lookup(t *testing.T) (string, int) {
	t.Helper()
	before := s.requests
	num, ok, err := s.c.LatestBuildNumber(context.Background(), "app1", "")
	if err != nil || ok != (num != "") {
		t.Fatalf("latest = %q %v %v", num, ok, err)
	}
	return num, s.requests - before
}

// fullScan is LatestBuildNumber as it was before marks, without its limit of 50 pages.
func (s *appStore) fullScan(t *testing.T) string {
	t.Helper()
	q := url.Values{
		"filter[app]":                        {"app1"},
		"filter[preReleaseVersion.platform]": {Platform},
		"filter[processingState]":            {allProcessingStates},
		"fields[builds]":                     {"version"},
		"limit":                              {"200"},
	}
	var best string
	err := s.c.getPages(context.Background(), "/v1/builds?"+q.Encode(), maxScanPages, func(doc *document) (bool, error) {
		builds, err := doc.list()
		if err != nil {
			return false, err
		}
		for _, r := range builds {
			var a struct {
				Version string `json:"version"`
			}
			if json.Unmarshal(r.Attributes, &a) == nil && a.Version != "" &&
				(best == "" || CompareBuildNumbers(a.Version, best) > 0) {
				best = a.Version
			}
		}
		return false, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return best
}

var (
	firstUpload = time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	orders      = map[string]func(a, b string) int{"numeric": CompareBuildNumbers, "text": cmp.Compare[string]}
)

// history is n builds uploaded six hours apart, numbered up from from.
func history(from, n int) []storeBuild {
	out := make([]storeBuild, n)
	for i := range out {
		out[i] = storeBuild{number: strconv.Itoa(from + i), uploaded: firstUpload.Add(time.Duration(i) * 6 * time.Hour)}
	}
	return out
}

func TestLatestBuildNumberSizes(t *testing.T) {
	for _, tc := range []struct{ builds, first, later int }{
		{0, 1, 1}, {1, 1, 1}, {200, 1, 1}, {201, 2, 1}, {3000, 15, 1}, {10001, 51, 1},
	} {
		for order, byVersion := range orders {
			t.Run(fmt.Sprintf("%d/%s", tc.builds, order), func(t *testing.T) {
				t.Parallel()
				s := newAppStore(t, byVersion, history(1, tc.builds)...)
				check := func(what string, wantRequests int) {
					t.Helper()
					num, n := s.lookup(t)
					if want := s.highest(); num != want || n != wantRequests {
						t.Errorf("%s: %q in %d requests, want %q in %d", what, num, n, want, wantRequests)
					}
				}
				if scan := s.fullScan(t); scan != s.highest() {
					t.Fatalf("the old scan finds %q, the store has %q", scan, s.highest())
				}
				check("first", tc.first)
				check("again", tc.later)
				if tc.builds > 1 {
					last := s.builds[len(s.builds)-1].uploaded
					s.add("20991231235959", last.Add(time.Hour)) // far higher
					check("after an upload", map[bool]int{true: 2, false: 1}[tc.builds == 200])
					s.add("7", last.Add(2*time.Hour)) // the highest is no longer the newest
					check("after a low upload", 1)
				}
				if slices.Contains(s.sorts, "-version") {
					t.Error("relied on Apple's order of version")
				}
			})
		}
	}
}

// Random histories: after every change the lookup must answer what reading every build does.
func TestLatestBuildNumberMatchesFullScan(t *testing.T) {
	for seed := range uint64(40) {
		order := []string{"numeric", "text"}[seed%2]
		t.Run(fmt.Sprintf("%d/%s", seed, order), func(t *testing.T) {
			t.Parallel()
			rng := rand.New(rand.NewPCG(seed, 1))
			now := firstUpload
			number := func() string {
				switch rng.IntN(6) {
				case 0:
					return now.Format("200601021504")
				case 1:
					return now.Format("20060102150405")
				case 2:
					return fmt.Sprintf("%d.%d.%d", rng.IntN(4), rng.IntN(30), rng.IntN(30))
				case 3:
					return strconv.Itoa(rng.IntN(20))
				default:
					return strconv.Itoa(rng.IntN(100000))
				}
			}
			upload := func(s *appStore) {
				now = now.Add(time.Duration(rng.IntN(20*60)) * time.Minute)
				s.add(number(), now)
			}
			s := newAppStore(t, orders[order])
			s.pageSize = 5 + rng.IntN(20)
			for range rng.IntN(150) {
				upload(s)
			}
			for step := range 25 {
				what, removed := "nothing new", false
				switch rng.IntN(10) {
				case 0, 1, 2:
					what = "uploads"
					for range 1 + rng.IntN(5) {
						upload(s)
					}
				case 3:
					what = "a build that shows up late"
					s.add(number(), now.Add(-time.Duration(rng.IntN(60*24))*time.Hour))
				case 4:
					what = "a build without an upload date"
					s.add(number(), time.Time{})
				case 5:
					if len(s.builds) > 0 {
						what, removed = "a build that is gone", true
						i := rng.IntN(len(s.builds))
						s.builds = slices.Delete(s.builds, i, i+1)
					}
				case 6:
					what = "a damaged mark"
					data, err := os.ReadFile(s.c.markPath("app1"))
					if err == nil {
						err = os.WriteFile(s.c.markPath("app1"), data[:rng.IntN(len(data)-2)], 0o600)
					}
					if err != nil && !errors.Is(err, os.ErrNotExist) {
						t.Fatal(err)
					}
				case 7:
					what = "another key"
					s.c.KeyID = "KEY" + strconv.Itoa(step)
				case 8:
					what = "uploads during the lookup"
					s.during = func() {
						if rng.IntN(3) == 0 {
							upload(s)
						}
					}
				}
				low := s.highest()
				got, _ := s.lookup(t)
				s.during = nil
				high := s.fullScan(t)
				switch {
				case what == "uploads during the lookup":
					// Any answer between before and after is one the old scan could give.
					if less(got, low) || less(high, got) {
						t.Fatalf("step %d, %s: got %q, want %q to %q", step, what, got, low, high)
					}
				case removed:
					if less(got, high) {
						t.Fatalf("step %d, %s: got %q, below %q", step, what, got, high)
					}
					// It may stay higher while the mark remembers the build. Start afresh.
					if less(high, got) {
						_ = os.Remove(s.c.markPath("app1"))
					}
				case less(got, high) || less(high, got):
					t.Fatalf("step %d, %s: got %q, want %q", step, what, got, high)
				}
			}
		})
	}
}

// highest is the highest number right now, without requests.
func (s *appStore) highest() string {
	var best string
	for _, b := range s.builds {
		if less(best, b.number) {
			best = b.number
		}
	}
	return best
}

func less(a, b string) bool {
	if a == "" || b == "" {
		return a == "" && b != ""
	}
	return CompareBuildNumbers(a, b) < 0
}

func TestLatestBuildNumberPartialScanIsNotRemembered(t *testing.T) {
	s := newAppStore(t, CompareBuildNumbers, append([]storeBuild{{number: "999999", uploaded: firstUpload.Add(-time.Hour)}}, history(1, 900)...)...)
	s.failFrom = 3
	if num, ok, err := s.c.LatestBuildNumber(context.Background(), "app1", ""); num != "" || ok || !errors.Is(err, ErrForbidden) {
		t.Fatalf("third page fails: %q %v %v", num, ok, err)
	}
	if _, err := os.Stat(s.c.markPath("app1")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a mark after a partial scan: %v", err)
	}
	s.failFrom = 0
	if num, n := s.lookup(t); num != "999999" || n != 5 {
		t.Errorf("then: %q in %d requests", num, n)
	}
}

// A listing that ends before Apple's total answers as it always did, but only that once.
func TestLatestBuildNumberShortListingIsNotRemembered(t *testing.T) {
	s := newAppStore(t, CompareBuildNumbers, append([]storeBuild{{number: "999999", uploaded: firstUpload.Add(-time.Hour)}}, history(1, 900)...)...)
	s.endsAfter = 400
	if num, _ := s.lookup(t); num != "900" {
		t.Fatalf("short listing: %q", num)
	}
	s.endsAfter = 0
	if num, _ := s.lookup(t); num != "999999" {
		t.Errorf("then: %q", num)
	}
}

func TestLatestBuildNumberMarkBelongsToAppAndKey(t *testing.T) {
	s := newAppStore(t, CompareBuildNumbers, history(1, 500)...)
	s.lookup(t)
	for what, change := range map[string]func(){
		"key":    func() { s.c.KeyID = "OTHER" },
		"issuer": func() { s.c.IssuerID = "other" },
		"copied from another app": func() {
			data, err := os.ReadFile(s.c.markPath("app1"))
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(s.c.markPath("app1"), []byte(strings.Replace(string(data), "app1", "app2", 1)), 0o600); err != nil {
				t.Fatal(err)
			}
		},
	} {
		if _, n := s.lookup(t); n != 1 {
			t.Errorf("before %s: %d requests", what, n)
		}
		change()
		if num, n := s.lookup(t); num != "500" || n != 3 {
			t.Errorf("%s: %q in %d requests", what, num, n)
		}
	}
}

// Without Apple's total nothing can be proven, and without a writable directory nothing can be
// remembered: both read every build each time.
func TestLatestBuildNumberWithoutTotalOrDirectory(t *testing.T) {
	for what, change := range map[string]func(*appStore){
		"no total":     func(s *appStore) { s.noTotal = true },
		"no directory": func(s *appStore) { s.c.MarkDir += "/missing" },
	} {
		s := newAppStore(t, CompareBuildNumbers, history(1, 500)...)
		change(s)
		for range 2 {
			if num, n := s.lookup(t); num != "500" || n != 3 {
				t.Errorf("%s: %q in %d requests", what, num, n)
			}
		}
	}
}

// Two slots, sharing one mark.
func TestLatestBuildNumberTwoAtOnce(t *testing.T) {
	s := newAppStore(t, CompareBuildNumbers, history(1, 500)...)
	for round := range 5 {
		var wg sync.WaitGroup
		for range 2 {
			wg.Go(func() {
				num, _, err := s.c.LatestBuildNumber(context.Background(), "app1", "")
				if want := strconv.Itoa(500 + round); num != want || err != nil {
					t.Errorf("latest = %q %v, want %s", num, err, want)
				}
			})
		}
		wg.Wait()
		s.add(strconv.Itoa(501+round), s.builds[len(s.builds)-1].uploaded.Add(time.Hour))
	}
}

func TestLatestBuildNumberEndlessListing(t *testing.T) {
	var base string
	f := newFake(t, func(w http.ResponseWriter, r *http.Request) {
		reply(w, 200, map[string]any{
			"data":  []any{buildJSON("b1", "9", "VALID", "")},
			"links": map[string]string{"next": base + "/v1/builds?cursor=same"},
		})
	})
	base = f.c.BaseURL
	if num, _, err := f.c.LatestBuildNumber(context.Background(), "app1", ""); num != "" || err == nil || len(f.calls) != 2 {
		t.Errorf("latest = %q %v after %d requests", num, err, len(f.calls))
	}
}
