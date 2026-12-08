package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestChatNonStreamingDefault(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req chatReq
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode request: %v", err)
		}
		if req.Stream {
			t.Errorf("stream should default to false")
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"choices":[{"message":{"content":"ok","reasoning_content":"reason"},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5,"prompt_tokens_details":{"cached_tokens":1}}}`)
	}))
	defer srv.Close()

	c := New(srv.URL, "test", "", 100, 0)
	got, err := c.Chat(context.Background(), []Message{{Role: "user", Content: "hi"}})
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	if got.Content != "ok" || got.Reasoning != "reason" || got.FinishReason != "stop" || got.TotalTokens != 5 || got.CachedTokens != 1 {
		t.Fatalf("unexpected result: %+v", got)
	}
	if got.SawDone || got.ContentChars != 2 || got.ReasoningChars != 6 || got.CloseReason != closeReasonNonStream {
		t.Fatalf("unexpected non-stream diagnostics: %+v", got)
	}
}

func TestChatStreamingSSE(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req chatReq
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode request: %v", err)
		}
		if !req.Stream {
			t.Errorf("stream should be true")
		}
		if got := r.Header.Get("Accept"); got != "text/event-stream" {
			t.Errorf("Accept = %q", got)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintln(w, `data: {"choices":[{"delta":{"content":"hel","reasoning_content":"think"},"finish_reason":null}]}`)
		fmt.Fprintln(w)
		fmt.Fprintln(w, `data: {"choices":[{"delta":{"content":"lo"},"finish_reason":null}]}`)
		fmt.Fprintln(w)
		fmt.Fprintln(w, `data: {"choices":[{"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":7,"completion_tokens":4,"total_tokens":11,"prompt_tokens_details":{"cached_tokens":2}}}`)
		fmt.Fprintln(w)
		fmt.Fprintln(w, `data: [DONE]`)
	}))
	defer srv.Close()

	c := New(srv.URL, "test", "", 100, 0)
	c.Stream = true
	got, err := c.Chat(context.Background(), []Message{{Role: "user", Content: "hi"}})
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	if got.Content != "hello" || got.Reasoning != "think" || got.FinishReason != "stop" || got.TotalTokens != 11 || got.CachedTokens != 2 {
		t.Fatalf("unexpected result: %+v", got)
	}
	if !got.SawDone || got.ContentChars != 5 || got.ReasoningChars != 5 || got.CloseReason != closeReasonDoneEOF {
		t.Fatalf("unexpected stream diagnostics: %+v", got)
	}
}

func TestChatStreamingMergesTrailingUsageAfterDoneAndIgnoresNonJSON(t *testing.T) {
	body := strings.Join([]string{
		`data: {"choices":[{"delta":{"content":"ok","reasoning_content":"why"},"finish_reason":"stop"}],"usage":{"prompt_tokens":7,"completion_tokens":4,"total_tokens":11,"prompt_tokens_details":{"cached_tokens":2}}}`,
		"",
		"data: [DONE]",
		"",
		"data: not-json",
		"",
		`data: {"choices":[{"delta":{"content":"ignored","reasoning_content":"ignored"}}],"usage":{"prompt_tokens":99,"completion_tokens":99,"total_tokens":198,"prompt_tokens_details":{"cached_tokens":3}}}`,
		"",
	}, "\n")
	got, err := (&Client{}).chatStream(strings.NewReader(body))
	if err != nil {
		t.Fatalf("chatStream: %v", err)
	}
	if got.Content != "ok" || got.Reasoning != "why" || got.FinishReason != "stop" {
		t.Fatalf("trailing choices/content/reasoning must be ignored: %+v", got)
	}
	if got.TotalTokens != 198 || got.PromptTokens != 99 || got.CompletionTokens != 99 || got.CachedTokens != 3 {
		t.Fatalf("trailing usage after [DONE] was not merged: %+v", got)
	}
	if !got.SawDone || got.ContentChars != 2 || got.ReasoningChars != 3 || got.CloseReason != closeReasonDoneEOF {
		t.Fatalf("unexpected diagnostics: %+v", got)
	}
}

func TestChatStreamingOnlyDoneIsEmptyStream(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
	}{
		{name: "done only", body: "data: [DONE]\n\n"},
		{name: "done and usage", body: "data: [DONE]\n\ndata: {\"choices\":[],\"usage\":{\"total_tokens\":3}}\n\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := (&Client{}).chatStream(strings.NewReader(tc.body))
			if err == nil || !strings.Contains(err.Error(), "空 stream") {
				t.Fatalf("[DONE] without choice/content/reasoning must fail, err=%v", err)
			}
			if !got.SawDone || got.Content != "" || got.Reasoning != "" || got.CloseReason != closeReasonDoneEOF {
				t.Fatalf("unexpected empty-stream diagnostics: %+v", got)
			}
		})
	}
}

func TestChatStreamingEOFWithoutDoneReturnsPartialResultAndError(t *testing.T) {
	body := "data: {\"choices\":[{\"delta\":{\"content\":\"你好\",\"reasoning_content\":\"思考\"},\"finish_reason\":\"stop\"}]}\n\n"
	got, err := (&Client{}).chatStream(strings.NewReader(body))
	if err == nil || !strings.Contains(err.Error(), "incomplete SSE") {
		t.Fatalf("EOF without [DONE] must fail closed, err=%v", err)
	}
	if got.Content != "你好" || got.Reasoning != "思考" || got.FinishReason != "stop" {
		t.Fatalf("partial result was lost: %+v", got)
	}
	if got.SawDone || got.ContentChars != 2 || got.ReasoningChars != 2 || got.CloseReason != closeReasonEOFWithoutDone {
		t.Fatalf("unexpected EOF diagnostics: %+v", got)
	}
}

func TestDefaultClientsShareTransportAndClientTimeouts(t *testing.T) {
	first := New("http://example.test", "test", "", 100, 0)
	second := New("http://example.test", "test", "", 100, 0)
	if first.HTTP == second.HTTP {
		t.Fatal("default clients must have independent http.Client values")
	}
	if first.HTTP.Timeout != 300*time.Second || second.HTTP.Timeout != 300*time.Second {
		t.Fatalf("client timeouts = %v, %v; want 300s each", first.HTTP.Timeout, second.HTTP.Timeout)
	}
	firstTransport, ok := first.HTTP.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("first transport type = %T; want *http.Transport", first.HTTP.Transport)
	}
	secondTransport, ok := second.HTTP.Transport.(*http.Transport)
	if !ok || firstTransport != secondTransport {
		t.Fatal("default clients must share the same *http.Transport")
	}
	if firstTransport == http.DefaultTransport {
		t.Fatal("shared transport must be cloned from http.DefaultTransport")
	}
	if firstTransport.MaxConnsPerHost != 0 || firstTransport.MaxIdleConnsPerHost != 1 {
		t.Fatalf("transport limits = %d/%d; want MaxConnsPerHost=0 and MaxIdleConnsPerHost=1", firstTransport.MaxConnsPerHost, firstTransport.MaxIdleConnsPerHost)
	}
	base := http.DefaultTransport.(*http.Transport)
	if firstTransport.IdleConnTimeout != base.IdleConnTimeout ||
		firstTransport.TLSHandshakeTimeout != base.TLSHandshakeTimeout ||
		firstTransport.ExpectContinueTimeout != base.ExpectContinueTimeout {
		t.Fatalf("default transport timeouts were not preserved: %+v", firstTransport)
	}
}

func TestDefaultTransportSerializesConcurrentRequests(t *testing.T) {
	const requestCount = 8
	var active, maxActive, calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		current := atomic.AddInt32(&active, 1)
		for {
			previous := atomic.LoadInt32(&maxActive)
			if current <= previous || atomic.CompareAndSwapInt32(&maxActive, previous, current) {
				break
			}
		}
		atomic.AddInt32(&calls, 1)
		time.Sleep(30 * time.Millisecond)
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"choices":[{"message":{"content":"ok"},"finish_reason":"stop"}]}`)
		atomic.AddInt32(&active, -1)
	}))
	defer srv.Close()

	clients := make([]*Client, requestCount)
	for i := range clients {
		clients[i] = New(srv.URL, "test", "", 100, 0)
	}
	start := make(chan struct{})
	errs := make(chan error, requestCount)
	var wg sync.WaitGroup
	for _, client := range clients {
		wg.Add(1)
		go func(c *Client) {
			defer wg.Done()
			<-start
			if _, err := c.Chat(context.Background(), []Message{{Role: "user", Content: "hi"}}); err != nil {
				errs <- err
			}
		}(client)
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Errorf("concurrent Chat: %v", err)
	}
	if got := atomic.LoadInt32(&calls); got != requestCount {
		t.Fatalf("calls=%d; want %d", got, requestCount)
	}
	if got := atomic.LoadInt32(&maxActive); got != 1 {
		t.Fatalf("max active requests=%d; want 1", got)
	}
}

