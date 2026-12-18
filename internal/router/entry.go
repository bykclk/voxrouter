package router

import (
	"time"

	"github.com/bykclk/voxrouter/internal/config"
	"github.com/bykclk/voxrouter/internal/stt"
)

// Entry is one configured provider instance as the router sees it.
type Entry struct {
	ID       string
	Type     string
	Model    string
	Provider stt.Provider
	Caps     stt.Capabilities

	Priority            int
	CostPerMinute       float64
	MinBilledSeconds    float64
	FreeSecondsPerMonth float64
	Limits              config.Limits
	// Timeout per attempt; 0 uses the router default.
	Timeout time.Duration
	// Disabled says why the entry cannot be used (switched off, missing
	// credentials); empty means usable.
	Disabled string

	index int // position in the config, the last tie-breaker
}

// price is the cost of seconds of audio when freeRemaining seconds of the
// monthly free allowance are left.
func (e *Entry) price(seconds, freeRemaining float64) float64 {
	billed := max(seconds, e.MinBilledSeconds)
	paid := max(0, billed-freeRemaining)
	return paid / 60 * e.CostPerMinute
}
