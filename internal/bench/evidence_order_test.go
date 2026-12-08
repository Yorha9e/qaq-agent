package bench

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/Yorha9e/qaq-agent/internal/config"
	"github.com/Yorha9e/qaq-agent/internal/llm"
	"github.com/Yorha9e/qaq-agent/internal/model"
	"github.com/Yorha9e/qaq-agent/internal/prompt"
)

func TestEvidenceAndPromptsPopulatesOrderingMetadata(t *testing.T) {
	first := model.Hit{Meta: model.HitMeta{SourceRef: "beta/doc.md#~0", Status: model.StatusActive, SourceType: model.SourceFormal, Scope: "project:proj-beta", Conflict: true}}
	second := model.Hit{Meta: model.HitMeta{SourceRef: "alpha/doc.md#~0", Status: model.StatusPending, SourceType: model.SourceFormal, Scope: "project:proj-alpha"}}
	asmt := globalAsmt{scored: []globalScored{
		{hit: first, fuse: 0.91},
		{hit: second, fuse: 0.82},
	}}
	ev, prompts := evidenceAndPrompts(asmt)
	if len(ev) != 2 || ev[0].SourceRef != first.Meta.SourceRef || ev[1].SourceRef != second.Meta.SourceRef {
		t.Fatalf("引用抽取视图顺序被改变: %+v", ev)
	}
	if prompts[0].ProjectID != "proj-beta" || !prompts[0].Conflict || prompts[0].Fuse != 0.91 || prompts[0].OriginalIndex != 0 {
		t.Fatalf("首条 prompt 元数据错误: %+v", prompts[0])
	}
	if prompts[1].ProjectID != "proj-alpha" || prompts[1].Conflict || prompts[1].Fuse != 0.82 || prompts[1].OriginalIndex != 1 {
		t.Fatalf("第二条 prompt 元数据错误: %+v", prompts[1])
	}
	asmt.scored[0].fuse = 0.912345
	signals := globalSignals(asmt, nil)
	if len(signals.Evidence) != 2 || signals.Evidence[0].FuseRaw != 0.912345 {
		t.Fatalf("EvidenceSignal 缺 raw fuse: %+v", signals.Evidence)
	}
	fields := retrieveFields(asmt, false)
	hits, _ := fields["hits"].([]map[string]any)
	if len(hits) != 2 || hits[0]["fuse_raw"] != 0.912345 || hits[0]["fuse"] != 0.912 {
		t.Fatalf("retrieve trace 缺 raw/rounded fuse: %+v", hits)
	}
}

