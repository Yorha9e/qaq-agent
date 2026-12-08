package pipeline

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Yorha9e/qaq-agent/internal/client"
	"github.com/Yorha9e/qaq-agent/internal/config"
	"github.com/Yorha9e/qaq-agent/internal/credit"
	"github.com/Yorha9e/qaq-agent/internal/llm"
	"github.com/Yorha9e/qaq-agent/internal/model"
	"github.com/Yorha9e/qaq-agent/internal/prompt"
	"github.com/Yorha9e/qaq-agent/internal/trace"
)

func testCfg() *config.Config {
	cfg := &config.Config{}
	cfg.Retrieval.TopK = 20
	cfg.Retrieval.MinSim = 0.55
	cfg.Credit.ContextBudget = 6
	return cfg
}

func testPipeline() *Pipeline {
	cfg := testCfg()
	return &Pipeline{cfg: cfg, calc: credit.NewCalculator(cfg)}
}

func hit(ref, text string, sim float64, status, sourceType, scope string, version int, entryID string) model.Hit {
	return model.Hit{
		ChunkID:  "c_" + entryID,
		EntryIDs: []string{entryID},
		Text:     text,
		Sim:      sim,
		Meta: model.HitMeta{
			Status: status, SourceType: sourceType, Scope: scope,
			AnchorState: model.AnchorResolved, Version: version, SourceRef: ref,
			ProjectID: strings.TrimPrefix(scope, model.ScopeProjPfx),
		},
	}
}

func retrieveOf(hits ...model.Hit) client.RetrieveResult {
	return client.RetrieveResult{Resp: model.RetrieveResponse{Hits: hits}}
}

// TestAssessDedupesSameSourceRef 同 ref 新旧两版不得双计 n/mean（answer_credit 虚高）。
func TestAssessDedupesSameSourceRef(t *testing.T) {
	p := testPipeline()
	res := retrieveOf(
		hit("r.md#~0", "规则: 超时 = 30 秒", 0.92, model.StatusActive, model.SourceFormal, "project:proj-alpha", 2, "e_new"),
		hit("r.md#~0", "规则: 超时 = 60 秒", 0.88, model.StatusHistorical, model.SourceFormal, "project:proj-alpha", 1, "e_old"),
	)
	asmt := p.assess(res, "proj-alpha", 1)
	if asmt.n != 1 {
		t.Fatalf("同 source_ref 只应计 1 条独立证据，得 n=%d", asmt.n)
	}
	// 只按生效版计：credit=1.0 → answer = 0.4*1+0.4*1+0.2*(1/3)
	want := 0.4*1.0 + 0.4*1.0 + 0.2*(1.0/3.0)
	if asmt.answerCredit < want-1e-9 || asmt.answerCredit > want+1e-9 {
		t.Fatalf("answer_credit 应=%.4f（只计生效版），得 %.4f", want, asmt.answerCredit)
	}
	// 历史版仍展示（带 ⚠️ 状态标签）
	if len(asmt.scored) != 2 {
		t.Fatalf("历史版应仍在展示集内，得 %d 条", len(asmt.scored))
	}
	var sawHistorical bool
	for _, s := range asmt.scored {
		if s.hit.Meta.Status == model.StatusHistorical {
			sawHistorical = true
		}
	}
	if !sawHistorical {
		t.Fatal("历史版应保留展示")
	}
}

// TestDedupCreditsSlotIndex 回归：同 ref 的新版本排在 fuse 序非末位时，
// credit 必须写回该 ref 自己的槽位（不能写进别人的槽位，也不能留下历史版 credit）。
func TestDedupCreditsSlotIndex(t *testing.T) {
	// 交错顺序：[历史版 refA, 另一 refB, 生效版 refA]
	hist := hit("a.md#~0", "历史版", 0.95, model.StatusHistorical, model.SourceFormal, "project:proj-alpha", 1, "e1")
	other := hit("b.md#~0", "另一 ref", 0.90, model.StatusActive, model.SourceMeeting, model.ScopeGlobal, 1, "e2")
	cur := hit("a.md#~0", "生效版", 0.80, model.StatusActive, model.SourceFormal, "project:proj-alpha", 2, "e3")
	sigs := []scoredEv{
		{hit: hist, evCredit: 0.775},
		{hit: other, evCredit: 0.835},
		{hit: cur, evCredit: 1.0},
	}
	credits := dedupCredits(sigs)
	if len(credits) != 2 {
		t.Fatalf("去重后应 2 个独立证据槽位，得 %d: %v", len(credits), credits)
	}
	// 槽位 0 = refA（应被生效版 1.0 占据，不能残留历史版 0.775）
	if math.Abs(credits[0]-1.0) > 1e-9 {
		t.Fatalf("槽位 0 应为 refA 生效版 credit=1.0，得 %v", credits[0])
	}
	// 槽位 1 = refB（不应被 refA 的 credit 覆盖）
	if math.Abs(credits[1]-0.835) > 1e-9 {
		t.Fatalf("槽位 1 应为 refB credit=0.835，得 %v", credits[1])
	}
}

