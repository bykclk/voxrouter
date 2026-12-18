// Package server exposes the router over HTTP with an OpenAI-compatible
// transcription endpoint, so existing OpenAI/Groq clients only change their
// base URL.
package server

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/bykclk/voxrouter/internal/audio"
	"github.com/bykclk/voxrouter/internal/config"
	"github.com/bykclk/voxrouter/internal/router"
	"github.com/bykclk/voxrouter/internal/store"
	"github.com/bykclk/voxrouter/internal/stt"
)

type Server struct {
	router    *router.Router
	store     *store.Store
	log       *slog.Logger
	maxUpload int64
	// keys maps sha256(api key) to its project; empty means open access.
	keys map[[32]byte]config.Project
}

func New(cfg *config.Config, rt *router.Router, st *store.Store, log *slog.Logger) *Server {
	s := &Server{
		router:    rt,
		store:     st,
		log:       log,
		maxUpload: cfg.Server.MaxUploadMB << 20,
		keys:      map[[32]byte]config.Project{},
	}
	for _, p := range cfg.Projects {
		if p.APIKey != "" {
			s.keys[sha256.Sum256([]byte(p.APIKey))] = p
		}
	}
	return s
}

// AuthEnabled reports whether requests need an API key.
func (s *Server) AuthEnabled() bool { return len(s.keys) > 0 }

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", s.handleHealth)
	mux.Handle("POST /v1/audio/transcriptions", s.auth(false, s.handleTranscribe))
	mux.Handle("GET /v1/models", s.auth(false, s.handleModels))
	mux.Handle("GET /v1/usage", s.auth(false, s.handleUsage))
	mux.Handle("GET /v1/requests", s.auth(false, s.handleRequests))
	mux.Handle("GET /v1/providers", s.auth(true, s.handleProviders))
	return mux
}

type ctxKey struct{}

// project returns the caller's project; admin is true with open access.
func project(r *http.Request) config.Project {
	if p, ok := r.Context().Value(ctxKey{}).(config.Project); ok {
		return p
	}
	return config.Project{Name: "default", Admin: true}
}

func (s *Server) auth(adminOnly bool, next http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !s.AuthEnabled() {
			next(w, r)
			return
		}
		key, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		p, found := s.keys[sha256.Sum256([]byte(strings.TrimSpace(key)))]
		if !ok || !found {
			writeError(w, http.StatusUnauthorized, "invalid_api_key", "missing or invalid API key (Authorization: Bearer <key>)", nil)
			return
		}
		if adminOnly && !p.Admin {
			writeError(w, http.StatusForbidden, "forbidden", "this endpoint needs an admin project key", nil)
			return
		}
		next(w, r.WithContext(context.WithValue(r.Context(), ctxKey{}, p)))
	})
}

func (s *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	ready := 0
	for _, p := range s.router.Status() {
		if p.Status == "ready" || p.Status == "half_open" {
			ready++
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "providersReady": ready})
}

var responseFormats = []string{"json", "text", "verbose_json", "srt", "vtt"}