func TestEnhancedModesEvidenceOrderSelectedAndRecorded(t *testing.T) {
	hits := []model.Hit{
		evidenceOrderBenchHit("beta/doc.md#~0", "proj-beta", "project:proj-beta", 0.95, "e1"),
		evidenceOrderBenchHit("global/doc.md#~0", "", model.ScopeGlobal, 0.90, "e2"),
		evidenceOrderBenchHit("alpha/doc.md#~0", "proj-alpha", "project:proj-alpha", 0.85, "e3"),
	}
	cases := []struct {
		name, claims, domain, configured, want string
		reordered                              bool
	}{
		{name: "Mode A/domain", claims: ClaimsModeA, domain: `"proj-alpha"`, configured: prompt.EvidenceOrderDomainGrouped, want: prompt.EvidenceOrderDomainGrouped, reordered: true},
		{name: "Mode B multi/domain", claims: ClaimsModeB, domain: `["proj-alpha","proj-beta"]`, configured: prompt.EvidenceOrderDomainGrouped, want: prompt.EvidenceOrderDomainGrouped, reordered: true},
		{name: "Mode B single/domain", claims: ClaimsModeB, domain: `"proj-alpha"`, configured: prompt.EvidenceOrderDomainGrouped, want: prompt.EvidenceOrderDomainGrouped, reordered: true},
		{name: "Mode A/default", claims: ClaimsModeA, domain: `"proj-alpha"`, configured: "", want: prompt.EvidenceOrderFuseDesc},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			question := Question{
				ID: "q-order", Question: "规则是什么", ProjectDomain: json.RawMessage(tc.domain),
				ExpectAction: "A0", GoldAnswer: "规则", Judging: "machine",
			}
			toolSrv := newEvidenceOrderBenchToolServer(t, hits)
			users := make(chan string, 8)
			llmSrv := newEvidenceOrderBenchLLMServer(t, users)
			cfg := &config.Config{
				LLM:       config.LLMConfig{BaseURL: llmSrv.URL, Model: "test-model", MaxTokens: 1024},
				Retrieval: config.RetrievalConfig{TopK: 20, MinSim: 0.55},
				Credit:    config.CreditConfig{ContextBudget: 6},
				Prompt:    config.PromptConfig{GenVersion: prompt.VersionGen, EvidenceOrder: tc.configured},
			}
			runner, err := NewRunnerWithRun(cfg, toolSrv.URL, "tok", t.TempDir(), "")
			if err != nil {
				t.Fatal(err)
			}
			results := runner.Run(context.Background(), []Question{question}, RunConfig{
				Baseline: BaselineEnhanced, ClaimsMode: tc.claims, Order: "grouped", Concurrency: 1,
			})
			if len(results) != 1 || results[0].Error != "" {
				t.Fatalf("enhanced 运行失败: %+v", results)
			}
			res := results[0]
			if res.EvidenceOrder != tc.want || !res.OrderApplied {
				t.Fatalf("EvidenceOrder=%q OrderApplied=%v, want %q/true", res.EvidenceOrder, res.OrderApplied, tc.want)
			}
			if len(users) == 0 {
				t.Fatal("未捕获生成 prompt")
			}
			var user string
			for len(users) > 0 {
				user = <-users
			}
			promptRefs := benchPromptEvidenceRefs(user)
			if !sameBenchStringMultiset(promptRefs, res.EvidenceRefs) {
				t.Fatalf("prompt 证据集合改变: prompt=%v evidence=%v", promptRefs, res.EvidenceRefs)
			}
			if res.Signals != nil {
				signalRefs := make([]string, 0, len(res.Signals.Evidence))
				for _, e := range res.Signals.Evidence {
					signalRefs = append(signalRefs, e.SourceRef)
					if e.FuseRaw == 0 {
						t.Fatalf("EvidenceSignal 缺 raw fuse: %+v", e)
					}
				}
				if !reflect.DeepEqual(signalRefs, res.EvidenceRefs) {
					t.Fatalf("Result.EvidenceRefs 必须保持 fuse 顺序: signals=%v refs=%v", signalRefs, res.EvidenceRefs)
				}
			}
			if tc.reordered {
				if len(promptRefs) == 0 || promptRefs[0] != "alpha/doc.md#~0" {
					t.Fatalf("domain_grouped 主项目未优先: %v", promptRefs)
				}
				if res.OrderDiffCount == 0 || len(res.PositionChangedRefs) != res.OrderDiffCount {
					t.Fatalf("diff 记录错误: count=%d refs=%v", res.OrderDiffCount, res.PositionChangedRefs)
				}
			} else if !reflect.DeepEqual(promptRefs, res.EvidenceRefs) || res.OrderDiffCount != 0 || len(res.PositionChangedRefs) != 0 {
				t.Fatalf("默认顺序必须保持: prompt=%v evidence=%v diff=%d refs=%v", promptRefs, res.EvidenceRefs, res.OrderDiffCount, res.PositionChangedRefs)
			}

			raw, err := os.ReadFile(runner.traces.Path(res.TraceID))
			if err != nil {
				t.Fatal(err)
			}
			lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
			if len(lines) == 0 {
				t.Fatal("trace 为空")
			}
			var start struct {
				Kind   string         `json:"kind"`
				Fields map[string]any `json:"fields"`
			}
			if err := json.Unmarshal([]byte(lines[0]), &start); err != nil {
				t.Fatal(err)
			}
			if start.Kind != "turn_start" || start.Fields["evidence_order"] != tc.want || start.Fields["order_applied"] != true {
				t.Fatalf("turn_start 未记录证据顺序/应用标记: kind=%s fields=%+v", start.Kind, start.Fields)
			}
			var orderEvent map[string]any
			triggerIndex, orderIndex := -1, -1
			for i, line := range lines[1:] {
				var rec struct {
					Kind   string         `json:"kind"`
					Fields map[string]any `json:"fields"`
				}
				if err := json.Unmarshal([]byte(line), &rec); err != nil {
					t.Fatal(err)
				}
				if rec.Kind == "trigger" {
					triggerIndex = i
				}
				if rec.Kind == "evidence_order" {
					orderEvent = rec.Fields
					orderIndex = i
				}
			}
			if orderEvent == nil || orderEvent["round"] != "initial" || orderEvent["order_applied"] != true {
				t.Fatalf("evidence_order 事件缺 round/order_applied: %+v", orderEvent)
			}
			if triggerIndex < 0 || orderIndex <= triggerIndex {
				t.Fatalf("evidence_order 必须在 trigger 后: trigger=%d order=%d", triggerIndex, orderIndex)
			}
			diff, _ := start.Fields["order_diff_count"].(float64)
			if int(diff) != res.OrderDiffCount {
				t.Fatalf("turn_start diff=%v, want %d", start.Fields["order_diff_count"], res.OrderDiffCount)
			}
			if refs := benchAnyStrings(start.Fields["position_changed_refs"]); !reflect.DeepEqual(refs, res.PositionChangedRefs) {
				t.Fatalf("turn_start refs=%v, want %v", refs, res.PositionChangedRefs)
			}
		})
	}
}

