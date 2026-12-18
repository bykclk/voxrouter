package router

import (
	"fmt"
	"sync"
	"time"

	"github.com/bykclk/voxrouter/internal/config"
)

// Quota tracks per-provider usage in sliding windows (minute, hour, day)
// and per calendar month (UTC), plus in-flight reservations, so concurrent
// requests cannot overshoot a limit together.
type Quota struct {
	mu    sync.Mutex
	now   func() time.Time
	usage map[string]*usage
}

type usage struct {
	events []Event // attempts in the last 24h, oldest first

	month         string
	monthRequests int
	monthSeconds  float64
	monthCost     float64

	inFlight        int
	reservedSeconds float64
	reservedCost    float64
}

// Event is one attempt sent to a provider. Failed attempts count as
// requests (providers count them against RPM) with zero audio seconds.
type Event struct {
	At      time.Time
	Seconds float64
}

// History restores quota state after a restart; built from the request log.
type History struct {
	Events        []Event // last 24h, oldest first
	MonthRequests int
	MonthSeconds  float64
	MonthCost     float64
}

type Window struct {
	Requests     int     `json:"requests"`
	AudioSeconds float64 `json:"audioSeconds"`
}

type MonthUsage struct {
	Month        string  `json:"month"`
	Requests     int     `json:"requests"`
	AudioSeconds float64 `json:"audioSeconds"`
	CostUSD      float64 `json:"costUSD"`
}

type UsageSnapshot struct {
	Minute   Window     `json:"minute"`
	Hour     Window     `json:"hour"`
	Day      Window     `json:"day"`
	Month    MonthUsage `json:"month"`
	InFlight int        `json:"inFlight"`
}

func NewQuota(now func() time.Time) *Quota {
	return &Quota{now: now, usage: map[string]*usage{}}
}

func monthKey(t time.Time) string { return t.UTC().Format("2006-01") }

// MonthStart is the start of the current UTC month.
func MonthStart(t time.Time) time.Time {
	t = t.UTC()
	return time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC)
}

// get returns the usage record, rolling the month and pruning old events.
// Callers hold q.mu.
func (q *Quota) get(id string) *usage {
	u, ok := q.usage[id]
	if !ok {
		u = &usage{}
		q.usage[id] = u
	}
	now := q.now()
	if m := monthKey(now); u.month != m {
		u.month, u.monthRequests, u.monthSeconds, u.monthCost = m, 0, 0, 0
	}
	cutoff := now.Add(-24 * time.Hour)
	i := 0
	for i < len(u.events) && !u.events[i].At.After(cutoff) {
		i++
	}
	if i > 0 {
		u.events = append(u.events[:0:0], u.events[i:]...)
	}
	return u
}

func (u *usage) window(now time.Time, d time.Duration) Window {
	var w Window
	cutoff := now.Add(-d)
	for i := len(u.events) - 1; i >= 0 && u.events[i].At.After(cutoff); i-- {
		w.Requests++
		w.AudioSeconds += u.events[i].Seconds
	}
	return w
}

// check returns why one more request of seconds/cost would break a limit,
// or "" if it fits. Callers hold q.mu.
func (q *Quota) check(u *usage, lim config.Limits, seconds, cost float64) string {
	now := q.now()
	pendReq, pendSec := u.inFlight, u.reservedSeconds
	if lim.Concurrency > 0 && u.inFlight >= lim.Concurrency {
		return fmt.Sprintf("concurrency limit (%d/%d in flight)", u.inFlight, lim.Concurrency)
	}
	if lim.RPM > 0 {
		if n := u.window(now, time.Minute).Requests + pendReq; n+1 > lim.RPM {
			return fmt.Sprintf("rpm limit (%d/%d)", n, lim.RPM)
		}
	}
	if lim.RPD > 0 {
		if n := u.window(now, 24*time.Hour).Requests + pendReq; n+1 > lim.RPD {
			return fmt.Sprintf("rpd limit (%d/%d)", n, lim.RPD)
		}
	}
	if lim.AudioSecondsPerHour > 0 {
		if s := u.window(now, time.Hour).AudioSeconds + pendSec; s+seconds > lim.AudioSecondsPerHour {
			return fmt.Sprintf("audio seconds/hour limit (%.0f used + %.0f > %.0f)", s, seconds, lim.AudioSecondsPerHour)
		}
	}
	if lim.AudioSecondsPerDay > 0 {
		if s := u.window(now, 24*time.Hour).AudioSeconds + pendSec; s+seconds > lim.AudioSecondsPerDay {
			return fmt.Sprintf("audio seconds/day limit (%.0f used + %.0f > %.0f)", s, seconds, lim.AudioSecondsPerDay)
		}
	}
	if lim.AudioSecondsPerMonth > 0 {
		if s := u.monthSeconds + pendSec; s+seconds > lim.AudioSecondsPerMonth {
			return fmt.Sprintf("audio seconds/month limit (%.0f used + %.0f > %.0f)", s, seconds, lim.AudioSecondsPerMonth)
		}
	}
	if lim.MonthlyBudgetUSD > 0 {
		if c := u.monthCost + u.reservedCost; c+cost > lim.MonthlyBudgetUSD {
			return fmt.Sprintf("monthly budget ($%.4f spent + $%.4f > $%.2f)", c, cost, lim.MonthlyBudgetUSD)
		}
	}
	return ""
}