func (s *Server) handleTranscribe(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, s.maxUpload)
	if err := r.ParseMultipartForm(32 << 20); err != nil {
		if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
			writeError(w, http.StatusRequestEntityTooLarge, "file_too_large",
				fmt.Sprintf("upload exceeds %d MB", s.maxUpload>>20), nil)
			return
		}
		writeError(w, http.StatusBadRequest, "invalid_request", "expected multipart/form-data with a \"file\" field", nil)
		return
	}
	defer r.MultipartForm.RemoveAll()

	f, hdr, err := r.FormFile("file")
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "missing \"file\" field", nil)
		return
	}
	data, err := io.ReadAll(f)
	f.Close()
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "could not read the uploaded file", nil)
		return
	}
	if len(data) == 0 {
		writeError(w, http.StatusBadRequest, "invalid_request", "the uploaded file is empty", nil)
		return
	}

	format := cmp.Or(r.FormValue("response_format"), "json")
	if !slices.Contains(responseFormats, format) {
		writeError(w, http.StatusBadRequest, "invalid_request",
			fmt.Sprintf("response_format must be one of %s", strings.Join(responseFormats, ", ")), nil)
		return
	}

	req := &router.Request{Project: project(r).Name}
	// model: "auto" (or any unknown name such as "whisper-1") routes
	// automatically; "auto:<strategy>" picks a strategy; a provider id pins
	// the request to that provider.
	model := cmp.Or(r.FormValue("model"), "auto")
	if st, ok := strings.CutPrefix(model, "auto:"); ok {
		if req.Strategy, ok = router.ParseStrategy(st); !ok {
			writeError(w, http.StatusBadRequest, "invalid_request", "unknown strategy "+strconv.Quote(st), nil)
			return
		}
	} else if s.router.Has(model) {
		req.Only = model
	}
	if h := r.Header.Get("X-VoxRouter-Strategy"); h != "" {
		st, ok := router.ParseStrategy(h)
		if !ok {
			writeError(w, http.StatusBadRequest, "invalid_request", "unknown strategy "+strconv.Quote(h), nil)
			return
		}
		req.Strategy = st
	}

	req.Options = stt.Options{Language: r.FormValue("language"), Prompt: r.FormValue("prompt")}
	if t := r.FormValue("temperature"); t != "" {
		v, err := strconv.ParseFloat(t, 64)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid_request", "temperature must be a number", nil)
			return
		}
		req.Options.Temperature = new(v)
	}
	for _, g := range append(r.MultipartForm.Value["timestamp_granularities[]"], r.MultipartForm.Value["timestamp_granularities"]...) {
		if g == "word" {
			req.Options.WordTimestamps = true
		}
	}

	dur, estimated := audio.Duration(r.Context(), data, hdr.Filename)
	req.Audio = &stt.Audio{
		Data:      data,
		Filename:  cmp.Or(hdr.Filename, "audio"),
		MIMEType:  audio.MIMEType(hdr.Filename, hdr.Header.Get("Content-Type")),
		Duration:  dur,
		Estimated: estimated,
	}

	res, err := s.router.Transcribe(r.Context(), req)
	if err != nil {
		if re, ok := errors.AsType[*router.Error](err); ok {
			if re.RetryAfter > 0 {
				w.Header().Set("Retry-After", strconv.Itoa(int(re.RetryAfter.Seconds()+0.999)))
			}
			writeError(w, re.Status, re.Code, re.Msg, &routing{Attempts: re.Attempts, Skipped: re.Skipped})
			return
		}
		writeError(w, http.StatusInternalServerError, "internal_error", err.Error(), nil)
		return
	}

	h := w.Header()
	h.Set("X-VoxRouter-Request-Id", res.ID)
	h.Set("X-VoxRouter-Provider", res.Provider)
	h.Set("X-VoxRouter-Model", res.Model)
	h.Set("X-VoxRouter-Attempts", strconv.Itoa(len(res.Attempts)))
	h.Set("X-VoxRouter-Audio-Seconds", strconv.FormatFloat(res.AudioSeconds, 'f', 2, 64))
	h.Set("X-VoxRouter-Cost-USD", strconv.FormatFloat(res.CostUSD, 'f', 6, 64))

	t := res.Transcript
	switch format {
	case "text":
		writeText(w, "text/plain; charset=utf-8", t.Text+"\n")
	case "srt":
		writeText(w, "application/x-subrip; charset=utf-8", srt(cues(t, res.AudioSeconds)))
	case "vtt":
		writeText(w, "text/vtt; charset=utf-8", vtt(cues(t, res.AudioSeconds)))
	case "verbose_json":
		writeJSON(w, http.StatusOK, verboseResponse{
			Task: "transcribe", Language: t.Language, Duration: res.AudioSeconds, Text: t.Text,
			Segments: t.Segments, Words: t.Words,
			VoxRouter: &routing{
				RequestID: res.ID, Provider: res.Provider, Model: res.Model, Strategy: string(res.Strategy),
				CostUSD: res.CostUSD, LatencyMs: res.Latency.Milliseconds(), AudioSeconds: res.AudioSeconds,
				DurationEstimated: estimated, Attempts: res.Attempts, Skipped: res.Skipped,
			},
		})
	default:
		writeJSON(w, http.StatusOK, jsonResponse{Text: t.Text, Usage: usage{Type: "duration", Seconds: res.AudioSeconds}})
	}
}

