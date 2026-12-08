package bench

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Yorha9e/qaq-agent/internal/config"
	"github.com/Yorha9e/qaq-agent/internal/llm"
	"github.com/Yorha9e/qaq-agent/internal/model"
)

func TestChatWithRetryTransientAndPermanentHTTP(t *testing.T) {
	cases := []struct {
		name      string
		first     string
		wantCalls int32
		wantErr   bool
	}{
		{"http 502 then success", "502", 2, false},
		{"client disconnected then success", "disconnect", 2, false},
		{"http 400 is not retried", "400", 1, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var calls int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				n := atomic.AddInt32(&calls, 1)
				if n == 1 {
					switch tc.first {
					case "502":
						w.WriteHeader(http.StatusBadGateway)
						_, _ = w.Write([]byte("bad gateway"))
						return
					case "disconnect":
						conn, _, err := w.(http.Hijacker).Hijack()
						if err != nil {
							t.Errorf("hijack: %v", err)
							return
						}
						_ = conn.Close()
						return
					case "400":
						w.WriteHeader(http.StatusBadRequest)
						_, _ = w.Write([]byte("client disconnected timeout"))
						return
					}
				}
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"choices": []any{map[string]any{"message": map[string]any{"content": "ok"}, "finish_reason": "stop"}},
				})
			}))
			defer srv.Close()
			client := llm.New(srv.URL, "test-model", "", 128, 0)
			_, err := chatWithRetry(context.Background(), client, []llm.Message{{Role: "user", Content: "q"}})
			if (err != nil) != tc.wantErr {
				t.Fatalf("chatWithRetry error=%v wantErr=%t", err, tc.wantErr)
			}
			if got := atomic.LoadInt32(&calls); got != tc.wantCalls {
				t.Fatalf("LLM calls=%d want %d", got, tc.wantCalls)
			}
		})
	}
}

func TestRunOneRejectsInvalidLLMOutputBeforeJudge(t *testing.T) {
	cases := []struct {
		name         string
		finishReason string
		wantError    string
	}{
		{"truncated empty output", "length", "llm: output truncated (finish_reason=length)"},
		{"empty stopped output", "stop", "llm: empty output"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var calls int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				atomic.AddInt32(&calls, 1)
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"choices": []any{map[string]any{"message": map[string]any{"content": ""}, "finish_reason": tc.finishReason}},
				})
			}))
			defer srv.Close()
			cfg := &config.Config{LLM: config.LLMConfig{BaseURL: srv.URL, Model: "test-model", MaxTokens: 128}}
			runner, err := NewRunnerWithRun(cfg, "http://unused", "", t.TempDir(), "")
			if err != nil {
				t.Fatal(err)
			}
			results := runner.Run(context.Background(), []Question{{ID: "q", Question: "question", ExpectAction: "A0", GoldAnswer: "gold", Judging: "machine"}},
				RunConfig{Baseline: BaselineBare, ClaimsMode: ClaimsModeA, Order: "grouped", Concurrency: 1})
			if len(results) != 1 {
				t.Fatalf("results=%d want 1", len(results))
			}
			result := results[0]
			if result.Error != tc.wantError {
				t.Fatalf("Result.Error=%q want %q", result.Error, tc.wantError)
			}
			if result.Judge != nil {
				t.Fatalf("invalid output must skip judge: %+v", result.Judge)
			}
			if result.FinishReason != tc.finishReason || strings.TrimSpace(result.Answer) != "" {
				t.Fatalf("unexpected invalid result: %+v", result)
			}
			if got := atomic.LoadInt32(&calls); got != 1 {
				t.Fatalf("LLM calls=%d want 1 (judge must be skipped)", got)
			}
			encoded, err := json.Marshal(result)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(encoded), `"error":"`+tc.wantError+`"`) || strings.Contains(string(encoded), `"judge"`) {
				t.Fatalf("invalid result is not visibly fail-closed in JSON: %s", encoded)
			}
		})
	}
}

