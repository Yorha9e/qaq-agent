package pipeline

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/Yorha9e/qaq-agent/internal/client"
	"github.com/Yorha9e/qaq-agent/internal/credit"
	"github.com/Yorha9e/qaq-agent/internal/llm"
	"github.com/Yorha9e/qaq-agent/internal/model"
	"github.com/Yorha9e/qaq-agent/internal/slots"
	"github.com/Yorha9e/qaq-agent/internal/trace"
)

// TestTurnShadowTogglePreservesOnlineBehavior proves that shadow sees the full
// sorted pool and may reserve a different hypothetical pair, while every online
// result field remains exactly the baseline result.
//
// F9：假 LLM 记录**请求体原文**，并断言 shadow off/on 两次运行的 prompt 请求体
// 逐字一致——固定回答的 mock 只能证明「答案没变」，证明不了「prompt 没变」。
func TestTurnShadowTogglePreservesOnlineBehavior(t *testing.T) {
	baseA := hit("base-a.md#~0", "timeout_config 当前规则甲", 0.99, model.StatusActive, model.SourceFormal, "project:proj-alpha", 1, "base-a")
	baseB := hit("base-b.md#~0", "timeout_config 当前规则乙", 0.98, model.StatusActive, model.SourceFormal, "project:proj-alpha", 1, "base-b")
	conflictA := hit("conflict-a.md#~0", "timeout_config 冲突甲方", 0.80, model.StatusActive, model.SourceFormal, "project:proj-alpha", 1, "conflict-a")
	conflictB := hit("conflict-b.md#~0", "timeout_config 冲突乙方", 0.79, model.StatusActive, model.SourceFormal, "project:proj-alpha", 1, "conflict-b")
	conflictA.Meta.Conflict, conflictA.Meta.ConflictWith = true, []string{"conflict-b"}
	conflictB.Meta.Conflict, conflictB.Meta.ConflictWith = true, []string{"conflict-a"}
	hits := []model.Hit{baseA, baseB, conflictA, conflictB}
	question := "面对这组文档冲突，应返回什么动作？请处理 timeout_config。"

	run := func(enabled bool) (TurnResult, []map[string]any, []string) {
		t.Helper()
		cfg := testCfg()
		cfg.Credit.ContextBudget = 2
		cfg.Shadow.Enable = enabled
		dir := t.TempDir()
		sink, err := trace.NewSink(dir)
		if err != nil {
			t.Fatal(err)
		}
		toolSrv := newToolServer(t, [][]model.Hit{hits})
		llmSrv, bodies := newRecordingLLMServer(t, "基线答案 [base-a.md#~0]")
		p := New(cfg, llm.New(llmSrv.URL, "test-model", "", 1024, 0), client.NewToolClient(toolSrv.URL, "tok", ""), sink, nil)
		result, err := p.Turn(context.Background(), TurnInput{
			Question: question, ExplicitProject: "proj-alpha", CorrelationID: "shadow-toggle",
		})
		if err != nil {
			t.Fatal(err)
		}
		return result, readShadowTraceEvents(t, dir), *bodies
	}

	off, offEvents, offBodies := run(false)
	on, onEvents, onBodies := run(true)

	if off.Action != credit.ActionA0 {
		t.Fatalf("test premise: baseline should be A0, got %s", off.Action)
	}
	if off.Answer != on.Answer || off.Action != on.Action || off.AnswerCredit != on.AnswerCredit || off.ConflictFlag != on.ConflictFlag {
		t.Fatalf("shadow changed online result:\noff=%+v\non=%+v", off, on)
	}
	if !reflect.DeepEqual(off.Evidence, on.Evidence) {
		t.Fatalf("shadow changed evidence:\noff=%+v\non=%+v", off.Evidence, on.Evidence)
	}
	if !reflect.DeepEqual(off.Citations, on.Citations) {
		t.Fatalf("shadow changed citations: off=%v on=%v", off.Citations, on.Citations)
	}
	if off.Shadow != nil {
		t.Fatalf("disabled shadow must be omitted, got %+v", off.Shadow)
	}
	if on.Shadow == nil {
		t.Fatal("enabled shadow must be returned")
	}
	if on.Shadow.Decision.PredictedAction != slots.ActionA3 || on.Shadow.Decision.DeliverableAction != slots.ActionA3 {
		t.Fatalf("shadow should observe a relevant dual-ready conflict: %+v", on.Shadow)
	}
	if !reflect.DeepEqual(on.Shadow.BaselineRefs, []string{"base-a.md#~0", "base-b.md#~0"}) {
		t.Fatalf("shadow baseline must be the pruned online top-k: %v", on.Shadow.BaselineRefs)
	}
	if !reflect.DeepEqual(on.Shadow.SelectedRefs, []string{"conflict-a.md#~0", "conflict-b.md#~0"}) {
		t.Fatalf("shadow must reserve the lower-ranked conflict pair from the full pool: %v", on.Shadow.SelectedRefs)
	}
	if !reflect.DeepEqual(on.Shadow.Decision.ReservedRefs, on.Shadow.SelectedRefs) {
		t.Fatalf("reserved refs mismatch: %+v", on.Shadow.Decision)
	}
	if !reflect.DeepEqual(on.Shadow.Decision.DisplacedRefs, on.Shadow.BaselineRefs) {
		t.Fatalf("displaced refs mismatch: %+v", on.Shadow.Decision)
	}

	if len(offEvents) != 0 {
		t.Fatalf("disabled shadow must not emit slot_shadow events: %+v", offEvents)
	}
	if len(onEvents) != 1 {
		t.Fatalf("enabled shadow must emit exactly one slot_shadow event: %+v", onEvents)
	}
	decision, ok := onEvents[0]["decision"].(map[string]any)
	if !ok || decision["predicted_action"] != slots.ActionA3 {
		t.Fatalf("slot_shadow trace must contain the relation-level decision: %+v", onEvents[0])
	}

	offJSON, err := json.Marshal(off)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(offJSON), `"shadow"`) {
		t.Fatalf("disabled shadow changed JSON shape: %s", offJSON)
	}
	onJSON, err := json.Marshal(on)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(onJSON), `"shadow"`) {
		t.Fatalf("enabled shadow missing from JSON: %s", onJSON)
	}

	// F9：prompt 请求体逐字一致（固定回答的 mock 证明不了这一点）。
	if len(offBodies) == 0 {
		t.Fatal("no LLM request recorded")
	}
	if len(offBodies) != len(onBodies) {
		t.Fatalf("shadow changed LLM call count: off=%d on=%d", len(offBodies), len(onBodies))
	}
	for i := range offBodies {
		if offBodies[i] != onBodies[i] {
			t.Fatalf("shadow changed prompt request body #%d:\noff=%s\non=%s", i, offBodies[i], onBodies[i])
		}
	}
}

