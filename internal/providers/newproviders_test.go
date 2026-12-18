package providers

import (
	"encoding/base64"
	"encoding/json/v2"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bykclk/voxrouter/internal/config"
	"github.com/bykclk/voxrouter/internal/stt"
)

func TestCloudflare(t *testing.T) {
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/client/v4/accounts/acc123/ai/run/@cf/openai/whisper-large-v3-turbo" || r.Header.Get("Authorization") != "Bearer cf-token" {
			t.Errorf("unexpected request %s auth=%q", r.URL.Path, r.Header.Get("Authorization"))
		}
		raw, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Error(err)
		}
		io.WriteString(w, `{"success":true,"errors":[],"messages":[],"result":{"text":" Привет всем ","word_count":2,
			"transcription_info":{"language":"ru","language_probability":0.98,"duration":3.5,"duration_after_vad":3.2},
			"segments":[{"start":0,"end":3.5,"text":" Привет всем","words":[{"word":"Привет","start":0.1,"end":0.6},{"word":"всем","start":0.7,"end":1.0}]}],
			"vtt":"WEBVTT"}}`)
	}))
	defer srv.Close()

	entries, err := Entries(t.Context(), []config.Provider{{ID: "cf", Type: "cloudflare", APIKey: "cf-token", AccountID: "acc123",
		BaseURL: srv.URL + "/client/v4", Options: map[string]string{"vad_filter": "true", "beam_size": "5"}}})
	if err != nil || entries[0].Disabled != "" {
		t.Fatalf("build: %v %q", err, entries[0].Disabled)
	}
	tr, err := entries[0].Provider.Transcribe(t.Context(), audioFixture(), stt.Options{Language: "ru-RU", Prompt: "кастинг"})
	if err != nil {
		t.Fatal(err)
	}
	if tr.Text != "Привет всем" || tr.Language != "ru" || tr.Duration != 3.5 || len(tr.Segments) != 1 || len(tr.Words) != 2 {
		t.Fatalf("transcript = %+v", tr)
	}
	audio, _ := base64.StdEncoding.DecodeString(got["audio"].(string))
	if string(audio) != "RIFFfake" || got["language"] != "ru" || got["task"] != "transcribe" || got["initial_prompt"] != "кастинг" {
		t.Errorf("body = %v", got)
	}
	if got["vad_filter"] != true || got["beam_size"] != float64(5) {
		t.Errorf("options should keep their JSON types: %v", got)
	}
}

func TestCloudflareDailyAllocationUsedUp(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		io.WriteString(w, `{"success":false,"result":null,"errors":[{"code":4006,"message":"you have used up your daily free allocation of 10,000 neurons"}]}`)
	}))
	defer srv.Close()
	entries, _ := Entries(t.Context(), []config.Provider{{ID: "cf", Type: "cloudflare", APIKey: "k", AccountID: "a", BaseURL: srv.URL}})
	_, err := entries[0].Provider.Transcribe(t.Context(), audioFixture(), stt.Options{})
	e := stt.Classify(err)
	if e.Kind != stt.KindQuota || e.RetryAfter <= 0 || e.RetryAfter > 24*time.Hour || !strings.Contains(e.Msg, "daily free allocation") {
		t.Fatalf("got kind=%s retryAfter=%s msg=%q", e.Kind, e.RetryAfter, e.Msg)
	}
	if d := untilUTCMidnight(time.Date(2026, 12, 18, 23, 30, 0, 0, time.UTC)); d != 30*time.Minute {
		t.Errorf("untilUTCMidnight = %s", d)
	}
	// An ordinary rate limit stays a rate limit.
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "5")
		w.WriteHeader(http.StatusTooManyRequests)
		io.WriteString(w, `{"success":false,"errors":[{"code":3040,"message":"Capacity temporarily exceeded"}]}`)
	}))
	defer srv2.Close()
	entries, _ = Entries(t.Context(), []config.Provider{{ID: "cf", Type: "cloudflare", APIKey: "k", AccountID: "a", BaseURL: srv2.URL}})
	_, err = entries[0].Provider.Transcribe(t.Context(), audioFixture(), stt.Options{})
	if e := stt.Classify(err); e.Kind != stt.KindRateLimited || e.RetryAfter != 5*time.Second {
		t.Fatalf("got kind=%s retryAfter=%s", e.Kind, e.RetryAfter)
	}
}

