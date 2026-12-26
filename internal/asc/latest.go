package asc

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"time"
)

const (
	// markOverlap is how far below the newest known upload a lookup reads again. Builds that
	// show up later than this are still noticed, by the count, and cost one full scan.
	markOverlap = 48 * time.Hour
	// maxScanPages only stops a listing that never ends: 200,000 builds.
	maxScanPages = 1000
)

// buildMark is what a complete scan of an app's builds leaves behind, so the next lookup need
// not read them all again: Older builds were uploaded before Before (or have no upload date),
// and no build seen so far has a number above Highest.
type buildMark struct {
	AppID    string    `json:"appId"`
	KeyID    string    `json:"keyId"`
	IssuerID string    `json:"issuerId"`
	Highest  string    `json:"highest"`
	Before   time.Time `json:"before"`
	Older    int       `json:"older"`
}

// LatestBuildNumber returns the highest build number App Store Connect knows for this app,
// platform and marketing version, for the build-number allocator's floor (docs/design.md §6.3
// step 1). Build numbers compare numerically ("9" < "10" < "202610161458"); ok is false when
// the version has no builds.
// An empty version considers every version of the app.
//
// It reads builds newest upload first. With a mark from an earlier lookup it stops once past
// the mark, but only if Apple's total shows that the builds below it are as many as they were.
// In any other case it reads on to the end.
func (c *Client) LatestBuildNumber(ctx context.Context, appID, version string) (string, bool, error) {
	q := url.Values{
		"filter[app]":                        {appID},
		"filter[preReleaseVersion.version]":  {version},
		"filter[preReleaseVersion.platform]": {Platform},
		"filter[processingState]":            {allProcessingStates},
		"fields[builds]":                     {"version,uploadedDate"},
		"sort":                               {"-uploadedDate"},
		"limit":                              {"200"},
	}
	var mark *buildMark
	if version == "" {
		// Any version: eve's build numbers are monotonic across versions (docs/design.md §6.3).
		q.Del("filter[preReleaseVersion.version]")
		mark = c.loadMark(appID)
	}

	var best string
	seen := map[string]time.Time{} // upload date by build id; zero when unknown
	since := func(t time.Time) (n int) {
		for _, d := range seen {
			if !d.IsZero() && !d.Before(t) {
				n++
			}
		}
		return n
	}
	total, pages, resumed := 0, 0, false
	err := c.getPages(ctx, "/v1/builds?"+q.Encode(), maxScanPages, func(doc *document) (bool, error) {
		builds, err := doc.list()
		if err != nil {
			return false, err
		}
		pages++
		total = doc.Meta.Paging.Total
		known, passed := len(seen), false
		for _, r := range builds {
			var a struct {
				Version      string `json:"version"`
				UploadedDate string `json:"uploadedDate"`
			}
			if json.Unmarshal(r.Attributes, &a) == nil && a.Version != "" &&
				(best == "" || CompareBuildNumbers(a.Version, best) > 0) {
				best = a.Version
			}
			uploaded, _ := time.Parse(time.RFC3339, a.UploadedDate)
			seen[r.ID] = uploaded
			passed = passed || (mark != nil && !uploaded.IsZero() && uploaded.Before(mark.Before))
		}
		if len(builds) > 0 && len(seen) == known {
			return false, fmt.Errorf("asc: the build listing for app %s repeats itself", appID)
		}
		if passed {
			if total >= len(seen) && total-since(mark.Before) == mark.Older {
				resumed = true
				return true, nil
			}
			mark = nil // builds below the mark came or went: read them all
		}
		return false, nil
	})
	if err != nil {
		return "", false, err
	}
	if resumed && (best == "" || CompareBuildNumbers(mark.Highest, best) > 0) {
		best = mark.Highest
	}

	// Remember only what is proven complete, and only where it saves a request.
	if version == "" && pages > 0 && (resumed || (pages > 1 && total == len(seen))) {
		next := buildMark{AppID: appID, KeyID: c.KeyID, IssuerID: c.IssuerID, Highest: best}
		for _, d := range seen {
			if before := d.Add(-markOverlap); !d.IsZero() && before.After(next.Before) {
				next.Before = before
			}
		}
		if resumed && next.Before.Before(mark.Before) {
			next.Before = mark.Before
		}
		next.Older = total - since(next.Before)
		c.saveMark(next)
	}
	return best, best != "", nil
}

func (c *Client) markPath(appID string) string {
	return filepath.Join(c.MarkDir, "latest-build-"+url.PathEscape(appID)+".json")
}

// loadMark returns the app's mark, or nil (read every build) when there is none, it is
// unreadable, or it was made for another app or API key.
func (c *Client) loadMark(appID string) *buildMark {
	if c.MarkDir == "" {
		return nil
	}
	data, err := os.ReadFile(c.markPath(appID))
	if err != nil {
		return nil
	}
	var m buildMark
	if json.Unmarshal(data, &m) != nil || m.AppID != appID || m.KeyID != c.KeyID || m.IssuerID != c.IssuerID ||
		m.Highest == "" || m.Before.IsZero() || m.Older < 0 {
		return nil
	}
	return &m
}

// saveMark replaces the app's mark atomically. Every mark stays true on its own, so it does
// not matter which of two concurrent lookups saves last. A failure only costs a full scan.
func (c *Client) saveMark(m buildMark) {
	if c.MarkDir == "" || m.Highest == "" || m.Before.IsZero() {
		return
	}
	data, err := json.Marshal(m)
	if err != nil {
		return
	}
	tmp, err := os.CreateTemp(c.MarkDir, ".latest-build-*")
	if err != nil {
		return
	}
	_, err = tmp.Write(append(data, '\n'))
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp.Name(), c.markPath(m.AppID))
	}
	if err != nil {
		_ = os.Remove(tmp.Name())
	}
}