func TestEnhancedModesStatusGroupedSelectedAndRecorded(t *testing.T) {
	max := evidenceOrderBenchHit("max.md#~0", "proj-alpha", "project:proj-alpha", 0.95, "e1")
	hist := evidenceOrderBenchHit("hist.md#~0", "proj-alpha", "project:proj-alpha", 0.926, "e2")
	hist.Meta.Status = model.StatusHistorical
	active := evidenceOrderBenchHit("active.md#~0", "proj-alpha", "project:proj-alpha", 0.91, "e3")
	pending := evidenceOrderBenchHit("pending.md#~0", "proj-alpha", "project:proj-alpha", 0.90, "e4")
	pending.Meta.Status = model.StatusPending
	min := evidenceOrderBenchHit("min.md#~0", "proj-alpha", "project:proj-alpha", 0.85, "e5")
	hits := []model.Hit{max, hist, active, pending, min}
	question := Question{ID: "q-status", Question: "规则是什么", ProjectDomain: json.RawMessage(`"proj-alpha"`), ExpectAction: "A0", GoldAnswer: "规则", Judging: "machine"}
	toolSrv := newEvidenceOrderBenchToolServer(t, hits)
	users := make(chan string, 4)
	llmSrv := newEvidenceOrderBenchLLMServer(t, users)
	cfg := &config.Config{
		LLM:       config.LLMConfig{BaseURL: llmSrv.URL, Model: "test-model", MaxTokens: 1024},
		Retrieval: config.RetrievalConfig{TopK: 20, MinSim: 0.55},
		Credit:    config.CreditConfig{ContextBudget: 6},
		Prompt:    config.PromptConfig{GenVersion: prompt.VersionGen, EvidenceOrder: prompt.EvidenceOrderStatusGrouped},
	}
	runner, err := NewRunnerWithRun(cfg, toolSrv.URL, "tok", t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	results := runner.Run(context.Background(), []Question{question}, RunConfig{Baseline: BaselineEnhanced, ClaimsMode: ClaimsModeA, Order: "grouped", Concurrency: 1})
	if len(results) != 1 || results[0].Error != "" {
		t.Fatalf("status_grouped 运行失败: %+v", results)
	}
	res := results[0]
	if !res.OrderApplied || res.OrderDiffCount != 2 || !reflect.DeepEqual(res.PositionChangedRefs, []string{"active.md#~0", "hist.md#~0"}) {
		t.Fatalf("status_grouped diff 记录错误: applied=%v diff=%d refs=%v", res.OrderApplied, res.OrderDiffCount, res.PositionChangedRefs)
	}
	if len(users) != 1 {
		t.Fatalf("生成调用数=%d, want 1", len(users))
	}
	promptRefs := benchPromptEvidenceRefs(<-users)
	want := []string{"max.md#~0", "active.md#~0", "hist.md#~0", "pending.md#~0", "min.md#~0"}
	if !reflect.DeepEqual(promptRefs, want) {
		t.Fatalf("status_grouped prompt 顺序=%v, want %v", promptRefs, want)
	}
}

func TestBenchEvidenceOrderPairedInvariants(t *testing.T) {
	hits := []model.Hit{
		evidenceOrderBenchHit("beta/doc.md#~0", "proj-beta", "project:proj-beta", 0.95, "e1"),
		evidenceOrderBenchHit("global/doc.md#~0", "", model.ScopeGlobal, 0.90, "e2"),
		evidenceOrderBenchHit("alpha/doc.md#~0", "proj-alpha", "project:proj-alpha", 0.85, "e3"),
	}
	question := Question{ID: "q-invariant", Question: "规则是什么", ProjectDomain: json.RawMessage(`"proj-alpha"`), ExpectAction: "A0", GoldAnswer: "规则", Judging: "machine"}
	orders := []string{prompt.EvidenceOrderFuseDesc, prompt.EvidenceOrderStatusGrouped, prompt.EvidenceOrderDomainGrouped}
	var baseline Result
	for i, order := range orders {
		toolSrv := newEvidenceOrderBenchToolServer(t, hits)
		users := make(chan string, 2)
		llmSrv := newEvidenceOrderBenchLLMServerWithAnswer(t, users, "规则 [beta/doc.md#~0]")
		cfg := &config.Config{
			LLM:       config.LLMConfig{BaseURL: llmSrv.URL, Model: "test-model", MaxTokens: 1024},
			Retrieval: config.RetrievalConfig{TopK: 20, MinSim: 0.55},
			Credit:    config.CreditConfig{ContextBudget: 6},
			Prompt:    config.PromptConfig{GenVersion: prompt.VersionGen, EvidenceOrder: order},
		}
		runner, err := NewRunnerWithRun(cfg, toolSrv.URL, "tok", t.TempDir(), "")
		if err != nil {
			t.Fatal(err)
		}
		results := runner.Run(context.Background(), []Question{question}, RunConfig{Baseline: BaselineEnhanced, ClaimsMode: ClaimsModeA, Order: "grouped", Concurrency: 1})
		if len(results) != 1 || results[0].Error != "" {
			t.Fatalf("%s 运行失败: %+v", order, results)
		}
		res := results[0]
		if !res.OrderApplied {
			t.Fatalf("%s 应应用顺序", order)
		}
		if i == 0 {
			baseline = res
			continue
		}
		baseConflict := baseline.Signals != nil && baseline.Signals.ConflictFlag
		resConflict := res.Signals != nil && res.Signals.ConflictFlag
		if res.Action != baseline.Action || res.AnswerCredit != baseline.AnswerCredit || resConflict != baseConflict ||
			!reflect.DeepEqual(res.EvidenceRefs, baseline.EvidenceRefs) || !reflect.DeepEqual(res.Citations, baseline.Citations) {
			t.Fatalf("%s 改变动作/信用/冲突/证据/引用:\nbase=%+v\n%s=%+v", order, baseline, order, res)
		}
	}
}

func TestBenchTemplateActionsDoNotApplyEvidenceOrder(t *testing.T) {
	a2Other := evidenceOrderBenchHit("org-other/old.md#~0", "", "org:other", 0.95, "e1")
	a2Other.Meta.Status, a2Other.Meta.SourceType = model.StatusHistorical, model.SourceChat
	a2Primary := evidenceOrderBenchHit("proj-alpha/old.md#~0", "proj-alpha", "project:proj-alpha", 0.90, "e2")
	a2Primary.Meta.Status, a2Primary.Meta.SourceType = model.StatusHistorical, model.SourceChat
	a2Primary.Meta.Conflict, a2Primary.Meta.ConflictWith = true, []string{"missing-partner"}
	conflictA := evidenceOrderBenchHit("proj-alpha/a.md#~0", "proj-alpha", "project:proj-alpha", 0.90, "e3")
	conflictB := evidenceOrderBenchHit("proj-beta/b.md#~0", "proj-beta", "project:proj-beta", 0.95, "e4")
	conflictB.Meta.SourceType = model.SourceMeeting
	conflictA.Meta.Conflict, conflictA.Meta.ConflictWith = true, []string{"e4"}
	conflictB.Meta.Conflict, conflictB.Meta.ConflictWith = true, []string{"e3"}
	cases := []struct {
		name, action string
		hits         []model.Hit
		reorderable  bool
	}{
		{name: "A2", action: "A2", hits: []model.Hit{a2Other, a2Primary}, reorderable: true},
		{name: "A3", action: "A3", hits: []model.Hit{conflictA, conflictB}, reorderable: true},
		{name: "A4", action: "A4"}, // 零证据天然不存在可重排集合。
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			question := Question{ID: "q-template", Question: "规则是什么", ProjectDomain: json.RawMessage(`"proj-alpha"`), ExpectAction: tc.action, GoldAnswer: "规则", Judging: "machine"}
			toolSrv := newEvidenceOrderBenchToolServer(t, tc.hits)
			users := make(chan string, 2)
			llmSrv := newEvidenceOrderBenchLLMServer(t, users)
			cfg := &config.Config{
				LLM:       config.LLMConfig{BaseURL: llmSrv.URL, Model: "test-model", MaxTokens: 1024},
				Retrieval: config.RetrievalConfig{TopK: 20, MinSim: 0.55},
				Credit:    config.CreditConfig{ContextBudget: 6},
				Prompt:    config.PromptConfig{GenVersion: prompt.VersionGen, EvidenceOrder: prompt.EvidenceOrderDomainGrouped},
			}
			runner, err := NewRunnerWithRun(cfg, toolSrv.URL, "tok", t.TempDir(), "")
			if err != nil {
				t.Fatal(err)
			}
			if tc.reorderable {
				asmt := runner.assessHits(tc.hits, false, len(tc.hits), []string{"proj-alpha"})
				_, original := evidenceAndPrompts(asmt)
				ordered := prompt.OrderEvidence(original, prompt.EvidenceOrderDomainGrouped, "proj-alpha")
				if diff, _ := prompt.EvidenceOrderDiff(original, ordered); diff == 0 {
					t.Fatalf("%s 测试证据必须在 domain_grouped 下可重排", tc.action)
				}
			}
			results := runner.Run(context.Background(), []Question{question}, RunConfig{Baseline: BaselineEnhanced, ClaimsMode: ClaimsModeA, Order: "grouped", Concurrency: 1})
			if len(results) != 1 || results[0].Error != "" {
				t.Fatalf("模板动作运行失败: %+v", results)
			}
			res := results[0]
			if res.Action != tc.action || res.OrderApplied || res.OrderDiffCount != 0 || len(res.PositionChangedRefs) != 0 || len(users) != 0 {
				t.Fatalf("模板动作不得应用/记录顺序 diff: action=%s applied=%v diff=%d refs=%v calls=%d", res.Action, res.OrderApplied, res.OrderDiffCount, res.PositionChangedRefs, len(users))
			}
			raw, err := os.ReadFile(runner.traces.Path(res.TraceID))
			if err != nil {
				t.Fatal(err)
			}
			var sawOrderEvent bool
			triggerIndex, orderIndex := -1, -1
			for i, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
				var rec struct {
					Kind   string         `json:"kind"`
					Fields map[string]any `json:"fields"`
				}
				if err := json.Unmarshal([]byte(line), &rec); err != nil {
					t.Fatal(err)
				}
				if rec.Kind == "trigger" {
					triggerIndex = i
				}
				if rec.Kind == "evidence_order" {
					sawOrderEvent = true
					orderIndex = i
					if rec.Fields["round"] != "initial" || rec.Fields["order_applied"] != false || rec.Fields["order_diff_count"] != float64(0) || len(benchAnyStrings(rec.Fields["position_changed_refs"])) != 0 {
						t.Fatalf("模板动作 evidence_order 事件错误: %+v", rec.Fields)
					}
				}
				if rec.Kind != "turn_start" && rec.Kind != "turn_end" {
					continue
				}
				if rec.Fields["order_applied"] != false || rec.Fields["order_diff_count"] != float64(0) || len(benchAnyStrings(rec.Fields["position_changed_refs"])) != 0 {
					t.Fatalf("%s 未显式记录未应用顺序: %+v", rec.Kind, rec.Fields)
				}
			}
			if !sawOrderEvent || triggerIndex < 0 || orderIndex <= triggerIndex {
				t.Fatalf("模板动作缺 evidence_order 或事件顺序错误: trigger=%d order=%d", triggerIndex, orderIndex)
			}
		})
	}
}

