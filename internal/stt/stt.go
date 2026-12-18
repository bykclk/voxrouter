// Package stt defines the provider-neutral speech-to-text types shared by
// every adapter and by the router.
package stt

import "context"

// Audio is one uploaded audio file plus what we could learn about it.
type Audio struct {
	Data     []byte
	Filename string
	MIMEType string
	// Duration in seconds. Detected from the file when possible,
	// otherwise estimated from its size (see Estimated).
	Duration  float64
	Estimated bool
}

// Options are the per-request transcription settings a caller can pass.
type Options struct {
	// Language is an ISO-639-1 code ("tr") or a locale ("tr-TR").
	// Empty means the provider should detect the language.
	Language       string
	Prompt         string
	Temperature    *float64
	WordTimestamps bool
}

type Segment struct {
	Start float64 `json:"start"`
	End   float64 `json:"end"`
	Text  string  `json:"text"`
}

type Word struct {
	Start float64 `json:"start"`
	End   float64 `json:"end"`
	Word  string  `json:"word"`
}

// Transcript is a provider's answer, normalized.
type Transcript struct {
	Text     string
	Language string
	// Duration as reported by the provider, in seconds; 0 if it did not say.
	Duration float64
	Segments []Segment
	Words    []Word
}

// Capabilities describe what a provider instance accepts.
type Capabilities struct {
	MaxFileBytes int64
	// MaxDuration in seconds; 0 means no limit.
	MaxDuration float64
	// Languages it is allowed to receive (ISO-639-1); nil means any.
	Languages []string
}

// Provider is implemented by every STT adapter. It must honour ctx
// cancellation and should return *Error for failures it can classify.
type Provider interface {
	Transcribe(ctx context.Context, audio *Audio, opts Options) (*Transcript, error)
}