// TestAssessDedupesInterleavedVersions 回归：交错排序下 n/mean/max 与 answer_credit 正确。
func TestAssessDedupesInterleavedVersions(t *testing.T) {
	p := testPipeline()
	// fuse 序由 sim×credit 决定：历史版 sim 高排前，另一 ref 居中，生效版排后
	hist := hit("a.md#~0", "历史版", 0.95, model.StatusHistorical, model.SourceFormal, "project:proj-alpha", 1, "e1")
	other := hit("b.md#~0", "另一 ref", 0.90, model.StatusActive, model.SourceMeeting, model.ScopeGlobal, 1, "e2")
	cur := hit("a.md#~0", "生效版", 0.80, model.StatusActive, model.SourceFormal, "project:proj-alpha", 2, "e3")
	asmt := p.assess(retrieveOf(hist, other, cur), "proj-alpha", 1)
	if len(asmt.scored) != 3 {
		t.Fatalf("证据集应保留 3 条（历史版仅展示），得 %d", len(asmt.scored))
	}
	if asmt.scored[0].hit.Meta.SourceRef != "a.md#~0" || asmt.scored[2].hit.Meta.SourceRef != "a.md#~0" {
		t.Fatalf("fuse 序应为 [a,b,a]，得 %v", refsOf(asmt))
	}
	if asmt.n != 2 {
		t.Fatalf("独立证据数应为 2（同 ref 双版只计一次），得 n=%d", asmt.n)
	}
	// answer_credit = 0.4*max(1.0) + 0.4*mean(1.0,0.835) + 0.2*min(1,2/3)
	want := 0.4*1.0 + 0.4*(1.0+0.835)/2 + 0.2*(2.0/3.0)
	if math.Abs(asmt.answerCredit-want) > 1e-6 {
		t.Fatalf("answer_credit 应=%.6f（只计生效版），得 %.6f", want, asmt.answerCredit)
	}
	// 复算防回归：错误实现会得到 0.888333（历史版残留 + 另一 ref 被覆盖）
	if math.Abs(asmt.answerCredit-0.8883333) < 1e-6 {
		t.Fatalf("answer_credit 仍是错误实现的 0.888333")
	}
}

// refsOf 取证据集的 source_ref 序列（测试辅助）。
func refsOf(asmt assessment) []string {
	out := make([]string, 0, len(asmt.scored))
	for _, s := range asmt.scored {
		out = append(out, s.hit.Meta.SourceRef)
	}
	return out
}

// TestAssessTriggerIntegration 触发表集成：证据质量 → 动作分档（契约 §5）。
func TestAssessTriggerIntegration(t *testing.T) {
	cases := []struct {
		name   string
		hits   []model.Hit
		gate   int
		expect string
	}{
		{
			name:   "强证据→A0",
			hits:   []model.Hit{hit("a.md#~0", "正式规则", 0.95, model.StatusActive, model.SourceFormal, "project:proj-alpha", 1, "e1")},
			gate:   1,
			expect: credit.ActionA0,
		},
		{
			name:   "通用会议证据→A1",
			hits:   []model.Hit{hit("g.md#~0", "会议结论", 0.9, model.StatusActive, model.SourceMeeting, model.ScopeGlobal, 1, "e2")},
			gate:   1,
			expect: credit.ActionA1,
		},
		{
			name:   "邻域历史群聊→A2",
			hits:   []model.Hit{hit("o.md#~0", "群聊旧结论", 0.9, model.StatusHistorical, model.SourceChat, "org:other", 1, "e3")},
			gate:   1,
			expect: credit.ActionA2,
		},
		{
			name:   "零合格证据→A4",
			hits:   nil,
			gate:   1,
			expect: credit.ActionA4,
		},
		{
			name:   "低于相关性门槛→A4",
			hits:   []model.Hit{hit("a.md#~0", "无关内容", 0.10, model.StatusActive, model.SourceFormal, "project:proj-alpha", 1, "e4")},
			gate:   1,
			expect: credit.ActionA4,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p := testPipeline()
			asmt := p.assess(retrieveOf(c.hits...), "proj-alpha", c.gate)
			dec := p.calc.Trigger(c.gate, asmt.answerCredit, asmt.conflictFlag, asmt.n)
			if dec.Action != c.expect {
				t.Fatalf("应 %s，得 %s（credit=%.4f n=%d）", c.expect, dec.Action, asmt.answerCredit, asmt.n)
			}
		})
	}
}