func TestBareAndNaiveRowsUseNoneEvidenceOrder(t *testing.T) {
	question := Question{ID: "q-baseline", Question: "规则是什么", ExpectAction: "A0", GoldAnswer: "规则", Judging: "machine"}
	toolSrv := newEvidenceOrderBenchToolServer(t, []model.Hit{evidenceOrderBenchHit("a.md#~0", "proj-alpha", "project:proj-alpha", 0.9, "e1")})
	users := make(chan string, 4)
	llmSrv := newEvidenceOrderBenchLLMServer(t, users)
	cfg := &config.Config{
		LLM:       config.LLMConfig{BaseURL: llmSrv.URL, Model: "test-model", MaxTokens: 1024},
		Retrieval: config.RetrievalConfig{TopK: 20, MinSim: 0.55},
		Credit:    config.CreditConfig{ContextBudget: 6},
	}
	runner, err := NewRunnerWithRun(cfg, toolSrv.URL, "tok", t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	for _, baseline := range []string{BaselineBare, BaselineNaive} {
		results := runner.Run(context.Background(), []Question{question}, RunConfig{Baseline: baseline, ClaimsMode: ClaimsModeA, Order: "grouped", Concurrency: 1})
		if len(results) != 1 || results[0].Error != "" {
			t.Fatalf("%s 运行失败: %+v", baseline, results)
		}
		res := results[0]
		if res.EvidenceOrder != prompt.VersionNone || res.OrderApplied || res.OrderDiffCount != 0 || res.PositionChangedRefs == nil || len(res.PositionChangedRefs) != 0 {
			t.Fatalf("%s 行证据顺序字段错误: order=%q applied=%v diff=%d refs=%#v", baseline, res.EvidenceOrder, res.OrderApplied, res.OrderDiffCount, res.PositionChangedRefs)
		}
		encoded, err := json.Marshal(res)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(encoded), `"position_changed_refs":[]`) {
			t.Fatalf("%s position_changed_refs 不应为 null: %s", baseline, encoded)
		}
	}
}

