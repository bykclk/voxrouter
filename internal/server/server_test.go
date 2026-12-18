package server

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json/v2"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/bykclk/voxrouter/internal/config"
	"github.com/bykclk/voxrouter/internal/router"
	"github.com/bykclk/voxrouter/internal/store"
	"github.com/bykclk/voxrouter/internal/stt"
)

// wav builds a silent 16 kHz mono 16-bit WAV of the given length.
func wav(seconds float64) []byte {
	n := int(seconds * 16000)
	var b bytes.Buffer
	le := func(v any) { binary.Write(&b, binary.LittleEndian, v) }
	b.WriteString("RIFF")
	le(uint32(36 + n*2))
	b.WriteString("WAVEfmt ")
	le(uint32(16))
	le(uint16(1))
	le(uint16(1))
	le(uint32(16000))
	le(uint32(32000))
	le(uint16(2))
	le(uint16(16))
	b.WriteString("data")
	le(uint32(n * 2))
	b.Write(make([]byte, n*2))
	return b.Bytes()
}

type echo struct{ err error }

func (e echo) Transcribe(_ context.Context, a *stt.Audio, _ stt.Options) (*stt.Transcript, error) {
	if e.err != nil {
		return nil, e.err
	}
	return &stt.Transcript{Text: "merhaba dünya", Language: "tr",
		Segments: []stt.Segment{{Start: 0, End: 1, Text: "merhaba"}, {Start: 1, End: a.Duration, Text: "dünya"}}}, nil
}

func setup(t *testing.T, projects []config.Project, providers ...stt.Provider) (http.Handler, *store.Store) {
	t.Helper()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	var entries []*router.Entry
	for i, p := range providers {
		id := []string{"first", "second", "third"}[i]
		entries = append(entries, &router.Entry{ID: id, Type: "fake", Model: id + "-m", Provider: p, Priority: i,
			CostPerMinute: 0.006, Caps: stt.Capabilities{MaxFileBytes: 25 << 20}})
	}
	rt := router.New(entries, router.Options{Strategy: router.Priority, MaxAttempts: 3, Timeout: time.Second,
		Health: router.HealthConfig{FailureThreshold: 3, OpenFor: time.Second, MaxOpenFor: time.Minute}}, router.Deps{Recorder: st})
	cfg := &config.Config{Server: config.Server{MaxUploadMB: 1}, Projects: projects}
	return New(cfg, rt, st, nil).Handler(), st
}

