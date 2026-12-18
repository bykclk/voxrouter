// Package providers holds the STT adapters and turns provider config into
// router entries.
package providers

import (
	"cmp"
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/bykclk/voxrouter/internal/config"
	"github.com/bykclk/voxrouter/internal/lang"
	"github.com/bykclk/voxrouter/internal/router"
	"github.com/bykclk/voxrouter/internal/stt"
)

// Types lists the supported provider types.
var Types = []string{"groq", "openai", "openai-compatible", "deepgram", "cloudflare", "gladia", "aws-transcribe", "mock"}

type defaults struct {
	model     string
	baseURL   string
	maxFileMB float64
	maxDurSec float64
}

var typeDefaults = map[string]defaults{
	// Groq free tier accepts 25 MB; paid tiers allow more (set maxFileMB).
	"groq":              {model: "whisper-large-v3-turbo", baseURL: "https://api.groq.com/openai/v1", maxFileMB: 25},
	"openai":            {model: "whisper-1", baseURL: "https://api.openai.com/v1", maxFileMB: 25},
	"openai-compatible": {maxFileMB: 25},
	"deepgram":          {model: "nova-3", baseURL: "https://api.deepgram.com", maxFileMB: 2048},
	// Workers AI takes the audio base64-encoded in a JSON body capped at
	// 100 MB, so about 70 MB of audio.
	"cloudflare":     {model: "@cf/openai/whisper-large-v3-turbo", baseURL: "https://api.cloudflare.com/client/v4", maxFileMB: 70},
	"gladia":         {model: "solaria-1", baseURL: "https://api.gladia.io", maxFileMB: 1000},
	"aws-transcribe": {model: "standard", maxFileMB: 2048, maxDurSec: 4 * 3600},
	"mock":           {model: "mock", maxFileMB: 1024},
}

// Entries builds a router entry for every configured provider. Unknown
// types are errors; a provider that is switched off or lacks credentials
// becomes a disabled entry, so it still shows up in status output.
func Entries(ctx context.Context, cfgs []config.Provider) ([]*router.Entry, error) {
	client := &http.Client{Transport: http.DefaultTransport}
	var out []*router.Entry
	for _, c := range cfgs {
		d, ok := typeDefaults[c.Type]
		if !ok {
			return nil, fmt.Errorf("provider %q: unknown type %q (supported: %s)", c.ID, c.Type, strings.Join(Types, ", "))
		}
		maxFileMB := cmp.Or(c.MaxFileMB, d.maxFileMB)
		e := &router.Entry{
			ID:    c.ID,
			Type:  c.Type,
			Model: cmp.Or(c.Model, d.model),
			Caps: stt.Capabilities{
				MaxFileBytes: int64(maxFileMB * (1 << 20)),
				MaxDuration:  cmp.Or(c.MaxDurationSec, d.maxDurSec),
				Languages:    normalizeAll(c.Languages),
			},
			Priority:            c.Priority,
			CostPerMinute:       c.CostPerMinute,
			MinBilledSeconds:    c.MinBilledSeconds,
			FreeSecondsPerMonth: c.FreeSecondsPerMonth,
			Limits:              c.Limits,
			Timeout:             c.Timeout.Std(),
		}
		if !c.IsEnabled() {
			e.Disabled = "disabled in config"
		} else if p, why := build(ctx, c, e.Model, cmp.Or(c.BaseURL, d.baseURL), client); why != "" {
			e.Disabled = why
		} else {
			e.Provider = p
		}
		out = append(out, e)
	}
	return out, nil
}

// build creates the adapter, or returns why it cannot be used.
func build(ctx context.Context, c config.Provider, model, baseURL string, client *http.Client) (stt.Provider, string) {
	baseURL = strings.TrimRight(baseURL, "/")
	needKey := func() string {
		if c.APIKey == "" {
			return "missing apiKey"
		}
		return ""
	}
	switch c.Type {
	case "groq", "openai", "openai-compatible":
		if why := needKey(); why != "" {
			return nil, why
		}
		if baseURL == "" {
			return nil, "missing baseURL"
		}
		if model == "" {
			return nil, "missing model"
		}
		return &OpenAI{name: c.ID, baseURL: baseURL, apiKey: c.APIKey, model: model, options: c.Options, client: client}, ""
	case "deepgram":
		if why := needKey(); why != "" {
			return nil, why
		}
		return &Deepgram{name: c.ID, baseURL: baseURL, apiKey: c.APIKey, model: model, options: c.Options, client: client}, ""
	case "cloudflare":
		if why := needKey(); why != "" {
			return nil, why
		}
		if c.AccountID == "" {
			return nil, "missing accountId"
		}
		return &Cloudflare{name: c.ID, baseURL: baseURL, accountID: c.AccountID, apiKey: c.APIKey, model: model, options: c.Options, client: client}, ""
	case "gladia":
		if why := needKey(); why != "" {
			return nil, why
		}
		return &Gladia{name: c.ID, baseURL: baseURL, apiKey: c.APIKey, model: model, options: c.Options, client: client}, ""
	case "aws-transcribe":
		if c.Region == "" || c.Bucket == "" {
			return nil, "aws-transcribe needs region and bucket"
		}
		p, err := newAWSTranscribe(ctx, c.ID, c.Region, c.Bucket, c.Prefix, c.LanguageOptions, client)
		if err != nil {
			return nil, "aws config: " + err.Error()
		}
		return p, ""
	case "mock":
		return &Mock{
			name:     c.ID,
			latency:  cmp.Or(c.Mock.Latency.Std(), 200*time.Millisecond),
			failRate: c.Mock.FailRate,
			failWith: cmp.Or(stt.Kind(c.Mock.FailWith), stt.KindServer),
			text:     c.Mock.Text,
		}, ""
	}
	return nil, "unsupported type"
}

func normalizeAll(langs []string) []string {
	if len(langs) == 0 {
		return nil
	}
	out := make([]string, 0, len(langs))
	for _, l := range langs {
		out = append(out, lang.Normalize(l))
	}
	return out
}