func TestEnhancedScopedErrorKeepsConfiguredEvidenceOrder(t *testing.T) {
	toolSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_ = json.NewEncoder(w).Encode(model.ErrorBody{Error: model.ErrorDetail{Code: "forbidden", Message: "denied"}})
	}))
	t.Cleanup(toolSrv.Close)
	users := make(chan string, 2)
	llmSrv := newEvidenceOrderBenchLLMServer(t, users)
	cfg := &config.Config{
		LLM:       config.LLMConfig{BaseURL: llmSrv.URL, Model: "test-model", MaxTokens: 1024},
		Retrieval: config.RetrievalConfig{TopK: 20, MinSim: 0.55},
		Credit:    config.CreditConfig{ContextBudget: 6},
		Prompt:    config.PromptConfig{GenVersion: prompt.VersionGen, EvidenceOrder: prompt.EvidenceOrderStatusGrouped},
	}
	runner, err := NewRunnerWithRun(cfg, toolSrv.URL, "tok", t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	question := Question{ID: "q-error", Question: "规则是什么", ProjectDomain: json.RawMessage(`"proj-alpha"`), ExpectAction: "A0", GoldAnswer: "规则", Judging: "machine"}
	results := runner.Run(context.Background(), []Question{question}, RunConfig{Baseline: BaselineEnhanced, ClaimsMode: ClaimsModeB, Order: "grouped", Concurrency: 1})
	if len(results) != 1 || results[0].Error == "" {
		t.Fatalf("应返回 enhanced 错误行: %+v", results)
	}
	res := results[0]
	if res.EvidenceOrder != prompt.EvidenceOrderStatusGrouped || res.OrderApplied || res.OrderDiffCount != 0 || res.PositionChangedRefs == nil {
		t.Fatalf("enhanced 错误行丢失配置臂: order=%q applied=%v diff=%d refs=%#v", res.EvidenceOrder, res.OrderApplied, res.OrderDiffCount, res.PositionChangedRefs)
	}
}