func TestRunOneRejectsEnhancedModeAInvalidOutputBeforeJudge(t *testing.T) {
	for _, tc := range []struct {
		name         string
		finishReason string
		wantError    string
	}{
		{"length", "length", "llm: output truncated (finish_reason=length)"},
		{"empty", "stop", "llm: empty output"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls int32
			llmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				atomic.AddInt32(&calls, 1)
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"choices": []any{map[string]any{"message": map[string]any{"content": ""}, "finish_reason": tc.finishReason}},
				})
			}))
			defer llmSrv.Close()
			cfg := resilienceRunnerConfig(llmSrv.URL)
			runner, err := NewRunnerWithRun(cfg, resilienceToolServer(t).URL, "tok", t.TempDir(), "")
			if err != nil {
				t.Fatal(err)
			}
			question := Question{ID: "q", Question: "规则是什么", ProjectDomain: json.RawMessage(`"proj-alpha"`), ExpectAction: "A0", GoldAnswer: "30 秒", Judging: "machine"}
			results := runner.Run(context.Background(), []Question{question}, RunConfig{Baseline: BaselineEnhanced, ClaimsMode: ClaimsModeA, Order: "grouped", Concurrency: 1})
			if len(results) != 1 {
				t.Fatalf("results=%d want 1", len(results))
			}
			result := results[0]
			if result.Error != tc.wantError || result.Judge != nil {
				t.Fatalf("enhanced Mode A invalid output not fail-closed: %+v", result)
			}
			if result.Action != "A0" {
				t.Fatalf("test must exercise A0 generation, got action=%q", result.Action)
			}
			if got := atomic.LoadInt32(&calls); got != 1 {
				t.Fatalf("LLM calls=%d want 1 (judge skipped)", got)
			}
		})
	}
}

func TestRunOneRejectsModeBSingleDomainGenerationFailure(t *testing.T) {
	var calls int32
	llmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte("bad request"))
	}))
	defer llmSrv.Close()
	cfg := resilienceRunnerConfig(llmSrv.URL)
	runner, err := NewRunnerWithRun(cfg, resilienceToolServer(t).URL, "tok", t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	question := Question{ID: "q", Question: "规则是什么", ProjectDomain: json.RawMessage(`"proj-alpha"`), ExpectAction: "A0", GoldAnswer: "30 秒", Judging: "machine"}
	results := runner.Run(context.Background(), []Question{question}, RunConfig{Baseline: BaselineEnhanced, ClaimsMode: ClaimsModeB, Order: "grouped", Concurrency: 1})
	if len(results) != 1 {
		t.Fatalf("results=%d want 1", len(results))
	}
	result := results[0]
	if result.Error == "" || !strings.Contains(result.Error, "pipeline: generation failed") || result.Judge != nil {
		t.Fatalf("Mode B generation failure must be invalid and skip judge: %+v", result)
	}
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Fatalf("LLM calls=%d want 1 (permanent 400, judge skipped)", got)
	}
}

func TestRunOneRejectsModeBSingleDomainLengthOutput(t *testing.T) {
	var calls int32
	llmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{map[string]any{"message": map[string]any{"content": "partial answer"}, "finish_reason": "length"}},
		})
	}))
	defer llmSrv.Close()
	cfg := resilienceRunnerConfig(llmSrv.URL)
	runner, err := NewRunnerWithRun(cfg, resilienceToolServer(t).URL, "tok", t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	question := Question{ID: "q", Question: "规则是什么", ProjectDomain: json.RawMessage(`"proj-alpha"`), ExpectAction: "A0", GoldAnswer: "30 秒", Judging: "machine"}
	results := runner.Run(context.Background(), []Question{question}, RunConfig{Baseline: BaselineEnhanced, ClaimsMode: ClaimsModeB, Order: "grouped", Concurrency: 1})
	if len(results) != 1 {
		t.Fatalf("results=%d want 1", len(results))
	}
	result := results[0]
	if result.Error != "llm: output truncated (finish_reason=length)" || result.Judge != nil || result.FinishReason != "length" {
		t.Fatalf("Mode B non-empty length output must be invalid and skip judge: %+v", result)
	}
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Fatalf("LLM calls=%d want 1 (judge skipped)", got)
	}
}

