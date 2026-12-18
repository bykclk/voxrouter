package providers

import (
	"cmp"
	"context"
	"fmt"
	"math/rand/v2"
	"time"

	"github.com/bykclk/voxrouter/internal/lang"
	"github.com/bykclk/voxrouter/internal/stt"
)

// Mock is a fake provider for local demos and tests: configurable latency
// and a failure rate with a chosen failure kind.
type Mock struct {
	name     string
	latency  time.Duration
	failRate float64
	failWith stt.Kind
	text     string
}

func (p *Mock) Transcribe(ctx context.Context, a *stt.Audio, opts stt.Options) (*stt.Transcript, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(p.latency):
	}
	if p.failRate > 0 && rand.Float64() < p.failRate {
		e := &stt.Error{Kind: p.failWith, Msg: fmt.Sprintf("%s: simulated %s", p.name, p.failWith)}
		switch p.failWith {
		case stt.KindRateLimited:
			e.Status, e.RetryAfter = 429, 5*time.Second
		case stt.KindServer:
			e.Status = 503
		}
		return nil, e
	}
	text := cmp.Or(p.text, fmt.Sprintf("[%s] mock transcript of %s", p.name, a.Filename))
	return &stt.Transcript{
		Text:     text,
		Language: cmp.Or(lang.Normalize(opts.Language), "tr"),
		Duration: a.Duration,
		Segments: []stt.Segment{{Start: 0, End: a.Duration, Text: text}},
	}, nil
}
