package pipeline

import (
	"testing"
	"time"

	"github.com/self-deprecated/eve/internal/asc"
)

func TestPollInterval(t *testing.T) {
	const early, late = 5 * time.Minute, 20 * time.Minute
	for _, tc := range []struct {
		name string
		age  time.Duration
		rate asc.Rate
		n    int
		want time.Duration
	}{
		{"unknown", early, asc.Rate{}, 1, 30 * time.Second},
		{"unknown, late", late, asc.Rate{}, 1, 2 * time.Minute},
		{"full", early, asc.Rate{Limit: 3500, Remaining: 3500}, 1, 10 * time.Second},
		{"full, late", late, asc.Rate{Limit: 3500, Remaining: 3500}, 1, 15 * time.Second},
		{"half", early, asc.Rate{Limit: 3500, Remaining: 1750}, 1, 10 * time.Second},
		{"between", early, asc.Rate{Limit: 1000, Remaining: 375}, 1, 19 * time.Second},
		{"low", early, asc.Rate{Limit: 3500, Remaining: 875}, 1, 30 * time.Second},
		{"spent, late", late, asc.Rate{Limit: 3500}, 1, 2 * time.Minute},
		{"shared by 5", early, asc.Rate{Limit: 3600, Remaining: 3600}, 5, 20 * time.Second},
		{"shared by 20", early, asc.Rate{Limit: 3600, Remaining: 3600}, 20, 30 * time.Second},
		{"small limit", late, asc.Rate{Limit: 100, Remaining: 100}, 1, 2 * time.Minute},
	} {
		if got := pollInterval(tc.age, tc.rate, tc.n).Round(time.Second); got != tc.want {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
	for _, age := range []time.Duration{early, late} {
		last := time.Duration(0)
		for rem := 3500; rem >= 0; rem -= 50 {
			d := pollInterval(age, asc.Rate{Limit: 3500, Remaining: rem}, 1)
			if d < last || d > conservativePoll(age) {
				t.Fatalf("remaining %d: %v after %v", rem, d, last)
			}
			last = d
		}
	}
}

func TestMayBeReadySoon(t *testing.T) {
	for name, tc := range map[string]struct {
		b    *asc.Build
		want bool
	}{
		"not listed":        {nil, false},
		"processing":        {&asc.Build{ProcessingState: "PROCESSING"}, true},
		"no detail yet":     {&asc.Build{ProcessingState: "VALID"}, true},
		"TestFlight busy":   {valid("PROCESSING"), true},
		"compliance review": {valid("IN_EXPORT_COMPLIANCE_REVIEW"), false},
		"unknown state":     {valid("SOMETHING_NEW"), false},
	} {
		if got := mayBeReadySoon(tc.b); got != tc.want {
			t.Errorf("%s: %v", name, got)
		}
	}
}