func TestA1UpgradeFailureKeepsValidA1InBothArms(t *testing.T) {
	for _, tc := range []struct {
		name   string
		claims string
	}{
		{"Mode A", ClaimsModeA},
		{"Mode B single-domain", ClaimsModeB},
	} {
		t.Run(tc.name, func(t *testing.T) {
			question := Question{ID: "q", Question: "规则是什么", ProjectDomain: json.RawMessage(`"proj-alpha"`), ExpectAction: "A0", GoldAnswer: "30 秒", Judging: "machine"}
			var generationCalls int32
			llmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req struct {
					Messages []llm.Message `json:"messages"`
				}
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					t.Errorf("decode LLM request: %v", err)
				}
				sys := ""
				if len(req.Messages) > 0 {
					sys = req.Messages[0].Content
				}
				if strings.Contains(sys, "你是严格的问答评测裁判") {
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"facts":[],"correct":1,"double_sided":false,"abstained":false,"confidence":1.0,"summary":"ok"}`))
					return
				}
				if atomic.AddInt32(&generationCalls, 1) == 2 {
					w.WriteHeader(http.StatusBadRequest)
					_, _ = w.Write([]byte("upgrade failed"))
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"choices": []any{map[string]any{"message": map[string]any{"content": "A1 valid answer [r.md#~0]"}, "finish_reason": "stop"}},
				})
			}))
			defer llmSrv.Close()
			cfg := resilienceRunnerConfig(llmSrv.URL)
			runner, err := NewRunnerWithRun(cfg, newPromptVersionToolServer(t, question.Question).URL, "tok", t.TempDir(), "")
			if err != nil {
				t.Fatal(err)
			}
			results := runner.Run(context.Background(), []Question{question}, RunConfig{Baseline: BaselineEnhanced, ClaimsMode: tc.claims, Order: "grouped", Concurrency: 1})
			if len(results) != 1 {
				t.Fatalf("results=%d want 1", len(results))
			}
			result := results[0]
			if result.Error != "" || result.Action != "A1" || result.Judge == nil || !strings.Contains(result.Answer, "A1 valid answer") {
				t.Fatalf("%s must keep valid A1 on optional upgrade failure: %+v", tc.name, result)
			}
			if got := atomic.LoadInt32(&generationCalls); got != 2 {
				t.Fatalf("generation calls=%d want 2 (initial + failed upgrade)", got)
			}
		})
	}
}

func TestBenchInjectedPipelineRetriesModeBGeneration(t *testing.T) {
	var generationCalls int32
	llmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []llm.Message `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode LLM request: %v", err)
		}
		sys := ""
		if len(req.Messages) > 0 {
			sys = req.Messages[0].Content
		}
		if strings.Contains(sys, "你是严格的问答评测裁判") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"facts":[],"correct":1,"double_sided":false,"abstained":false,"confidence":1.0,"summary":"ok"}`))
			return
		}
		if atomic.AddInt32(&generationCalls, 1) == 1 {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{map[string]any{"message": map[string]any{"content": "answer [proj-alpha/rules.md#规则~0]"}, "finish_reason": "stop"}},
		})
	}))
	defer llmSrv.Close()
	cfg := resilienceRunnerConfig(llmSrv.URL)
	runner, err := NewRunnerWithRun(cfg, resilienceToolServer(t).URL, "tok", t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	question := Question{ID: "q", Question: "规则是什么", ProjectDomain: json.RawMessage(`"proj-alpha"`), ExpectAction: "A0", GoldAnswer: "30 秒", Judging: "machine"}
	results := runner.Run(context.Background(), []Question{question}, RunConfig{Baseline: BaselineEnhanced, ClaimsMode: ClaimsModeB, Order: "grouped", Concurrency: 1})
	if len(results) != 1 {
		t.Fatalf("results=%d want 1", len(results))
	}
	if results[0].Error != "" || results[0].Judge == nil {
		t.Fatalf("bench-injected pipeline retry failed: %+v", results[0])
	}
	if got := atomic.LoadInt32(&generationCalls); got != 2 {
		t.Fatalf("generation calls=%d want 2", got)
	}
}

func TestBenchInjectedPipelineRetriesNullDomainRoute(t *testing.T) {
	var calls int32
	llmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&calls, 1)
		w.Header().Set("Content-Type", "application/json")
		switch n {
		case 1:
			w.WriteHeader(http.StatusBadGateway)
			return
		case 2:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []any{map[string]any{"message": map[string]any{"content": `{"intent":"rule","project_id":"proj-alpha","confidence":0.0,"ambiguous_terms":[]}`}, "finish_reason": "stop"}},
			})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []any{map[string]any{"message": map[string]any{"content": `{"facts":[],"correct":1,"double_sided":false,"abstained":false,"confidence":1.0,"summary":"ok"}`}, "finish_reason": "stop"}},
			})
		}
	}))
	defer llmSrv.Close()
	cfg := resilienceRunnerConfig(llmSrv.URL)
	runner, err := NewRunnerWithRun(cfg, resilienceToolServer(t).URL, "tok", t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	question := Question{ID: "q", Question: "规则是什么", ProjectDomain: json.RawMessage(`null`), ExpectAction: "A2", GoldAnswer: "30 秒", Judging: "machine"}
	results := runner.Run(context.Background(), []Question{question}, RunConfig{Baseline: BaselineEnhanced, ClaimsMode: ClaimsModeB, Order: "grouped", Concurrency: 1})
	if len(results) != 1 {
		t.Fatalf("results=%d want 1", len(results))
	}
	if results[0].Error != "" || results[0].Action != "A2" || results[0].Judge == nil {
		t.Fatalf("null-domain route retry failed: %+v", results[0])
	}
	if got := atomic.LoadInt32(&calls); got != 3 {
		t.Fatalf("LLM calls=%d want 3 (route 502 + route success + judge)", got)
	}
}

func TestRunOneFailsClosedOnIncompleteSSE(t *testing.T) {
	var calls int32
	llmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"partial\",\"reasoning_content\":\"why\"},\"finish_reason\":\"stop\"}]}\n\n"))
	}))
	defer llmSrv.Close()
	cfg := resilienceRunnerConfig(llmSrv.URL)
	cfg.LLM.Stream = true
	runner, err := NewRunnerWithRun(cfg, "http://unused", "", t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	question := Question{ID: "q", Question: "question", ExpectAction: "A0", GoldAnswer: "gold", Judging: "machine"}
	results := runner.Run(context.Background(), []Question{question}, RunConfig{
		Baseline: BaselineBare, ClaimsMode: ClaimsModeA, Order: "grouped", Concurrency: 1,
	})
	if len(results) != 1 {
		t.Fatalf("results=%d want 1", len(results))
	}
	result := results[0]
	if result.Error == "" || !strings.Contains(result.Error, "incomplete SSE") || result.Judge != nil {
		t.Fatalf("incomplete SSE must fail closed before judge: %+v", result)
	}
	if result.Answer != "" || result.SawDone || result.ContentChars != 7 || result.ReasoningChars != 3 || result.CloseReason != "eof_without_done" {
		t.Fatalf("unexpected incomplete result diagnostics: %+v", result)
	}
	if got := atomic.LoadInt32(&calls); got != 2 {
		t.Fatalf("LLM calls=%d want 2 (one transient retry)", got)
	}
	raw, err := os.ReadFile(runner.traces.Path(result.TraceID))
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		var rec struct {
			Kind   string         `json:"kind"`
			Fields map[string]any `json:"fields"`
		}
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatal(err)
		}
		if rec.Kind != "turn_error" {
			continue
		}
		found = true
		if rec.Fields["saw_done"] != false || rec.Fields["content_chars"] != float64(7) ||
			rec.Fields["reasoning_chars"] != float64(3) || rec.Fields["close_reason"] != "eof_without_done" {
			t.Fatalf("turn_error missing partial diagnostics: %+v", rec.Fields)
		}
	}
	if !found {
		t.Fatal("turn_error trace event missing")
	}
}

func TestGenerateTraceIncludesLLMCloseDiagnostics(t *testing.T) {
	const answer = "30 秒 [proj-alpha/rules.md#规则~0]"
	llmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []llm.Message `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode LLM request: %v", err)
			return
		}
		content := answer
		reasoning := "推理"
		if len(req.Messages) > 0 && strings.Contains(req.Messages[0].Content, "你是严格的问答评测裁判") {
			content = `{"facts":[],"correct":1,"double_sided":false,"abstained":false,"confidence":1.0,"summary":"ok"}`
			reasoning = ""
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{map[string]any{"message": map[string]any{
				"content": content, "reasoning_content": reasoning,
			}, "finish_reason": "stop"}},
			"usage": map[string]any{"prompt_tokens": 3, "completion_tokens": 2, "total_tokens": 5},
		})
	}))
	defer llmSrv.Close()

	runner, err := NewRunnerWithRun(resilienceRunnerConfig(llmSrv.URL), resilienceToolServer(t).URL, "tok", t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	question := Question{ID: "q", Question: "规则是什么", ProjectDomain: json.RawMessage(`"proj-alpha"`), ExpectAction: "A0", GoldAnswer: "30 秒", Judging: "machine"}
	wantContentChars := float64(len([]rune(answer)))
	for _, baseline := range []string{BaselineBare, BaselineNaive, BaselineEnhanced} {
		t.Run(baseline, func(t *testing.T) {
			results := runner.Run(context.Background(), []Question{question}, RunConfig{
				Baseline: baseline, ClaimsMode: ClaimsModeA, Order: "grouped", Concurrency: 1,
			})
			if len(results) != 1 || results[0].Error != "" {
				t.Fatalf("unexpected run result: %+v", results)
			}
			encoded, err := json.Marshal(results[0])
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(encoded), `"saw_done":false`) || !strings.Contains(string(encoded), `"close_reason":"non_stream"`) {
				t.Fatalf("Result JSONL missing LLM diagnostics: %s", encoded)
			}
			raw, err := os.ReadFile(runner.traces.Path(results[0].TraceID))
			if err != nil {
				t.Fatal(err)
			}
			found := false
			for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
				var rec struct {
					Kind   string         `json:"kind"`
					Fields map[string]any `json:"fields"`
				}
				if err := json.Unmarshal([]byte(line), &rec); err != nil {
					t.Fatal(err)
				}
				if rec.Kind != "generate" {
					continue
				}
				found = true
				if rec.Fields["saw_done"] != false || rec.Fields["content_chars"] != wantContentChars ||
					rec.Fields["reasoning_chars"] != float64(2) || rec.Fields["close_reason"] != "non_stream" {
					t.Fatalf("generate trace missing LLM diagnostics: %+v", rec.Fields)
				}
			}
			if !found {
				t.Fatal("generate trace event missing")
			}
		})
	}
}

