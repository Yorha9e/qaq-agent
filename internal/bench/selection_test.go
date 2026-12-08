package bench

import (
	"context"
	"encoding/json"
	"math"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/Yorha9e/qaq-agent/internal/config"
	"github.com/Yorha9e/qaq-agent/internal/credit"
	"github.com/Yorha9e/qaq-agent/internal/model"
	"github.com/Yorha9e/qaq-agent/internal/prompt"
)

func TestBenchEvidenceSelectionDefaultDiverseAndModeB(t *testing.T) {
	refs := []string{"a.md#~0", "a.md#~1", "b.md#~0", "b.md#~1", "c.md#~0", "c.md#~1", "d.md#~0", "e.md#~0", "f.md#~0"}
	hits := make([]model.Hit, 0, len(refs))
	for i, ref := range refs {
		hits = append(hits, evidenceOrderBenchHit(ref, "proj-alpha", "project:proj-alpha", 0.99-float64(i)*0.01, ref))
	}
	for _, tc := range []struct {
		name     string
		claims   string
		budget   int
		strategy string
		want     []string
		replaced []string
		added    []string
	}{
		{"Mode A default", ClaimsModeA, 6, "", []string{"a.md#~0", "a.md#~1", "b.md#~0", "b.md#~1", "c.md#~0", "c.md#~1"}, []string{}, []string{}},
		{"Mode A k12 preserves baseline", ClaimsModeA, 12, credit.SelectionFuseDesc, []string{"a.md#~0", "a.md#~1", "b.md#~0", "b.md#~1", "c.md#~0", "c.md#~1", "d.md#~0", "e.md#~0", "f.md#~0"}, []string{}, []string{"d.md#~0", "e.md#~0", "f.md#~0"}},
		{"Mode A diverse", ClaimsModeA, 8, credit.SelectionDocumentDiverse, []string{"a.md#~0", "a.md#~1", "b.md#~0", "b.md#~1", "c.md#~0", "d.md#~0", "e.md#~0", "f.md#~0"}, []string{"c.md#~1"}, []string{"d.md#~0", "e.md#~0", "f.md#~0"}},
		{"Mode B inherits diverse", ClaimsModeB, 8, credit.SelectionDocumentDiverse, []string{"a.md#~0", "a.md#~1", "b.md#~0", "b.md#~1", "c.md#~0", "d.md#~0", "e.md#~0", "f.md#~0"}, []string{"c.md#~1"}, []string{"d.md#~0", "e.md#~0", "f.md#~0"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			users := make(chan string, 4)
			llmSrv := newEvidenceOrderBenchLLMServerWithAnswer(t, users, "ok")
			cfg := &config.Config{
				LLM:       config.LLMConfig{BaseURL: llmSrv.URL, Model: "test-model", MaxTokens: 1024},
				Retrieval: config.RetrievalConfig{TopK: 20, MinSim: 0.55},
				Credit:    config.CreditConfig{ContextBudget: tc.budget, Selection: tc.strategy},
				Prompt:    config.PromptConfig{GenVersion: prompt.VersionGen},
			}
			runner, err := NewRunnerWithRun(cfg, newEvidenceOrderBenchToolServer(t, hits).URL, "tok", t.TempDir(), "")
			if err != nil {
				t.Fatal(err)
			}
			question := Question{ID: "q", Question: "规则是什么", ProjectDomain: json.RawMessage(`"proj-alpha"`), ExpectAction: "A0", GoldAnswer: "规则", Judging: "machine"}
			results := runner.Run(context.Background(), []Question{question}, RunConfig{Baseline: BaselineEnhanced, ClaimsMode: tc.claims, Order: "grouped", Concurrency: 1})
			if len(results) != 1 || results[0].Error != "" {
				t.Fatalf("bench selection run failed: %+v", results)
			}
			result := results[0]
			wantStrategy := tc.strategy
			if wantStrategy == "" {
				wantStrategy = credit.SelectionFuseDesc
			}
			if result.Selection != wantStrategy || !reflect.DeepEqual(result.SelectionReplacedRefs, tc.replaced) || !reflect.DeepEqual(result.SelectionAddedRefs, tc.added) {
				t.Fatalf("result selection fields wrong: %+v", result)
			}
			assertBenchSelectionShape(t, result)
			assertBenchSelectionInvariants(t, result, hits, tc.budget)
			if wantStrategy == credit.SelectionFuseDesc && tc.budget >= credit.BaselineContextBudget {
				selected := make(map[string]bool)
				for _, ref := range result.EvidenceRefs {
					selected[ref] = true
				}
				for _, ref := range refs[:credit.BaselineContextBudget] {
					if !selected[ref] {
						t.Fatalf("fuse_desc budget=%d lost baseline ref %s", tc.budget, ref)
					}
				}
			}
			if !reflect.DeepEqual(result.EvidenceRefs, tc.want) {
				t.Fatalf("evidence_refs=%v want %v", result.EvidenceRefs, tc.want)
			}
			if got := benchPromptEvidenceRefs(<-users); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("prompt evidence=%v want %v", got, tc.want)
			}
			raw, err := os.ReadFile(runner.traces.Path(result.TraceID))
			if err != nil {
				t.Fatal(err)
			}
			retrieve := findBenchRetrieveFields(t, string(raw))
			if retrieve == nil || retrieve["selection"] != wantStrategy || !reflect.DeepEqual(benchAnyStrings(retrieve["selection_replaced_refs"]), tc.replaced) || !reflect.DeepEqual(benchAnyStrings(retrieve["selection_added_refs"]), tc.added) {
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

func assertBenchSelectionShape(t *testing.T, result Result) {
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
			t.Fatalf("Result JSON %s must be an array, got %s", key, raw)
		}
	}
}

func assertBenchSelectionInvariants(t *testing.T, result Result, input []model.Hit, budget int) {
	t.Helper()
	if len(result.EvidenceRefs) > budget {
		t.Fatalf("selected=%d exceeds budget=%d", len(result.EvidenceRefs), budget)
	}
	if result.Signals == nil || len(result.Signals.Evidence) != len(result.EvidenceRefs) {
		t.Fatalf("signals/evidence mismatch: %+v", result)
	}
	allowed := make(map[string]bool, len(input))
	for _, hit := range input {
		allowed[hit.Meta.SourceRef] = true
	}
	for i, ref := range result.EvidenceRefs {
		if !allowed[ref] {
			t.Fatalf("selected ref %s not in input", ref)
		}
		if i > 0 && result.Signals.Evidence[i-1].FuseRaw < result.Signals.Evidence[i].FuseRaw {
			t.Fatalf("selected evidence not fuse-sorted: %+v", result.Signals.Evidence)
		}
	}
}

func TestSelectedGlobalScoredEvidenceMapsNaNFuseBySourceRef(t *testing.T) {
	ref := "a.md#~0"
	sigs := []globalScored{{hit: model.Hit{Meta: model.HitMeta{SourceRef: ref}}, fuse: math.NaN()}}
	selected := []credit.EvidenceCandidate{{SourceRef: ref, Fuse: math.NaN()}}
	got := selectedGlobalScoredEvidence(sigs, selected)
	if len(got) != 1 || got[0].hit.Meta.SourceRef != ref {
		t.Fatalf("NaN fuse entry was dropped: %+v", got)
	}
}

func TestBenchA1ToA0CopiesSupplementSelectionMetadata(t *testing.T) {
	initialQuery := "规则是什么"
	first := []model.Hit{evidenceOrderBenchHit("meeting.md#~0", "", model.ScopeGlobal, 0.90, "meeting")}
	first[0].Meta.SourceType = model.SourceMeeting
	refs := []string{"a.md#~0", "a.md#~1", "b.md#~0", "b.md#~1", "c.md#~0", "c.md#~1", "d.md#~0", "e.md#~0"}
	second := make([]model.Hit, 0, len(refs))
	for i, ref := range refs {
		second = append(second, evidenceOrderBenchHit(ref, "proj-alpha", "project:proj-alpha", 0.99-float64(i)*0.01, ref))
	}
	users := make(chan string, 8)
	llmSrv := newEvidenceOrderBenchLLMServerWithAnswer(t, users, "ok")
	cfg := &config.Config{
		LLM:       config.LLMConfig{BaseURL: llmSrv.URL, Model: "test-model", MaxTokens: 1024},
		Retrieval: config.RetrievalConfig{TopK: 20, MinSim: 0.55},
		Credit:    config.CreditConfig{ContextBudget: 6, Selection: credit.SelectionDocumentDiverse},
		Prompt:    config.PromptConfig{GenVersion: prompt.VersionGen},
	}
	runner, err := NewRunnerWithRun(cfg, newEvidenceOrderBenchSequenceToolServer(t, initialQuery, first, second).URL, "tok", t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	question := Question{ID: "q", Question: initialQuery, ProjectDomain: json.RawMessage(`"proj-alpha"`), ExpectAction: "A0", GoldAnswer: "规则", Judging: "machine"}
	results := runner.Run(context.Background(), []Question{question}, RunConfig{Baseline: BaselineEnhanced, ClaimsMode: ClaimsModeA, Order: "grouped", Concurrency: 1})
	if len(results) != 1 || results[0].Error != "" {
		t.Fatalf("bench A1 upgrade failed: %+v", results)
	}
	result := results[0]
	if result.Action != credit.ActionA0 || result.Selection != credit.SelectionDocumentDiverse {
		t.Fatalf("bench upgraded result wrong: %+v", result)
	}
	wantRefs := []string{"a.md#~0", "a.md#~1", "b.md#~0", "c.md#~0", "d.md#~0", "e.md#~0"}
	if !reflect.DeepEqual(result.EvidenceRefs, wantRefs) {
		t.Fatalf("upgraded evidence=%v want %v", result.EvidenceRefs, wantRefs)
	}
	if !reflect.DeepEqual(result.SelectionReplacedRefs, []string{"b.md#~1", "c.md#~1"}) || !reflect.DeepEqual(result.SelectionAddedRefs, []string{"d.md#~0", "e.md#~0"}) {
		t.Fatalf("upgraded selection diffs wrong: %+v", result)
	}
	raw, err := os.ReadFile(runner.traces.Path(result.TraceID))
	if err != nil {
		t.Fatal(err)
	}
	supplementFields := findBenchTraceEventFields(t, string(raw), "supplement")
	if supplementFields == nil || supplementFields["selection"] != credit.SelectionDocumentDiverse ||
		!reflect.DeepEqual(benchAnyStrings(supplementFields["selection_replaced_refs"]), result.SelectionReplacedRefs) ||
		!reflect.DeepEqual(benchAnyStrings(supplementFields["selection_added_refs"]), result.SelectionAddedRefs) {
		t.Fatalf("supplement trace selection metadata wrong: %+v", supplementFields)
	}
}

func findBenchTraceEventFields(t *testing.T, raw, kind string) map[string]any {
	t.Helper()
	for _, line := range strings.Split(strings.TrimSpace(raw), "\n") {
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
	return nil
}

func findBenchRetrieveFields(t *testing.T, raw string) map[string]any {
	t.Helper()
	for _, line := range strings.Split(strings.TrimSpace(raw), "\n") {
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
	return nil
}