// TestTriggerConflictHardTrigger 硬触发优先：未消解冲突 → A3（不分档）。
func TestTriggerConflictHardTrigger(t *testing.T) {
	p := testPipeline()
	h1 := hit("a.md#~0", "超时 60 秒", 0.9, model.StatusActive, model.SourceFormal, "project:proj-alpha", 1, "e1")
	h2 := hit("m.md#~0", "超时 30 秒", 0.88, model.StatusActive, model.SourceMeeting, "project:proj-alpha", 1, "e2")
	h1.Meta.Conflict = true
	h1.Meta.ConflictWith = []string{"e2"}
	h2.Meta.Conflict = true
	h2.Meta.ConflictWith = []string{"e1"}
	asmt := p.assess(retrieveOf(h1, h2), "proj-alpha", 1)
	if !asmt.conflictFlag {
		t.Fatal("双方都在剪枝集应判未消解冲突")
	}
	dec := p.calc.Trigger(1, asmt.answerCredit, asmt.conflictFlag, asmt.n)
	if dec.Action != credit.ActionA3 {
		t.Fatalf("应 A3，得 %s", dec.Action)
	}
}

// TestA3CardUsesRealConflictPair A3 卡片渲染真实冲突对（不是"前两条带 conflict 标记"）。
func TestA3CardUsesRealConflictPair(t *testing.T) {
	p := testPipeline()
	h1 := hit("a.md#~0", "甲方规则：超时 60 秒", 0.9, model.StatusActive, model.SourceFormal, "project:proj-alpha", 1, "e1")
	h2 := hit("m.md#~0", "乙方规则：超时 30 秒", 0.88, model.StatusActive, model.SourceMeeting, "project:proj-alpha", 1, "e2")
	// e3 也带 conflict 标记，但它的伙伴 e4 不在剪枝集 → 不是一对真实冲突
	h3 := hit("x.md#~0", "无关冲突项：其他规则", 0.5, model.StatusActive, model.SourceChat, "project:proj-alpha", 1, "e3")
	h1.Meta.Conflict, h1.Meta.ConflictWith = true, []string{"e2"}
	h2.Meta.Conflict, h2.Meta.ConflictWith = true, []string{"e1"}
	h3.Meta.Conflict, h3.Meta.ConflictWith = true, []string{"e4"}

	asmt := p.assess(retrieveOf(h1, h2, h3), "proj-alpha", 1)
	card := a3Card(asmt)
	if !strings.Contains(card, "甲方规则：超时 60 秒") || !strings.Contains(card, "乙方规则：超时 30 秒") {
		t.Fatalf("卡片应渲染真实冲突对甲/乙：\n%s", card)
	}
	if strings.Contains(card, "无关冲突项") {
		t.Fatalf("卡片不应取非配对条目：\n%s", card)
	}
	// 日期不是版本号
	if strings.Contains(card, "，v1，") {
		t.Fatalf("日期位不应填版本号：\n%s", card)
	}
}

