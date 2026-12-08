package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestIsTransientChatError(t *testing.T) {
	live := context.Background()
	canceled, cancel := context.WithCancel(live)
	cancel()
	expired, expire := context.WithDeadline(live, time.Now().Add(-time.Second))
	defer expire()
	cases := []struct {
		name string
		ctx  context.Context
		err  error
		want bool
	}{
		{"nil", live, nil, false},
		{"caller canceled", canceled, &net.OpError{Op: "read", Err: errors.New("reset")}, false},
		{"caller deadline", expired, context.DeadlineExceeded, false},
		{"client timeout with live caller", live, fmt.Errorf("llm: 请求失败: %w", context.DeadlineExceeded), true},
		{"wrapped transport", live, fmt.Errorf("wrapped: %w", &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("network failure")}), true},
		{"http 408", live, errors.New("llm: HTTP 408: request timeout"), true},
		{"http 429", live, errors.New("llm: HTTP 429: rate limited"), true},
		{"http 500", live, errors.New("llm: HTTP 500: internal error"), true},
		{"http 502", live, errors.New("llm: HTTP 502: bad gateway"), true},
		{"http 503", live, errors.New("llm: HTTP 503: service unavailable"), true},
		{"http 504", live, errors.New("llm: HTTP 504: gateway timeout"), true},
		{"http 520", live, errors.New("llm: HTTP 520: web server returned an unknown error"), true},
		{"http 522", live, errors.New("llm: HTTP 522: connection timed out"), true},
		{"http 524", live, errors.New("llm: HTTP 524: a timeout occurred"), true},
		{"http 400", live, errors.New("llm: HTTP 400: bad request"), false},
		{"http 401", live, errors.New("llm: HTTP 401: unauthorized"), false},
		{"http 403", live, errors.New("llm: HTTP 403: forbidden"), false},
		{"http 404", live, errors.New("llm: HTTP 404: not found"), false},
		{"http 400 transient body", live, errors.New("llm: HTTP 400: client disconnected timeout"), false},
		{"client disconnected", live, errors.New("llm: request failed: client disconnected"), true},
		{"timeout", live, errors.New("llm: request timeout"), true},
		{"timed out", live, errors.New("llm: request timed out"), true},
		{"eof", live, errors.New("llm: unexpected EOF"), true},
		{"connection reset", live, errors.New("read: connection reset by peer"), true},
		{"connection refused", live, errors.New("dial: connection refused"), true},
		{"no such host", live, errors.New("dial: no such host"), true},
		{"tls handshake timeout", live, errors.New("tls: TLS handshake timeout"), true},
		{"upstream request failed", live, errors.New("upstream request failed"), true},
		{"unavailable", live, errors.New("grpc: UNAVAILABLE"), true},
		{"rate limit", live, errors.New("provider: rate limit exceeded"), true},
		{"rate underscore", live, errors.New("provider: rate_limit"), true},
		{"too many requests", live, errors.New("too many requests"), true},
		{"rate limit exceeded", live, errors.New("rate_limit_exceeded"), true},
		{"server error", live, errors.New("server_error"), true},
		{"overloaded", live, errors.New("server overloaded"), true},
		{"capacity", live, errors.New("insufficient capacity"), true},
		{"case insensitive", live, errors.New("RaTe_LiMiT_ExCeEdEd"), true},
		{"parse failure", live, errors.New("llm: 解析响应: invalid character"), false},
		{"judge contract failure", live, errors.New("judge_v3_contract_failed"), false},
		{"permanent failure", live, errors.New("permanent validation failure"), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isTransientChatError(tc.ctx, tc.err); got != tc.want {
				t.Fatalf("isTransientChatError=%t want %t (err=%v)", got, tc.want, tc.err)
			}
		})
	}
}

func TestChatWithRetryShortClientTimeoutThenSuccess(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt32(&calls, 1) == 1 {
			time.Sleep(150 * time.Millisecond)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{map[string]any{"message": map[string]any{"content": "ok"}, "finish_reason": "stop"}},
		})
	}))
	defer srv.Close()
	client := New(srv.URL, "test", "", 128, 0)
	client.HTTP.Timeout = 50 * time.Millisecond
	started := time.Now()
	got, err := client.ChatWithRetry(context.Background(), []Message{{Role: "user", Content: "q"}})
	elapsed := time.Since(started)
	if err != nil || got.Content != "ok" {
		t.Fatalf("ChatWithRetry result=%+v err=%v", got, err)
	}
	if calls != 2 {
		t.Fatalf("calls=%d want 2", calls)
	}
	if elapsed < chatRetryBackoff-200*time.Millisecond {
		t.Fatalf("retry backoff too short: %v", elapsed)
	}
}

func TestChatWithRetryBothAttemptsFail(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte("bad gateway"))
	}))
	defer srv.Close()
	client := New(srv.URL, "test", "", 128, 0)
	if _, err := client.ChatWithRetry(context.Background(), []Message{{Role: "user", Content: "q"}}); err == nil {
		t.Fatal("expected error after both attempts fail")
	}
	if calls != 2 {
		t.Fatalf("calls=%d want 2", calls)
	}
}

func TestChatWithRetryCallerCancellationNotRetried(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		cancel()
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer srv.Close()
	client := New(srv.URL, "test", "", 128, 0)
	if _, err := client.ChatWithRetry(ctx, []Message{{Role: "user", Content: "q"}}); err == nil {
		t.Fatal("expected cancellation error")
	}
	if calls != 1 {
		t.Fatalf("calls=%d want 1", calls)
	}
}

func TestChatWithRetryRetriesPartialResponseBody(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt32(&calls, 1) == 1 {
			conn, _, err := w.(http.Hijacker).Hijack()
			if err != nil {
				t.Errorf("hijack: %v", err)
				return
			}
			_, _ = fmt.Fprint(conn, "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: 1000\r\nConnection: close\r\n\r\n{\"choices\":[")
			_ = conn.Close()
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ok"},"finish_reason":"stop"}]}`))
	}))
	defer srv.Close()
	client := New(srv.URL, "test", "", 128, 0)
	got, err := client.ChatWithRetry(context.Background(), []Message{{Role: "user", Content: "q"}})
	if err != nil || got.Content != "ok" {
		t.Fatalf("partial-body retry result=%+v err=%v", got, err)
	}
	if gotCalls := atomic.LoadInt32(&calls); gotCalls != 2 {
		t.Fatalf("calls=%d want 2", gotCalls)
	}
}