func TestGladiaJob(t *testing.T) {
	var polls atomic.Int32
	var job map[string]any
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-gladia-key") != "gl-key" {
			t.Errorf("%s %s without the key", r.Method, r.URL.Path)
		}
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v2/upload":
			if err := r.ParseMultipartForm(1 << 20); err != nil {
				t.Fatal(err)
			}
			fh := r.MultipartForm.File["audio"]
			if len(fh) != 1 || fh[0].Filename != "clip.wav" {
				t.Errorf("upload part = %v", r.MultipartForm.File)
			}
			io.WriteString(w, `{"audio_url":"https://api.gladia.io/file/abc","audio_metadata":{"id":"abc","audio_duration":3.1}}`)
		case r.Method == http.MethodPost && r.URL.Path == "/v2/pre-recorded":
			raw, _ := io.ReadAll(r.Body)
			json.Unmarshal(raw, &job)
			io.WriteString(w, `{"id":"job1","result_url":"`+srv.URL+`/v2/pre-recorded/job1"}`)
		case r.Method == http.MethodGet && r.URL.Path == "/v2/pre-recorded/job1":
			if polls.Add(1) < 2 {
				io.WriteString(w, `{"id":"job1","status":"processing","result":null,"error_code":null}`)
				return
			}
			io.WriteString(w, `{"id":"job1","status":"done","error_code":null,"result":{"metadata":{"audio_duration":3.1,"billing_time":3.1},
				"transcription":{"full_transcript":" Кастинг в пятницу ","languages":["ru"],
				"utterances":[{"start":0.2,"end":2.9,"text":" Кастинг в пятницу","language":"ru","words":[{"word":"Кастинг","start":0.2,"end":0.8,"confidence":0.9}]}]}}}`)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	entries, err := Entries(t.Context(), []config.Provider{{ID: "gl", Type: "gladia", APIKey: "gl-key", BaseURL: srv.URL}})
	if err != nil || entries[0].Disabled != "" {
		t.Fatalf("build: %v %q", err, entries[0].Disabled)
	}
	g := entries[0].Provider.(*Gladia)
	g.poll = time.Millisecond
	tr, err := g.Transcribe(t.Context(), audioFixture(), stt.Options{Language: "ru-RU"})
	if err != nil {
		t.Fatal(err)
	}
	if tr.Text != "Кастинг в пятницу" || tr.Language != "ru" || tr.Duration != 3.1 || len(tr.Segments) != 1 || len(tr.Words) != 1 {
		t.Fatalf("transcript = %+v", tr)
	}
	if job["audio_url"] != "https://api.gladia.io/file/abc" || job["model"] != "solaria-1" {
		t.Errorf("job = %v", job)
	}
	if langs := job["language_config"].(map[string]any)["languages"].([]any); len(langs) != 1 || langs[0] != "ru" {
		t.Errorf("languages = %v", langs)
	}
	if polls.Load() != 2 {
		t.Errorf("polled %d times, want 2", polls.Load())
	}
}

func TestGladiaFailures(t *testing.T) {
	for _, c := range []struct {
		name    string
		handler http.HandlerFunc
		kind    stt.Kind
	}{
		{"monthly hours used up", func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusPaymentRequired)
			io.WriteString(w, `{"message":"Monthly quota exceeded"}`)
		}, stt.KindQuota},
		{"job failed on bad audio", func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/v2/upload":
				io.WriteString(w, `{"audio_url":"u"}`)
			case "/v2/pre-recorded":
				io.WriteString(w, `{"id":"j"}`)
			default:
				io.WriteString(w, `{"status":"error","error_code":422}`)
			}
		}, stt.KindBadRequest},
		{"upload answers no url", func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, `{}`) }, stt.KindServer},
		{"unreadable answer", func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, `{"audio_url":`) }, stt.KindServer},
	} {
		t.Run(c.name, func(t *testing.T) {
			srv := httptest.NewServer(c.handler)
			defer srv.Close()
			entries, _ := Entries(t.Context(), []config.Provider{{ID: "gl", Type: "gladia", APIKey: "k", BaseURL: srv.URL}})
			g := entries[0].Provider.(*Gladia)
			g.poll = time.Millisecond
			_, err := g.Transcribe(t.Context(), audioFixture(), stt.Options{})
			if e := stt.Classify(err); e.Kind != c.kind {
				t.Fatalf("kind = %s (%v), want %s", e.Kind, err, c.kind)
			}
		})
	}
	for code, want := range map[int]stt.Kind{429: stt.KindRateLimited, 402: stt.KindQuota, 400: stt.KindBadRequest, 500: stt.KindServer} {
		if got := gladiaJobError("gl", code).Kind; got != want {
			t.Errorf("job error %d = %s, want %s", code, got, want)
		}
	}
}

func TestNewProvidersNeedTheirSettings(t *testing.T) {
	entries, err := Entries(t.Context(), []config.Provider{
		{ID: "cf-nokey", Type: "cloudflare", AccountID: "a"},
		{ID: "cf-noacc", Type: "cloudflare", APIKey: "k"},
		{ID: "gl-nokey", Type: "gladia"},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.Disabled == "" {
			t.Errorf("%s should be disabled", e.ID)
		}
	}
	if scalar("false") != false || scalar("0.5") != 0.5 || scalar("ru") != "ru" {
		t.Error("scalar")
	}
}

func TestDeepgramSendsTheBaseLanguageCode(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if q := r.URL.Query(); q.Get("language") != "ru" || q.Has("detect_language") {
			t.Errorf("query = %s", r.URL.RawQuery)
		}
		io.WriteString(w, `{"metadata":{"duration":1},"results":{"channels":[]}}`)
	}))
	defer srv.Close()
	entries, _ := Entries(t.Context(), []config.Provider{{ID: "dg", Type: "deepgram", APIKey: "k", BaseURL: srv.URL}})
	if _, err := entries[0].Provider.Transcribe(t.Context(), audioFixture(), stt.Options{Language: "ru-RU"}); err != nil {
		t.Fatal(err)
	}
}
