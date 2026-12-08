package bench

import (
	"context"
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/Yorha9e/qaq-agent/internal/config"
	"github.com/Yorha9e/qaq-agent/internal/model"
	"github.com/Yorha9e/qaq-agent/internal/prompt"
)

func TestRunnerL4FormatDefaultAndFailClosed(t *testing.T) {
	runner := &Runner{cfg: &config.Config{}}
	if got := runner.l4Format(); got != prompt.L4FormatBaseline {
		t.Fatalf("runner l4_format 缺省=%q, want baseline", got)
	}
	if got := runner.rowL4Format(BaselineBare); got != prompt.VersionNone {
		t.Fatalf("bare l4_format=%q, want none", got)
	}
	if got := runner.rowL4Format(BaselineNaive); got != prompt.VersionNone {
		t.Fatalf("naive l4_format=%q, want none", got)
	}
	cfg := &config.Config{Prompt: config.PromptConfig{L4Format: "invalid"}}
	if _, err := NewRunnerWithRun(cfg, "http://unused", "", t.TempDir(), ""); err == nil || !strings.Contains(err.Error(), "l4_format") {
		t.Fatalf("runner 非法 l4_format 必须 fail-closed, got err=%v", err)
	}
}

func TestBenchL4FormatsPreserveEvidenceAcrossModes(t *testing.T) {
	hits := []model.Hit{
		evidenceOrderBenchHit("beta/doc.md#~0", "proj-beta", "project:proj-beta", 0.95, "e1"),
		evidenceOrderBenchHit("global/doc.md#~0", "", model.ScopeGlobal, 0.90, "e2"),
		evidenceOrderBenchHit("alpha/doc.md#~0", "proj-alpha", "project:proj-alpha", 0.85, "e3"),
	}
	cases := []struct {
		name, claims, domain string
	}{
		{name: "Mode A", claims: ClaimsModeA, domain: `"proj-alpha"`},
		{name: "Mode B multi", claims: ClaimsModeB, domain: `["proj-alpha","proj-beta"]`},
		{name: "Mode B single", claims: ClaimsModeB, domain: `"proj-alpha"`},
	}
	formats := []string{prompt.L4FormatBaseline, prompt.L4FormatMetaHeader, prompt.L4FormatMetaRole}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			question := Question{ID: "q-l4", Question: "规则是什么", ProjectDomain: json.RawMessage(tc.domain), ExpectAction: "A0", GoldAnswer: "规则", Judging: "machine"}
			var baseline Result
			var baselinePromptRefs []string
			for i, format := range formats {
				toolSrv := newEvidenceOrderBenchToolServer(t, hits)
				users := make(chan string, 8)
				llmSrv := newEvidenceOrderBenchLLMServer(t, users)
				cfg := &config.Config{
					LLM:       config.LLMConfig{BaseURL: llmSrv.URL, Model: "test-model", MaxTokens: 1024},
					Retrieval: config.RetrievalConfig{TopK: 20, MinSim: 0.55},
					Credit:    config.CreditConfig{ContextBudget: 6},
					Prompt:    config.PromptConfig{GenVersion: prompt.VersionGen, L4Format: format},
				}
				runner, err := NewRunnerWithRun(cfg, toolSrv.URL, "tok", t.TempDir(), "")
				if err != nil {
					t.Fatal(err)
				}
				results := runner.Run(context.Background(), []Question{question}, RunConfig{Baseline: BaselineEnhanced, ClaimsMode: tc.claims, Order: "grouped", Concurrency: 1})
				if len(results) != 1 || results[0].Error != "" {
					t.Fatalf("%s/%s 运行失败: %+v", tc.name, format, results)
				}
				res := results[0]
				if res.Action != "A0" || res.L4Format != format {
					t.Fatalf("%s/%s action/l4_format=%s/%q", tc.name, format, res.Action, res.L4Format)
				}
				if len(users) != 1 {
					t.Fatalf("%s/%s 生成调用数=%d, want 1", tc.name, format, len(users))
				}
				user := <-users
				promptRefs := benchL4PromptSourceRefs(user)
				if !reflect.DeepEqual(promptRefs, res.EvidenceRefs) {
					t.Fatalf("%s/%s prompt 证据顺序改变: prompt=%v evidence=%v", tc.name, format, promptRefs, res.EvidenceRefs)
				}
				if format == prompt.L4FormatBaseline && strings.Contains(user, "SourceRef: ") {
					t.Fatalf("baseline 不得渲染 meta header: %s", user)
				}
				if format != prompt.L4FormatBaseline && !strings.Contains(user, "SourceRef: ") {
					t.Fatalf("%s 缺 SourceRef header: %s", format, user)
				}
				if format == prompt.L4FormatMetaRole && !strings.Contains(user, "role: CURRENT") {
					t.Fatalf("meta_role 缺角色标签: %s", user)
				}
				assertBenchL4Trace(t, runner.traces.Path(res.TraceID), format)
				if i == 0 {
					baseline, baselinePromptRefs = res, promptRefs
					continue
				}
				if res.Action != baseline.Action || res.AnswerCredit != baseline.AnswerCredit ||
					!reflect.DeepEqual(res.EvidenceRefs, baseline.EvidenceRefs) || !reflect.DeepEqual(res.Citations, baseline.Citations) ||
					!reflect.DeepEqual(promptRefs, baselinePromptRefs) {
					t.Fatalf("%s/%s 改变动作/信用/证据/引用/SourceRef 顺序:\nbase=%+v\n%s=%+v", tc.name, format, baseline, format, res)
				}
			}
		})
	}
}

