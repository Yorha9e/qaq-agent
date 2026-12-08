package pipeline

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

	"github.com/Yorha9e/qaq-agent/internal/client"
	"github.com/Yorha9e/qaq-agent/internal/llm"
	"github.com/Yorha9e/qaq-agent/internal/model"
	"github.com/Yorha9e/qaq-agent/internal/prompt"
	"github.com/Yorha9e/qaq-agent/internal/trace"
)

func TestToPromptEvidencePopulatesOrderingMetadata(t *testing.T) {
	first := hit("beta/doc.md#~0", "beta", 0.9, model.StatusActive, model.SourceFormal, "project:proj-beta", 1, "e1")
	first.Meta.Conflict = true
	second := hit("alpha/doc.md#~0", "alpha", 0.8, model.StatusPending, model.SourceFormal, "project:proj-alpha", 1, "e2")
	second.Meta.ProjectID = "" // 旧服务端可能只回 scope，prompt metadata 仍需可分组。
	asmt := assessment{scored: []scoredEv{
		{hit: first, fuse: 0.91},
		{hit: second, fuse: 0.82},
	}}
	got := toPromptEvidence(asmt)
	if len(got) != 2 {
		t.Fatalf("证据数=%d, want 2", len(got))
	}
	if got[0].ProjectID != "proj-beta" || !got[0].Conflict || got[0].Fuse != 0.91 || got[0].OriginalIndex != 0 {
		t.Fatalf("首条元数据错误: %+v", got[0])
	}
	if got[1].ProjectID != "proj-alpha" || got[1].Conflict || got[1].Fuse != 0.82 || got[1].OriginalIndex != 1 {
		t.Fatalf("第二条元数据错误: %+v", got[1])
	}
}

