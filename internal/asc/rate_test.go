package asc

import (
	"context"
	"net/http"
	"testing"
)

func TestParseRateLimit(t *testing.T) {
	for v, want := range map[string]Rate{
		"user-hour-lim:3500;user-hour-rem:500;":  {3500, 500},
		"user-hour-rem:0; user-hour-lim:3600":    {3600, 0},
		"":                                       {},
		"garbage":                                {},
		"user-hour-lim:3500;":                    {},
		"user-hour-rem:500;":                     {},
		"user-hour-lim:0;user-hour-rem:0;":       {},
		"user-hour-lim:10;user-hour-rem:-1;":     {},
		"user-hour-lim:10;user-hour-rem:11;":     {},
		"user-hour-lim:many;user-hour-rem:lots;": {},
	} {
		if got := parseRateLimit(v); got != want {
			t.Errorf("%q = %+v", v, got)
		}
	}
}

func TestRateIsTheLastAnswers(t *testing.T) {
	var status int
	header := "user-hour-lim:3500;user-hour-rem:900;"
	f := newFake(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Rate-Limit", header)
		reply(w, status, list())
	})
	for _, status = range []int{200, 429, 200, 503} {
		_, err := f.c.get(SingleTry(context.Background()), "/v1/apps")
		if ok := status == 200; (err == nil) != ok || (f.c.Rate() == Rate{3500, 900}) != ok {
			t.Errorf("%d: %+v %v", status, f.c.Rate(), err)
		}
	}
	if len(f.calls) != 4 || len(f.sleeps) != 0 {
		t.Errorf("SingleTry: %d requests, sleeps %v", len(f.calls), f.sleeps)
	}
	header, status = "", 200
	if _, err := f.c.get(context.Background(), "/v1/apps"); err != nil || f.c.Rate() != (Rate{}) {
		t.Errorf("no header: %+v %v", f.c.Rate(), err)
	}
}
