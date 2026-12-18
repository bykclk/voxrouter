package providers

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/bykclk/voxrouter/internal/lang"
	"github.com/bykclk/voxrouter/internal/stt"
)

// Deepgram uses the pre-recorded /v1/listen endpoint with the raw audio as
// the request body.
type Deepgram struct {
	name    string
	baseURL string
	apiKey  string
	model   string
	options map[string]string
	client  *http.Client
}

func (p *Deepgram) Transcribe(ctx context.Context, a *stt.Audio, opts stt.Options) (*stt.Transcript, error) {
	q := url.Values{}
	q.Set("model", p.model)
	q.Set("smart_format", "true")
	q.Set("punctuate", "true")
	if l := lang.Normalize(opts.Language); l != "" {
		// The base code ("ru", not "ru-RU"): Nova-3's monolingual models
		// are named by it.
		q.Set("language", l)
	} else {
		// Without this Deepgram assumes English.
		q.Set("detect_language", "true")
	}
	for k, v := range p.options {
		q.Set(k, v)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL+"/v1/listen?"+q.Encode(), bytes.NewReader(a.Data))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Token "+p.apiKey)
	req.Header.Set("Content-Type", a.MIMEType)
	resp, err := p.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return nil, stt.FromResponse(p.name, resp)
	}

	var r struct {
		Metadata struct {
			Duration float64 `json:"duration"`
		} `json:"metadata"`
		Results struct {
			Channels []struct {
				DetectedLanguage string `json:"detected_language"`
				Alternatives     []struct {
					Transcript string `json:"transcript"`
					Words      []struct {
						Word           string  `json:"word"`
						PunctuatedWord string  `json:"punctuated_word"`
						Start          float64 `json:"start"`
						End            float64 `json:"end"`
					} `json:"words"`
					Paragraphs struct {
						Paragraphs []struct {
							Sentences []stt.Segment `json:"sentences"`
						} `json:"paragraphs"`
					} `json:"paragraphs"`
				} `json:"alternatives"`
			} `json:"channels"`
		} `json:"results"`
	}
	if err := json.UnmarshalRead(resp.Body, &r); err != nil {
		return nil, &stt.Error{Kind: stt.KindServer, Msg: fmt.Sprintf("%s: unreadable response: %v", p.name, err), Err: err}
	}

	t := &stt.Transcript{Duration: r.Metadata.Duration, Language: lang.Normalize(opts.Language)}
	if len(r.Results.Channels) == 0 || len(r.Results.Channels[0].Alternatives) == 0 {
		return t, nil
	}
	ch := r.Results.Channels[0]
	alt := ch.Alternatives[0]
	t.Text = strings.TrimSpace(alt.Transcript)
	t.Language = cmp.Or(lang.Normalize(ch.DetectedLanguage), t.Language)
	for _, w := range alt.Words {
		t.Words = append(t.Words, stt.Word{Start: w.Start, End: w.End, Word: cmp.Or(w.PunctuatedWord, w.Word)})
	}
	for _, para := range alt.Paragraphs.Paragraphs {
		t.Segments = append(t.Segments, para.Sentences...)
	}
	return t, nil
}
