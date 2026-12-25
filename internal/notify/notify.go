// Package notify delivers job notifications from Eve's durable outbox (docs/design.md §8) to generic
// webhooks and an optional human webhook. Agents are not notified here: they follow their jobs
// with `eve wait`, which streams events from the server.
//
// The store writes one outbox row per (event, target) in the same transaction as the job
// transition, then calls Deliverer.Kick. The Deliverer sends due rows, to several targets at once
// but one at a time and oldest first within a target, records success, and
// reschedules failures with backoff (Backoff) for MaxAge after the row was created; after that,
// or at once for a permanent refusal, the row is exhausted and OnExhausted lets the server copy
// a one-liner to the human hook (ExhaustedCopy).
//
// # Webhooks
//
// A generic webhook (`eve submit --notify-url`) receives a POST whose body is the
// api.Notification JSON ({event, id, deliveryId, result}) with these headers:
//
//	Content-Type:    application/json
//	User-Agent:      eve/<version>
//	X-Eve-Event:     job.succeeded (the event name)
//	X-Eve-Delivery:  the notification's deliveryId, stable across retries; dedupe on it
//	X-Eve-Signature: sha256=<hex HMAC-SHA256 of the raw body>, when a secret applies
//
// Any 2xx is success. 408, 429, 5xx and network errors are retried; redirects and other 4xx are
// permanent. Each attempt times out after 10 s.
//
// # Human webhook
//
// notify.human.url (for example a chat bot or push service) receives the same headers and a body made
// for chat bots:
//
//	{
//	  "text":    "eve: lineage device j_01… needs you: unlock the iPhone — device is locked",
//	  "event":   "job.needs_human",
//	  "payload": { …the api.Notification… }
//	}
//
// text is one plain-text line. event is job.needs_human, job.waiting_for_device, or
// delivery.exhausted when an agent could not be reached for MaxAge (payload is then the
// notification that was not delivered). Size-guard confirmations never go to the human: they
// are the agent's call.
package notify

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/self-deprecated/eve/internal/api"
)

// Target kinds.
const (
	KindWebhook = "webhook"
	KindHuman   = "human"
)

// EventDeliveryExhausted is the event of a human-hook copy of a delivery that gave up.
const EventDeliveryExhausted = "delivery.exhausted"

// MaxAge is how long after its creation a delivery keeps being retried.
const MaxAge = 24 * time.Hour

// Target is one recipient of a notification.
type Target struct {
	Kind    string // KindWebhook or KindHuman
	Address string // webhook URL
}

// Delivery is one outbox row: a notification for one target.
type Delivery struct {
	ID        int64
	JobID     string
	Event     string
	Target    Target
	Payload   api.Notification
	Attempts  int // attempts made before this one
	CreatedAt time.Time
	// LastError is the latest failure; the Deliverer sets it before calling OnExhausted.
	LastError string
}

// Pending sums up the undelivered, unexhausted rows of one target.
type Pending struct {
	Target   Target
	NextAt   time.Time // the earliest next attempt
	Attempts int       // the most attempts made at any of the rows
}

// Outbox is the durable queue the store implements. Its methods are called concurrently.
type Outbox interface {
	// Pending returns every target with undelivered, unexhausted rows, due or not.
	Pending(ctx context.Context) ([]Pending, error)
	// Due returns up to limit undelivered, unexhausted rows of t whose next attempt is at or
	// before now, oldest first.
	Due(ctx context.Context, t Target, now time.Time, limit int) ([]Delivery, error)
	// Delivered marks a row sent.
	Delivered(ctx context.Context, id int64) error
	// Retry records a failed attempt (attempt counts it) and when to try again.
	Retry(ctx context.Context, id int64, attempt int, next time.Time, lastErr string) error
	// Exhausted gives up on a row; it stays visible to `eve status`.
	Exhausted(ctx context.Context, id int64, lastErr string) error
}

// ErrPermanent marks a failure that retrying cannot fix. Deliveries failing with it are
// exhausted at once.
var ErrPermanent = errors.New("permanent delivery failure")

// IsPermanent reports whether err should end a delivery without retrying.
func IsPermanent(err error) bool {
	return errors.Is(err, ErrPermanent)
}

// backoff is the retry schedule; the last step repeats until MaxAge.
var backoff = []time.Duration{
	10 * time.Second, 30 * time.Second, time.Minute, 2 * time.Minute,
	5 * time.Minute, 10 * time.Minute, 30 * time.Minute,
}

// Backoff returns the delay after the attempt-th failed attempt (1-based).
func Backoff(attempt int) time.Duration {
	if attempt < 1 {
		attempt = 1
	}
	return backoff[min(attempt, len(backoff))-1]
}