// TestA2TemporalUsesRealVersions A2 时效分支取真实历史/生效条目，不填字面量。
func TestA2TemporalUsesRealVersions(t *testing.T) {
	p := testPipeline()
	old := hit("r.md#超时~3", "旧规则：超时 60 秒", 0.9, model.StatusHistorical, model.SourceFormal, "project:proj-alpha", 1, "e1")
	cur := hit("r.md#超时~3", "新规则：超时 30 秒", 0.88, model.StatusActive, model.SourceFormal, "project:proj-alpha", 2, "e2")
	asmt := p.assess(retrieveOf(old, cur), "proj-alpha", 1)
	out := a2Clarification("fresh", "proj-alpha", "智能广告平台", asmt)
	if !strings.Contains(out, "r.md#超时~3") {
		t.Fatalf("应填真实 source_ref：\n%s", out)
	}
	if !strings.Contains(out, "v1") || !strings.Contains(out, "v2") {
		t.Fatalf("应填真实版本号：\n%s", out)
	}
	// 证据池里没有历史/生效版时回落字面量
	empty := assessment{}
	out2 := a2Clarification("fresh", "proj-alpha", "智能广告平台", empty)
	if !strings.Contains(out2, "旧版本") || !strings.Contains(out2, "新版本") {
		t.Fatalf("缺证据时应回落字面量：\n%s", out2)
	}
}

// TestLogRetrieveSignalBreakdown trace 需落五信号分解 + 池统计（机判复算）。
func TestLogRetrieveSignalBreakdown(t *testing.T) {
	p := testPipeline()
	res := retrieveOf(
		hit("a.md#~0", "正式规则", 0.95, model.StatusActive, model.SourceFormal, "project:proj-alpha", 1, "e1"),
		hit("b.md#~0", "低相关", 0.10, model.StatusActive, model.SourceChat, "project:proj-alpha", 1, "e2"),
	)
	asmt := p.assess(res, "proj-alpha", 1)
	var fields map[string]any
	log := func(kind string, f map[string]any) {
		if kind == "retrieve" {
			fields = f
		}
	}
	logRetrieve(log, asmt, false)
	if fields == nil {
		t.Fatal("未落 retrieve 记录")
	}
	if fields["pool_size"] != 2 {
		t.Fatalf("pool_size 应为 2，得 %v", fields["pool_size"])
	}
	if fields["dropped_by_min_sim"] != 1 {
		t.Fatalf("dropped_by_min_sim 应为 1，得 %v", fields["dropped_by_min_sim"])
	}
	hits, ok := fields["hits"].([]map[string]any)
	if !ok || len(hits) == 0 {
		t.Fatalf("hits 缺失: %v", fields["hits"])
	}
	h := hits[0]
	for _, k := range []string{"fresh", "auth", "scope_fit", "anchor", "conflict_signal", "sim", "norm_sim"} {
		if _, ok := h[k]; !ok {
			t.Fatalf("命中记录缺字段 %s: %+v", k, h)
		}
	}
}

// TestRecheckCitationsSendsQuote 回验须带摘录指纹（引用条目正文前 16 字）。
func TestRecheckCitationsSendsQuote(t *testing.T) {
	var got model.ResolveRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&got)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(model.ResolveResponse{State: model.AnchorResolved})
	}))
	defer srv.Close()

	cfg := testCfg()
	p := &Pipeline{cfg: cfg, calc: credit.NewCalculator(cfg), tools: client.NewToolClient(srv.URL, "tok", "")}
	text := "规则: 超时 = 60 秒，失败重试至多 2 次"
	result := &TurnResult{Evidence: []EvidenceOut{{SourceRef: "r.md#~0", Text: text}}}
	answer := "超时为 60 秒 [r.md#~0]"
	p.recheckCitations(context.Background(), func(string, map[string]any) {}, result, answer)
	if got.Quote == "" {
		t.Fatal("回验必须带 Quote（摘录指纹）")
	}
	want := string([]rune(strings.TrimSpace(text))[:16])
	if got.Quote != want {
		t.Fatalf("Quote 应为正文前 16 字 %q，得 %q", want, got.Quote)
	}
	if len(result.Citations) != 1 {
		t.Fatalf("resolved 应记入 citations，得 %v", result.Citations)
	}
}

// TestA1MissingAspect A1 尾部按最低信号分支给对应说法。
func TestA1MissingAspect(t *testing.T) {
	cases := map[string]string{
		"fresh":    "生效版本确认",
		"scope":    "项目内专属约定",
		"auth":     "权威来源",
		"anchor":   "可定位的原文",
		"evidence": "缺失规则面",
	}
	for lowest, want := range cases {
		if got := missingAspectCN(lowest); got != want {
			t.Fatalf("lowest=%s 应 %q，得 %q", lowest, want, got)
		}
	}
}