func upload(t *testing.T, h http.Handler, key string, fields map[string]string, audio []byte) *httptest.ResponseRecorder {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	fw, _ := mw.CreateFormFile("file", "clip.wav")
	fw.Write(audio)
	for k, v := range fields {
		mw.WriteField(k, v)
	}
	mw.Close()
	req := httptest.NewRequest("POST", "/v1/audio/transcriptions", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func get(h http.Handler, path, key string) *httptest.ResponseRecorder {
	req := httptest.NewRequest("GET", path, nil)
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func decode[T any](t *testing.T, rec *httptest.ResponseRecorder) T {
	t.Helper()
	var v T
	if err := json.Unmarshal(rec.Body.Bytes(), &v); err != nil {
		t.Fatalf("decode %q: %v", rec.Body.String(), err)
	}
	return v
}

func TestTranscribeOpenAIShape(t *testing.T) {
	h, _ := setup(t, nil, echo{})
	rec := upload(t, h, "", map[string]string{"model": "whisper-1"}, wav(2))
	if rec.Code != 200 {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	got := decode[jsonResponse](t, rec)
	if got.Text != "merhaba dünya" || got.Usage.Seconds != 2 {
		t.Fatalf("body = %+v", got)
	}
	if rec.Header().Get("X-VoxRouter-Provider") != "first" || rec.Header().Get("X-VoxRouter-Cost-USD") != "0.000200" {
		t.Fatalf("headers = %v", rec.Header())
	}
}

func TestResponseFormats(t *testing.T) {
	h, _ := setup(t, nil, echo{})

	rec := upload(t, h, "", map[string]string{"response_format": "verbose_json"}, wav(2))
	v := decode[verboseResponse](t, rec)
	if v.Duration != 2 || len(v.Segments) != 2 || v.VoxRouter == nil || v.VoxRouter.Provider != "first" {
		t.Fatalf("verbose = %+v", v)
	}

	rec = upload(t, h, "", map[string]string{"response_format": "srt"}, wav(2))
	if !strings.HasPrefix(rec.Body.String(), "1\n00:00:00,000 --> 00:00:01,000\nmerhaba\n\n2\n00:00:01,000 --> 00:00:02,000\ndünya") {
		t.Fatalf("srt = %q", rec.Body)
	}
	rec = upload(t, h, "", map[string]string{"response_format": "vtt"}, wav(2))
	if !strings.HasPrefix(rec.Body.String(), "WEBVTT\n\n00:00:00.000 --> 00:00:01.000") {
		t.Fatalf("vtt = %q", rec.Body)
	}
	rec = upload(t, h, "", map[string]string{"response_format": "text"}, wav(2))
	if rec.Body.String() != "merhaba dünya\n" {
		t.Fatalf("text = %q", rec.Body)
	}
	if rec = upload(t, h, "", map[string]string{"response_format": "xml"}, wav(2)); rec.Code != 400 {
		t.Fatalf("bad format status = %d", rec.Code)
	}
}

func TestFallbackAndPinning(t *testing.T) {
	h, _ := setup(t, nil, echo{err: &stt.Error{Kind: stt.KindServer, Status: 503, Msg: "first: down"}}, echo{})
	rec := upload(t, h, "", nil, wav(1))
	if rec.Code != 200 || rec.Header().Get("X-VoxRouter-Provider") != "second" || rec.Header().Get("X-VoxRouter-Attempts") != "2" {
		t.Fatalf("want fallback to second: %d %v", rec.Code, rec.Header())
	}
	rec = upload(t, h, "", map[string]string{"model": "first"}, wav(1))
	if rec.Code != 502 {
		t.Fatalf("pinned to failing provider: want 502, got %d %s", rec.Code, rec.Body)
	}
}

func TestRateLimitedEverywhere(t *testing.T) {
	limited := echo{err: &stt.Error{Kind: stt.KindRateLimited, Status: 429, RetryAfter: 20 * time.Second, Msg: "slow down"}}
	h, _ := setup(t, nil, limited, limited)
	rec := upload(t, h, "", nil, wav(1))
	if rec.Code != 429 || rec.Header().Get("Retry-After") == "" {
		t.Fatalf("want 429 with Retry-After, got %d %v", rec.Code, rec.Header())
	}
	body := decode[map[string]map[string]any](t, rec)
	if body["error"]["code"] != "rate_limited" || body["error"]["x_voxrouter"] == nil {
		t.Fatalf("error body = %s", rec.Body)
	}
	// Both are cooling down now: 503 without calling them.
	if rec = upload(t, h, "", nil, wav(1)); rec.Code != 503 {
		t.Fatalf("want 503 while cooling down, got %d", rec.Code)
	}
}

func TestBadUploads(t *testing.T) {
	h, _ := setup(t, nil, echo{})
	if rec := upload(t, h, "", nil, nil); rec.Code != 400 {
		t.Fatalf("empty file: %d", rec.Code)
	}
	if rec := upload(t, h, "", nil, make([]byte, 2<<20)); rec.Code != 413 {
		t.Fatalf("over maxUploadMB: %d", rec.Code)
	}
	req := httptest.NewRequest("POST", "/v1/audio/transcriptions", strings.NewReader("{}"))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 400 {
		t.Fatalf("not multipart: %d", rec.Code)
	}
}

func TestAuthAndProjects(t *testing.T) {
	projects := []config.Project{{Name: "ops", APIKey: "admin-key", Admin: true}, {Name: "app", APIKey: "app-key"}}
	h, _ := setup(t, projects, echo{})

	if rec := upload(t, h, "", nil, wav(1)); rec.Code != 401 {
		t.Fatalf("no key: %d", rec.Code)
	}
	if rec := upload(t, h, "wrong", nil, wav(1)); rec.Code != 401 {
		t.Fatalf("wrong key: %d", rec.Code)
	}
	if rec := upload(t, h, "app-key", nil, wav(3)); rec.Code != 200 {
		t.Fatalf("app key: %d %s", rec.Code, rec.Body)
	}
	if rec := upload(t, h, "admin-key", nil, wav(1)); rec.Code != 200 {
		t.Fatalf("admin key: %d", rec.Code)
	}

	if rec := get(h, "/v1/providers", "app-key"); rec.Code != 403 {
		t.Fatalf("providers as non-admin: %d", rec.Code)
	}
	if rec := get(h, "/v1/providers", "admin-key"); rec.Code != 200 || !strings.Contains(rec.Body.String(), `"status":"ready"`) {
		t.Fatalf("providers as admin: %d %s", rec.Code, rec.Body)
	}

	// A project sees only its own usage; admin sees everyone.
	own := decode[store.Usage](t, get(h, "/v1/usage?since=24h", "app-key"))
	if own.Totals.Requests != 1 || own.Totals.AudioSeconds != 3 || own.Project != "app" {
		t.Fatalf("app usage = %+v", own)
	}
	all := decode[store.Usage](t, get(h, "/v1/usage", "admin-key"))
	if all.Totals.Requests != 2 || len(all.Projects) != 2 || all.Providers[0].Provider != "first" {
		t.Fatalf("admin usage = %+v", all)
	}
	reqs := decode[map[string][]store.RequestRow](t, get(h, "/v1/requests", "app-key"))
	if len(reqs["requests"]) != 1 || reqs["requests"][0].Project != "app" {
		t.Fatalf("app requests = %+v", reqs)
	}
	if rec := get(h, "/health", ""); rec.Code != 200 {
		t.Fatalf("health should not need a key: %d", rec.Code)
	}
}

func TestModelsList(t *testing.T) {
	h, _ := setup(t, nil, echo{})
	rec := get(h, "/v1/models", "")
	b, _ := io.ReadAll(rec.Body)
	for _, want := range []string{`"auto"`, `"auto:cheapest"`, `"first"`} {
		if !strings.Contains(string(b), want) {
			t.Fatalf("models missing %s: %s", want, b)
		}
	}
}