func TestTurnEvidenceOrderSelectedAndRecorded(t *testing.T) {
	hits := []model.Hit{
		hit("beta/doc.md#~0", "beta 规则", 0.95, model.StatusActive, model.SourceFormal, "project:proj-beta", 1, "e1"),
		hit("global/doc.md#~0", "global 规则", 0.90, model.StatusActive, model.SourceFormal, model.ScopeGlobal, 1, "e2"),
		hit("alpha/doc.md#~0", "alpha 规则", 0.85, model.StatusActive, model.SourceFormal, "project:proj-alpha", 1, "e3"),
	}
	for _, tc := range []struct {
		name, configured, want string
		reordered              bool
	}{
		{name: "default", configured: "", want: prompt.EvidenceOrderFuseDesc},
		{name: "domain", configured: prompt.EvidenceOrderDomainGrouped, want: prompt.EvidenceOrderDomainGrouped, reordered: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			toolSrv := newToolServer(t, [][]model.Hit{hits})
			users := make(chan string, 4)
			llmSrv := newEvidenceOrderLLMServer(t, users)
			cfg := testCfg()
			cfg.Prompt.EvidenceOrder = tc.configured
			sink, err := trace.NewSink(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			p := New(cfg, llm.New(llmSrv.URL, "test-model", "", 1024, 0), client.NewToolClient(toolSrv.URL, "tok", ""), sink, nil)
			original := refsOf(p.assess(retrieveOf(hits...), "proj-alpha", 1))

			res, err := p.Turn(context.Background(), TurnInput{Question: "规则是什么", ExplicitProject: "proj-alpha"})
			if err != nil {
				t.Fatal(err)
			}
			if res.Action != "A0" {
				t.Fatalf("action=%s, want A0", res.Action)
			}
			if res.EvidenceOrder != tc.want || !res.OrderApplied {
				t.Fatalf("EvidenceOrder=%q OrderApplied=%v, want %q/true", res.EvidenceOrder, res.OrderApplied, tc.want)
			}
			evidenceRefs := make([]string, 0, len(res.Evidence))
			for _, e := range res.Evidence {
				evidenceRefs = append(evidenceRefs, e.SourceRef)
			}
			if !reflect.DeepEqual(evidenceRefs, original) {
				t.Fatalf("Result.Evidence 顺序被改变: got=%v want=%v", evidenceRefs, original)
			}
			if len(users) != 1 {
				t.Fatalf("生成调用数=%d, want 1", len(users))
			}
			promptRefs := promptEvidenceRefs(<-users)
			if !sameStringMultiset(promptRefs, evidenceRefs) {
				t.Fatalf("prompt 证据集合改变: prompt=%v evidence=%v", promptRefs, evidenceRefs)
			}
			if tc.reordered {
				if len(promptRefs) == 0 || promptRefs[0] != "alpha/doc.md#~0" {
					t.Fatalf("domain_grouped 主项目未优先: %v", promptRefs)
				}
				if res.OrderDiffCount == 0 || len(res.PositionChangedRefs) != res.OrderDiffCount {
					t.Fatalf("diff 记录错误: count=%d refs=%v", res.OrderDiffCount, res.PositionChangedRefs)
				}
			} else if !reflect.DeepEqual(promptRefs, evidenceRefs) || res.OrderDiffCount != 0 || len(res.PositionChangedRefs) != 0 {
				t.Fatalf("默认顺序必须逐字保持: prompt=%v evidence=%v diff=%d refs=%v", promptRefs, evidenceRefs, res.OrderDiffCount, res.PositionChangedRefs)
			}

			raw, err := os.ReadFile(sink.Path(res.TraceID))
			if err != nil {
				t.Fatal(err)
			}
			lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
			if len(lines) == 0 {
				t.Fatal("trace 为空")
			}
			var first struct {
				Kind   string         `json:"kind"`
				Fields map[string]any `json:"fields"`
			}
			if err := json.Unmarshal([]byte(lines[0]), &first); err != nil {
				t.Fatal(err)
			}
			if first.Kind != "turn_start" {
				t.Fatalf("trace 首事件=%q, want turn_start", first.Kind)
			}
			if first.Fields["evidence_order"] != tc.want || first.Fields["order_applied"] != true {
				t.Fatalf("turn_start 未记录证据顺序/应用标记: %+v", first.Fields)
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
			diff, _ := first.Fields["order_diff_count"].(float64)
			if int(diff) != res.OrderDiffCount {
				t.Fatalf("turn_start diff=%v, want %d", first.Fields["order_diff_count"], res.OrderDiffCount)
			}
			if refs := anyStrings(first.Fields["position_changed_refs"]); !reflect.DeepEqual(refs, res.PositionChangedRefs) {
				t.Fatalf("turn_start refs=%v, want %v", refs, res.PositionChangedRefs)
			}
		})
	}
}

func TestDoGenerateStatusGroupedOrdersPromptCopyOnly(t *testing.T) {
	asmt := assessment{scored: []scoredEv{
		{hit: hit("hist.md#~0", "历史规则", 0.9, model.StatusHistorical, model.SourceFormal, "project:proj-alpha", 1, "e1"), fuse: 0.84},
		{hit: hit("pending.md#~0", "待确认规则", 0.9, model.StatusPending, model.SourceFormal, "project:proj-alpha", 1, "e2"), fuse: 0.83},
		{hit: hit("active.md#~0", "生效规则", 0.9, model.StatusActive, model.SourceFormal, "project:proj-alpha", 1, "e3"), fuse: 0.82},
	}}
	users := make(chan string, 1)
	llmSrv := newEvidenceOrderLLMServer(t, users)
	p := testPipeline()
	p.cfg.Prompt.EvidenceOrder = prompt.EvidenceOrderStatusGrouped
	p.llm = llm.New(llmSrv.URL, "test-model", "", 1024, 0)
	result := TurnResult{Evidence: evidenceOut(asmt)}
	usage := TokenUsage{}
	p.doGenerate(context.Background(), func(string, map[string]any) {}, &usage, &result, asmt,
		"proj-alpha", "Alpha", "规则是什么", nil, 0, "A0", prompt.VersionGen, prompt.L4FormatBaseline, shadowRoundInitial)

	promptRefs := promptEvidenceRefs(<-users)
	if want := []string{"active.md#~0", "pending.md#~0", "hist.md#~0"}; !reflect.DeepEqual(promptRefs, want) {
		t.Fatalf("status_grouped prompt 顺序=%v, want %v", promptRefs, want)
	}
	evidenceRefs := make([]string, 0, len(result.Evidence))
	for _, e := range result.Evidence {
		evidenceRefs = append(evidenceRefs, e.SourceRef)
	}
	if want := []string{"hist.md#~0", "pending.md#~0", "active.md#~0"}; !reflect.DeepEqual(evidenceRefs, want) {
		t.Fatalf("Result.Evidence 顺序被改变: got=%v want=%v", evidenceRefs, want)
	}
	if result.EvidenceOrder != prompt.EvidenceOrderStatusGrouped || !result.OrderApplied || result.OrderDiffCount != 2 ||
		!reflect.DeepEqual(result.PositionChangedRefs, []string{"active.md#~0", "hist.md#~0"}) {
		t.Fatalf("status_grouped diff 记录错误: %+v", result)
	}
}

func TestTurnTemplateActionsDoNotApplyEvidenceOrder(t *testing.T) {
	a2Other := hit("org-other/old.md#~0", "旧群聊结论", 0.95, model.StatusHistorical, model.SourceChat, "org:other", 1, "e1")
	a2Primary := hit("proj-alpha/old.md#~0", "主项目旧群聊结论", 0.90, model.StatusHistorical, model.SourceChat, "project:proj-alpha", 1, "e2")
	a2Primary.Meta.Conflict, a2Primary.Meta.ConflictWith = true, []string{"missing-partner"}
	conflictA := hit("proj-alpha/a.md#~0", "规则 60 秒", 0.90, model.StatusActive, model.SourceFormal, "project:proj-alpha", 1, "e3")
	conflictB := hit("proj-beta/b.md#~0", "规则 30 秒", 0.95, model.StatusActive, model.SourceMeeting, "project:proj-beta", 1, "e4")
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
			toolSrv := newToolServer(t, [][]model.Hit{tc.hits})
			cfg := testCfg()
			cfg.Prompt.EvidenceOrder = prompt.EvidenceOrderDomainGrouped
			sink, err := trace.NewSink(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			p := New(cfg, nil, client.NewToolClient(toolSrv.URL, "tok", ""), sink, nil)
			if tc.reorderable {
				asmt := p.assess(retrieveOf(tc.hits...), "proj-alpha", 1)
				original := toPromptEvidence(asmt)
				ordered := prompt.OrderEvidence(original, prompt.EvidenceOrderDomainGrouped, "proj-alpha")
				if diff, _ := prompt.EvidenceOrderDiff(original, ordered); diff == 0 {
					t.Fatalf("%s 测试证据必须在 domain_grouped 下可重排", tc.action)
				}
			}
			res, err := p.Turn(context.Background(), TurnInput{Question: "规则是什么", ExplicitProject: "proj-alpha"})
			if err != nil {
				t.Fatal(err)
			}
			if res.Action != tc.action || res.OrderApplied || res.OrderDiffCount != 0 || len(res.PositionChangedRefs) != 0 {
				t.Fatalf("模板动作不得应用/记录顺序 diff: action=%s applied=%v diff=%d refs=%v", res.Action, res.OrderApplied, res.OrderDiffCount, res.PositionChangedRefs)
			}
			raw, err := os.ReadFile(sink.Path(res.TraceID))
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
					if rec.Fields["round"] != "initial" || rec.Fields["order_applied"] != false || rec.Fields["order_diff_count"] != float64(0) || len(anyStrings(rec.Fields["position_changed_refs"])) != 0 {
						t.Fatalf("模板动作 evidence_order 事件错误: %+v", rec.Fields)
					}
				}
				if rec.Kind != "turn_start" && rec.Kind != "turn_end" {
					continue
				}
				if rec.Fields["order_applied"] != false || rec.Fields["order_diff_count"] != float64(0) || len(anyStrings(rec.Fields["position_changed_refs"])) != 0 {
					t.Fatalf("%s 未显式记录未应用顺序: %+v", rec.Kind, rec.Fields)
				}
			}
			if !sawOrderEvent || triggerIndex < 0 || orderIndex <= triggerIndex {
				t.Fatalf("模板动作缺 evidence_order 或事件顺序错误: trigger=%d order=%d", triggerIndex, orderIndex)
			}
		})
	}
}