func TestBenchA1UpgradePassesL4FormatToBothGenerations(t *testing.T) {
	initialQuery := "规则是什么"
	first := []model.Hit{evidenceOrderBenchHit("r.md#~0", "", model.ScopeGlobal, 0.9, "e1")}
	first[0].Meta.SourceType = model.SourceMeeting
	second := []model.Hit{
		evidenceOrderBenchHit("beta/doc.md#~0", "proj-beta", "project:proj-beta", 0.95, "e2"),
		evidenceOrderBenchHit("global/doc.md#~0", "", model.ScopeGlobal, 0.90, "e3"),
		evidenceOrderBenchHit("alpha/doc.md#~0", "proj-alpha", "project:proj-alpha", 0.85, "e4"),
	}
	toolSrv := newEvidenceOrderBenchSequenceToolServer(t, initialQuery, first, second)
	users := make(chan string, 8)
	llmSrv := newEvidenceOrderBenchLLMServer(t, users)
	cfg := &config.Config{
		LLM:       config.LLMConfig{BaseURL: llmSrv.URL, Model: "test-model", MaxTokens: 1024},
		Retrieval: config.RetrievalConfig{TopK: 20, MinSim: 0.55},
		Credit:    config.CreditConfig{ContextBudget: 6},
		Prompt:    config.PromptConfig{GenVersion: prompt.VersionGen, L4Format: prompt.L4FormatMetaRole},
	}
	runner, err := NewRunnerWithRun(cfg, toolSrv.URL, "tok", t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	question := Question{ID: "q-a1-l4", Question: initialQuery, ProjectDomain: json.RawMessage(`"proj-alpha"`), ExpectAction: "A0", GoldAnswer: "规则", Judging: "machine"}
	results := runner.Run(context.Background(), []Question{question}, RunConfig{Baseline: BaselineEnhanced, ClaimsMode: ClaimsModeA, Order: "grouped", Concurrency: 1})
	if len(results) != 1 || results[0].Error != "" {
		t.Fatalf("A1 升级运行失败: %+v", results)
	}
	res := results[0]
	if res.Action != "A0" || res.L4Format != prompt.L4FormatMetaRole {
		t.Fatalf("A1 升级结果错误: action=%s l4_format=%q", res.Action, res.L4Format)
	}
	if len(users) != 2 {
		t.Fatalf("A1 首次生成与升级重生成应共 2 次, got %d", len(users))
	}
	for i := 0; i < 2; i++ {
		user := <-users
		if !strings.Contains(user, "SourceRef: ") || !strings.Contains(user, "role: CURRENT") {
			t.Fatalf("第 %d 次生成未传递 meta_role: %s", i+1, user)
		}
	}
	assertBenchL4Trace(t, runner.traces.Path(res.TraceID), prompt.L4FormatMetaRole)
}

func TestNonEnhancedRowsAndTracesUseNoneL4Format(t *testing.T) {
	question := Question{ID: "q-none-l4", Question: "接口超时是多少", ProjectDomain: json.RawMessage(`"proj-alpha"`), ExpectAction: "A0", GoldAnswer: "30 秒", Judging: "machine"}
	for _, baseline := range []string{BaselineBare, BaselineNaive} {
		t.Run(baseline, func(t *testing.T) {
			toolSrv := promptVersionNoneToolServer(t, question.Question)
			llmSrv := promptVersionNoneLLMServer(t)
			cfg := &config.Config{
				LLM:       config.LLMConfig{BaseURL: llmSrv.URL, Model: "test-model", MaxTokens: 1024},
				Retrieval: config.RetrievalConfig{TopK: 20, MinSim: 0.55},
				Credit:    config.CreditConfig{ContextBudget: 6},
				Prompt:    config.PromptConfig{GenVersion: prompt.VersionGenV3, L4Format: prompt.L4FormatMetaRole},
			}
			runner, err := NewRunnerWithRun(cfg, toolSrv.URL, "tok", t.TempDir(), "")
			if err != nil {
				t.Fatal(err)
			}
			results := runner.Run(context.Background(), []Question{question}, RunConfig{Baseline: baseline, ClaimsMode: ClaimsModeA, Order: "grouped", Concurrency: 1})
			if len(results) != 1 || results[0].Error != "" {
				t.Fatalf("%s 运行失败: %+v", baseline, results)
			}
			res := results[0]
			if res.L4Format != prompt.VersionNone {
				t.Fatalf("%s Result.l4_format=%q, want none", baseline, res.L4Format)
			}
			assertBenchL4Trace(t, runner.traces.Path(res.TraceID), prompt.VersionNone)
		})
	}
}

func TestResultL4FormatJSON(t *testing.T) {
	empty, err := json.Marshal(Result{})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(empty), "l4_format") {
		t.Fatalf("旧归档空值不应被写成 baseline: %s", empty)
	}
	encoded, err := json.Marshal(Result{L4Format: prompt.L4FormatMetaHeader})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(encoded), `"l4_format":"meta_header"`) {
		t.Fatalf("Result JSON 缺 l4_format: %s", encoded)
	}
}