func TestBenchA1SupplementFinalDiffMatchesFinalPrompt(t *testing.T) {
	initialQuery := "规则是什么"
	first := []model.Hit{evidenceOrderBenchHit("r.md#~0", "", model.ScopeGlobal, 0.9, "e1")}
	first[0].Meta.SourceType = model.SourceMeeting
	second := []model.Hit{
		evidenceOrderBenchHit("beta/doc.md#~0", "proj-beta", "project:proj-beta", 0.95, "e2"),
		evidenceOrderBenchHit("global/doc.md#~0", "", model.ScopeGlobal, 0.90, "e3"),
		evidenceOrderBenchHit("alpha/doc.md#~0", "proj-alpha", "project:proj-alpha", 0.85, "e4"),
	}
	toolSrv := newEvidenceOrderBenchSequenceToolServer(t, initialQuery, first, second)
	users := make(chan string, 4)
	llmSrv := newEvidenceOrderBenchLLMServer(t, users)
	cfg := &config.Config{
		LLM:       config.LLMConfig{BaseURL: llmSrv.URL, Model: "test-model", MaxTokens: 1024},
		Retrieval: config.RetrievalConfig{TopK: 20, MinSim: 0.55},
		Credit:    config.CreditConfig{ContextBudget: 6},
		Prompt:    config.PromptConfig{GenVersion: prompt.VersionGen, EvidenceOrder: prompt.EvidenceOrderDomainGrouped},
	}
	runner, err := NewRunnerWithRun(cfg, toolSrv.URL, "tok", t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	question := Question{ID: "q-a1", Question: initialQuery, ProjectDomain: json.RawMessage(`"proj-alpha"`), ExpectAction: "A0", GoldAnswer: "规则", Judging: "machine"}
	results := runner.Run(context.Background(), []Question{question}, RunConfig{Baseline: BaselineEnhanced, ClaimsMode: ClaimsModeA, Order: "grouped", Concurrency: 1})
	if len(results) != 1 || results[0].Error != "" {
		t.Fatalf("A1 升级运行失败: %+v", results)
	}
	res := results[0]
	asmt := runner.assessHits(second, false, len(second), []string{"proj-alpha"})
	_, original := evidenceAndPrompts(asmt)
	ordered := prompt.OrderEvidence(original, prompt.EvidenceOrderDomainGrouped, "proj-alpha")
	wantDiff, wantRefs := prompt.EvidenceOrderDiff(original, ordered)
	if res.Action != "A0" || !res.OrderApplied || res.OrderDiffCount != wantDiff || !reflect.DeepEqual(res.PositionChangedRefs, wantRefs) || len(users) != 2 {
		t.Fatalf("A1 升级最终 diff 错误: action=%s applied=%v diff=%d refs=%v want=%d/%v calls=%d", res.Action, res.OrderApplied, res.OrderDiffCount, res.PositionChangedRefs, wantDiff, wantRefs, len(users))
	}
	raw, err := os.ReadFile(runner.traces.Path(res.TraceID))
	if err != nil {
		t.Fatal(err)
	}
	var rounds []string
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		var rec struct {
			Kind   string         `json:"kind"`
			Fields map[string]any `json:"fields"`
		}
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatal(err)
		}
		if rec.Kind != "evidence_order" {
			continue
		}
		round, _ := rec.Fields["round"].(string)
		rounds = append(rounds, round)
		if round == "supplement" {
			diff, _ := rec.Fields["order_diff_count"].(float64)
			if rec.Fields["order_applied"] != true || int(diff) != wantDiff || !reflect.DeepEqual(benchAnyStrings(rec.Fields["position_changed_refs"]), wantRefs) {
				t.Fatalf("supplement evidence_order 不是最终 prompt diff: %+v", rec.Fields)
			}
		}
	}
	if !reflect.DeepEqual(rounds, []string{"initial", "supplement"}) {
		t.Fatalf("evidence_order rounds=%v, want [initial supplement]", rounds)
	}
}