func TestEvidenceOrderPairedInvariants(t *testing.T) {
	hits := []model.Hit{
		hit("beta/doc.md#~0", "beta 规则", 0.95, model.StatusActive, model.SourceFormal, "project:proj-beta", 1, "e1"),
		hit("global/doc.md#~0", "global 规则", 0.90, model.StatusActive, model.SourceFormal, model.ScopeGlobal, 1, "e2"),
		hit("alpha/doc.md#~0", "alpha 规则", 0.85, model.StatusActive, model.SourceFormal, "project:proj-alpha", 1, "e3"),
	}
	orders := []string{prompt.EvidenceOrderFuseDesc, prompt.EvidenceOrderStatusGrouped, prompt.EvidenceOrderDomainGrouped}
	var baseline TurnResult
	for i, order := range orders {
		toolSrv := newToolServer(t, [][]model.Hit{hits})
		users := make(chan string, 1)
		llmSrv := newEvidenceOrderLLMServerWithAnswer(t, users, "规则 [beta/doc.md#~0]")
		cfg := testCfg()
		cfg.Prompt.EvidenceOrder = order
		sink, err := trace.NewSink(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		p := New(cfg, llm.New(llmSrv.URL, "test-model", "", 1024, 0), client.NewToolClient(toolSrv.URL, "tok", ""), sink, nil)
		res, err := p.Turn(context.Background(), TurnInput{Question: "规则是什么", ExplicitProject: "proj-alpha"})
		if err != nil {
			t.Fatal(err)
		}
		if !res.OrderApplied {
			t.Fatalf("%s 应应用顺序", order)
		}
		if i == 0 {
			baseline = res
			continue
		}
		if res.Action != baseline.Action || res.AnswerCredit != baseline.AnswerCredit || res.ConflictFlag != baseline.ConflictFlag ||
			!reflect.DeepEqual(res.Evidence, baseline.Evidence) || !reflect.DeepEqual(res.Citations, baseline.Citations) {
			t.Fatalf("%s 改变动作/信用/冲突/证据/引用:\nbase=%+v\n%s=%+v", order, baseline, order, res)
		}
	}
}

func TestA1SupplementFinalDiffMatchesFinalPrompt(t *testing.T) {
	first := []model.Hit{hit("r.md#~0", "会议结论", 0.9, model.StatusActive, model.SourceMeeting, model.ScopeGlobal, 1, "e1")}
	second := []model.Hit{
		hit("beta/doc.md#~0", "beta 规则", 0.95, model.StatusActive, model.SourceFormal, "project:proj-beta", 1, "e2"),
		hit("global/doc.md#~0", "global 规则", 0.90, model.StatusActive, model.SourceFormal, model.ScopeGlobal, 1, "e3"),
		hit("alpha/doc.md#~0", "alpha 规则", 0.85, model.StatusActive, model.SourceFormal, "project:proj-alpha", 1, "e4"),
	}
	toolSrv := newToolServer(t, [][]model.Hit{first, second})
	users := make(chan string, 4)
	llmSrv := newEvidenceOrderLLMServer(t, users)
	cfg := testCfg()
	cfg.Prompt.EvidenceOrder = prompt.EvidenceOrderDomainGrouped
	sink, err := trace.NewSink(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	p := New(cfg, llm.New(llmSrv.URL, "test-model", "", 1024, 0), client.NewToolClient(toolSrv.URL, "tok", ""), sink, nil)
	suppAsmt := p.assess(retrieveOf(second...), "proj-alpha", 1)
	original := toPromptEvidence(suppAsmt)
	ordered := prompt.OrderEvidence(original, prompt.EvidenceOrderDomainGrouped, "proj-alpha")
	wantDiff, wantRefs := prompt.EvidenceOrderDiff(original, ordered)
	if wantDiff == 0 {
		t.Fatal("测试补检索集必须产生顺序 diff")
	}
	res, err := p.Turn(context.Background(), TurnInput{Question: "规则是什么", ExplicitProject: "proj-alpha"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Action != "A0" || !res.OrderApplied || res.OrderDiffCount != wantDiff || !reflect.DeepEqual(res.PositionChangedRefs, wantRefs) {
		t.Fatalf("A1 升级后最终 diff 错误: action=%s applied=%v diff=%d refs=%v want=%d/%v", res.Action, res.OrderApplied, res.OrderDiffCount, res.PositionChangedRefs, wantDiff, wantRefs)
	}
	if len(users) != 2 {
		t.Fatalf("A1 首次生成与升级重生成应共 2 次, got %d", len(users))
	}
	raw, err := os.ReadFile(sink.Path(res.TraceID))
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
			if rec.Fields["order_applied"] != true || int(diff) != wantDiff || !reflect.DeepEqual(anyStrings(rec.Fields["position_changed_refs"]), wantRefs) {
				t.Fatalf("supplement evidence_order 不是最终 prompt diff: %+v", rec.Fields)
			}
		}
	}
	if !reflect.DeepEqual(rounds, []string{"initial", "supplement"}) {
		t.Fatalf("evidence_order rounds=%v, want [initial supplement]", rounds)
	}
}

func TestRawFuseRecordedInEvidenceAndTrace(t *testing.T) {
	asmt := assessment{scored: []scoredEv{{hit: hit("a.md#~0", "规则", 0.9, model.StatusActive, model.SourceFormal, "project:proj-alpha", 1, "e1"), fuse: 0.912345}}}
	evidence := evidenceOut(asmt)
	if len(evidence) != 1 || evidence[0].FuseRaw != 0.912345 || evidence[0].Fuse != 0.912 {
		t.Fatalf("EvidenceOut 必须同时记录 raw/rounded fuse: %+v", evidence)
	}
	var fields map[string]any
	logRetrieve(func(kind string, f map[string]any) {
		if kind == "retrieve" {
			fields = f
		}
	}, asmt, false)
	hits, _ := fields["hits"].([]map[string]any)
	if len(hits) != 1 || hits[0]["fuse_raw"] != 0.912345 || hits[0]["fuse"] != 0.912 {
		t.Fatalf("retrieve trace 必须同时记录 raw/rounded fuse: %+v", hits)
	}
}

func newEvidenceOrderLLMServer(t *testing.T, users chan<- string) *httptest.Server {
	return newEvidenceOrderLLMServerWithAnswer(t, users, "ok")
}

func newEvidenceOrderLLMServerWithAnswer(t *testing.T, users chan<- string, answer string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []llm.Message `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("解码 LLM 请求失败: %v", err)
		}
		if len(req.Messages) > 1 && strings.Contains(req.Messages[0].Content, "你是知识问答 harness 的答题组件") {
			users <- req.Messages[1].Content
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{map[string]any{"message": map[string]any{"content": answer}, "finish_reason": "stop"}},
			"usage":   map[string]any{"prompt_tokens": 100, "completion_tokens": 20, "total_tokens": 120},
		})
	}))
	t.Cleanup(srv.Close)
	return srv
}

func promptEvidenceRefs(user string) []string {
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

func sameStringMultiset(a, b []string) bool {
	a = append([]string(nil), a...)
	b = append([]string(nil), b...)
	sort.Strings(a)
	sort.Strings(b)
	return reflect.DeepEqual(a, b)
}

func anyStrings(v any) []string {
	items, _ := v.([]any)
	out := make([]string, 0, len(items))
	for _, item := range items {
		if s, ok := item.(string); ok {
			out = append(out, s)
		}
	}
	return out
}
