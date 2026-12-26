package pipeline

import (
	"time"

	"github.com/self-deprecated/eve/internal/asc"
)

// How often watchers ask App Store Connect about a build (docs/design.md §6.3 step 5).
const (
	pollEvery     = 30 * time.Second // without a known budget
	pollEveryLate = 2 * time.Minute  // the same, after pollLate
	pollLate      = 10 * time.Minute

	fastPoll     = 10 * time.Second // with budget to spare: the knee of delay against requests
	fastPollLate = 15 * time.Second // the same, after pollLate

	pollShare  = 0.25 // of the key's hourly allowance, for all watchers together
	budgetFull = 0.5  // remaining fraction from which watchers poll at full speed
	budgetLow  = 0.25 // and at which they are back to the pace without a budget

	quietMisses = 4               // unanswered lookups in a row before the job notes it
	missBackoff = 2 * time.Second // after the first of them, doubled per miss
)

// conservativePoll is the pace when nothing is known about the budget or little is left.
func conservativePoll(age time.Duration) time.Duration {
	if age > pollLate {
		return pollEveryLate
	}
	return pollEvery
}

// pollInterval is the pace of one of n watchers, watching for age so far. They share pollShare
// of the allowance and slow down to conservativePoll as the remainder falls; it is never slower
// than that.
func pollInterval(age time.Duration, r asc.Rate, n int) time.Duration {
	slow := conservativePoll(age)
	if !r.Known() {
		return slow
	}
	share := time.Duration(float64(max(n, 1)) * float64(time.Hour) / (pollShare * float64(r.Limit)))
	fast := fastPoll
	if age > pollLate {
		fast = fastPollLate
	}
	fast = max(fast, share)
	if fast >= slow {
		return slow
	}
	left := float64(r.Remaining) / float64(r.Limit)
	x := min(max((left-budgetLow)/(budgetFull-budgetLow), 0), 1)
	// Blend the rates, not the intervals, so requests fall in step with the remainder.
	perSlow, perFast := 1/float64(slow), 1/float64(fast)
	return time.Duration(1 / (perSlow + x*(perFast-perSlow)))
}

// mayBeReadySoon reports whether testers could get the build any moment. A build App Store
// Connect does not list yet still has processing ahead, an export compliance review takes a
// person at Apple, and an unknown state is noted on every look.
func mayBeReadySoon(b *asc.Build) bool {
	v := asc.BuildVerdict(b)
	return b != nil && v.Kind == asc.Wait && v.State != "IN_EXPORT_COMPLIANCE_REVIEW"
}
