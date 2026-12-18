package router

import (
	"context"
	"errors"
	"math"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bykclk/voxrouter/internal/config"
	"github.com/bykclk/voxrouter/internal/stt"
)

// fake returns the scripted errors in order, then succeeds.
type fake struct {
	mu     sync.Mutex
	script []error
	delay  time.Duration
	calls  int
}

func (f *fake) Transcribe(ctx context.Context, a *stt.Audio, _ stt.Options) (*stt.Transcript, error) {
	f.mu.Lock()
	f.calls++
	var err error
	if len(f.script) > 0 {
		err, f.script = f.script[0], f.script[1:]
	}
	f.mu.Unlock()
	if f.delay > 0 {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(f.delay):
		}
	}
	if err != nil {
		return nil, err
	}
	return &stt.Transcript{Text: "ok", Duration: a.Duration}, nil
}

func (f *fake) Calls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

type clock struct{ t time.Time }

func (c *clock) now() time.Time          { return c.t }
func (c *clock) advance(d time.Duration) { c.t = c.t.Add(d) }

func newRouter(strategy Strategy, entries ...*Entry) (*Router, *clock) {
	clk := &clock{t: time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)}
	r := New(entries, Options{
		Strategy:    strategy,
		MaxAttempts: 3,
		Timeout:     2 * time.Second,
		Weights:     config.Weights{Cost: 1, Latency: 1, Reliability: 2, Headroom: 0.5},
		Health:      HealthConfig{FailureThreshold: 3, OpenFor: 30 * time.Second, MaxOpenFor: 5 * time.Minute},
	}, Deps{Now: clk.now})
	return r, clk
}

func entry(id string, p stt.Provider, mod func(*Entry)) *Entry {
	e := &Entry{ID: id, Type: "fake", Model: id + "-model", Provider: p, Caps: stt.Capabilities{MaxFileBytes: 1 << 30}}
	if mod != nil {
		mod(e)
	}
	return e
}

func request(seconds float64) *Request {
	return &Request{Audio: &stt.Audio{Data: make([]byte, 1000), Filename: "a.wav", Duration: seconds}}
}

func mustRoute(t *testing.T, r *Router, req *Request) *Result {
	t.Helper()
	res, err := r.Transcribe(t.Context(), req)
	if err != nil {
		t.Fatalf("Transcribe: %v", err)
	}
	return res
}

func TestFallbackOnRateLimitThenCooldown(t *testing.T) {
	a := &fake{script: []error{&stt.Error{Kind: stt.KindRateLimited, Status: 429, RetryAfter: time.Minute, Msg: "slow down"}}}
	b := &fake{}
	r, clk := newRouter(Priority,
		entry("a", a, func(e *Entry) { e.Priority = 1 }),
		entry("b", b, func(e *Entry) { e.Priority = 2 }))

	res := mustRoute(t, r, request(10))
	if res.Provider != "b" || len(res.Attempts) != 2 || res.Attempts[0].ErrorKind != stt.KindRateLimited {
		t.Fatalf("want fallback a->b, got provider=%s attempts=%+v", res.Provider, res.Attempts)
	}

	// a is cooling down: the next request goes straight to b.
	res = mustRoute(t, r, request(10))
	if res.Provider != "b" || len(res.Attempts) != 1 || a.Calls() != 1 {
		t.Fatalf("want b without trying a, got %s attempts=%d aCalls=%d", res.Provider, len(res.Attempts), a.Calls())
	}
	if len(res.Skipped) == 0 || !strings.Contains(res.Skipped[0].Reason, "rate limited") {
		t.Fatalf("want a skipped as rate limited, got %+v", res.Skipped)
	}

	// After Retry-After passes, a is preferred again.
	clk.advance(61 * time.Second)
	if res = mustRoute(t, r, request(10)); res.Provider != "a" {
		t.Fatalf("want a after cooldown, got %s", res.Provider)
	}
}

func TestCheapestUsesFreeTierThenHardStop(t *testing.T) {
	aws, groq := &fake{}, &fake{}
	r, _ := newRouter(Cheapest,
		entry("aws", aws, func(e *Entry) {
			e.CostPerMinute, e.FreeSecondsPerMonth = 0.024, 60
			e.Limits = config.Limits{AudioSecondsPerMonth: 60}
		}),
		entry("groq", groq, func(e *Entry) { e.CostPerMinute = 0.000667 }))

	for i := range 2 {
		res := mustRoute(t, r, request(30))
		if res.Provider != "aws" || res.CostUSD != 0 {
			t.Fatalf("request %d: want free aws, got %s cost=%v", i, res.Provider, res.CostUSD)
		}
	}
	res := mustRoute(t, r, request(30))
	if res.Provider != "groq" {
		t.Fatalf("free tier used up: want groq, got %s", res.Provider)
	}
	if want := 30.0 / 60 * 0.000667; math.Abs(res.CostUSD-want) > 1e-9 {
		t.Fatalf("groq cost = %v, want %v", res.CostUSD, want)
	}
}

