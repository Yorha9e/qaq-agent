package bench

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/Yorha9e/qaq-agent/internal/config"
	"github.com/Yorha9e/qaq-agent/internal/llm"
	"github.com/Yorha9e/qaq-agent/internal/model"
	"github.com/Yorha9e/qaq-agent/internal/prompt"
)

// TestNonEnhancedBaselinesRecordPromptVersionNone 锁定 F2：
// bare-llm / naive-rag 不走版本化生成 prompt，结果行必须写 "none"
// （不得写配置里的 gen 版本），且与 trace 的 prompt_version 一致；
// enhanced 写实际使用的 gen 版本。
func TestNonEnhancedBaselinesRecordPromptVersionNone(t *testing.T) {
	question := Question{
		ID: "q-f2", Question: "接口超时是多少", ProjectDomain: json.RawMessage(`"proj-alpha"`),
		ExpectAction: "A0", GoldAnswer: "30 秒", Judging: "machine",
	}
	cases := []struct {
		baseline string
		want     string
	}{
		{BaselineBare, prompt.VersionNone},
		{BaselineNaive, prompt.VersionNone},
		{BaselineEnhanced, prompt.VersionGenV3},
	}
	for _, tc := range cases {
		t.Run(tc.baseline, func(t *testing.T) {
			toolSrv := promptVersionNoneToolServer(t, question.Question)
			llmSrv := promptVersionNoneLLMServer(t)
			cfg := &config.Config{
				LLM:       config.LLMConfig{BaseURL: llmSrv.URL, Model: "test-model", MaxTokens: 1024},
				Retrieval: config.RetrievalConfig{TopK: 20, MinSim: 0.55},
				Credit:    config.CreditConfig{ContextBudget: 6},
				Prompt:    config.PromptConfig{GenVersion: prompt.VersionGenV3},
			}
			runner, err := NewRunnerWithRun(cfg, toolSrv.URL, "tok", t.TempDir(), "")
			if err != nil {
				t.Fatal(err)
			}
			results := runner.Run(context.Background(), []Question{question}, RunConfig{
				Baseline: tc.baseline, ClaimsMode: ClaimsModeA, Order: "grouped", Concurrency: 1,
			})
			if len(results) != 1 {
				t.Fatalf("应返回 1 条结果，得 %d", len(results))
			}
			res := results[0]
			if res.Error != "" {
				t.Fatalf("%s 运行失败: %s", tc.baseline, res.Error)
			}
			if res.PromptVersion != tc.want {
				t.Fatalf("%s 的 Result.prompt_version=%q, want %q", tc.baseline, res.PromptVersion, tc.want)
			}
			// 行与 trace 必须一致（trace 是行的运行时真相）。
			raw, err := os.ReadFile(runner.traces.Path(res.TraceID))
			if err != nil {
				t.Fatal(err)
			}
			var sawStart bool
			for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
				var rec struct {
					Kind   string         `json:"kind"`
					Fields map[string]any `json:"fields"`
				}
				if err := json.Unmarshal([]byte(line), &rec); err != nil {
					t.Fatal(err)
				}
				if rec.Kind != "turn_start" {
					continue
				}
				sawStart = true
				if rec.Fields["prompt_version"] != tc.want {
					t.Fatalf("%s 的 turn_start.prompt_version=%v, want %q", tc.baseline, rec.Fields["prompt_version"], tc.want)
				}
				versions, ok := rec.Fields["prompt_versions"].(map[string]any)
				if !ok || versions["gen"] != tc.want {
					t.Fatalf("%s 的 turn_start.prompt_versions.gen=%v, want %q", tc.baseline, versions["gen"], tc.want)
				}
			}
			if !sawStart {
				t.Fatal("trace 缺 turn_start")
			}
		})
	}
}

// TestBareNaiveDoNotClaimGenVersion 单独钉住 F2 的核心：
// 配置了 gen-v3 时，bare-llm / naive-rag 的结果行仍不得写 gen-v3。
func TestBareNaiveDoNotClaimGenVersion(t *testing.T) {
	runner := &Runner{cfg: &config.Config{Prompt: config.PromptConfig{GenVersion: prompt.VersionGenV3}}}
	for _, baseline := range []string{BaselineBare, BaselineNaive} {
		if got := runner.rowPromptVersion(baseline); got != prompt.VersionNone {
			t.Fatalf("%s 的 prompt_version=%q, want %q", baseline, got, prompt.VersionNone)
		}
		if strings.Contains(runner.rowPromptVersion(baseline), "gen-v") {
			t.Fatalf("%s 不得声称使用 gen 版本", baseline)
		}
	}
	if got := runner.rowPromptVersion(BaselineEnhanced); got != prompt.VersionGenV3 {
		t.Fatalf("enhanced 的 prompt_version=%q, want %q", got, prompt.VersionGenV3)
	}
}

func promptVersionNoneToolServer(t *testing.T, initialQuery string) *httptest.Server {
	t.Helper()
	meeting := model.Hit{
		ChunkID: "c-e1", EntryIDs: []string{"e1"}, Text: "会议结论：超时 30 秒", Sim: 0.9,
		Meta: model.HitMeta{
			Status: model.StatusActive, SourceType: model.SourceMeeting, Scope: model.ScopeGlobal,
			AnchorState: model.AnchorResolved, Version: 1, SourceRef: "r.md#~0", Qualified: true,
		},
	}
	formal := model.Hit{
		ChunkID: "c-e2", EntryIDs: []string{"e2"}, Text: "正式规则：超时 30 秒", Sim: 0.95,
		Meta: model.HitMeta{
			Status: model.StatusActive, SourceType: model.SourceFormal, Scope: "project:proj-alpha",
			AnchorState: model.AnchorResolved, Version: 2, SourceRef: "r.md#~0", Qualified: true,
		},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/projects", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode([]model.ProjectView{{ID: "proj-alpha", Name: "Alpha"}})
	})
	mux.HandleFunc("POST /v1/retrieve", func(w http.ResponseWriter, r *http.Request) {
		var req model.RetrieveRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("解码 retrieve 请求失败: %v", err)
		}
		hits := []model.Hit{meeting}
		if req.Query != initialQuery {
			hits = []model.Hit{formal}
		}
		_ = json.NewEncoder(w).Encode(model.RetrieveResponse{Hits: hits})
	})
	mux.HandleFunc("POST /v1/resolve", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(model.ResolveResponse{State: model.AnchorResolved})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func promptVersionNoneLLMServer(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []llm.Message `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("解码 LLM 请求失败: %v", err)
		}
		content := "超时为 30 秒 [r.md#~0]"
		if len(req.Messages) > 0 && strings.Contains(req.Messages[0].Content, "你是严格的问答评测裁判") {
			content = `{"facts":[],"correct":1,"double_sided":false,"abstained":false,"confidence":1.0,"summary":"ok"}`
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{map[string]any{
				"message":       map[string]any{"content": content},
				"finish_reason": "stop",
			}},
			"usage": map[string]any{"prompt_tokens": 100, "completion_tokens": 20, "total_tokens": 120},
		})
	}))
	t.Cleanup(srv.Close)
	return srv
}