func benchL4PromptSourceRefs(user string) []string {
	var refs []string
	for _, line := range strings.Split(user, "\n") {
		_, rest, ok := strings.Cut(line, ". ")
		if !ok || rest == "" || line[0] < '0' || line[0] > '9' {
			continue
		}
		if strings.HasPrefix(rest, "SourceRef: ") {
			refs = append(refs, strings.TrimPrefix(rest, "SourceRef: "))
			continue
		}
		ref, _, ok := strings.Cut(rest, " | ")
		if ok {
			refs = append(refs, ref)
		}
	}
	return refs
}

func assertBenchL4Trace(t *testing.T, path, want string) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var sawStart, sawEnd bool
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		var rec struct {
			Kind   string         `json:"kind"`
			Fields map[string]any `json:"fields"`
		}
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatal(err)
		}
		if rec.Kind != "turn_start" && rec.Kind != "turn_end" {
			continue
		}
		if rec.Fields["l4_format"] != want {
			t.Fatalf("%s.l4_format=%v, want %q", rec.Kind, rec.Fields["l4_format"], want)
		}
		if rec.Kind == "turn_start" {
			sawStart = true
		} else {
			sawEnd = true
		}
	}
	if !sawStart || !sawEnd {
		t.Fatalf("trace 缺 turn_start/turn_end: start=%v end=%v", sawStart, sawEnd)
	}
}