func TestFreeTierExhaustedIsPricedAsPaid(t *testing.T) {
	// No hard limit: after the free minute, aws costs its normal price
	// and cheapest moves to groq on its own.
	r, _ := newRouter(Cheapest,
		entry("aws", &fake{}, func(e *Entry) { e.CostPerMinute, e.FreeSecondsPerMonth = 0.024, 60 }),
		entry("groq", &fake{}, func(e *Entry) { e.CostPerMinute = 0.000667 }))
	mustRoute(t, r, request(60))
	if res := mustRoute(t, r, request(30)); res.Provider != "groq" {
		t.Fatalf("want groq once free tier is gone, got %s", res.Provider)
	}
}

func TestPartialFreeTierCost(t *testing.T) {
	r, _ := newRouter(Cheapest, entry("aws", &fake{}, func(e *Entry) { e.CostPerMinute, e.FreeSecondsPerMonth = 0.024, 60 }))
	mustRoute(t, r, request(40))
	res := mustRoute(t, r, request(50)) // 20 s free + 30 s paid
	if want := 30.0 / 60 * 0.024; math.Abs(res.CostUSD-want) > 1e-9 {
		t.Fatalf("cost = %v, want %v", res.CostUSD, want)
	}
}

func TestCircuitBreakerOpensAndRecovers(t *testing.T) {
	boom := func() error { return &stt.Error{Kind: stt.KindServer, Status: 503, Msg: "down"} }
	a := &fake{script: []error{boom(), boom(), boom()}}
	b := &fake{}
	r, clk := newRouter(Priority,
		entry("a", a, func(e *Entry) { e.Priority = 1 }),
		entry("b", b, func(e *Entry) { e.Priority = 2 }))

	for range 3 {
		if res := mustRoute(t, r, request(5)); res.Provider != "b" {
			t.Fatalf("want fallback to b, got %s", res.Provider)
		}
	}
	res := mustRoute(t, r, request(5))
	if a.Calls() != 3 || len(res.Attempts) != 1 {
		t.Fatalf("circuit should be open: aCalls=%d attempts=%d", a.Calls(), len(res.Attempts))
	}
	if st := r.Status()[0]; st.Status != "circuit_open" {
		t.Fatalf("status = %s, want circuit_open", st.Status)
	}

	clk.advance(31 * time.Second) // half-open: one probe goes to a and succeeds
	if res := mustRoute(t, r, request(5)); res.Provider != "a" {
		t.Fatalf("want probe to a, got %s", res.Provider)
	}
	if st := r.Status()[0]; st.Status != "ready" || st.Health.State != StateClosed {
		t.Fatalf("after successful probe: %+v", st)
	}
}

func TestEveryProviderRejectsInput(t *testing.T) {
	bad := func() error { return &stt.Error{Kind: stt.KindBadRequest, Status: 400, Msg: "corrupt audio"} }
	r, _ := newRouter(Priority, entry("a", &fake{script: []error{bad()}}, nil), entry("b", &fake{script: []error{bad()}}, nil))
	_, err := r.Transcribe(t.Context(), request(5))
	re, ok := errors.AsType[*Error](err)
	if !ok || re.Status != 400 || len(re.Attempts) != 2 {
		t.Fatalf("want 400 after 2 attempts, got %v", err)
	}
	// Bad input says nothing about provider health.
	if st := r.Status()[0]; st.Health.ErrorRate != 0 {
		t.Fatalf("error rate = %v, want 0", st.Health.ErrorRate)
	}
}

func TestNoProviderFits(t *testing.T) {
	r, _ := newRouter(Priority,
		entry("small", &fake{}, func(e *Entry) { e.Caps.MaxFileBytes = 100 }),
		entry("off", &fake{}, func(e *Entry) { e.Disabled = "missing apiKey" }))
	_, err := r.Transcribe(t.Context(), request(5))
	re, ok := errors.AsType[*Error](err)
	if !ok || re.Status != 503 || len(re.Skipped) != 2 || !strings.Contains(re.Msg, "file too large") {
		t.Fatalf("want 503 with both skipped, got %v", err)
	}
}

