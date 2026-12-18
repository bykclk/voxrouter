package providers

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/bykclk/voxrouter/internal/lang"
	"github.com/bykclk/voxrouter/internal/stt"
)

// Cloudflare runs Whisper on Workers AI. The free allocation (10,000
// neurons a day, about 3.5 hours of whisper-large-v3-turbo) resets at
// 00:00 UTC; on the free plan requests fail once it is used up.
type Cloudflare struct {
	name      string
	baseURL   string
	accountID string
	apiKey    string
	model     string
	options   map[string]string
	client    *http.Client
}

func (p *Cloudflare) Transcribe(ctx context.Context, a *stt.Audio, opts stt.Options) (*stt.Transcript, error) {
	body := map[string]any{
		"audio": base64.StdEncoding.EncodeToString(a.Data),
		"task":  "transcribe",
	}
	// Without a language the model detects one.
	if l := cmp.Or(lang.Normalize(opts.Language), p.options["language"]); l != "" {
		body["language"] = l
	}
	if opts.Prompt != "" {
		body["initial_prompt"] = opts.Prompt
	}
	for k, v := range p.options {
		if k != "language" {
			body[k] = scalar(v)
		}
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}

	url := fmt.Sprintf("%s/accounts/%s/ai/run/%s", p.baseURL, p.accountID, p.model)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+p.apiKey)
	req.Header.Set("Content-Type", "application/json")
	resp, err := p.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		e := stt.FromResponse(p.name, resp)
		// The daily free allocation is gone: nothing until 00:00 UTC.
		if m := strings.ToLower(e.Msg); strings.Contains(m, "neuron") || strings.Contains(m, "allocation") {
			e.Kind, e.RetryAfter = stt.KindQuota, untilUTCMidnight(time.Now())
		}
		return nil, e
	}

	var r struct {
		Result struct {
			Text string `json:"text"`
			Info struct {
				Language string  `json:"language"`
				Duration float64 `json:"duration"`
			} `json:"transcription_info"`
			Segments []struct {
				Start float64    `json:"start"`
				End   float64    `json:"end"`
				Text  string     `json:"text"`
				Words []stt.Word `json:"words"`
			} `json:"segments"`
		} `json:"result"`
	}
	if err := json.UnmarshalRead(resp.Body, &r); err != nil {
		return nil, &stt.Error{Kind: stt.KindServer, Msg: fmt.Sprintf("%s: unreadable response: %v", p.name, err), Err: err}
	}
	t := &stt.Transcript{
		Text:     strings.TrimSpace(r.Result.Text),
		Language: cmp.Or(lang.Normalize(r.Result.Info.Language), lang.Normalize(opts.Language)),
		Duration: r.Result.Info.Duration,
	}
	for _, s := range r.Result.Segments {
		t.Segments = append(t.Segments, stt.Segment{Start: s.Start, End: s.End, Text: strings.TrimSpace(s.Text)})
		t.Words = append(t.Words, s.Words...)
	}
	return t, nil
}

// scalar turns an option given as text into the JSON type the API expects:
// "true" is a boolean, "0.5" a number, anything else stays a string.
func scalar(v string) any {
	if b, err := strconv.ParseBool(v); err == nil {
		return b
	}
	if f, err := strconv.ParseFloat(v, 64); err == nil {
		return f
	}
	return v
}

func untilUTCMidnight(now time.Time) time.Duration {
	now = now.UTC()
	next := time.Date(now.Year(), now.Month(), now.Day()+1, 0, 0, 0, 0, time.UTC)
	return next.Sub(now)
}
