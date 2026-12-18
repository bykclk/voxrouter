package stt

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Kind classifies a provider failure. The router uses it to decide how to
// treat the provider afterwards (cool down, open the circuit, or nothing).
type Kind string

const (
	KindRateLimited Kind = "rate_limited"   // 429: back off for Retry-After
	KindQuota       Kind = "quota_exceeded" // credits/plan exhausted
	KindAuth        Kind = "auth"           // bad or missing credentials
	KindTooLarge    Kind = "too_large"      // this provider rejects the file size
	KindBadRequest  Kind = "bad_request"    // provider rejected this input
	KindServer      Kind = "server"         // 5xx
	KindTimeout     Kind = "timeout"
	KindNetwork     Kind = "network"
	KindUnknown     Kind = "unknown"
)

// Error is a classified provider failure.
type Error struct {
	Kind       Kind
	Status     int           // HTTP status, if any
	RetryAfter time.Duration // provider-suggested wait, if any
	Msg        string
	Err        error
}

func (e *Error) Error() string { return e.Msg }
func (e *Error) Unwrap() error { return e.Err }

// FromResponse builds an *Error from a non-2xx HTTP response. It reads (and
// does not close) a bounded prefix of the body.
func FromResponse(provider string, resp *http.Response) *Error {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<10))
	lower := strings.ToLower(string(body))
	s := resp.StatusCode

	var kind Kind
	switch {
	case s == http.StatusTooManyRequests:
		kind = KindRateLimited
		if strings.Contains(lower, "insufficient_quota") ||
			(strings.Contains(lower, "quota") && !strings.Contains(lower, "rate limit")) {
			kind = KindQuota
		}
	case s == http.StatusPaymentRequired:
		kind = KindQuota
	case s == http.StatusUnauthorized || s == http.StatusForbidden:
		kind = KindAuth
		if strings.Contains(lower, "quota") || strings.Contains(lower, "credit") {
			kind = KindQuota
		}
	case s == http.StatusRequestEntityTooLarge:
		kind = KindTooLarge
	case s == http.StatusRequestTimeout || s == http.StatusGatewayTimeout:
		kind = KindTimeout
	case s >= 500:
		kind = KindServer
	case s >= 400:
		kind = KindBadRequest
	default:
		kind = KindUnknown
	}
	return &Error{
		Kind:       kind,
		Status:     s,
		RetryAfter: ParseRetryAfter(resp.Header, time.Now()),
		Msg:        fmt.Sprintf("%s: HTTP %d: %s", provider, s, extractMessage(body)),
	}
}

// Classify turns any error into an *Error, keeping one that already is.
func Classify(err error) *Error {
	if err == nil {
		return nil
	}
	if e, ok := errors.AsType[*Error](err); ok {
		return e
	}
	switch {
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		return &Error{Kind: KindTimeout, Msg: err.Error(), Err: err}
	}
	if ne, ok := errors.AsType[net.Error](err); ok {
		if ne.Timeout() {
			return &Error{Kind: KindTimeout, Msg: err.Error(), Err: err}
		}
		return &Error{Kind: KindNetwork, Msg: err.Error(), Err: err}
	}
	if errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) {
		return &Error{Kind: KindNetwork, Msg: err.Error(), Err: err}
	}
	return &Error{Kind: KindUnknown, Msg: err.Error(), Err: err}
}

// ParseRetryAfter reads Retry-After (seconds or HTTP date), falling back to
// the x-ratelimit-reset-requests header Groq and OpenAI send ("6m0s", "1.5s").
func ParseRetryAfter(h http.Header, now time.Time) time.Duration {
	if v := h.Get("Retry-After"); v != "" {
		if sec, err := strconv.ParseFloat(v, 64); err == nil {
			return time.Duration(sec * float64(time.Second))
		}
		if t, err := http.ParseTime(v); err == nil {
			return max(0, t.Sub(now))
		}
	}
	if v := h.Get("X-Ratelimit-Reset-Requests"); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			return d
		}
	}
	return 0
}

func extractMessage(body []byte) string {
	var v any
	if json.Unmarshal(body, &v) == nil {
		if m := findMessage(v); m != "" {
			return truncate(m, 300)
		}
	}
	return truncate(strings.TrimSpace(string(body)), 300)
}

// findMessage looks for the usual error-message fields across provider
// response shapes: {"error":{"message":..}}, {"error":".."}, {"message":..},
// {"detail":{"message":..}}, {"err_msg":..}, {"errors":[{"message":..}]}.
func findMessage(v any) string {
	m, ok := v.(map[string]any)
	if !ok {
		return ""
	}
	for _, k := range []string{"message", "err_msg", "error", "detail", "errors"} {
		switch x := m[k].(type) {
		case string:
			if x != "" {
				return x
			}
		case map[string]any:
			if s := findMessage(x); s != "" {
				return s
			}
		case []any:
			if len(x) > 0 {
				if s := findMessage(x[0]); s != "" {
					return s
				}
			}
		}
	}
	return ""
}

// truncate shortens s to about n bytes and keeps it valid UTF-8, since the
// message ends up in JSON responses (json/v2 rejects invalid UTF-8).
func truncate(s string, n int) string {
	if len(s) <= n {
		return strings.ToValidUTF8(s, "")
	}
	return strings.ToValidUTF8(s[:n], "") + "…"
}
