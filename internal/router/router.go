// Package router picks a provider for each transcription request, falls
// back to the next one on failure, and keeps quota and health state.
package router

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"
	"uuid"

	"github.com/bykclk/voxrouter/internal/config"
	"github.com/bykclk/voxrouter/internal/lang"
	"github.com/bykclk/voxrouter/internal/stt"
)

type Options struct {
	Strategy    Strategy
	MaxAttempts int
	Timeout     time.Duration // per attempt, unless the entry sets its own
	Weights     config.Weights
	Health      HealthConfig
}

// Recorder persists finished requests (the store implements it).
type Recorder interface {
	Record(ctx context.Context, r *Record) error
}

type Router struct {
	entries []*Entry
	byID    map[string]*Entry
	opts    Options
	quota   *Quota
	health  *Health
	rec     Recorder
	log     *slog.Logger
	now     func() time.Time
}

type Deps struct {
	Recorder Recorder         // optional
	Log      *slog.Logger     // optional
	Now      func() time.Time // optional, for tests
}

func New(entries []*Entry, opts Options, deps Deps) *Router {
	now := deps.Now
	if now == nil {
		now = time.Now
	}
	r := &Router{
		entries: entries,
		byID:    map[string]*Entry{},
		opts:    opts,
		quota:   NewQuota(now),
		health:  NewHealth(opts.Health, now),
		rec:     deps.Recorder,
		log:     cmp.Or(deps.Log, slog.New(slog.DiscardHandler)),
		now:     now,
	}
	for i, e := range entries {
		e.index = i
		r.byID[e.ID] = e
	}
	return r
}

func (r *Router) Entries() []*Entry            { return r.entries }
func (r *Router) Has(id string) bool           { return r.byID[id] != nil }
func (r *Router) Restore(h map[string]History) { r.quota.Restore(h) }

type Request struct {
	Audio    *stt.Audio
	Options  stt.Options
	Strategy Strategy // empty = configured default
	Only     string   // pin to one provider id (no fallback)
	Project  string
}

type Attempt struct {
	Provider  string    `json:"provider"`
	Model     string    `json:"model"`
	OK        bool      `json:"ok"`
	At        time.Time `json:"-"`
	LatencyMS int64     `json:"latencyMs"`
	// AudioSeconds and CostUSD are counted for successful attempts only.
	AudioSeconds float64  `json:"-"`
	CostUSD      float64  `json:"-"`
	ErrorKind    stt.Kind `json:"errorKind,omitempty"`
	Error        string   `json:"error,omitempty"`
	Status       int      `json:"status,omitzero"`
}

type Skip struct {
	Provider string `json:"provider"`
	Reason   string `json:"reason"`
}

type Result struct {
	ID           string
	Transcript   *stt.Transcript
	Provider     string
	Model        string
	Strategy     Strategy
	AudioSeconds float64
	CostUSD      float64
	Latency      time.Duration
	Attempts     []Attempt
	Skipped      []Skip
}

// Record is what gets persisted for every request, successful or not.
type Record struct {
	ID           string
	At           time.Time
	Project      string
	Strategy     Strategy
	OK           bool
	Status       int
	ErrorCode    string
	Error        string
	Provider     string
	Model        string
	Language     string
	Bytes        int
	AudioSeconds float64
	CostUSD      float64
	Latency      time.Duration
	Attempts     []Attempt
}

// Error is returned when no provider produced a transcript.
type Error struct {
	Status     int
	Code       string
	Msg        string
	RetryAfter time.Duration
	Attempts   []Attempt
	Skipped    []Skip
}

func (e *Error) Error() string { return e.Msg }

