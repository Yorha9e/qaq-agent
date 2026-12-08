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

func TestRunnerPromptVersionDefaultAndFailClosed(t *testing.T) {
	for _, tc := range []struct{ configured, want string }{
		{configured: "", want: prompt.VersionGen},
		{configured: prompt.VersionGen, want: prompt.VersionGen},
		{configured: prompt.VersionGenV3, want: prompt.VersionGenV3},
		{configured: prompt.VersionGenV4, want: prompt.VersionGenV4},
	} {
		if got := (&Runner{cfg: &config.Config{Prompt: config.PromptConfig{GenVersion: tc.configured}}}).genVersion(); got != tc.want {
			t.Fatalf("runner gen_version=%q: want %q got %q", tc.configured, tc.want, got)
		}
	}
	cfg := &config.Config{Prompt: config.PromptConfig{GenVersion: "gen-v5"}}
	if _, err := NewRunnerWithRun(cfg, "http://unused", "", t.TempDir(), ""); err == nil || !strings.Contains(err.Error(), "gen_version") {
		t.Fatalf("runner 非法 prompt 版本必须 fail-closed，得 err=%v", err)
	}
}

// TestEnhancedModesUseSelectedPromptVersion 覆盖 Mode A、Mode B 单域与 Mode B 多域：
// 首次 A1 生成和补检索升级 A0 重生成都必须使用所选 gen-v3/gen-v4，Result/trace 记录实际版本。
func TestEnhancedModesUseSelectedPromptVersion(t *testing.T) {
	cases := []struct {
		name, claims string
		domain       string
	}{
		{name: "Mode A", claims: ClaimsModeA, domain: `"proj-alpha"`},
		{name: "Mode B 单域", claims: ClaimsModeB, domain: `"proj-alpha"`},
		{name: "Mode B 多域", claims: ClaimsModeB, domain: `["proj-alpha","proj-beta"]`},
	}
	for _, tc := range cases {
		for _, version := range []string{prompt.VersionGenV3, prompt.VersionGenV4} {
			t.Run(tc.name+"/"+version, func(t *testing.T) {
				question := Question{
					ID: "q-version", Question: "接口超时是多少", ProjectDomain: json.RawMessage(tc.domain),
					ExpectAction: "A0", GoldAnswer: "30 秒", Judging: "machine",
				}
				toolSrv := newPromptVersionToolServer(t, question.Question)
				systems := make(chan string, 16)
				llmSrv := newPromptVersionLLMServer(t, systems)

				cfg := &config.Config{
					LLM:       config.LLMConfig{BaseURL: llmSrv.URL, Model: "test-model", MaxTokens: 1024},
					Retrieval: config.RetrievalConfig{TopK: 20, MinSim: 0.55},
					Credit:    config.CreditConfig{ContextBudget: 6},
					Prompt:    config.PromptConfig{GenVersion: version},
				}
				runner, err := NewRunnerWithRun(cfg, toolSrv.URL, "tok", t.TempDir(), "")
				if err != nil {
					t.Fatal(err)
				}
				results := runner.Run(context.Background(), []Question{question}, RunConfig{
					Baseline: BaselineEnhanced, ClaimsMode: tc.claims, Order: "grouped", Concurrency: 1,
				})
				if len(results) != 1 {
					t.Fatalf("应返回 1 条结果，得 %d", len(results))
				}
				res := results[0]
				if res.Error != "" {
					t.Fatalf("enhanced 运行失败: %s", res.Error)
				}
				if res.Action != "A0" {
					t.Fatalf("补检索后应升级 A0，得 %s（credit=%.3f）", res.Action, res.AnswerCredit)
				}
				if res.PromptVersion != version {
					t.Fatalf("Result.prompt_version: want %q got %q", version, res.PromptVersion)
				}
				if len(systems) != 2 {
					t.Fatalf("A1 首次生成与升级重生成应共 2 次，得 %d", len(systems))
				}
				for i := 0; i < 2; i++ {
					sys := <-systems
					switch version {
					case prompt.VersionGenV3:
						if !strings.Contains(sys, "①证据核对") || strings.Contains(sys, "输出：先结论后依据") {
							t.Fatalf("第 %d 次生成未使用 gen-v3: %s", i+1, sys)
						}
					case prompt.VersionGenV4:
						if !strings.Contains(sys, "断言—证据边界：") || strings.Contains(sys, "①证据核对") || !strings.Contains(sys, "输出：先结论后依据") {
							t.Fatalf("第 %d 次生成未使用 gen-v4: %s", i+1, sys)
						}
					}
				}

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
					versions, ok := rec.Fields["prompt_versions"].(map[string]any)
					if rec.Fields["prompt_version"] != version || !ok || versions["gen"] != version {
						t.Fatalf("turn_start 未记录实际 %s: %+v", version, rec.Fields)
					}
				}
				if !sawStart {
					t.Fatal("trace 缺 turn_start")
				}
				encoded, err := json.Marshal(res)
				if err != nil {
					t.Fatal(err)
				}
				if !strings.Contains(string(encoded), `"prompt_version":"`+version+`"`) {
					t.Fatalf("Result JSON 缺 prompt_version %q: %s", version, encoded)
				}
			})
		}
	}
}

func newPromptVersionToolServer(t *testing.T, initialQuery string) *httptest.Server {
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
		_ = json.NewEncoder(w).Encode([]model.ProjectView{{ID: "proj-alpha", Name: "Alpha"}, {ID: "proj-beta", Name: "Beta"}})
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

func newPromptVersionLLMServer(t *testing.T, systems chan<- string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []llm.Message `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("解码 LLM 请求失败: %v", err)
		}
		content := "超时为 30 秒 [r.md#~0]"
		if len(req.Messages) > 0 {
			sys := req.Messages[0].Content
			if strings.Contains(sys, "你是知识问答 harness 的答题组件") {
				systems <- sys
			} else {
				content = `{"facts":[],"correct":1,"double_sided":false,"abstained":false,"confidence":1.0,"summary":"ok"}`
			}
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
