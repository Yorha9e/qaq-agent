package pipeline

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Yorha9e/qaq-agent/internal/llm"
	"github.com/Yorha9e/qaq-agent/internal/prompt"
)

func TestDoGenerateSetsGenerationErrorForInvalidPromptVersion(t *testing.T) {
	p := testPipeline()
	result := TurnResult{}
	usage := TokenUsage{}
	p.doGenerate(context.Background(), func(string, map[string]any) {}, &usage, &result, assessment{},
		"proj-alpha", "Alpha", "规则是什么", nil, 0, "A0", "gen-v5", prompt.L4FormatBaseline, shadowRoundInitial)
	if result.GenerationError == "" || !strings.Contains(result.GenerationError, "unsupported prompt version") {
		t.Fatalf("invalid prompt version must set GenerationError: %+v", result)
	}
	if !strings.Contains(result.Answer, "生成失败") {
		t.Fatalf("invalid prompt version placeholder missing: %+v", result)
	}
}

func TestDoGenerateSetsGenerationErrorOnLLMFailure(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte("bad request"))
	}))
	defer srv.Close()
	p := testPipeline()
	p.llm = llm.New(srv.URL, "test", "", 128, 0)
	result := TurnResult{}
	usage := TokenUsage{}
	p.doGenerate(context.Background(), func(string, map[string]any) {}, &usage, &result, assessment{},
		"proj-alpha", "Alpha", "规则是什么", nil, 0, "A0", prompt.VersionGen, prompt.L4FormatBaseline, shadowRoundInitial)
	if result.GenerationError == "" || !strings.Contains(result.GenerationError, "HTTP 400") {
		t.Fatalf("LLM failure must set GenerationError: %+v", result)
	}
	if !strings.Contains(result.Answer, "生成失败") {
		t.Fatalf("LLM failure placeholder missing: %+v", result)
	}
}

func TestPipelineDefaultChatDoesNotRetry(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt32(&calls, 1) == 1 {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ok"},"finish_reason":"stop"}]}`))
	}))
	defer srv.Close()
	p := testPipeline()
	p.llm = llm.New(srv.URL, "test", "", 128, 0)
	result := TurnResult{}
	usage := TokenUsage{}
	p.doGenerate(context.Background(), func(string, map[string]any) {}, &usage, &result, assessment{},
		"proj-alpha", "Alpha", "规则是什么", nil, 0, "A0", prompt.VersionGen, prompt.L4FormatBaseline, shadowRoundInitial)
	if result.GenerationError == "" || !strings.Contains(result.GenerationError, "HTTP 502") {
		t.Fatalf("default pipeline must preserve the first failure: %+v", result)
	}
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Fatalf("default pipeline calls=%d want 1", got)
	}
}

func TestPipelineSetChatFuncRetries(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt32(&calls, 1) == 1 {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{map[string]any{"message": map[string]any{"content": "ok"}, "finish_reason": "stop"}},
		})
	}))
	defer srv.Close()
	p := testPipeline()
	p.llm = llm.New(srv.URL, "test", "", 128, 0)
	p.SetChatFunc(p.llm.ChatWithRetry)
	result := TurnResult{}
	usage := TokenUsage{}
	p.doGenerate(context.Background(), func(string, map[string]any) {}, &usage, &result, assessment{},
		"proj-alpha", "Alpha", "规则是什么", nil, 0, "A0", prompt.VersionGen, prompt.L4FormatBaseline, shadowRoundInitial)
	if result.GenerationError != "" || result.Answer != "ok" || result.FinishReason != "stop" {
		t.Fatalf("injected retry should succeed: %+v", result)
	}
	if got := atomic.LoadInt32(&calls); got != 2 {
		t.Fatalf("injected pipeline calls=%d want 2", got)
	}
}

func TestDoGenerateTracesLLMCloseDiagnostics(t *testing.T) {
	p := testPipeline()
	p.SetChatFunc(func(context.Context, []llm.Message) (llm.Result, error) {
		return llm.Result{
			Content: "答案", Reasoning: "推理", ContentChars: 2, ReasoningChars: 2,
			SawDone: true, CloseReason: "done_eof",
		}, nil
	})
	var generate map[string]any
	log := func(kind string, fields map[string]any) {
		if kind == "generate" {
			generate = fields
		}
	}
	result := TurnResult{}
	usage := TokenUsage{}
	p.doGenerate(context.Background(), log, &usage, &result, assessment{},
		"proj-alpha", "Alpha", "规则是什么", nil, 0, "A0", prompt.VersionGen, prompt.L4FormatBaseline, shadowRoundInitial)
	if result.GenerationError != "" {
		t.Fatalf("doGenerate failed: %s", result.GenerationError)
	}
	if generate == nil {
		t.Fatal("generate trace event missing")
	}
	if generate["saw_done"] != true || generate["content_chars"] != 2 ||
		generate["reasoning_chars"] != 2 || generate["close_reason"] != "done_eof" {
		t.Fatalf("generate trace missing LLM diagnostics: %+v", generate)
	}
	encoded, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(encoded), `"saw_done":true`) || !strings.Contains(string(encoded), `"close_reason":"done_eof"`) {
		t.Fatalf("TurnResult JSON missing LLM diagnostics: %s", encoded)
	}
}

func TestDoGenerateFailsClosedOnIncompleteSSE(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"partial\",\"reasoning_content\":\"why\"},\"finish_reason\":\"stop\"}]}\n\n"))
	}))
	defer srv.Close()
	p := testPipeline()
	p.llm = llm.New(srv.URL, "test", "", 128, 0)
	p.llm.Stream = true
	var generateError map[string]any
	log := func(kind string, fields map[string]any) {
		if kind == "generate_error" {
			generateError = fields
		}
	}
	result := TurnResult{}
	usage := TokenUsage{}
	p.doGenerate(context.Background(), log, &usage, &result, assessment{},
		"proj-alpha", "Alpha", "规则是什么", nil, 0, "A0", prompt.VersionGen, prompt.L4FormatBaseline, shadowRoundInitial)
	if result.GenerationError == "" || !strings.Contains(result.GenerationError, "incomplete SSE") {
		t.Fatalf("incomplete SSE must fail closed: %+v", result)
	}
	if !strings.Contains(result.Answer, "生成失败") {
		t.Fatalf("partial answer must not be delivered: %q", result.Answer)
	}
	if result.SawDone || result.ContentChars != 7 || result.ReasoningChars != 3 || result.CloseReason != "eof_without_done" {
		t.Fatalf("partial diagnostics missing from TurnResult: %+v", result)
	}
	if generateError == nil || generateError["saw_done"] != false || generateError["content_chars"] != 7 ||
		generateError["reasoning_chars"] != 3 || generateError["close_reason"] != "eof_without_done" {
		t.Fatalf("generate_error missing partial diagnostics: %+v", generateError)
	}
}