// Deliverer drains an Outbox. Its zero value is not usable: set Outbox, and HTTP and Secrets
// as needed.
type Deliverer struct {
	Outbox  Outbox
	HTTP    *http.Client // nil: a plain client; redirects are never followed
	Secrets Secrets      // nil: webhooks are unsigned
	// AllowHosts, when set, re-checks webhook URLs at delivery time (see AllowedURL), so a
	// host removed from server.yml stops receiving queued notifications.
	AllowHosts []string
	Now        func() time.Time // nil: time.Now
	// OnExhausted is called after a delivery is given up; the server uses it to copy a
	// one-liner to the human hook (ExhaustedCopy). Calls to it and OnError never overlap.
	OnExhausted func(Delivery)
	// OnError is called after every failed attempt (logging).
	OnError   func(Delivery, error)
	Version   string        // for User-Agent; empty means "dev"
	Interval  time.Duration // poll interval; 0 means 5 s
	BatchSize int           // rows per Due call; 0 means 50
	Logger    *slog.Logger  // nil: slog.Default()

	once sync.Once
	kick chan struct{}
	cb   sync.Mutex // held while calling OnExhausted or OnError

	mu      sync.Mutex
	busy    map[Target]bool    // targets being sent to; the value is whether they were failing
	last    map[Target]outcome // how the latest turn of each pending target went
	turns   int64              // turns finished
	changed chan struct{}      // closed and replaced when a turn finishes
}

// outcome is what a target's latest turn left behind.
type outcome struct {
	turn    int64 // its place among all turns; 0 is none yet
	failing bool  // its last attempt failed
}

// WebhookTimeout bounds each webhook attempt.
const WebhookTimeout = 10 * time.Second

// Each busy target has one sender. Targets whose last attempt failed may hold only some of the
// senders, so any number of dead ones leaves room for the rest.
const (
	maxSenders = 8
	maxFailing = 4
)

// maxTurn is how long a sender keeps to one target before it lets waiting ones go first.
const maxTurn = time.Second

func (d *Deliverer) now() time.Time {
	if d.Now != nil {
		return d.Now()
	}
	return time.Now()
}

func (d *Deliverer) logger() *slog.Logger {
	if d.Logger != nil {
		return d.Logger
	}
	return slog.Default()
}

func (d *Deliverer) kickChan() chan struct{} {
	d.once.Do(func() { d.kick = make(chan struct{}, 1) })
	return d.kick
}

// Kick asks Run to deliver now instead of at the next poll. Call it after committing outbox
// rows. It never blocks.
func (d *Deliverer) Kick() {
	select {
	case d.kickChan() <- struct{}{}:
	default: // a kick is already pending
	}
}

// Run delivers due rows every Interval and on Kick until ctx is done. A slow target does not
// hold up the others, nor new rows for them.
func (d *Deliverer) Run(ctx context.Context) error {
	interval := d.Interval
	if interval <= 0 {
		interval = 5 * time.Second
	}
	kick := d.kickChan()
	t := time.NewTicker(interval)
	defer t.Stop()
	p := &pass{}
	defer p.senders.Wait()
	for {
		_, changed, err := d.startTurns(ctx, p, d.now())
		if err = errors.Join(d.takeErrs(p), err); err != nil && ctx.Err() == nil {
			d.logger().Error("notify: outbox", "err", err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
			d.mu.Lock()
			p.stalled = nil
			d.mu.Unlock()
		case <-kick:
		case <-changed:
		}
	}
}

// DeliverOnce sends every due row once and returns when none is left or being sent. Delivery
// failures are recorded in the outbox, not returned; the error reports outbox failures only.
func (d *Deliverer) DeliverOnce(ctx context.Context) error {
	p, now := &pass{}, d.now() // one now: rows that fail meanwhile are not due again
	for {
		busy, changed, err := d.startTurns(ctx, p, now)
		if err != nil || busy == 0 {
			p.senders.Wait()
			return errors.Join(d.takeErrs(p), err)
		}
		select {
		case <-ctx.Done():
		case <-changed:
		}
	}
}

// pass is the state of one Run or DeliverOnce call; Deliverer.mu guards all but senders.
type pass struct {
	senders sync.WaitGroup
	errs    []error
	// stalled targets had an outcome the outbox failed to record. Their rows are still due, so
	// sending again at once could spin; Run retries them at the next poll.
	stalled map[Target]bool
}

func (d *Deliverer) takeErrs(p *pass) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	err := errors.Join(p.errs...)
	p.errs = nil
	return err
}

