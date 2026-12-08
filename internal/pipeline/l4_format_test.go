package pipeline

import (
	"context"
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/Yorha9e/qaq-agent/internal/client"
	"github.com/Yorha9e/qaq-agent/internal/llm"
	"github.com/Yorha9e/qaq-agent/internal/model"
	"github.com/Yorha9e/qaq-agent/internal/prompt"
	"github.com/Yorha9e/qaq-agent/internal/trace"
)

func TestPipelineL4FormatDefaultAndFailClosed(t *testing.T) {
	p := &Pipeline{cfg: testCfg()}
	if got := p.l4Format(); got != prompt.L4FormatBaseline {
		t.Fatalf("pipeline l4_format 缺省=%q, want baseline", got)
	}
	p.cfg.Prompt.L4Format = "invalid"
	if _, err := p.Turn(context.Background(), TurnInput{Question: "q"}); err == nil || !strings.Contains(err.Error(), "l4_format") {
		t.Fatalf("pipeline 非法 l4_format 必须 fail-closed, got err=%v", err)
	}
}

func TestPipelineL4FormatsPreserveEvidenceAndRecordProvenance(t *testing.T) {
	hits := []model.Hit{
		hit("beta/doc.md#~0", "beta 规则", 0.95, model.StatusActive, model.SourceFormal, "project:proj-beta", 1, "e1"),
		hit("global/doc.md#~0", "global 规则", 0.90, model.StatusActive, model.SourceFormal, model.ScopeGlobal, 1, "e2"),
		hit("alpha/doc.md#~0", "alpha 规则", 0.85, model.StatusActive, model.SourceFormal, "project:proj-alpha", 1, "e3"),
	}
	formats := []string{prompt.L4FormatBaseline, prompt.L4FormatMetaHeader, prompt.L4FormatMetaRole}
	var baseline TurnResult
	var baselinePromptRefs []string
	for i, format := range formats {
		toolSrv := newToolServer(t, [][]model.Hit{hits})
		users := make(chan string, 4)
		llmSrv := newEvidenceOrderLLMServer(t, users)
		cfg := testCfg()
		cfg.Prompt.L4Format = format
		sink, err := trace.NewSink(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		p := New(cfg, llm.New(llmSrv.URL, "test-model", "", 1024, 0), client.NewToolClient(toolSrv.URL, "tok", ""), sink, nil)
		res, err := p.Turn(context.Background(), TurnInput{Question: "规则是什么", ExplicitProject: "proj-alpha"})
		if err != nil {
			t.Fatal(err)
		}
		if res.Action != "A0" || res.L4Format != format {
			t.Fatalf("%s action/l4_format=%s/%q", format, res.Action, res.L4Format)
		}
		if len(users) != 1 {
			t.Fatalf("%s 生成调用数=%d, want 1", format, len(users))
		}
		user := <-users
		promptRefs := pipelinePromptSourceRefs(user)
		evidenceRefs := pipelineEvidenceRefs(res.Evidence)
		if !reflect.DeepEqual(promptRefs, evidenceRefs) {
			t.Fatalf("%s prompt 证据顺序改变: prompt=%v evidence=%v", format, promptRefs, evidenceRefs)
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
		assertPipelineL4Trace(t, sink.Path(res.TraceID), format)
		if i == 0 {
			baseline, baselinePromptRefs = res, promptRefs
			continue
		}
		if res.Action != baseline.Action || res.AnswerCredit != baseline.AnswerCredit || res.ConflictFlag != baseline.ConflictFlag ||
			!reflect.DeepEqual(res.Evidence, baseline.Evidence) || !reflect.DeepEqual(res.Citations, baseline.Citations) ||
			!reflect.DeepEqual(promptRefs, baselinePromptRefs) {
			t.Fatalf("%s 改变动作/信用/冲突/证据/引用/SourceRef 顺序:\nbase=%+v\n%s=%+v", format, baseline, format, res)
		}
	}
}

func TestPipelineA1UpgradePassesL4FormatToBothGenerations(t *testing.T) {
	first := []model.Hit{hit("r.md#~0", "会议结论：超时 30 秒", 0.9, model.StatusActive, model.SourceMeeting, model.ScopeGlobal, 1, "e1")}
	second := []model.Hit{hit("r.md#~0", "正式规则：超时 30 秒", 0.95, model.StatusActive, model.SourceFormal, "project:proj-alpha", 2, "e2")}
	toolSrv := newToolServer(t, [][]model.Hit{first, second})
	users := make(chan string, 4)
	llmSrv := newEvidenceOrderLLMServer(t, users)
	cfg := testCfg()
	cfg.Prompt.L4Format = prompt.L4FormatMetaRole
	sink, err := trace.NewSink(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	p := New(cfg, llm.New(llmSrv.URL, "test-model", "", 1024, 0), client.NewToolClient(toolSrv.URL, "tok", ""), sink, nil)
	res, err := p.Turn(context.Background(), TurnInput{Question: "接口超时是多少", ExplicitProject: "proj-alpha"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Action != "A0" || res.L4Format != prompt.L4FormatMetaRole {
		t.Fatalf("A1 升级结果错误: action=%s l4_format=%q", res.Action, res.L4Format)
	}
	if len(users) != 2 {
		t.Fatalf("A1 首次生成与升级重生成应共 2 次, got %d", len(users))
	}
	for i := 0; i < 2; i++ {
		user := <-users
		if !strings.Contains(user, "SourceRef: r.md#~0") || !strings.Contains(user, "role: CURRENT") {
			t.Fatalf("第 %d 次生成未传递 meta_role: %s", i+1, user)
		}
	}
	assertPipelineL4Trace(t, sink.Path(res.TraceID), prompt.L4FormatMetaRole)
}

func TestTurnResultL4FormatJSON(t *testing.T) {
	empty, err := json.Marshal(TurnResult{})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(empty), "l4_format") {
		t.Fatalf("旧归档空值不应被写成 baseline: %s", empty)
	}
	encoded, err := json.Marshal(TurnResult{L4Format: prompt.L4FormatMetaHeader})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(encoded), `"l4_format":"meta_header"`) {
		t.Fatalf("TurnResult JSON 缺 l4_format: %s", encoded)
	}
}

func pipelinePromptSourceRefs(user string) []string {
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

func pipelineEvidenceRefs(evidence []EvidenceOut) []string {
	refs := make([]string, 0, len(evidence))
	for _, e := range evidence {
		refs = append(refs, e.SourceRef)
	}
	return refs
}

func assertPipelineL4Trace(t *testing.T, path, want string) {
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