func TestHostGateSerializesHTTP2Requests(t *testing.T) {
	const requestCount = 6
	var active, maxActive, calls, http2Calls int32
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor == 2 {
			atomic.AddInt32(&http2Calls, 1)
		}
		current := atomic.AddInt32(&active, 1)
		for {
			previous := atomic.LoadInt32(&maxActive)
			if current <= previous || atomic.CompareAndSwapInt32(&maxActive, previous, current) {
				break
			}
		}
		atomic.AddInt32(&calls, 1)
		time.Sleep(30 * time.Millisecond)
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"choices":[{"message":{"content":"ok"},"finish_reason":"stop"}]}`)
		atomic.AddInt32(&active, -1)
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()

	transport := srv.Client().Transport
	clients := make([]*Client, requestCount)
	for i := range clients {
		clients[i] = New(srv.URL, "test", "", 100, 0)
		clients[i].HTTP.Transport = transport
	}
	start := make(chan struct{})
	errs := make(chan error, requestCount)
	var wg sync.WaitGroup
	for _, client := range clients {
		wg.Add(1)
		go func(c *Client) {
			defer wg.Done()
			<-start
			if _, err := c.Chat(context.Background(), []Message{{Role: "user", Content: "hi"}}); err != nil {
				errs <- err
			}
		}(client)
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Errorf("concurrent HTTP/2 Chat: %v", err)
	}
	if got := atomic.LoadInt32(&http2Calls); got != requestCount {
		t.Fatalf("HTTP/2 calls=%d; want %d", got, requestCount)
	}
	if got := atomic.LoadInt32(&calls); got != requestCount {
		t.Fatalf("calls=%d; want %d", got, requestCount)
	}
	if got := atomic.LoadInt32(&maxActive); got != 1 {
		t.Fatalf("max active HTTP/2 requests=%d; want 1", got)
	}
}

func TestHostQueueWaitDoesNotConsumeClientTimeout(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt32(&calls, 1) == 1 {
			close(entered)
			<-release
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"choices":[{"message":{"content":"ok"},"finish_reason":"stop"}]}`)
	}))
	defer srv.Close()

	first := New(srv.URL, "test", "", 100, 0)
	first.HTTP.Timeout = 3 * time.Second
	second := New(srv.URL, "test", "", 100, 0)
	second.HTTP.Timeout = 100 * time.Millisecond
	firstDone := make(chan error, 1)
	go func() {
		_, err := first.Chat(context.Background(), []Message{{Role: "user", Content: "first"}})
		firstDone <- err
	}()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("first request did not enter handler")
	}
	secondDone := make(chan error, 1)
	go func() {
		_, err := second.Chat(context.Background(), []Message{{Role: "user", Content: "second"}})
		secondDone <- err
	}()
	time.Sleep(250 * time.Millisecond)
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Fatalf("queued request entered handler early: calls=%d", got)
	}
	close(release)
	select {
	case err := <-firstDone:
		if err != nil {
			t.Fatalf("first Chat: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("first Chat did not finish")
	}
	select {
	case err := <-secondDone:
		if err != nil {
			t.Fatalf("queue wait consumed Client.Timeout: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("queued Chat did not finish")
	}
}

func TestHostQueueHonorsContextCancellation(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt32(&calls, 1) == 1 {
			close(entered)
			<-release
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"choices":[{"message":{"content":"ok"},"finish_reason":"stop"}]}`)
	}))
	defer srv.Close()

	first := New(srv.URL, "test", "", 100, 0)
	firstDone := make(chan error, 1)
	go func() {
		_, err := first.Chat(context.Background(), []Message{{Role: "user", Content: "first"}})
		firstDone <- err
	}()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("first request did not enter handler")
	}
	ctx, cancel := context.WithCancel(context.Background())
	second := New(srv.URL, "test", "", 100, 0)
	secondDone := make(chan error, 1)
	go func() {
		_, err := second.Chat(ctx, []Message{{Role: "user", Content: "second"}})
		secondDone <- err
	}()
	time.Sleep(50 * time.Millisecond)
	cancel()
	select {
	case err := <-secondDone:
		if err == nil || !strings.Contains(err.Error(), "context canceled") {
			t.Fatalf("queued cancellation error=%v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("queued Chat ignored context cancellation")
	}
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Fatalf("canceled queued request reached handler: calls=%d", got)
	}
	close(release)
	if err := <-firstDone; err != nil {
		t.Fatalf("first Chat: %v", err)
	}
}

func TestChatStreamingDoneThenDrainTimeoutKeepsAnswer(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"complete\",\"reasoning_content\":\"why\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\ndata: {\"choices\":[],\"usage\":{\"total_tokens\":9}}\n\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer srv.Close()

	client := New(srv.URL, "test", "", 100, 0)
	client.Stream = true
	client.HTTP.Timeout = 5 * time.Second
	started := time.Now()
	got, err := client.Chat(context.Background(), []Message{{Role: "user", Content: "hi"}})
	elapsed := time.Since(started)
	if err != nil {
		t.Fatalf("[DONE] must preserve the confirmed answer after drain timeout: %v", err)
	}
	if got.Content != "complete" || got.Reasoning != "why" || got.TotalTokens != 9 || !got.SawDone || got.CloseReason != closeReasonDoneThenDrainTimeout {
		t.Fatalf("unexpected drain-timeout result: %+v", got)
	}
	if elapsed < sseDrainTimeout-250*time.Millisecond || elapsed > sseDrainTimeout+3*time.Second {
		t.Fatalf("drain timeout elapsed=%v; want about %v", elapsed, sseDrainTimeout)
	}
}

func TestChatStreamingDoneThenDrainErrorKeepsAnswer(t *testing.T) {
	body := "data: {\"choices\":[{\"delta\":{\"content\":\"complete\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"
	reader := &errorAfterReader{reader: strings.NewReader(body), err: fmt.Errorf("reset")}
	got, err := (&Client{}).chatStream(reader)
	if err != nil {
		t.Fatalf("[DONE] must preserve the confirmed answer after drain error: %v", err)
	}
	if got.Content != "complete" || !got.SawDone || got.CloseReason != closeReasonDoneThenDrainError {
		t.Fatalf("unexpected drain-error result: %+v", got)
	}
}

func TestChatStreamingReadErrorReturnsPartialResultAndError(t *testing.T) {
	body := "data: {\"choices\":[{\"delta\":{\"content\":\"partial\",\"reasoning_content\":\"why\"},\"finish_reason\":\"stop\"}]}\n\n"
	reader := &errorAfterReader{reader: strings.NewReader(body), err: fmt.Errorf("reset")}
	got, err := (&Client{}).chatStream(reader)
	if err == nil || !strings.Contains(err.Error(), "incomplete SSE") {
		t.Fatalf("read error must fail closed, err=%v", err)
	}
	if got.Content != "partial" || got.Reasoning != "why" || got.ContentChars != 7 || got.ReasoningChars != 3 || got.CloseReason != closeReasonReadError {
		t.Fatalf("partial diagnostics were lost: %+v", got)
	}
}

func TestChatStreamingParseAndProviderErrorsKeepPartialResult(t *testing.T) {
	cases := []struct {
		name, trailing, closeReason string
	}{
		{name: "parse", trailing: "data: not-json\n\n", closeReason: closeReasonParseError},
		{name: "provider", trailing: "data: {\"error\":{\"message\":\"boom\"}}\n\n", closeReason: closeReasonProviderError},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := "data: {\"choices\":[{\"delta\":{\"content\":\"partial\",\"reasoning_content\":\"why\"}}]}\n\n" + tc.trailing
			got, err := (&Client{}).chatStream(strings.NewReader(body))
			if err == nil {
				t.Fatal("expected SSE error")
			}
			if got.Content != "partial" || got.Reasoning != "why" || got.ContentChars != 7 || got.ReasoningChars != 3 || got.CloseReason != tc.closeReason {
				t.Fatalf("partial diagnostics were lost: %+v", got)
			}
		})
	}
}

func TestChatStreamingMessageFallbackDoesNotDuplicateDeltas(t *testing.T) {
	t.Run("delta stream with final full message", func(t *testing.T) {
		body := strings.Join([]string{
			`data: {"choices":[{"delta":{"content":"AAA","reasoning_content":"r1"}}]}`,
			"",
			`data: {"choices":[{"delta":{"content":"BBB"}}]}`,
			"",
			`data: {"choices":[{"delta":{},"message":{"content":"AAABBB","reasoning_content":"r1"},"finish_reason":"stop"}]}`,
			"",
			"data: [DONE]",
			"",
		}, "\n")
		got, err := (&Client{}).chatStream(strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		if got.Content != "AAABBB" || got.Reasoning != "r1" || got.ContentChars != 6 || got.ReasoningChars != 2 {
			t.Fatalf("delta/message duplication: %+v", got)
		}
	})
	t.Run("message-only fallback", func(t *testing.T) {
		body := "data: {\"choices\":[{\"delta\":{},\"message\":{\"content\":\"full\",\"reasoning_content\":\"reason\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"
		got, err := (&Client{}).chatStream(strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		if got.Content != "full" || got.Reasoning != "reason" {
			t.Fatalf("message fallback failed: %+v", got)
		}
	})
}

func TestChatStreamingMergesUsageFieldsIndependently(t *testing.T) {
	body := strings.Join([]string{
		`data: {"choices":[{"delta":{"content":"ok"}}],"usage":{"prompt_tokens":7,"completion_tokens":4,"total_tokens":11,"prompt_tokens_details":{"cached_tokens":2}}}`,
		"",
		`data: {"choices":[],"usage":{"total_tokens":12}}`,
		"",
		"data: [DONE]",
		"",
	}, "\n")
	got, err := (&Client{}).chatStream(strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if got.PromptTokens != 7 || got.CompletionTokens != 4 || got.TotalTokens != 12 || got.CachedTokens != 2 {
		t.Fatalf("partial usage overwrote existing fields: %+v", got)
	}
}

func TestTruncateRuneSafe(t *testing.T) {
	got := truncate("你好世界", 2)
	if got != "你好…" {
		t.Fatalf("truncate=%q; want %q", got, "你好…")
	}
}

type errorAfterReader struct {
	reader io.Reader
	err    error
}

func (r *errorAfterReader) Read(p []byte) (int, error) {
	n, err := r.reader.Read(p)
	if err == io.EOF {
		err = r.err
	}
	return n, err
}
