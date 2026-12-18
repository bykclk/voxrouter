package router

import (
	"cmp"
	"slices"

	"github.com/bykclk/voxrouter/internal/config"
)

// Strategy decides the order in which eligible providers are tried.
type Strategy string

const (
	// Priority follows the configured priority (lowest first): a fixed
	// fallback chain.
	Priority Strategy = "priority"
	// Cheapest minimizes the price of this request, counting unused free
	// allowance as free; used up free tiers first, then cheapest paid.
	Cheapest Strategy = "cheapest"
	// Fastest prefers the lowest observed latency per audio second.
	Fastest Strategy = "fastest"
	// Balanced weighs cost, latency, reliability and quota headroom.
	Balanced Strategy = "balanced"
)

func ParseStrategy(s string) (Strategy, bool) {
	switch st := Strategy(s); st {
	case Priority, Cheapest, Fastest, Balanced:
		return st, true
	}
	return "", false
}

// candidate is an eligible entry with the numbers strategies rank on.
type candidate struct {
	entry     *Entry
	cost      float64 // estimated USD for this request
	latencyMs float64 // predicted; filled with the median when unknown
	known     bool    // latency came from real observations
	errorRate float64
	headroom  float64 // 0..1, smallest remaining fraction of any limit
	score     float64 // balanced only; lower is better
}

// rank orders candidates in place according to the strategy.
func rank(cs []*candidate, s Strategy, w config.Weights) {
	tie := func(a, b *candidate) int {
		return cmp.Or(cmp.Compare(a.entry.Priority, b.entry.Priority), cmp.Compare(a.entry.index, b.entry.index))
	}
	switch s {
	case Cheapest:
		slices.SortStableFunc(cs, func(a, b *candidate) int {
			return cmp.Or(cmp.Compare(a.cost, b.cost), tie(a, b))
		})
	case Fastest:
		// Unmeasured providers sort first (latency 0) so each one is tried
		// once; after that the measurements decide.
		slices.SortStableFunc(cs, func(a, b *candidate) int {
			return cmp.Or(cmp.Compare(a.latencyMs, b.latencyMs), tie(a, b))
		})
	case Balanced:
		fillUnknownLatency(cs)
		var maxCost, maxLat float64
		for _, c := range cs {
			maxCost, maxLat = max(maxCost, c.cost), max(maxLat, c.latencyMs)
		}
		for _, c := range cs {
			c.score = w.Cost*ratio(c.cost, maxCost) +
				w.Latency*ratio(c.latencyMs, maxLat) +
				w.Reliability*c.errorRate +
				w.Headroom*(1-c.headroom)
		}
		slices.SortStableFunc(cs, func(a, b *candidate) int {
			return cmp.Or(cmp.Compare(a.score, b.score), tie(a, b))
		})
	default: // Priority
		slices.SortStableFunc(cs, tie)
	}
}

func ratio(v, maxV float64) float64 {
	if maxV <= 0 {
		return 0
	}
	return v / maxV
}

// fillUnknownLatency gives providers without observations the median of
// the known ones, so they are neither starved nor favoured; once they
// serve traffic their own numbers take over.
func fillUnknownLatency(cs []*candidate) {
	var known []float64
	for _, c := range cs {
		if c.known {
			known = append(known, c.latencyMs)
		}
	}
	if len(known) == 0 {
		return
	}
	slices.Sort(known)
	median := known[len(known)/2]
	for _, c := range cs {
		if !c.known {
			c.latencyMs = median
		}
	}
}
