package providers

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/bykclk/voxrouter/internal/config"
	"github.com/bykclk/voxrouter/internal/stt"
)

func audioFixture() *stt.Audio {
	return &stt.Audio{Data: []byte("RIFFfake"), Filename: "clip.wav", MIMEType: "audio/wav", Duration: 3}
}

func TestOpenAICompatibleRequestAndResponse(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/openai/v1/audio/transcriptions" || r.Header.Get("Authorization") != "Bearer gsk_test" {
			t.Errorf("unexpected request %s auth=%q", r.URL.Path, r.Header.Get("Authorization"))
		}
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			t.Fatal(err)
		}
		f := r.MultipartForm
		check := func(k, want string) {
			if got := f.Value[k]; len(got) == 0 || got[0] != want {
				t.Errorf("field %s = %v, want %q", k, got, want)
			}
		}
		check("model", "whisper-large-v3-turbo")
		check("language", "tr")
		check("response_format", "verbose_json")
		file := f.File["file"][0]
		if file.Filename != "clip.wav" || file.Header.Get("Content-Type") != "audio/wav" {
			t.Errorf("file part: %s %s", file.Filename, file.Header.Get("Content-Type"))
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"task":"transcribe","language":"turkish","duration":3.2,"text":" Merhaba dünya ",
			"segments":[{"id":0,"start":0,"end":3.2,"text":" Merhaba dünya","tokens":[1,2]}],"x_groq":{"id":"req_1"}}`)
	}))
	defer srv.Close()

	entries, err := Entries(t.Context(), []config.Provider{{ID: "groq", Type: "groq", APIKey: "gsk_test", BaseURL: srv.URL + "/openai/v1"}})
	if err != nil || entries[0].Disabled != "" {
		t.Fatalf("build: %v %q", err, entries[0].Disabled)
	}
	tr, err := entries[0].Provider.Transcribe(t.Context(), audioFixture(), stt.Options{Language: "tr-TR"})
	if err != nil {
		t.Fatal(err)
	}
	if tr.Text != "Merhaba dünya" || tr.Language != "tr" || tr.Duration != 3.2 || len(tr.Segments) != 1 {
		t.Fatalf("transcript = %+v", tr)
	}
}

func TestUploadName(t *testing.T) {
	for in, want := range map[string]string{"a.oga": "a.ogg", "v.OPUS": "v.ogg", "x.mp3": "x.mp3", "noext": "noext"} {
		if got := uploadName(in); got != want {
			t.Errorf("uploadName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestOpenAICompatibleRateLimit(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "17")
		w.WriteHeader(429)
		io.WriteString(w, `{"error":{"message":"Rate limit reached for model on audio seconds per hour (ASH)","type":"tokens"}}`)
	}))
	defer srv.Close()
	entries, _ := Entries(t.Context(), []config.Provider{{ID: "groq", Type: "groq", APIKey: "k", BaseURL: srv.URL}})
	_, err := entries[0].Provider.Transcribe(t.Context(), audioFixture(), stt.Options{})
	e := stt.Classify(err)
	if e.Kind != stt.KindRateLimited || e.RetryAfter != 17*time.Second {
		t.Fatalf("got kind=%s retryAfter=%s msg=%s", e.Kind, e.RetryAfter, e.Msg)
	}
}

func TestDeepgram(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("model") != "nova-3" || q.Get("detect_language") != "true" || r.Header.Get("Authorization") != "Token dg" {
			t.Errorf("unexpected request %s auth=%q", r.URL, r.Header.Get("Authorization"))
		}
		if body, _ := io.ReadAll(r.Body); string(body) != "RIFFfake" {
			t.Errorf("body = %q", body)
		}
		io.WriteString(w, `{"metadata":{"duration":3.5},"results":{"channels":[{"detected_language":"tr",
			"alternatives":[{"transcript":"merhaba","words":[{"word":"merhaba","punctuated_word":"Merhaba.","start":0.1,"end":0.6}],
			"paragraphs":{"paragraphs":[{"sentences":[{"text":"Merhaba.","start":0.1,"end":0.6}]}]}}]}]}}`)
	}))
	defer srv.Close()
	entries, _ := Entries(t.Context(), []config.Provider{{ID: "dg", Type: "deepgram", APIKey: "dg", BaseURL: srv.URL}})
	tr, err := entries[0].Provider.Transcribe(t.Context(), audioFixture(), stt.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if tr.Text != "merhaba" || tr.Language != "tr" || tr.Duration != 3.5 || tr.Words[0].Word != "Merhaba." || len(tr.Segments) != 1 {
		t.Fatalf("transcript = %+v", tr)
	}
}

func TestMissingCredentialsDisableNotFail(t *testing.T) {
	entries, err := Entries(t.Context(), []config.Provider{
		{ID: "groq", Type: "groq"},
		{ID: "aws", Type: "aws-transcribe", Region: "eu-central-1"},
		{ID: "off", Type: "mock", Enabled: new(false)},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.Disabled == "" || e.Provider != nil {
			t.Errorf("%s should be disabled", e.ID)
		}
	}
	if _, err := Entries(t.Context(), []config.Provider{{ID: "x", Type: "whisperzilla"}}); err == nil {
		t.Error("unknown type should be an error")
	}
}
