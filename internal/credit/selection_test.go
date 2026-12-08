package credit

import (
	"reflect"
	"testing"
)

func candidateRefs(candidates []EvidenceCandidate) []string {
	refs := make([]string, 0, len(candidates))
	for _, candidate := range candidates {
		refs = append(refs, candidate.SourceRef)
	}
	return refs
}

func TestSelectEvidenceFuseDescDefaultUnchanged(t *testing.T) {
	candidates := []EvidenceCandidate{
		{SourceRef: "d.md#~0", Fuse: 0.82},
		{SourceRef: "a.md#~0", Fuse: 0.99},
		{SourceRef: "c.md#~0", Fuse: 0.90},
		{SourceRef: "b.md#~0", Fuse: 0.95},
		{SourceRef: "e.md#~0", Fuse: 0.78},
		{SourceRef: "f.md#~0", Fuse: 0.74},
		{SourceRef: "g.md#~0", Fuse: 0.70},
		{SourceRef: "h.md#~0", Fuse: 0.65},
	}
	original := append([]EvidenceCandidate(nil), candidates...)
	selected, replaced, added := SelectEvidence(candidates, 6, SelectionFuseDesc)
	want := []string{"a.md#~0", "b.md#~0", "c.md#~0", "d.md#~0", "e.md#~0", "f.md#~0"}
	if got := candidateRefs(selected); !reflect.DeepEqual(got, want) {
		t.Fatalf("fuse_desc selected=%v want %v", got, want)
	}
	if len(replaced) != 0 || len(added) != 0 {
		t.Fatalf("baseline top-6 must not report diffs: replaced=%v added=%v", replaced, added)
	}
	if !reflect.DeepEqual(candidates, original) {
		t.Fatal("selector must not mutate input")
	}
}

func TestSelectEvidenceK12ContainsBaselineTop6(t *testing.T) {
	candidates := make([]EvidenceCandidate, 0, 14)
	for i, ref := range []string{"a", "b", "c", "d", "e", "f", "g", "h", "i", "j", "k", "l", "m", "n"} {
		candidates = append(candidates, EvidenceCandidate{SourceRef: ref + ".md#~0", Fuse: 1 - float64(i)*0.01})
	}
	baseline, _, _ := SelectEvidence(candidates, 6, SelectionFuseDesc)
	top12, _, added := SelectEvidence(candidates, 12, SelectionFuseDesc)
	if len(top12) != 12 || len(added) != 6 {
		t.Fatalf("top12=%d added=%d want 12/6", len(top12), len(added))
	}
	selectedSet := make(map[string]bool)
	for _, candidate := range top12 {
		selectedSet[candidate.SourceRef] = true
	}
	for _, candidate := range baseline {
		if !selectedSet[candidate.SourceRef] {
			t.Fatalf("top12 lost baseline ref %s", candidate.SourceRef)
		}
	}
}

func TestSelectEvidenceDocumentDiverseFillSortAndDiffs(t *testing.T) {
	candidates := []EvidenceCandidate{
		{SourceRef: "a.md#~0", Fuse: 0.99},
		{SourceRef: "a.md#~1", Fuse: 0.98},
		{SourceRef: "b.md#~0", Fuse: 0.97},
		{SourceRef: "b.md#~1", Fuse: 0.96},
		{SourceRef: "c.md#~0", Fuse: 0.95},
		{SourceRef: "c.md#~1", Fuse: 0.94},
		{SourceRef: "d.md#~0", Fuse: 0.93},
		{SourceRef: "e.md#~0", Fuse: 0.92},
		{SourceRef: "f.md#~0", Fuse: 0.91},
	}
	selected, replaced, added := SelectEvidence(candidates, 8, SelectionDocumentDiverse)
	want := []string{"a.md#~0", "a.md#~1", "b.md#~0", "b.md#~1", "c.md#~0", "d.md#~0", "e.md#~0", "f.md#~0"}
	if got := candidateRefs(selected); !reflect.DeepEqual(got, want) {
		t.Fatalf("document_diverse selected=%v want %v", got, want)
	}
	if !reflect.DeepEqual(replaced, []string{"c.md#~1"}) {
		t.Fatalf("replaced=%v want [c.md#~1]", replaced)
	}
	if !reflect.DeepEqual(added, []string{"d.md#~0", "e.md#~0", "f.md#~0"}) {
		t.Fatalf("added=%v want [d.md#~0 e.md#~0 f.md#~0]", added)
	}
	for i := 1; i < len(selected); i++ {
		if selected[i-1].Fuse < selected[i].Fuse {
			t.Fatalf("selected set not fuse-sorted: %+v", selected)
		}
	}
}

func TestSelectEvidenceEqualFuseTieBreak(t *testing.T) {
	candidates := []EvidenceCandidate{
		{SourceRef: "c.md#~0", Fuse: 0.90},
		{SourceRef: "a.md#~0", Fuse: 0.90},
		{SourceRef: "b.md#~0", Fuse: 0.90},
	}
	for _, strategy := range []string{SelectionFuseDesc, SelectionDocumentDiverse} {
		selected, _, _ := SelectEvidence(candidates, 3, strategy)
		if got := candidateRefs(selected); !reflect.DeepEqual(got, []string{"a.md#~0", "b.md#~0", "c.md#~0"}) {
			t.Fatalf("strategy=%s equal-fuse order=%v", strategy, got)
		}
	}
}

func TestSelectEvidenceBudgetAndDefaultStrategy(t *testing.T) {
	candidates := []EvidenceCandidate{
		{SourceRef: "a.md#~0", Fuse: 0.99},
		{SourceRef: "a.md#~1", Fuse: 0.98},
		{SourceRef: "b.md#~0", Fuse: 0.97},
		{SourceRef: "c.md#~0", Fuse: 0.96},
	}
	selected, _, _ := SelectEvidence(candidates, 2, SelectionDocumentDiverse)
	if got := candidateRefs(selected); !reflect.DeepEqual(got, []string{"a.md#~0", "b.md#~0"}) {
		t.Fatalf("budget=2 diverse selected=%v", got)
	}
	selected, _, _ = SelectEvidence(candidates, 0, "")
	if len(selected) != 4 {
		t.Fatalf("budget=0 should default to 6 and keep all candidates, got %d", len(selected))
	}
}
