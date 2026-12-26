package asc

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const (
	// firstPause is how long a 429 without Retry-After holds requests back, doubled per 429 in
	// a row.
	firstPause = time.Minute
	// maxPause bounds any pause: Apple counts requests over a rolling hour.
	maxPause = time.Hour
)

// Rate is what App Store Connect last said about this key's request allowance. Apple counts per
// key over a rolling hour, so the numbers include every other user of the key.
type Rate struct {
	Limit     int // requests per hour; 0 when Apple did not say
	Remaining int
	// RetryAt is when to ask again after a 429, or a 5xx with Retry-After; past or zero otherwise.
	RetryAt time.Time
}

// Known reports whether Apple's last answer carried a readable allowance.
func (r Rate) Known() bool { return r.Limit > 0 }

// Rate returns the allowance as of the latest response.
func (c *Client) Rate() Rate {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.rate
}

// observe records a response's allowance and, when Apple turns requests away, how long everyone has to wait.
func (c *Client) observe(status int, h http.Header) {
	limit, remaining, ok := parseRateLimit(h.Get("X-Rate-Limit"))
	now := c.now()
	c.mu.Lock()
	defer c.mu.Unlock()
	// A gateway's 5xx says nothing about the allowance; any other answer without it means unknown.
	if ok || status < 500 {
		c.rate.Limit, c.rate.Remaining = limit, remaining
	}
	switch {
	case status == http.StatusTooManyRequests || status >= 500:
		pause := min(retryAfter(h.Get("Retry-After"), now), maxPause)
		if status >= 500 {
			pause = min(pause, maxRetryWait) // an outage can end before its estimate
		} else if pause == 0 {
			if now.Before(c.rate.RetryAt) {
				return // sent before the pause began
			}
			pause = min(firstPause<<min(c.denied, 6), maxPause)
			c.denied++
		}
		if at := now.Add(pause); pause > 0 && at.After(c.rate.RetryAt) {
			c.rate.RetryAt = at
		}
	case status < 300:
		c.denied = 0
	}
}

// parseRateLimit reads Apple's "user-hour-lim:3500;user-hour-rem:500;". ok is false, with zero
// numbers, unless both are there and make sense.
func parseRateLimit(v string) (limit, remaining int, ok bool) {
	limit, remaining = -1, -1
	for part := range strings.SplitSeq(v, ";") {
		name, value, _ := strings.Cut(part, ":")
		n, err := strconv.Atoi(strings.TrimSpace(value))
		if err != nil {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(name)) {
		case "user-hour-lim":
			limit = n
		case "user-hour-rem":
			remaining = n
		}
	}
	if limit <= 0 || remaining < 0 || remaining > limit {
		return 0, 0, false
	}
	return limit, remaining, true
}

type singleTry struct{}

// SingleTry makes requests under ctx fail at once instead of being retried, for a caller that
// polls and paces its own retries.
func SingleTry(ctx context.Context) context.Context {
	return context.WithValue(ctx, singleTry{}, true)
}
