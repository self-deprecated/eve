package asc

import (
	"context"
	"net/http"
	"strconv"
	"strings"
)

// Rate is this key's request allowance. Apple counts per key over a rolling hour, so it includes
// every other user of the key.
type Rate struct {
	Limit     int // requests per hour; 0 when unknown
	Remaining int
}

// Rate returns the allowance App Store Connect reported on its last answer; unknown when that
// had none or was an error.
func (c *Client) Rate() Rate {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.rate
}

func (c *Client) observe(status int, h http.Header) {
	var r Rate
	if status < 300 {
		r = parseRateLimit(h.Get("X-Rate-Limit"))
	}
	c.mu.Lock()
	c.rate = r
	c.mu.Unlock()
}

// parseRateLimit reads Apple's "user-hour-lim:3500;user-hour-rem:500;"; unknown unless both
// numbers are there and make sense.
func parseRateLimit(v string) Rate {
	r := Rate{Remaining: -1}
	for part := range strings.SplitSeq(v, ";") {
		name, value, _ := strings.Cut(strings.TrimSpace(part), ":")
		n, err := strconv.Atoi(value)
		if err != nil {
			continue
		}
		switch name {
		case "user-hour-lim":
			r.Limit = n
		case "user-hour-rem":
			r.Remaining = n
		}
	}
	if r.Limit <= 0 || r.Remaining < 0 || r.Remaining > r.Limit {
		return Rate{}
	}
	return r
}

type singleTry struct{}

// SingleTry makes a request under ctx fail at once instead of being retried.
func SingleTry(ctx context.Context) context.Context {
	return context.WithValue(ctx, singleTry{}, true)
}