// Transcribe routes one request: rank eligible providers, try them in
// order up to MaxAttempts, and record the outcome.
func (r *Router) Transcribe(ctx context.Context, req *Request) (*Result, error) {
	start := time.Now()
	id := uuid.NewV7().String()
	strategy := cmp.Or(req.Strategy, r.opts.Strategy)
	if req.Only != "" && !r.Has(req.Only) {
		return nil, &Error{Status: 400, Code: "unknown_provider", Msg: fmt.Sprintf("no provider with id %q", req.Only)}
	}

	cands, skipped := r.plan(req, strategy)
	secs := req.Audio.Duration
	var attempts []Attempt

	for _, c := range cands {
		if len(attempts) >= r.opts.MaxAttempts {
			break
		}
		e := c.entry
		// State may have changed while earlier attempts ran; re-check.
		if ok, why := r.health.Acquire(e.ID); !ok {
			skipped = append(skipped, Skip{e.ID, why})
			continue
		}
		est := e.price(secs, r.quota.FreeRemaining(e.ID, e.FreeSecondsPerMonth))
		res, why := r.quota.TryReserve(e.ID, e.Limits, secs, est)
		if res == nil {
			r.health.Release(e.ID)
			skipped = append(skipped, Skip{e.ID, why})
			continue
		}

		at := r.now()
		actx, cancel := context.WithTimeout(ctx, cmp.Or(e.Timeout, r.opts.Timeout))
		t0 := time.Now()
		tr, err := e.Provider.Transcribe(actx, req.Audio, req.Options)
		lat := time.Since(t0)
		cancel()

		if err == nil {
			got := secs
			if tr.Duration > 0 {
				got = tr.Duration
			}
			cost := res.Commit(got, e.FreeSecondsPerMonth, e.price)
			r.health.Success(e.ID, lat, got)
			attempts = append(attempts, Attempt{Provider: e.ID, Model: e.Model, OK: true, At: at,
				LatencyMS: lat.Milliseconds(), AudioSeconds: got, CostUSD: cost})
			out := &Result{
				ID: id, Transcript: tr, Provider: e.ID, Model: e.Model, Strategy: strategy,
				AudioSeconds: got, CostUSD: cost, Latency: time.Since(start), Attempts: attempts, Skipped: skipped,
			}
			if len(attempts) > 1 {
				r.log.Info("served after fallback", "request", id, "provider", e.ID, "attempts", len(attempts))
			}
			r.record(req, &Record{ID: id, OK: true, Status: 200, Provider: e.ID, Model: e.Model,
				Language: tr.Language, AudioSeconds: got, CostUSD: cost, Latency: out.Latency, Attempts: attempts}, strategy, at)
			return out, nil
		}

		res.Fail()
		if ctx.Err() != nil { // the caller went away; not the provider's fault
			r.health.Release(e.ID)
			attempts = append(attempts, Attempt{Provider: e.ID, Model: e.Model, At: at, LatencyMS: lat.Milliseconds(),
				ErrorKind: stt.KindTimeout, Error: "client closed request"})
			rerr := &Error{Status: 499, Code: "client_closed_request", Msg: "client closed request", Attempts: attempts, Skipped: skipped}
			r.recordFailure(req, id, strategy, start, rerr)
			return nil, rerr
		}
		se := stt.Classify(err)
		if errors.Is(err, context.DeadlineExceeded) {
			se = &stt.Error{Kind: stt.KindTimeout, Msg: fmt.Sprintf("%s: no answer within %s", e.ID, cmp.Or(e.Timeout, r.opts.Timeout)), Err: err}
		}
		r.health.Failure(e.ID, se)
		attempts = append(attempts, Attempt{Provider: e.ID, Model: e.Model, At: at, LatencyMS: lat.Milliseconds(),
			ErrorKind: se.Kind, Error: se.Msg, Status: se.Status})
		r.log.Warn("provider attempt failed", "request", id, "provider", e.ID, "kind", se.Kind, "error", se.Msg)
	}

	rerr := r.failure(attempts, skipped)
	r.recordFailure(req, id, strategy, start, rerr)
	return nil, rerr
}

// plan filters providers that can take this request and ranks the rest.
func (r *Router) plan(req *Request, strategy Strategy) ([]*candidate, []Skip) {
	var cands []*candidate
	var skipped []Skip
	a := req.Audio
	want := lang.Normalize(req.Options.Language)
	for _, e := range r.entries {
		if req.Only != "" && e.ID != req.Only {
			continue
		}
		skip := func(format string, args ...any) { skipped = append(skipped, Skip{e.ID, fmt.Sprintf(format, args...)}) }
		switch {
		case e.Disabled != "":
			skip("%s", e.Disabled)
			continue
		case e.Caps.MaxFileBytes > 0 && int64(len(a.Data)) > e.Caps.MaxFileBytes:
			skip("file too large (%.1f MB > %.0f MB)", float64(len(a.Data))/(1<<20), float64(e.Caps.MaxFileBytes)/(1<<20))
			continue
		case e.Caps.MaxDuration > 0 && a.Duration > e.Caps.MaxDuration:
			skip("audio too long (%.0fs > %.0fs)", a.Duration, e.Caps.MaxDuration)
			continue
		case want != "" && e.Caps.Languages != nil && !slices.Contains(e.Caps.Languages, want):
			skip("language %q not enabled for this provider", want)
			continue
		}
		if ok, why := r.health.Peek(e.ID); !ok {
			skip("%s", why)
			continue
		}
		cost := e.price(a.Duration, r.quota.FreeRemaining(e.ID, e.FreeSecondsPerMonth))
		if why := r.quota.Check(e.ID, e.Limits, a.Duration, cost); why != "" {
			skip("%s", why)
			continue
		}
		ms, known := r.health.Predict(e.ID, a.Duration)
		cands = append(cands, &candidate{
			entry:     e,
			cost:      cost,
			latencyMs: ms,
			known:     known,
			errorRate: r.health.ErrorRate(e.ID),
			headroom:  r.quota.Headroom(e.ID, e.Limits, a.Duration),
		})
	}
	rank(cands, strategy, r.opts.Weights)
	return cands, skipped
}