// startTurns gives a sender to each idle target with rows due at now, as far as the limits allow. It
// returns how many targets are busy and a channel closed when the next of them finishes.
func (d *Deliverer) startTurns(ctx context.Context, p *pass, now time.Time) (int, <-chan struct{}, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.changed == nil {
		d.busy, d.changed = map[Target]bool{}, make(chan struct{})
	}
	if err := ctx.Err(); err != nil {
		return len(d.busy), d.changed, err
	}
	if len(d.busy) == maxSenders {
		return len(d.busy), d.changed, nil
	}
	pending, err := d.Outbox.Pending(ctx)
	if err != nil {
		return len(d.busy), d.changed, err
	}
	last := make(map[Target]outcome, len(pending)) // forgets targets with nothing pending
	var due []Pending
	for _, t := range pending {
		o, ok := d.last[t.Target]
		if !ok {
			o.failing = t.Attempts > 0 // from before a restart
		}
		last[t.Target] = o
		if _, busy := d.busy[t.Target]; !busy && !p.stalled[t.Target] && !t.NextAt.After(now) {
			due = append(due, t)
		}
	}
	d.last = last
	// Whoever had a turn longest ago goes first, so targets that always have due rows alternate.
	slices.SortFunc(due, func(a, b Pending) int {
		return cmp.Or(cmp.Compare(last[a.Target].turn, last[b.Target].turn), a.NextAt.Compare(b.NextAt))
	})
	failing := 0
	for _, f := range d.busy {
		if f {
			failing++
		}
	}
	for _, t := range due {
		if len(d.busy) == maxSenders {
			break
		}
		f := last[t.Target].failing
		if f {
			if failing == maxFailing {
				continue
			}
			failing++
		}
		d.busy[t.Target] = f
		p.senders.Go(func() { d.turn(ctx, p, t.Target, now) })
	}
	return len(d.busy), d.changed, nil
}

// turn sends due rows of t in order, up to a batch or maxTurn. t is busy meanwhile, so no other
// sender sees its rows until their outcomes are recorded.
func (d *Deliverer) turn(ctx context.Context, p *pass, t Target, now time.Time) {
	limit := d.BatchSize
	if limit <= 0 {
		limit = 50
	}
	start := time.Now()
	failing := false
	var errs []error
	due, err := d.Outbox.Due(ctx, t, now, limit)
	if err != nil {
		errs = append(errs, err)
	}
	for _, row := range due {
		if ctx.Err() != nil || time.Since(start) >= maxTurn {
			break
		}
		sent, err := d.handle(ctx, row)
		if err != nil {
			errs = append(errs, err)
		}
		failing = !sent
	}

	d.mu.Lock()
	defer d.mu.Unlock()
	if len(errs) > 0 {
		p.errs = append(p.errs, errs...)
		if p.stalled == nil {
			p.stalled = map[Target]bool{}
		}
		p.stalled[t] = true
	}
	d.turns++
	d.last[t] = outcome{turn: d.turns, failing: failing}
	delete(d.busy, t)
	close(d.changed)
	d.changed = make(chan struct{})
}

// handle attempts one row and records the outcome. It reports whether the target took the row;
// the error is the outbox's.
func (d *Deliverer) handle(ctx context.Context, row Delivery) (sent bool, _ error) {
	err := d.deliver(ctx, row)
	if err == nil {
		return true, d.Outbox.Delivered(ctx, row.ID)
	}
	if ctx.Err() != nil {
		return false, nil // shutting down: the row stays due and is retried on start
	}
	attempt := row.Attempts + 1
	msg := truncate(err.Error(), 500)
	d.logger().Warn("notify: delivery failed", "id", row.ID, "job", row.JobID, "event", row.Event,
		"kind", row.Target.Kind, "attempt", attempt, "err", msg)
	if d.OnError != nil {
		d.cb.Lock()
		d.OnError(row, err)
		d.cb.Unlock()
	}

	now := d.now()
	deadline := row.CreatedAt.Add(MaxAge)
	if IsPermanent(err) || !now.Before(deadline) {
		if xerr := d.Outbox.Exhausted(ctx, row.ID, msg); xerr != nil {
			return false, xerr
		}
		row.Attempts, row.LastError = attempt, msg
		if d.OnExhausted != nil {
			d.cb.Lock()
			d.OnExhausted(row)
			d.cb.Unlock()
		}
		return false, nil
	}
	// The final attempt lands exactly on the deadline; if it fails too, the row is exhausted.
	next := now.Add(Backoff(attempt))
	if next.After(deadline) {
		next = deadline
	}
	return false, d.Outbox.Retry(ctx, row.ID, attempt, next, msg)
}

// deliver performs one attempt.
func (d *Deliverer) deliver(ctx context.Context, row Delivery) error {
	switch row.Target.Kind {
	case KindWebhook:
		if d.AllowHosts != nil {
			if err := AllowedURL(row.Target.Address, d.AllowHosts); err != nil {
				return fmt.Errorf("%w: %w", ErrPermanent, err)
			}
		}
		return d.postWebhook(ctx, row, row.Payload)
	case KindHuman:
		return d.postWebhook(ctx, row, HumanBody(row))
	}
	return fmt.Errorf("%w: unknown target kind %q", ErrPermanent, row.Target.Kind)
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return strings.ToValidUTF8(s[:n], "") + "…"
}