func TestBenchA1SupplementFailureKeepsInitialDiffAndTrace(t *testing.T) {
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
	genCalls := 0
	llmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []llm.Message `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("解码 LLM 请求失败: %v", err)
		}
		content := `{"facts":[],"correct":1,"double_sided":false,"abstained":false,"confidence":1.0,"summary":"ok"}`
		if len(req.Messages) > 0 && strings.Contains(req.Messages[0].Content, "你是知识问答 harness 的答题组件") {
			genCalls++
			if len(req.Messages) > 1 {
				users <- req.Messages[1].Content
			}
			if genCalls >= 2 {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"error":"regeneration failed"}`))
				return
			}
			content = "ok"
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{map[string]any{"message": map[string]any{"content": content}, "finish_reason": "stop"}},
			"usage":   map[string]any{"prompt_tokens": 100, "completion_tokens": 20, "total_tokens": 120},
		})
	}))
	t.Cleanup(llmSrv.Close)
	cfg := &config.Config{
		LLM:       config.LLMConfig{BaseURL: llmSrv.URL, Model: "test-model", MaxTokens: 1024},
		Retrieval: config.RetrievalConfig{TopK: 20, MinSim: 0.55},
		Credit:    config.CreditConfig{ContextBudget: 6},
		Prompt:    config.PromptConfig{GenVersion: prompt.VersionGen, EvidenceOrder: prompt.EvidenceOrderDomainGrouped},
	}
	runner, err := NewRunnerWithRun(cfg, toolSrv.URL, "tok", t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	question := Question{ID: "q-a1-fail", Question: initialQuery, ProjectDomain: json.RawMessage(`"proj-alpha"`), ExpectAction: "A0", GoldAnswer: "规则", Judging: "machine"}
	results := runner.Run(context.Background(), []Question{question}, RunConfig{Baseline: BaselineEnhanced, ClaimsMode: ClaimsModeA, Order: "grouped", Concurrency: 1})
	if len(results) != 1 || results[0].Error != "" {
		t.Fatalf("A1 升级失败应保留首轮结果: %+v", results)
	}
	res := results[0]
	if res.Action != "A1" || !res.OrderApplied || res.OrderDiffCount != 0 || len(res.PositionChangedRefs) != 0 || genCalls < 2 {
		t.Fatalf("gen2 失败后 result/trace 口径错误: action=%s applied=%v diff=%d refs=%v calls=%d", res.Action, res.OrderApplied, res.OrderDiffCount, res.PositionChangedRefs, genCalls)
	}
	raw, err := os.ReadFile(runner.traces.Path(res.TraceID))
	if err != nil {
		t.Fatal(err)
	}
	var rounds []string
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		var rec struct {
			Kind   string         `json:"kind"`
			Fields map[string]any `json:"fields"`
		}
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatal(err)
		}
		if rec.Kind != "evidence_order" {
			continue
		}
		round, _ := rec.Fields["round"].(string)
		rounds = append(rounds, round)
		if rec.Fields["order_applied"] != true || rec.Fields["order_diff_count"] != float64(0) || len(benchAnyStrings(rec.Fields["position_changed_refs"])) != 0 {
			t.Fatalf("gen2 失败 trace 不得落 supplement diff: %+v", rec.Fields)
		}
	}
	if !reflect.DeepEqual(rounds, []string{"initial"}) {
		t.Fatalf("gen2 失败 evidence_order rounds=%v, want [initial]", rounds)
	}
}