// failure picks the status that best explains why nothing worked.
func (r *Router) failure(attempts []Attempt, skipped []Skip) *Error {
	e := &Error{Attempts: attempts, Skipped: skipped}
	if len(attempts) == 0 {
		e.Status, e.Code = 503, "no_provider_available"
		var reasons []string
		for _, s := range skipped {
			reasons = append(reasons, s.Provider+": "+s.Reason)
		}
		e.Msg = "no provider can take this request"
		if len(reasons) > 0 {
			e.Msg += " (" + strings.Join(reasons, "; ") + ")"
		}
		e.RetryAfter = r.soonestUnblock()
		return e
	}
	all := func(kinds ...stt.Kind) bool {
		return !slices.ContainsFunc(attempts, func(a Attempt) bool { return !slices.Contains(kinds, a.ErrorKind) })
	}
	last := attempts[len(attempts)-1].Error
	switch {
	case all(stt.KindBadRequest):
		e.Status, e.Code, e.Msg = 400, "invalid_audio", "every provider rejected the input: "+last
	case all(stt.KindTooLarge):
		e.Status, e.Code, e.Msg = 413, "file_too_large", "file too large for every provider tried"
	case all(stt.KindRateLimited, stt.KindQuota):
		e.Status, e.Code, e.Msg = 429, "rate_limited", "every provider tried is rate limited or out of quota"
		e.RetryAfter = r.soonestUnblock()
	default:
		e.Status, e.Code, e.Msg = 502, "upstream_failed", fmt.Sprintf("all %d attempts failed; last: %s", len(attempts), last)
	}
	return e
}

func (r *Router) soonestUnblock() time.Duration {
	var best time.Duration
	for _, e := range r.entries {
		if e.Disabled != "" {
			continue
		}
		if d := r.health.BlockedFor(e.ID); d > 0 && (best == 0 || d < best) {
			best = d
		}
	}
	return best
}

func (r *Router) recordFailure(req *Request, id string, strategy Strategy, start time.Time, e *Error) {
	r.record(req, &Record{ID: id, Status: e.Status, ErrorCode: e.Code, Error: e.Msg,
		AudioSeconds: req.Audio.Duration, Latency: time.Since(start), Attempts: e.Attempts}, strategy, r.now())
}

func (r *Router) record(req *Request, rec *Record, strategy Strategy, at time.Time) {
	if r.rec == nil {
		return
	}
	rec.At = at
	rec.Project = req.Project
	rec.Strategy = strategy
	rec.Bytes = len(req.Audio.Data)
	rec.Language = cmp.Or(rec.Language, lang.Normalize(req.Options.Language))
	// Persist even if the caller has gone away.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := r.rec.Record(ctx, rec); err != nil {
		r.log.Error("could not record request", "request", rec.ID, "error", err)
	}
}

// ProviderStatus is the public view of one provider.
type ProviderStatus struct {
	ID                   string         `json:"id"`
	Type                 string         `json:"type"`
	Model                string         `json:"model"`
	Status               string         `json:"status"` // ready | blocked | circuit_open | half_open | disabled
	Reason               string         `json:"reason,omitempty"`
	Priority             int            `json:"priority"`
	CostPerMinute        float64        `json:"costPerMinute"`
	FreeSecondsPerMonth  float64        `json:"freeSecondsPerMonth,omitzero"`
	FreeSecondsRemaining float64        `json:"freeSecondsRemaining,omitzero"`
	Limits               config.Limits  `json:"limits"`
	Usage                UsageSnapshot  `json:"usage"`
	Health               HealthSnapshot `json:"health"`
}

func (r *Router) Status() []ProviderStatus {
	out := make([]ProviderStatus, 0, len(r.entries))
	for _, e := range r.entries {
		h := r.health.Snapshot(e.ID)
		s := ProviderStatus{
			ID: e.ID, Type: e.Type, Model: e.Model, Priority: e.Priority,
			CostPerMinute: e.CostPerMinute, FreeSecondsPerMonth: e.FreeSecondsPerMonth,
			FreeSecondsRemaining: r.quota.FreeRemaining(e.ID, e.FreeSecondsPerMonth),
			Limits:               e.Limits, Usage: r.quota.Snapshot(e.ID), Health: h,
		}
		switch {
		case e.Disabled != "":
			s.Status, s.Reason = "disabled", e.Disabled
		case h.BlockedUntil != nil && h.State == StateOpen:
			s.Status, s.Reason = "circuit_open", h.BlockedReason
		case h.BlockedUntil != nil:
			s.Status, s.Reason = "blocked", h.BlockedReason
		case h.State != StateClosed:
			s.Status = "half_open"
		default:
			s.Status = "ready"
			if why := r.quota.Check(e.ID, e.Limits, 0, 0); why != "" {
				s.Status, s.Reason = "at_limit", why
			}
		}
		out = append(out, s)
	}
	return out
}