// Check reports why a request would not fit, without reserving anything.
func (q *Quota) Check(id string, lim config.Limits, seconds, cost float64) string {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.check(q.get(id), lim, seconds, cost)
}

// Headroom is the smallest remaining fraction (0..1) across the configured
// limits after this request; 1 when the provider has no limits.
func (q *Quota) Headroom(id string, lim config.Limits, seconds float64) float64 {
	q.mu.Lock()
	defer q.mu.Unlock()
	u := q.get(id)
	now := q.now()
	h := 1.0
	frac := func(used, limit float64) {
		if limit > 0 {
			h = min(h, max(0, 1-used/limit))
		}
	}
	frac(float64(u.window(now, time.Minute).Requests+u.inFlight+1), float64(lim.RPM))
	frac(float64(u.window(now, 24*time.Hour).Requests+u.inFlight+1), float64(lim.RPD))
	frac(u.window(now, time.Hour).AudioSeconds+u.reservedSeconds+seconds, lim.AudioSecondsPerHour)
	frac(u.window(now, 24*time.Hour).AudioSeconds+u.reservedSeconds+seconds, lim.AudioSecondsPerDay)
	frac(u.monthSeconds+u.reservedSeconds+seconds, lim.AudioSecondsPerMonth)
	return h
}

// FreeRemaining is how much of a monthly free allowance is still unused,
// counting reservations in flight.
func (q *Quota) FreeRemaining(id string, freePerMonth float64) float64 {
	if freePerMonth <= 0 {
		return 0
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	u := q.get(id)
	return max(0, freePerMonth-u.monthSeconds-u.reservedSeconds)
}

// Reservation holds capacity for one attempt until it is committed or failed.
type Reservation struct {
	q       *Quota
	id      string
	seconds float64
	cost    float64
	done    bool
}

// TryReserve checks the limits and, if the request fits, reserves capacity
// atomically. It returns nil and the reason when it does not fit.
func (q *Quota) TryReserve(id string, lim config.Limits, seconds, cost float64) (*Reservation, string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	u := q.get(id)
	if why := q.check(u, lim, seconds, cost); why != "" {
		return nil, why
	}
	u.inFlight++
	u.reservedSeconds += seconds
	u.reservedCost += cost
	return &Reservation{q: q, id: id, seconds: seconds, cost: cost}, ""
}

func (r *Reservation) release(u *usage) {
	u.inFlight--
	u.reservedSeconds -= r.seconds
	u.reservedCost -= r.cost
	r.done = true
}

// Commit records a successful attempt of seconds and returns its cost,
// priced with the free allowance that was left before it.
func (r *Reservation) Commit(seconds, freePerMonth float64, price func(seconds, freeRemaining float64) float64) float64 {
	q := r.q
	q.mu.Lock()
	defer q.mu.Unlock()
	if r.done {
		return 0
	}
	u := q.get(r.id)
	r.release(u)
	free := max(0, freePerMonth-u.monthSeconds-u.reservedSeconds)
	cost := price(seconds, free)
	u.events = append(u.events, Event{At: q.now(), Seconds: seconds})
	u.monthRequests++
	u.monthSeconds += seconds
	u.monthCost += cost
	return cost
}

// Fail records a failed attempt: it counts as a request, with no audio.
func (r *Reservation) Fail() {
	q := r.q
	q.mu.Lock()
	defer q.mu.Unlock()
	if r.done {
		return
	}
	u := q.get(r.id)
	r.release(u)
	u.events = append(u.events, Event{At: q.now()})
	u.monthRequests++
}

func (q *Quota) Snapshot(id string) UsageSnapshot {
	q.mu.Lock()
	defer q.mu.Unlock()
	u := q.get(id)
	now := q.now()
	return UsageSnapshot{
		Minute:   u.window(now, time.Minute),
		Hour:     u.window(now, time.Hour),
		Day:      u.window(now, 24*time.Hour),
		Month:    MonthUsage{Month: u.month, Requests: u.monthRequests, AudioSeconds: u.monthSeconds, CostUSD: u.monthCost},
		InFlight: u.inFlight,
	}
}

// Restore loads usage recorded before a restart.
func (q *Quota) Restore(h map[string]History) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for id, hist := range h {
		u := q.get(id)
		u.events = append(u.events[:0:0], hist.Events...)
		u.monthRequests, u.monthSeconds, u.monthCost = hist.MonthRequests, hist.MonthSeconds, hist.MonthCost
		q.get(id) // prune anything older than 24h
	}
}