func evidenceOrderBenchHit(ref, projectID, scope string, sim float64, entryID string) model.Hit {
	return model.Hit{
		ChunkID: "c-" + entryID, EntryIDs: []string{entryID}, Text: ref + " 规则", Sim: sim,
		Meta: model.HitMeta{
			Status: model.StatusActive, SourceType: model.SourceFormal, Scope: scope, ProjectID: projectID,
			AnchorState: model.AnchorResolved, Version: 1, SourceRef: ref, Qualified: true,
		},
	}
}

func newEvidenceOrderBenchToolServer(t *testing.T, hits []model.Hit) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/projects", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode([]model.ProjectView{{ID: "proj-alpha", Name: "Alpha"}, {ID: "proj-beta", Name: "Beta"}})
	})
	mux.HandleFunc("POST /v1/retrieve", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(model.RetrieveResponse{Hits: hits})
	})
	mux.HandleFunc("POST /v1/resolve", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(model.ResolveResponse{State: model.AnchorResolved})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func newEvidenceOrderBenchSequenceToolServer(t *testing.T, initialQuery string, first, second []model.Hit) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/projects", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode([]model.ProjectView{{ID: "proj-alpha", Name: "Alpha"}, {ID: "proj-beta", Name: "Beta"}})
	})
	mux.HandleFunc("POST /v1/retrieve", func(w http.ResponseWriter, r *http.Request) {
		var req model.RetrieveRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("解码 retrieve 请求失败: %v", err)
		}
		hits := second
		if req.Query == initialQuery {
			hits = first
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

func newEvidenceOrderBenchLLMServer(t *testing.T, users chan<- string) *httptest.Server {
	return newEvidenceOrderBenchLLMServerWithAnswer(t, users, "ok")
}

func newEvidenceOrderBenchLLMServerWithAnswer(t *testing.T, users chan<- string, answer string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []llm.Message `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("解码 LLM 请求失败: %v", err)
		}
		content := answer
		if len(req.Messages) > 0 && strings.Contains(req.Messages[0].Content, "你是知识问答 harness 的答题组件") {
			if len(req.Messages) > 1 {
				users <- req.Messages[1].Content
			}
		} else {
			content = `{"facts":[],"correct":1,"double_sided":false,"abstained":false,"confidence":1.0,"summary":"ok"}`
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{map[string]any{"message": map[string]any{"content": content}, "finish_reason": "stop"}},
			"usage":   map[string]any{"prompt_tokens": 100, "completion_tokens": 20, "total_tokens": 120},
		})
	}))
	t.Cleanup(srv.Close)
	return srv
}

func benchPromptEvidenceRefs(user string) []string {
	var refs []string
	for _, line := range strings.Split(user, "\n") {
		if line == "" || line[0] < '0' || line[0] > '9' {
			continue
		}
		left, _, ok := strings.Cut(line, " | ")
		if !ok {
			continue
		}
		_, ref, ok := strings.Cut(left, ". ")
		if ok {
			refs = append(refs, ref)
		}
	}
	return refs
}

func sameBenchStringMultiset(a, b []string) bool {
	a = append([]string(nil), a...)
	b = append([]string(nil), b...)
	sort.Strings(a)
	sort.Strings(b)
	return reflect.DeepEqual(a, b)
}

func benchAnyStrings(v any) []string {
	items, _ := v.([]any)
	out := make([]string, 0, len(items))
	for _, item := range items {
		if s, ok := item.(string); ok {
			out = append(out, s)
		}
	}
	return out
}
