package stt

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

func resp(status int, body string, h map[string]string) *http.Response {
	r := &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}
	for k, v := range h {
		r.Header.Set(k, v)
	}
	return r
}

func TestFromResponse(t *testing.T) {
	cases := []struct {
		status int
		body   string
		hdr    map[string]string
		kind   Kind
		retry  time.Duration
		msg    string
	}{
		{429, `{"error":{"message":"Rate limit reached"}}`, map[string]string{"Retry-After": "7"}, KindRateLimited, 7 * time.Second, "Rate limit reached"},
		{429, `{"error":{"message":"You exceeded your current quota","code":"insufficient_quota"}}`, nil, KindQuota, 0, "current quota"},
		{429, `{}`, map[string]string{"X-Ratelimit-Reset-Requests": "1m30s"}, KindRateLimited, 90 * time.Second, ""},
		{402, `{"err_msg":"Insufficient credits"}`, nil, KindQuota, 0, "Insufficient credits"},
		{401, `{"detail":{"status":"quota_exceeded","message":"quota"}}`, nil, KindQuota, 0, "quota"},
		{401, `{"error":"invalid key"}`, nil, KindAuth, 0, "invalid key"},
		{413, `too big`, nil, KindTooLarge, 0, "too big"},
		{400, `{"message":"unsupported format"}`, nil, KindBadRequest, 0, "unsupported format"},
		{503, `<html>oops</html>`, nil, KindServer, 0, "oops"},
		{429, `{"success":false,"errors":[{"code":4006,"message":"daily free allocation used"}]}`, nil, KindRateLimited, 0, "daily free allocation"},
	}
	for _, c := range cases {
		e := FromResponse("p", resp(c.status, c.body, c.hdr))
		if e.Kind != c.kind || e.RetryAfter != c.retry || !strings.Contains(e.Msg, c.msg) {
			t.Errorf("%d %s: got kind=%s retry=%s msg=%q", c.status, c.body, e.Kind, e.RetryAfter, e.Msg)
		}
	}
}

func TestClassify(t *testing.T) {
	if k := Classify(fmt.Errorf("wrapped: %w", context.DeadlineExceeded)).Kind; k != KindTimeout {
		t.Errorf("deadline: %s", k)
	}
	orig := &Error{Kind: KindAuth, Msg: "x"}
	if Classify(fmt.Errorf("ctx: %w", orig)) != orig {
		t.Error("wrapped *Error should be returned as is")
	}
	if !strings.HasSuffix(truncate(strings.Repeat("ş", 200), 301), "…") {
		t.Error("truncate should cut and mark long messages")
	}
}
