package providers

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"strings"
	"time"

	"github.com/bykclk/voxrouter/internal/lang"
	"github.com/bykclk/voxrouter/internal/stt"
)

// Gladia runs pre-recorded jobs: upload the file, start a job, poll until it
// is done. The free plan gives 10 hours a month and 3 jobs at a time.
type Gladia struct {
	name    string
	baseURL string
	apiKey  string
	model   string
	options map[string]string
	client  *http.Client
	// poll is the first wait between result checks; it grows to 3 s.
	poll time.Duration
}

func (p *Gladia) Transcribe(ctx context.Context, a *stt.Audio, opts stt.Options) (*stt.Transcript, error) {
	audioURL, err := p.upload(ctx, a)
	if err != nil {
		return nil, err
	}

	job := map[string]any{"audio_url": audioURL}
	if p.model != "" {
		job["model"] = p.model
	}
	// No language lets Gladia detect it from the first utterance.
	languages := []string{}
	if l := lang.Normalize(opts.Language); l != "" {
		languages = append(languages, l)
	}
	job["language_config"] = map[string]any{"languages": languages}
	for k, v := range p.options {
		job[k] = scalar(v)
	}
	var started struct {
		ID        string `json:"id"`
		ResultURL string `json:"result_url"`
	}
	if err := p.call(ctx, http.MethodPost, p.baseURL+"/v2/pre-recorded", job, &started); err != nil {
		return nil, err
	}
	resultURL := cmp.Or(started.ResultURL, p.baseURL+"/v2/pre-recorded/"+started.ID)
	return p.wait(ctx, resultURL, opts)
}

func (p *Gladia) upload(ctx context.Context, a *stt.Audio) (string, error) {
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	h := textproto.MIMEHeader{}
	h.Set("Content-Disposition", multipart.FileContentDisposition("audio", a.Filename))
	h.Set("Content-Type", a.MIMEType)
	part, _ := mw.CreatePart(h) // writes to memory cannot fail
	_, _ = part.Write(a.Data)
	_ = mw.Close()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL+"/v2/upload", &body)
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	var out struct {
		AudioURL string `json:"audio_url"`
	}
	if err := p.do(req, &out); err != nil {
		return "", err
	}
	if out.AudioURL == "" {
		return "", &stt.Error{Kind: stt.KindServer, Msg: p.name + ": upload returned no audio_url"}
	}
	return out.AudioURL, nil
}

type gladiaResult struct {
	Status    string `json:"status"`
	ErrorCode int    `json:"error_code"`
	Result    struct {
		Metadata struct {
			AudioDuration float64 `json:"audio_duration"`
		} `json:"metadata"`
		Transcription struct {
			FullTranscript string   `json:"full_transcript"`
			Languages      []string `json:"languages"`
			Utterances     []struct {
				Start float64    `json:"start"`
				End   float64    `json:"end"`
				Text  string     `json:"text"`
				Words []stt.Word `json:"words"`
			} `json:"utterances"`
		} `json:"transcription"`
	} `json:"result"`
}

func (p *Gladia) wait(ctx context.Context, url string, opts stt.Options) (*stt.Transcript, error) {
	interval := cmp.Or(p.poll, time.Second)
	for {
		var r gladiaResult
		if err := p.call(ctx, http.MethodGet, url, nil, &r); err != nil {
			return nil, err
		}
		switch r.Status {
		case "done":
			tr := r.Result.Transcription
			t := &stt.Transcript{
				Text:     strings.TrimSpace(tr.FullTranscript),
				Language: lang.Normalize(opts.Language),
				Duration: r.Result.Metadata.AudioDuration,
			}
			if len(tr.Languages) > 0 {
				t.Language = lang.Normalize(tr.Languages[0])
			}
			for _, u := range tr.Utterances {
				t.Segments = append(t.Segments, stt.Segment{Start: u.Start, End: u.End, Text: strings.TrimSpace(u.Text)})
				t.Words = append(t.Words, u.Words...)
			}
			return t, nil
		case "error":
			return nil, gladiaJobError(p.name, r.ErrorCode)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(interval):
		}
		interval = min(interval*3/2, 3*time.Second)
	}
}

// gladiaJobError classifies a failed job by the HTTP status Gladia gives it.
func gladiaJobError(name string, code int) *stt.Error {
	kind := stt.KindServer
	switch {
	case code == http.StatusTooManyRequests:
		kind = stt.KindRateLimited
	case code == http.StatusPaymentRequired:
		kind = stt.KindQuota
	case code >= 400 && code < 500:
		kind = stt.KindBadRequest
	}
	return &stt.Error{Kind: kind, Status: code, Msg: fmt.Sprintf("%s: job failed (%d)", name, code)}
}

// call sends JSON (or nothing) and decodes the JSON answer into out.
func (p *Gladia) call(ctx context.Context, method, url string, in, out any) error {
	var body io.Reader
	if in != nil {
		raw, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, body)
	if err != nil {
		return err
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return p.do(req, out)
}

func (p *Gladia) do(req *http.Request, out any) error {
	req.Header.Set("x-gladia-key", p.apiKey)
	resp, err := p.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return stt.FromResponse(p.name, resp)
	}
	if err := json.UnmarshalRead(resp.Body, out); err != nil {
		return &stt.Error{Kind: stt.KindServer, Msg: fmt.Sprintf("%s: unreadable response: %v", p.name, err), Err: err}
	}
	return nil
}