// TestTurnShadowSupplementRoundFollowsFinalEvidence 覆盖补检索轮（F6）：
// A1 → A0 升级后最终证据来自补检索轮，shadow 必须随之覆盖，
// 且 trace 事件要标出 round（initial / supplement）。
func TestTurnShadowSupplementRoundFollowsFinalEvidence(t *testing.T) {
	// 首轮：中信用 → A1（走补检索）；补检索轮：强信用 → 升级 A0。
	first := []model.Hit{
		hit("first.md#~0", "会议结论：timeout_config 取 30 秒", 0.80, model.StatusActive, model.SourceMeeting, model.ScopeGlobal, 1, "first"),
	}
	second := []model.Hit{
		hit("second.md#~0", "正式规则：timeout_config 取 30 秒", 0.99, model.StatusActive, model.SourceFormal, "project:proj-alpha", 2, "second"),
	}
	cfg := testCfg()
	cfg.Shadow.Enable = true
	dir := t.TempDir()
	sink, err := trace.NewSink(dir)
	if err != nil {
		t.Fatal(err)
	}
	toolSrv := newToolServer(t, [][]model.Hit{first, second})
	llmSrv := newLLMServer(t, "答案 [second.md#~0]")
	p := New(cfg, llm.New(llmSrv.URL, "test-model", "", 1024, 0), client.NewToolClient(toolSrv.URL, "tok", ""), sink, nil)

	res, err := p.Turn(context.Background(), TurnInput{
		Question: "接口超时是多少", ExplicitProject: "proj-alpha", CorrelationID: "shadow-supplement",
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Action != credit.ActionA0 {
		t.Fatalf("test premise: supplement round should upgrade to A0, got %s", res.Action)
	}
	if res.Shadow == nil {
		t.Fatal("enabled shadow must be returned")
	}
	if res.Shadow.Round != shadowRoundSupplement {
		t.Fatalf("shadow must follow the final evidence round, got %q", res.Shadow.Round)
	}
	for _, e := range res.Evidence {
		if e.SourceRef == "second.md#~0" && res.Shadow.BaselineRefs[0] != "second.md#~0" {
			t.Fatalf("shadow baseline must match the final evidence set: %v vs %v", res.Shadow.BaselineRefs, res.Evidence)
		}
	}
	events := readShadowTraceEvents(t, dir)
	rounds := map[string]bool{}
	for _, event := range events {
		round, _ := event["round"].(string)
		rounds[round] = true
	}
	if !rounds[shadowRoundInitial] || !rounds[shadowRoundSupplement] {
		t.Fatalf("trace must record both shadow rounds, got %v", rounds)
	}
}

// newRecordingLLMServer 造一个会**记录请求体原文**的假 LLM：固定回答 + 记录 prompt body。
func newRecordingLLMServer(t *testing.T, content string) (*httptest.Server, *[]string) {
	t.Helper()
	bodies := &[]string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		*bodies = append(*bodies, string(raw))
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{map[string]any{
				"message": map[string]any{"content": content},
			}},
			"usage": map[string]any{"prompt_tokens": 100, "completion_tokens": 20, "total_tokens": 120},
		})
	}))
	t.Cleanup(srv.Close)
	return srv, bodies
}

func readShadowTraceEvents(t *testing.T, dir string) []map[string]any {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(dir, "*.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var events []map[string]any
	for _, path := range files {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
			if line == "" {
				continue
			}
			var record struct {
				Kind   string         `json:"kind"`
				Fields map[string]any `json:"fields"`
			}
			if err := json.Unmarshal([]byte(line), &record); err != nil {
				t.Fatal(err)
			}
			if record.Kind == "slot_shadow" {
				events = append(events, record.Fields)
			}
		}
	}
	return events
}
