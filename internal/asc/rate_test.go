package asc

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"
)

func TestParseRateLimit(t *testing.T) {
	for v, want := range map[string][2]int{
		"user-hour-lim:3500;user-hour-rem:500;":     {3500, 500},
		" User-Hour-Rem: 0 ; user-hour-lim: 3600 ":  {3600, 0},
		"user-hour-lim:10;user-hour-rem:10;other:x": {10, 10},
		"":                                    {},
		"garbage":                             {},
		"user-hour-lim:3500;":                 {},
		"user-hour-rem:500;":                  {},
		"user-hour-lim:0;user-hour-rem:0;":    {},
		"user-hour-lim:10;user-hour-rem:-1;":  {},
		"user-hour-lim:10;user-hour-rem:11;":  {},
		"user-hour-lim:1e3;user-hour-rem:10;": {},
	} {
		limit, rem, ok := parseRateLimit(v)
		if limit != want[0] || rem != want[1] || ok != (want[0] > 0) {
			t.Errorf("%q = %d %d %v", v, limit, rem, ok)
		}
	}
}

func TestRateFollowsResponses(t *testing.T) {
	var status int
	var limit, after string
	f := newFake(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Rate-Limit", limit)
		if after != "" {
			w.Header().Set("Retry-After", after)
		}
		reply(w, status, list())
	})
	ask := func(s int, l, a string) (Rate, error) {
		status, limit, after = s, l, a
		_, err := f.c.get(SingleTry(context.Background()), "/v1/apps")
		return f.c.Rate(), err
	}
	const good = "user-hour-lim:3500;user-hour-rem:900;"
	if f.c.Rate().Known() {
		t.Error("known before any response")
	}
	if r, _ := ask(200, good, ""); r != (Rate{Limit: 3500, Remaining: 900}) {
		t.Errorf("%+v", r)
	}
	if r, err := ask(503, "", ""); !r.Known() || !r.RetryAt.IsZero() || !errors.Is(err, ErrUnavailable) {
		t.Errorf("a gateway error: %+v %v", r, err)
	}
	if r, _ := ask(200, "nonsense", ""); r.Known() {
		t.Errorf("an unreadable allowance must be unknown: %+v", r)
	}

	pause := func(s int, a string) time.Duration {
		r, _ := ask(s, good, a)
		return r.RetryAt.Sub(f.clock())
	}
	if d := pause(429, "7"); d != 7*time.Second {
		t.Errorf("Retry-After 7: %v", d)
	}
	f.advance(7 * time.Second)
	for _, want := range []time.Duration{time.Minute, 2 * time.Minute, 4 * time.Minute} {
		if d := pause(429, ""); d != want {
			t.Errorf("429 without Retry-After: %v, want %v", d, want)
		}
		if d := pause(429, ""); d != want {
			t.Errorf("a second refusal within the pause moved it to %v", d)
		}
		f.advance(want)
	}
	if d := pause(200, ""); d > 0 {
		t.Errorf("paused for %v after a success", d)
	}
	if d := pause(429, ""); d != time.Minute {
		t.Errorf("after a success the pause starts over, got %v", d)
	}
	f.advance(time.Minute)
	if d := pause(503, "86400"); d != maxRetryWait {
		t.Errorf("503 with a long Retry-After: %v", d)
	}
	f.advance(maxRetryWait)
	if d := pause(429, "86400"); d != maxPause {
		t.Errorf("429 with a long Retry-After: %v", d)
	}
	if len(f.sleeps) != 0 {
		t.Errorf("SingleTry slept %v", f.sleeps)
	}
}