type jsonResponse struct {
	Text  string `json:"text"`
	Usage usage  `json:"usage"`
}

type usage struct {
	Type    string  `json:"type"`
	Seconds float64 `json:"seconds"`
}

type verboseResponse struct {
	Task      string        `json:"task"`
	Language  string        `json:"language"`
	Duration  float64       `json:"duration"`
	Text      string        `json:"text"`
	Segments  []stt.Segment `json:"segments,omitempty"`
	Words     []stt.Word    `json:"words,omitempty"`
	VoxRouter *routing      `json:"x_voxrouter,omitempty"`
}

// routing explains a routing decision in responses and errors.
type routing struct {
	RequestID         string           `json:"requestId,omitempty"`
	Provider          string           `json:"provider,omitempty"`
	Model             string           `json:"model,omitempty"`
	Strategy          string           `json:"strategy,omitempty"`
	AudioSeconds      float64          `json:"audioSeconds,omitzero"`
	DurationEstimated bool             `json:"durationEstimated,omitzero"`
	CostUSD           float64          `json:"costUSD,omitzero"`
	LatencyMs         int64            `json:"latencyMs,omitzero"`
	Attempts          []router.Attempt `json:"attempts"`
	Skipped           []router.Skip    `json:"skipped,omitempty"`
}

func (s *Server) handleModels(w http.ResponseWriter, _ *http.Request) {
	type model struct {
		ID      string `json:"id"`
		Object  string `json:"object"`
		OwnedBy string `json:"owned_by"`
	}
	list := []model{{"auto", "model", "voxrouter"}}
	for _, st := range []router.Strategy{router.Priority, router.Cheapest, router.Fastest, router.Balanced} {
		list = append(list, model{"auto:" + string(st), "model", "voxrouter"})
	}
	for _, e := range s.router.Entries() {
		if e.Disabled == "" {
			list = append(list, model{e.ID, "model", e.Type})
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": list})
}

func (s *Server) handleProviders(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"providers": s.router.Status()})
}

// handleUsage: ?since=24h | 7d | 30d | month (default month).
func (s *Server) handleUsage(w http.ResponseWriter, r *http.Request) {
	since, err := parseSince(r.URL.Query().Get("since"), time.Now())
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error(), nil)
		return
	}
	u, err := s.store.Usage(r.Context(), since, scope(r))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal_error", err.Error(), nil)
		return
	}
	writeJSON(w, http.StatusOK, u)
}

func (s *Server) handleRequests(w http.ResponseWriter, r *http.Request) {
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	limit = min(max(cmp.Or(limit, 50), 1), 500)
	rows, err := s.store.Recent(r.Context(), limit, scope(r))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal_error", err.Error(), nil)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"requests": rows})
}

// scope limits non-admin projects to their own data.
func scope(r *http.Request) string {
	p := project(r)
	if p.Admin {
		return r.URL.Query().Get("project")
	}
	return p.Name
}

func parseSince(v string, now time.Time) (time.Time, error) {
	switch v {
	case "", "month":
		return router.MonthStart(now), nil
	}
	if days, ok := strings.CutSuffix(v, "d"); ok {
		if n, err := strconv.Atoi(days); err == nil && n > 0 {
			return now.AddDate(0, 0, -n), nil
		}
	}
	if d, err := time.ParseDuration(v); err == nil && d > 0 {
		return now.Add(-d), nil
	}
	return time.Time{}, fmt.Errorf("since must be month, a number of days (7d) or a duration (24h)")
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.MarshalWrite(w, v)
}

func writeText(w http.ResponseWriter, contentType, body string) {
	w.Header().Set("Content-Type", contentType)
	_, _ = io.WriteString(w, body)
}

// writeError uses the OpenAI error shape, plus routing details if any.
func writeError(w http.ResponseWriter, status int, code, msg string, rt *routing) {
	type body struct {
		Message string   `json:"message"`
		Type    string   `json:"type"`
		Code    string   `json:"code"`
		Routing *routing `json:"x_voxrouter,omitempty"`
	}
	typ := "invalid_request_error"
	if status >= 500 || status == http.StatusTooManyRequests {
		typ = "server_error"
	}
	writeJSON(w, status, map[string]body{"error": {Message: msg, Type: typ, Code: code, Routing: rt}})
}
