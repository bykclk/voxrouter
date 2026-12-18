package providers

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json/v2"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"strconv"
	"strings"

	"github.com/bykclk/voxrouter/internal/audio"
	"github.com/bykclk/voxrouter/internal/lang"
	"github.com/bykclk/voxrouter/internal/stt"
)

// OpenAI talks to any OpenAI-compatible /audio/transcriptions endpoint:
// OpenAI itself, Groq, and self-hosted Whisper servers that copy the API.
type OpenAI struct {
	name    string
	baseURL string
	apiKey  string
	model   string
	options map[string]string
	client  *http.Client
}

func (p *OpenAI) Transcribe(ctx context.Context, a *stt.Audio, opts stt.Options) (*stt.Transcript, error) {
	// gpt-4o-*-transcribe models only answer json/text; Whisper models
	// give segments and the detected language with verbose_json.
	format := "verbose_json"
	if strings.HasPrefix(p.model, "gpt-4o") {
		format = "json"
	}
	format = cmp.Or(p.options["response_format"], format)

	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	h := textproto.MIMEHeader{}
	h.Set("Content-Disposition", multipart.FileContentDisposition("file", uploadName(a.Filename)))
	h.Set("Content-Type", a.MIMEType)
	fw, err := mw.CreatePart(h)
	if err != nil {
		return nil, err
	}
	if _, err := fw.Write(a.Data); err != nil {
		return nil, err
	}
	field := func(k, v string) {
		if v != "" {
			_ = mw.WriteField(k, v)
		}
	}
	field("model", p.model)
	field("response_format", format)
	field("language", lang.Normalize(opts.Language))
	field("prompt", opts.Prompt)
	if opts.Temperature != nil {
		field("temperature", strconv.FormatFloat(*opts.Temperature, 'f', -1, 64))
	}
	if format == "verbose_json" {
		field("timestamp_granularities[]", "segment")
		if opts.WordTimestamps {
			field("timestamp_granularities[]", "word")
		}
	}
	for k, v := range p.options {
		if k != "response_format" {
			field(k, v)
		}
	}
	if err := mw.Close(); err != nil {
		return nil, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL+"/audio/transcriptions", &body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+p.apiKey)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	resp, err := p.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return nil, stt.FromResponse(p.name, resp)
	}

	var r struct {
		Text     string        `json:"text"`
		Language string        `json:"language"`
		Duration float64       `json:"duration"`
		Segments []stt.Segment `json:"segments"`
		Words    []stt.Word    `json:"words"`
	}
	if err := json.UnmarshalRead(resp.Body, &r); err != nil {
		return nil, &stt.Error{Kind: stt.KindServer, Msg: fmt.Sprintf("%s: unreadable response: %v", p.name, err), Err: err}
	}
	for i := range r.Segments {
		r.Segments[i].Text = strings.TrimSpace(r.Segments[i].Text)
	}
	return &stt.Transcript{
		Text:     strings.TrimSpace(r.Text),
		Language: cmp.Or(lang.Normalize(r.Language), lang.Normalize(opts.Language)),
		Duration: r.Duration,
		Segments: r.Segments,
		Words:    r.Words,
	}, nil
}

// uploadName gives Ogg audio the .ogg extension: OpenAI-style APIs pick the
// decoder by extension and refuse .oga and .opus.
func uploadName(filename string) string {
	switch ext := audio.Ext(filename); ext {
	case "oga", "opus":
		return strings.TrimSuffix(filename, filename[len(filename)-len(ext)-1:]) + ".ogg"
	}
	return filename
}