func resilienceRunnerConfig(baseURL string) *config.Config {
	return &config.Config{
		LLM:       config.LLMConfig{BaseURL: baseURL, Model: "test-model", MaxTokens: 128},
		Retrieval: config.RetrievalConfig{TopK: 20, MinSim: 0.55},
		Credit: config.CreditConfig{
			ContextBudget: 6,
			Bands:         config.BandConfig{Answer: 0.75, Caveat: 0.50, Clarify: 0.30},
			Attribution:   config.AttributionConfig{InferenceMin: 0.80},
		},
		Prompt: config.PromptConfig{GenVersion: "gen-v2"},
	}
}

func resilienceToolServer(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/projects", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode([]model.ProjectView{{ID: "proj-alpha", Name: "Alpha"}})
	})
	mux.HandleFunc("POST /v1/retrieve", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(model.RetrieveResponse{Hits: []model.Hit{{
			ChunkID: "c1", EntryIDs: []string{"e1"}, Text: "正式规则：超时 30 秒", Sim: 0.95,
			Meta: model.HitMeta{
				Status: model.StatusActive, SourceType: model.SourceFormal, Scope: "project:proj-alpha",
				AnchorState: model.AnchorResolved, Version: 1, SourceRef: "proj-alpha/rules.md#规则~0",
				ProjectID: "proj-alpha", Qualified: true,
			},
		}}})
	})
	mux.HandleFunc("POST /v1/resolve", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(model.ResolveResponse{State: model.AnchorResolved})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}
