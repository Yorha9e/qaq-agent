package pipeline

import (
	"context"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/Yorha9e/qaq-agent/internal/client"
	"github.com/Yorha9e/qaq-agent/internal/credit"
	"github.com/Yorha9e/qaq-agent/internal/llm"
	"github.com/Yorha9e/qaq-agent/internal/model"
	"github.com/Yorha9e/qaq-agent/internal/trace"
)

func TestTurnEvidenceSelectionDefaultAndDiverse(t *testing.T) {
	refs := []string{"a.md#~0", "a.md#~1", "b.md#~0", "b.md#~1", "c.md#~0", "c.md#~1", "d.md#~0", "e.md#~0", "f.md#~0"}
	hits := make([]model.Hit, 0, len(refs))
	for i, ref := range refs {
		hits = append(hits, hit(ref, ref+" 规则", 0.99-float64(i)*0.01, model.StatusActive, model.SourceFormal, "project:proj-alpha", 1, ref))
	}
	for _, tc := range []struct {
		name     string
		budget   int
		strategy string
		want     []string
		replaced []string
		added    []string
	}{
		{"default", 6, "", []string{"a.md#~0", "a.md#~1", "b.md#~0", "b.md#~1", "c.md#~0", "c.md#~1"}, []string{}, []string{}},
		{"diverse", 8, credit.SelectionDocumentDiverse, []string{"a.md#~0", "a.md#~1", "b.md#~0", "b.md#~1", "c.md#~0", "d.md#~0", "e.md#~0", "f.md#~0"}, []string{"c.md#~1"}, []string{"d.md#~0", "e.md#~0", "f.md#~0"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := testCfg()
			cfg.Credit.ContextBudget = tc.budget
			cfg.Credit.Selection = tc.strategy
			toolSrv := newToolServer(t, [][]model.Hit{hits})
			users := make(chan string, 4)
			llmSrv := newEvidenceOrderLLMServerWithAnswer(t, users, "ok")
			traceDir := t.TempDir()
			sink, err := trace.NewSink(traceDir)
			if err != nil {
				t.Fatal(err)
			}
			p := New(cfg, llm.New(llmSrv.URL, "test", "", 1024, 0), client.NewToolClient(toolSrv.URL, "tok", ""), sink, nil)
			result, err := p.Turn(context.Background(), TurnInput{Question: "规则是什么", ExplicitProject: "proj-alpha"})
			if err != nil {
				t.Fatal(err)
			}
			wantStrategy := tc.strategy
			if wantStrategy == "" {
				wantStrategy = credit.SelectionFuseDesc
			}
			if result.Selection != wantStrategy || !reflect.DeepEqual(result.SelectionReplacedRefs, tc.replaced) || !reflect.DeepEqual(result.SelectionAddedRefs, tc.added) {
				t.Fatalf("selection fields wrong: %+v", result)
			}
			assertTurnSelectionShape(t, result)
			assertTurnSelectionInvariants(t, result.Evidence, hits, tc.budget)
			if wantStrategy == credit.SelectionFuseDesc && tc.budget >= credit.BaselineContextBudget {
				selected := make(map[string]bool)
				for _, ref := range evidenceRefs(result.Evidence) {
					selected[ref] = true
				}
				for _, ref := range refs[:credit.BaselineContextBudget] {
					if !selected[ref] {
						t.Fatalf("fuse_desc budget=%d lost baseline ref %s", tc.budget, ref)
					}
				}
			}
			if got := evidenceRefs(result.Evidence); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("selected evidence=%v want %v", got, tc.want)
			}
			if got := promptEvidenceRefs(<-users); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("prompt evidence=%v want %v", got, tc.want)
			}
			retrieve := findRetrieveTraceFields(t, traceDir)
			if retrieve == nil || retrieve["selection"] != wantStrategy || !reflect.DeepEqual(anyStrings(retrieve["selection_replaced_refs"]), tc.replaced) || !reflect.DeepEqual(anyStrings(retrieve["selection_added_refs"]), tc.added) {
				t.Fatalf("retrieve trace selection fields wrong: %+v", retrieve)
			}
			wantPruned := len(hits) - tc.budget
			if wantPruned < 0 {
				wantPruned = 0
			}
			if retrieve["pruned_by_budget"] != float64(wantPruned) {
				t.Fatalf("pruned_by_budget=%v want %d", retrieve["pruned_by_budget"], wantPruned)
			}
		})
	}
}

func TestGateZeroA2UsesConfiguredSelectionStrategy(t *testing.T) {
	cfg := testCfg()
	cfg.Credit.Selection = credit.SelectionDocumentDiverse
	cfg.Credit.Attribution.InferenceMin = 0.80
	toolSrv := newToolServer(t, [][]model.Hit{{}})
	llmSrv := newLLMServer(t, `{"intent":"rule","project_id":"proj-alpha","confidence":0.0,"ambiguous_terms":[]}`)
	traceDir := t.TempDir()
	sink, err := trace.NewSink(traceDir)
	if err != nil {
		t.Fatal(err)
	}
	p := New(cfg, llm.New(llmSrv.URL, "test", "", 1024, 0), client.NewToolClient(toolSrv.URL, "tok", ""), sink, nil)
	result, err := p.Turn(context.Background(), TurnInput{Question: "规则是什么"})
	if err != nil {
		t.Fatal(err)
	}
	if result.Action != credit.ActionA2 || result.Gate != 0 {
		t.Fatalf("low-confidence null-domain route must return gate=0 A2: %+v", result)
	}
	if result.Selection != credit.SelectionDocumentDiverse {
		t.Fatalf("gate=0 Selection=%q want %q", result.Selection, credit.SelectionDocumentDiverse)
	}
	if result.SelectionReplacedRefs == nil || result.SelectionAddedRefs == nil || len(result.SelectionReplacedRefs) != 0 || len(result.SelectionAddedRefs) != 0 {
		t.Fatalf("gate=0 selection diffs must be empty arrays: %+v", result)
	}
	assertTurnSelectionShape(t, result)
}