// newToolServer 造一个假服务端：按调用序返回不同的命中集。
func newToolServer(t *testing.T, hitsSeq [][]model.Hit) *httptest.Server {
	t.Helper()
	var n int
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/projects", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode([]model.ProjectView{})
	})
	mux.HandleFunc("POST /v1/retrieve", func(w http.ResponseWriter, r *http.Request) {
		i := n
		n++
		if i >= len(hitsSeq) {
			i = len(hitsSeq) - 1
		}
		_ = json.NewEncoder(w).Encode(model.RetrieveResponse{Hits: hitsSeq[i]})
	})
	mux.HandleFunc("POST /v1/resolve", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(model.ResolveResponse{State: model.AnchorResolved})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

// newLLMServer 造一个假 LLM：固定内容 + token 用量。
func newLLMServer(t *testing.T, content string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{map[string]any{
				"message": map[string]any{"content": content},
			}},
			"usage": map[string]any{"prompt_tokens": 100, "completion_tokens": 20, "total_tokens": 120},
		})
	}))
	t.Cleanup(srv.Close)
	return srv
}

// newCapturingLLMServer 记录每次生成的 system prompt，供版本溯源与重生成路径断言。
func newCapturingLLMServer(t *testing.T, content string, systems chan<- string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []llm.Message `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("解码 LLM 请求失败: %v", err)
		}
		if len(req.Messages) > 0 {
			systems <- req.Messages[0].Content
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{map[string]any{
				"message": map[string]any{"content": content},
			}},
			"usage": map[string]any{"prompt_tokens": 100, "completion_tokens": 20, "total_tokens": 120},
		})
	}))
	t.Cleanup(srv.Close)
	return srv
}

// TestTurnPromptVersionProvenanceAndRegeneration 验证 A1 首次生成与补检索升级 A0
// 都使用配置版本，并且 TurnResult 与 turn_start trace 记录同一实际版本。
func TestTurnPromptVersionProvenanceAndRegeneration(t *testing.T) {
	cases := []struct {
		name, configured, want string
	}{
		{name: "零值默认", configured: "", want: prompt.VersionGen},
		{name: "显式gen-v2", configured: prompt.VersionGen, want: prompt.VersionGen},
		{name: "gen-v3", configured: prompt.VersionGenV3, want: prompt.VersionGenV3},
		{name: "gen-v4", configured: prompt.VersionGenV4, want: prompt.VersionGenV4},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			first := []model.Hit{hit("r.md#~0", "会议结论：超时 30 秒", 0.9, model.StatusActive, model.SourceMeeting, model.ScopeGlobal, 1, "e1")}
			second := []model.Hit{hit("r.md#~0", "正式规则：超时 30 秒", 0.95, model.StatusActive, model.SourceFormal, "project:proj-alpha", 2, "e2")}
			toolSrv := newToolServer(t, [][]model.Hit{first, second})
			systems := make(chan string, 4)
			llmSrv := newCapturingLLMServer(t, "超时为 30 秒 [r.md#~0]", systems)

			cfg := testCfg()
			cfg.Prompt.GenVersion = tc.configured
			dir := t.TempDir()
			sink, err := trace.NewSink(dir)
			if err != nil {
				t.Fatal(err)
			}
			lm := llm.New(llmSrv.URL, "test-model", "", 1024, 0)
			tools := client.NewToolClient(toolSrv.URL, "tok", "")
			p := New(cfg, lm, tools, sink, nil)

			res, err := p.Turn(context.Background(), TurnInput{
				Question: "接口超时是多少", ExplicitProject: "proj-alpha", CorrelationID: "corr-version",
			})
			if err != nil {
				t.Fatal(err)
			}
			if res.Action != credit.ActionA0 {
				t.Fatalf("补检索后应升级 A0，得 %s（credit=%.3f）", res.Action, res.AnswerCredit)
			}
			if res.PromptVersion != tc.want {
				t.Fatalf("TurnResult.prompt_version: want %q got %q", tc.want, res.PromptVersion)
			}
			if len(systems) != 2 {
				t.Fatalf("A1 首次生成与升级重生成应共 2 次，得 %d", len(systems))
			}
			for i := 0; i < 2; i++ {
				sys := <-systems
				switch tc.want {
				case prompt.VersionGenV3:
					if !strings.Contains(sys, "①证据核对") || strings.Contains(sys, "输出：先结论后依据") {
						t.Fatalf("第 %d 次生成未使用 gen-v3: %s", i+1, sys)
					}
				case prompt.VersionGenV4:
					if !strings.Contains(sys, "输出：先结论后依据") || !strings.Contains(sys, "断言—证据边界：") || strings.Contains(sys, "①证据核对") {
						t.Fatalf("第 %d 次生成未使用 gen-v4: %s", i+1, sys)
					}
				default:
					if !strings.Contains(sys, "输出：先结论后依据") || strings.Contains(sys, "①证据核对") {
						t.Fatalf("第 %d 次生成未使用 gen-v2: %s", i+1, sys)
					}
				}
			}

			raw, err := os.ReadFile(sink.Path(res.TraceID))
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
				if rec.Fields["prompt_version"] != tc.want || !ok || versions["gen"] != tc.want {
					t.Fatalf("turn_start 未记录实际 gen 版本 %q: %+v", tc.want, rec.Fields)
				}
			}
			if !sawStart {
				t.Fatal("trace 缺 turn_start")
			}
		})
	}
}

// TestTurnRejectsInvalidPromptVersion 即使绕过 config.Load，非法版本也必须在调用 LLM 前失败。
func TestTurnRejectsInvalidPromptVersion(t *testing.T) {
	cfg := testCfg()
	cfg.Prompt.GenVersion = "gen-v5"
	p := &Pipeline{cfg: cfg}
	if _, err := p.Turn(context.Background(), TurnInput{Question: "q"}); err == nil || !strings.Contains(err.Error(), "gen_version") {
		t.Fatalf("非法 prompt 版本必须 fail-closed，得 err=%v", err)
	}
}

// TestTurnResultPromptVersionJSON 验证 omitempty 语义与 populated provenance。
func TestTurnResultPromptVersionJSON(t *testing.T) {
	empty, err := json.Marshal(TurnResult{})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(empty), "prompt_version") {
		t.Fatalf("空 TurnResult 不应输出 prompt_version: %s", empty)
	}
	populated, err := json.Marshal(TurnResult{PromptVersion: prompt.VersionGenV3})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(populated), `"prompt_version":"gen-v3"`) {
		t.Fatalf("Populated TurnResult 缺 prompt_version: %s", populated)
	}
}

// TestTurnA1UpgradeKeepsCitations A1→A0 升级后引用回验必须生效（citations 非空）+ token usage 回填。
func TestTurnA1UpgradeKeepsCitations(t *testing.T) {
	// 第 1 轮检索：中等信用 → A1；补检索后：强信用 → 升级 A0
	first := []model.Hit{hit("r.md#~0", "会议结论：超时 30 秒", 0.9, model.StatusActive, model.SourceMeeting, model.ScopeGlobal, 1, "e1")}
	second := []model.Hit{hit("r.md#~0", "正式规则：超时 30 秒", 0.95, model.StatusActive, model.SourceFormal, "project:proj-alpha", 2, "e2")}
	srv := newToolServer(t, [][]model.Hit{first, second})
	llmSrv := newLLMServer(t, "超时为 30 秒 [r.md#~0]")

	cfg := testCfg()
	dir := t.TempDir()
	sink, err := trace.NewSink(dir)
	if err != nil {
		t.Fatal(err)
	}
	lm := llm.New(llmSrv.URL, "test-model", "", 1024, 0)
	tools := client.NewToolClient(srv.URL, "tok", "")
	p := New(cfg, lm, tools, sink, nil)

	res, err := p.Turn(context.Background(), TurnInput{
		Question: "接口超时是多少", ExplicitProject: "proj-alpha",
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Action != credit.ActionA0 {
		t.Fatalf("补检索后应升级 A0，得 %s（credit=%.3f）", res.Action, res.AnswerCredit)
	}
	if len(res.Citations) == 0 {
		t.Fatalf("升级 A0 后引用回验必须生效（citations 非空），evidence=%d", len(res.Evidence))
	}
	if res.TokenUsage.Total <= 0 {
		t.Fatalf("token usage 必须回填到结果，得 %+v", res.TokenUsage)
	}
	if res.TokenUsage.Total != 240 {
		t.Fatalf("两轮生成应累计 240 token，得 %d", res.TokenUsage.Total)
	}
	// R3：citations 只能是最终答案（升级后 A0）的引用，必须 ⊆ 最终证据集
	finalRefs := map[string]bool{}
	for _, e := range res.Evidence {
		finalRefs[e.SourceRef] = true
	}
	for _, c := range res.Citations {
		if !finalRefs[c] {
			t.Fatalf("citation %q 不在最终证据集内（citations 应 ⊆ evidence）", c)
		}
	}
	// A1 轮的引用在 trace 的 supplement_upgrade.a1_citations 单独留档
	files, err := filepath.Glob(filepath.Join(dir, "*.jsonl"))
	if err != nil || len(files) == 0 {
		t.Fatalf("未找到 trace 文件: %v", err)
	}
	var sawA1Field bool
	for _, f := range files {
		raw, _ := os.ReadFile(f)
		for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
			if !strings.Contains(line, "supplement_upgrade") {
				continue
			}
			var rec struct {
				Kind   string         `json:"kind"`
				Fields map[string]any `json:"fields"`
			}
			if err := json.Unmarshal([]byte(line), &rec); err != nil {
				t.Fatal(err)
			}
			if _, ok := rec.Fields["a1_citations"]; ok {
				sawA1Field = true
			}
		}
	}
	if !sawA1Field {
		t.Fatal("supplement_upgrade 记录应含 a1_citations 字段（A1 轮引用单独留档）")
	}
}

// TestTurnErrorPathWritesTraceEnd 错误路径（retrieve 失败）也必须有 turn_error + turn_end 终结行。
func TestTurnErrorPathWritesTraceEnd(t *testing.T) {
	cfg := testCfg()
	dir := t.TempDir()
	sink, err := trace.NewSink(dir)
	if err != nil {
		t.Fatal(err)
	}
	// 服务端 403（越权）：retrieve 直接报错
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(403)
		_ = json.NewEncoder(w).Encode(model.ErrorBody{Error: model.ErrorDetail{Code: "forbidden", Message: "denied"}})
	}))
	defer bad.Close()
	llmSrv := newLLMServer(t, "x")
	lm := llm.New(llmSrv.URL, "test-model", "", 1024, 0)
	tools := client.NewToolClient(bad.URL, "tok", "")
	p := New(cfg, lm, tools, sink, nil)

	if _, err := p.Turn(context.Background(), TurnInput{
		Question: "构建命令是什么", ExplicitProject: "proj-alpha", CorrelationID: "corr-err",
	}); err == nil {
		t.Fatal("403 应导致 Turn 报错")
	}
	assertTraceHasEnd(t, dir, "corr-err")
}

// assertTraceHasEnd 断言该 correlation_id 的 trace 里有 turn_error 与 turn_end 终结行。
func assertTraceHasEnd(t *testing.T, dir, corr string) {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(dir, "*.jsonl"))
	if err != nil || len(files) == 0 {
		t.Fatalf("未找到 trace 文件: %v", err)
	}
	var kinds []string
	var errField string
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
			if line == "" {
				continue
			}
			var rec struct {
				Kind          string         `json:"kind"`
				CorrelationID string         `json:"correlation_id"`
				Fields        map[string]any `json:"fields"`
			}
			if err := json.Unmarshal([]byte(line), &rec); err != nil {
				t.Fatal(err)
			}
			if rec.CorrelationID != corr {
				continue
			}
			kinds = append(kinds, rec.Kind)
			if rec.Kind == "turn_error" {
				errField, _ = rec.Fields["error"].(string)
			}
		}
	}
	var hasErr, hasEnd bool
	for _, k := range kinds {
		if k == "turn_error" {
			hasErr = true
		}
		if k == "turn_end" {
			hasEnd = true
		}
	}
	if !hasErr {
		t.Fatalf("错误路径缺 turn_error 终结行: %v", kinds)
	}
	if !hasEnd {
		t.Fatalf("错误路径缺 turn_end 终结行: %v", kinds)
	}
	if errField == "" {
		t.Fatal("turn_error 应含 error 字段")
	}
}