func TestRPMLimit(t *testing.T) {
	r, clk := newRouter(Priority,
		entry("a", &fake{}, func(e *Entry) { e.Priority, e.Limits = 1, config.Limits{RPM: 2} }),
		entry("b", &fake{}, func(e *Entry) { e.Priority = 2 }))
	got := []string{}
	for range 3 {
		got = append(got, mustRoute(t, r, request(5)).Provider)
	}
	if strings.Join(got, ",") != "a,a,b" {
		t.Fatalf("got %v, want a,a,b", got)
	}
	clk.advance(61 * time.Second)
	if p := mustRoute(t, r, request(5)).Provider; p != "a" {
		t.Fatalf("after a minute want a, got %s", p)
	}
}

func TestPinnedProviderDoesNotFallBack(t *testing.T) {
	r, _ := newRouter(Priority,
		entry("a", &fake{}, nil),
		entry("b", &fake{script: []error{&stt.Error{Kind: stt.KindServer, Msg: "down"}}}, nil))
	req := request(5)
	req.Only = "b"
	if _, err := r.Transcribe(t.Context(), req); err == nil {
		t.Fatal("pinned request to failing b should fail, not fall back")
	}
	req.Only = "nope"
	if _, err := r.Transcribe(t.Context(), req); err == nil {
		t.Fatal("unknown provider should fail")
	}
}

func TestFastestExploresThenUsesMeasurements(t *testing.T) {
	slow := &fake{delay: 40 * time.Millisecond}
	quick := &fake{delay: time.Millisecond}
	r, _ := newRouter(Fastest,
		entry("slow", slow, func(e *Entry) { e.Priority = 1 }),
		entry("quick", quick, func(e *Entry) { e.Priority = 2 }))
	got := []string{}
	for range 4 {
		got = append(got, mustRoute(t, r, request(5)).Provider)
	}
	if strings.Join(got, ",") != "slow,quick,quick,quick" {
		t.Fatalf("got %v", got)
	}
}

func TestLanguageRestriction(t *testing.T) {
	r, _ := newRouter(Priority,
		entry("en-only", &fake{}, func(e *Entry) { e.Priority, e.Caps.Languages = 1, []string{"en"} }),
		entry("any", &fake{}, func(e *Entry) { e.Priority = 2 }))
	req := request(5)
	req.Options.Language = "tr-TR"
	if p := mustRoute(t, r, req).Provider; p != "any" {
		t.Fatalf("Turkish should skip en-only, got %s", p)
	}
}

func TestTimeoutFallsBack(t *testing.T) {
	r, _ := newRouter(Priority,
		entry("hang", &fake{delay: time.Hour}, func(e *Entry) { e.Priority, e.Timeout = 1, 20*time.Millisecond }),
		entry("b", &fake{}, func(e *Entry) { e.Priority = 2 }))
	res := mustRoute(t, r, request(5))
	if res.Provider != "b" || res.Attempts[0].ErrorKind != stt.KindTimeout {
		t.Fatalf("want timeout then b, got %+v", res.Attempts)
	}
}

func TestRestoredMonthUsageCountsAgainstLimits(t *testing.T) {
	r, clk := newRouter(Priority,
		entry("aws", &fake{}, func(e *Entry) { e.Priority, e.Limits = 1, config.Limits{AudioSecondsPerMonth: 3600} }),
		entry("groq", &fake{}, func(e *Entry) { e.Priority = 2 }))
	r.Restore(map[string]History{"aws": {MonthRequests: 100, MonthSeconds: 3590, Events: []Event{{At: clk.now().Add(-time.Hour), Seconds: 30}}}})
	if p := mustRoute(t, r, request(30)).Provider; p != "groq" {
		t.Fatalf("aws has only 10 s left this month, want groq, got %s", p)
	}
	clk.advance(25 * 24 * time.Hour) // into January: the month resets
	if p := mustRoute(t, r, request(30)).Provider; p != "aws" {
		t.Fatalf("new month: want aws, got %s", p)
	}
}

func TestReservationsBlockConcurrentOvershoot(t *testing.T) {
	q := NewQuota(time.Now)
	lim := config.Limits{Concurrency: 1, AudioSecondsPerHour: 100}
	res, why := q.TryReserve("p", lim, 60, 0)
	if res == nil {
		t.Fatalf("first reservation refused: %s", why)
	}
	if r2, _ := q.TryReserve("p", config.Limits{AudioSecondsPerHour: 100}, 60, 0); r2 != nil {
		t.Fatal("second 60 s reservation should not fit in 100 s/hour while the first is in flight")
	}
	res.Fail() // a failure frees the audio seconds
	if r3, why := q.TryReserve("p", lim, 60, 0); r3 == nil {
		t.Fatalf("after failure the capacity should be back: %s", why)
	}
}