func evidenceRefs(evidence []EvidenceOut) []string {
	refs := make([]string, 0, len(evidence))
	for _, item := range evidence {
		refs = append(refs, item.SourceRef)
	}
	return refs
}

func assertTurnSelectionShape(t *testing.T, result TurnResult) {
	t.Helper()
	data, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	var object map[string]json.RawMessage
	if err := json.Unmarshal(data, &object); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"selection_replaced_refs", "selection_added_refs"} {
		raw, ok := object[key]
		if !ok || len(raw) == 0 || raw[0] != '[' {
			t.Fatalf("TurnResult JSON %s must be an array, got %s", key, raw)
		}
	}
}

func assertTurnSelectionInvariants(t *testing.T, evidence []EvidenceOut, input []model.Hit, budget int) {
	t.Helper()
	if len(evidence) > budget {
		t.Fatalf("selected=%d exceeds budget=%d", len(evidence), budget)
	}
	allowed := make(map[string]bool, len(input))
	for _, hit := range input {
		allowed[hit.Meta.SourceRef] = true
	}
	for i, item := range evidence {
		if !allowed[item.SourceRef] {
			t.Fatalf("selected ref %s not in input", item.SourceRef)
		}
		if i > 0 && evidence[i-1].FuseRaw < item.FuseRaw {
			t.Fatalf("selected evidence not fuse-sorted: %+v", evidence)
		}
	}
}

func TestSelectedScoredEvidenceMapsNaNFuseBySourceRef(t *testing.T) {
	ref := "a.md#~0"
	sigs := []scoredEv{{hit: model.Hit{Meta: model.HitMeta{SourceRef: ref}}, fuse: math.NaN()}}
	selected := []credit.EvidenceCandidate{{SourceRef: ref, Fuse: math.NaN()}}
	got := selectedScoredEvidence(sigs, selected)
	if len(got) != 1 || got[0].hit.Meta.SourceRef != ref {
		t.Fatalf("NaN fuse entry was dropped: %+v", got)
	}
}

func TestA1ToA0CopiesSupplementSelectionMetadata(t *testing.T) {
	initial := hit("meeting.md#~0", "会议结论", 0.90, model.StatusActive, model.SourceMeeting, model.ScopeGlobal, 1, "meeting")
	refs := []string{"a.md#~0", "a.md#~1", "b.md#~0", "b.md#~1", "c.md#~0", "c.md#~1", "d.md#~0", "e.md#~0"}
	supplement := make([]model.Hit, 0, len(refs))
	for i, ref := range refs {
		supplement = append(supplement, hit(ref, ref+" 规则", 0.99-float64(i)*0.01, model.StatusActive, model.SourceFormal, "project:proj-alpha", 1, ref))
	}
	cfg := testCfg()
	cfg.Credit.ContextBudget = 6
	cfg.Credit.Selection = credit.SelectionDocumentDiverse
	toolSrv := newToolServer(t, [][]model.Hit{{initial}, supplement})
	users := make(chan string, 4)
	llmSrv := newEvidenceOrderLLMServerWithAnswer(t, users, "ok")
	traceDir := t.TempDir()
	sink, err := trace.NewSink(traceDir)
	if err != nil {
		t.Fatal(err)
	}
	p := New(cfg, llm.New(llmSrv.URL, "test", "", 1024, 0), client.NewToolClient(toolSrv.URL, "tok", ""), sink, nil)
	result, err := p.Turn(context.Background(), TurnInput{Question: "规则是什么", ExplicitProject: "proj-alpha"})
	if err != nil {
		t.Fatal(err)
	}
	if result.Action != credit.ActionA0 || result.Selection != credit.SelectionDocumentDiverse {
		t.Fatalf("A1 upgrade result wrong: %+v", result)
	}
	wantRefs := []string{"a.md#~0", "a.md#~1", "b.md#~0", "c.md#~0", "d.md#~0", "e.md#~0"}
	if got := evidenceRefs(result.Evidence); !reflect.DeepEqual(got, wantRefs) {
		t.Fatalf("upgraded evidence=%v want %v", got, wantRefs)
	}
	if !reflect.DeepEqual(result.SelectionReplacedRefs, []string{"b.md#~1", "c.md#~1"}) || !reflect.DeepEqual(result.SelectionAddedRefs, []string{"d.md#~0", "e.md#~0"}) {
		t.Fatalf("upgraded selection diffs wrong: %+v", result)
	}
	supplementFields := findPipelineTraceEventFields(t, traceDir, "supplement")
	if supplementFields == nil || supplementFields["selection"] != credit.SelectionDocumentDiverse ||
		!reflect.DeepEqual(anyStrings(supplementFields["selection_replaced_refs"]), result.SelectionReplacedRefs) ||
		!reflect.DeepEqual(anyStrings(supplementFields["selection_added_refs"]), result.SelectionAddedRefs) {
		t.Fatalf("supplement trace selection metadata wrong: %+v", supplementFields)
	}
}

func findPipelineTraceEventFields(t *testing.T, dir, kind string) map[string]any {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(dir, "*.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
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
			if record.Kind == kind {
				return record.Fields
			}
		}
	}
	return nil
}

func findRetrieveTraceFields(t *testing.T, dir string) map[string]any {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(dir, "*.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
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
			if record.Kind == "retrieve" {
				return record.Fields
			}
		}
	}
	return nil
}
