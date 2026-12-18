package router

import (
	"fmt"
	"sync"
	"time"

	"github.com/bykclk/voxrouter/internal/stt"
)

// HealthConfig configures the circuit breaker.
type HealthConfig struct {
	FailureThreshold int           // consecutive failures that open the circuit
	OpenFor          time.Duration // first open period; doubles on each re-open
	MaxOpenFor       time.Duration
}

const (
	StateClosed   = "closed"
	StateOpen     = "open"
	StateHalfOpen = "half_open"
)

const recentSize = 20

// Health tracks each provider's reliability and speed, and when it must not
// be used: rate-limit cool-downs and an open circuit.
type Health struct {
	mu  sync.Mutex
	cfg HealthConfig
	now func() time.Time
	m   map[string]*health
}

type health struct {
	state         string
	consecutive   int
	opens         int
	blockedUntil  time.Time
	blockedReason string
	probeInFlight bool

	msPerSec  float64 // EWMA of latency per audio second; 0 = unknown
	successes int
	failures  int
	recent    []bool // last outcomes that say something about reliability
	lastError *LastError
}

type LastError struct {
	Kind    stt.Kind  `json:"kind"`
	Message string    `json:"message"`
	At      time.Time `json:"at"`
}

type HealthSnapshot struct {
	State           string     `json:"state"`
	Successes       int        `json:"successes"`
	Failures        int        `json:"failures"`
	ErrorRate       float64    `json:"errorRate"`
	LatencyMsPerSec float64    `json:"latencyMsPerAudioSecond,omitzero"`
	BlockedUntil    *time.Time `json:"blockedUntil,omitempty"`
	BlockedReason   string     `json:"blockedReason,omitempty"`
	LastError       *LastError `json:"lastError,omitempty"`
}

func NewHealth(cfg HealthConfig, now func() time.Time) *Health {
	return &Health{cfg: cfg, now: now, m: map[string]*health{}}
}

func (h *Health) get(id string) *health {
	s, ok := h.m[id]
	if !ok {
		s = &health{state: StateClosed}
		h.m[id] = s
	}
	return s
}

// available reports whether the provider may get a request now. With
// acquire set, a half-open circuit hands out its single probe slot.
func (h *Health) available(id string, acquire bool) (bool, string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	s := h.get(id)
	now := h.now()
	if now.Before(s.blockedUntil) {
		return false, fmt.Sprintf("%s (%s left)", s.blockedReason, s.blockedUntil.Sub(now).Round(time.Second))
	}
	if s.state == StateOpen {
		if !acquire {
			return true, "" // would be probed
		}
		s.state = StateHalfOpen
	}
	if s.state == StateHalfOpen {
		if s.probeInFlight {
			return false, "circuit half-open, probe in flight"
		}
		if acquire {
			s.probeInFlight = true
		}
	}
	return true, ""
}

// Peek reports availability without changing state (for planning).
func (h *Health) Peek(id string) (bool, string) { return h.available(id, false) }

// Acquire reports availability and takes the probe slot of a half-open circuit.
func (h *Health) Acquire(id string) (bool, string) { return h.available(id, true) }

// Release gives back a probe slot without judging the provider (the
// attempt never happened or the client went away).
func (h *Health) Release(id string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.get(id).probeInFlight = false
}

func (h *Health) Success(id string, latency time.Duration, audioSeconds float64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	s := h.get(id)
	s.successes++
	s.push(true)
	s.consecutive, s.opens, s.probeInFlight = 0, 0, false
	s.state = StateClosed
	// Floor at 5s so fixed per-request overhead on short clips does not
	// dominate the speed estimate.
	v := float64(latency.Milliseconds()) / max(audioSeconds, 5)
	if s.msPerSec == 0 {
		s.msPerSec = v
	} else {
		s.msPerSec = 0.7*s.msPerSec + 0.3*v
	}
}

func (h *Health) Failure(id string, e *stt.Error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	s := h.get(id)
	now := h.now()
	s.failures++
	s.probeInFlight = false
	s.lastError = &LastError{Kind: e.Kind, Message: e.Msg, At: now}

	block := func(d time.Duration, reason string) {
		if until := now.Add(d); until.After(s.blockedUntil) {
			s.blockedUntil, s.blockedReason = until, reason
		}
	}
	switch e.Kind {
	case stt.KindRateLimited:
		block(clamp(e.RetryAfter, 30*time.Second, time.Second, time.Hour), "rate limited by provider")
	case stt.KindQuota:
		block(clamp(e.RetryAfter, time.Hour, time.Minute, 24*time.Hour), "provider quota or credits exhausted")
	case stt.KindAuth:
		block(15*time.Minute, "authentication failed, check credentials")
	case stt.KindTooLarge, stt.KindBadRequest:
		// About this input, not the provider's health.
	default:
		s.push(false)
		s.consecutive++
		if s.state == StateHalfOpen || s.consecutive >= h.cfg.FailureThreshold {
			d := min(h.cfg.OpenFor<<s.opens, h.cfg.MaxOpenFor)
			s.state, s.opens, s.consecutive = StateOpen, s.opens+1, 0
			block(d, "circuit open after repeated failures")
		}
	}
}

func clamp(d, fallback, lo, hi time.Duration) time.Duration {
	if d <= 0 {
		d = fallback
	}
	return min(max(d, lo), hi)
}

func (s *health) push(ok bool) {
	s.recent = append(s.recent, ok)
	if len(s.recent) > recentSize {
		s.recent = s.recent[len(s.recent)-recentSize:]
	}
}

func (s *health) errorRate() float64 {
	if len(s.recent) == 0 {
		return 0
	}
	bad := 0
	for _, ok := range s.recent {
		if !ok {
			bad++
		}
	}
	return float64(bad) / float64(len(s.recent))
}

// Predict estimates the latency for audioSeconds; ok is false while the
// provider has no successful requests yet.
func (h *Health) Predict(id string, audioSeconds float64) (ms float64, ok bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	s := h.get(id)
	if s.msPerSec == 0 {
		return 0, false
	}
	return s.msPerSec * max(audioSeconds, 5), true
}

func (h *Health) ErrorRate(id string) float64 {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.get(id).errorRate()
}

// BlockedFor returns how long the provider stays blocked (0 if not).
func (h *Health) BlockedFor(id string) time.Duration {
	h.mu.Lock()
	defer h.mu.Unlock()
	return max(0, h.get(id).blockedUntil.Sub(h.now()))
}

func (h *Health) Snapshot(id string) HealthSnapshot {
	h.mu.Lock()
	defer h.mu.Unlock()
	s := h.get(id)
	snap := HealthSnapshot{
		State:           s.state,
		Successes:       s.successes,
		Failures:        s.failures,
		ErrorRate:       s.errorRate(),
		LatencyMsPerSec: s.msPerSec,
		LastError:       s.lastError,
	}
	if h.now().Before(s.blockedUntil) {
		snap.BlockedUntil = new(s.blockedUntil)
		snap.BlockedReason = s.blockedReason
	}
	return snap
}
