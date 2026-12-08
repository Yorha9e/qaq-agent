package prompt

import (
	"reflect"
	"testing"
)

func evidenceIndices(evidence []Evidence) []int {
	out := make([]int, len(evidence))
	for i := range evidence {
		out[i] = evidence[i].OriginalIndex
	}
	return out
}

func TestOrderEvidenceFuseDescAndStableTies(t *testing.T) {
	input := []Evidence{
		{SourceRef: "b", Fuse: 0.5, OriginalIndex: 0},
		{SourceRef: "a", Fuse: 0.9, OriginalIndex: 1, Text: "first"},
		{SourceRef: "c", Fuse: 0.9, OriginalIndex: 2},
		{SourceRef: "a", Fuse: 0.9, OriginalIndex: 3, Text: "second"},
		{SourceRef: "d", Fuse: 0.9, OriginalIndex: 4},
	}
	got := OrderEvidence(input, EvidenceOrderFuseDesc, "")
	want := []int{1, 3, 2, 4, 0}
	if indices := evidenceIndices(got); !reflect.DeepEqual(indices, want) {
		t.Fatalf("fuse_desc indices=%v, want %v", indices, want)
	}
	if input[0].SourceRef != "b" {
		t.Fatal("OrderEvidence 修改了原切片")
	}
}

func TestOrderEvidenceEmptyPreservesOrderAndCopies(t *testing.T) {
	input := []Evidence{
		{SourceRef: "b", Fuse: 0.1, OriginalIndex: 0, Text: "original"},
		{SourceRef: "a", Fuse: 0.9, OriginalIndex: 1},
	}
	got := OrderEvidence(input, "", "")
	if !reflect.DeepEqual(got, input) {
		t.Fatalf("空策略必须保持原顺序: got=%+v want=%+v", got, input)
	}
	got[0].Text = "changed"
	if input[0].Text != "original" {
		t.Fatal("OrderEvidence 空策略也必须返回副本")
	}
}

func TestOrderEvidenceStatusGroupedKeepsRelevanceBandPrimary(t *testing.T) {
	input := []Evidence{
		{SourceRef: "high", Status: modelStatusHistorical, Fuse: 0.91, OriginalIndex: 0},
		{SourceRef: "dep", Status: modelStatusDeprecated, Fuse: 0.84, OriginalIndex: 1},
		{SourceRef: "unknown", Status: "unknown", Fuse: 0.835, OriginalIndex: 2},
		{SourceRef: "hist", Status: modelStatusHistorical, Fuse: 0.83, OriginalIndex: 3},
		{SourceRef: "pending", Status: modelStatusPending, Fuse: 0.82, OriginalIndex: 4},
		{SourceRef: "current", Status: "current", Fuse: 0.81, OriginalIndex: 5},
		{SourceRef: "active", Status: modelStatusActive, Fuse: 0.81, OriginalIndex: 6, Text: "first"},
		{SourceRef: "active", Status: modelStatusActive, Fuse: 0.81, OriginalIndex: 7, Text: "second"},
		{SourceRef: "low", Status: modelStatusActive, Fuse: 0.72, OriginalIndex: 8},
	}
	got := OrderEvidence(input, EvidenceOrderStatusGrouped, "")
	want := []int{0, 6, 7, 5, 4, 1, 3, 2, 8}
	if indices := evidenceIndices(got); !reflect.DeepEqual(indices, want) {
		t.Fatalf("status_grouped indices=%v, want %v", indices, want)
	}
}

func TestOrderEvidenceDomainGrouped(t *testing.T) {
	input := []Evidence{
		{ProjectID: "beta", SourceRef: "beta/b", Fuse: 0.60, OriginalIndex: 0},
		{ProjectID: "alpha", SourceRef: "alpha/a2", Fuse: 0.40, OriginalIndex: 1},
		{SourceRef: "confluence/c1", Fuse: 0.90, OriginalIndex: 2},
		{ProjectID: "alpha", SourceRef: "alpha/a1", Fuse: 0.80, OriginalIndex: 3},
		{ProjectID: "beta", SourceRef: "beta/b1", Fuse: 0.70, OriginalIndex: 4},
		{SourceRef: "confluence/c2", Fuse: 0.85, OriginalIndex: 5},
		{SourceRef: "slack/s1", Fuse: 0.90, OriginalIndex: 6},
		{ProjectID: "alpha", SourceRef: "alpha/a1", Fuse: 0.80, OriginalIndex: 7, Text: "second"},
		{ProjectID: "beta", SourceRef: "confluence/override", Fuse: 0.65, OriginalIndex: 8},
	}
	got := OrderEvidence(input, EvidenceOrderDomainGrouped, "alpha")
	want := []int{3, 7, 1, 2, 5, 6, 4, 8, 0}
	if indices := evidenceIndices(got); !reflect.DeepEqual(indices, want) {
		t.Fatalf("domain_grouped indices=%v, want %v", indices, want)
	}
}

func TestOrderEvidencePreservesMultisetForEveryStrategy(t *testing.T) {
	input := []Evidence{
		{SourceRef: "b/doc#~0", Status: modelStatusPending, Fuse: 0.82, OriginalIndex: 0},
		{SourceRef: "a/doc#~0", Status: modelStatusActive, Fuse: 0.82, OriginalIndex: 1},
		{SourceRef: "a/doc#~0", Status: modelStatusHistorical, Fuse: 0.82, OriginalIndex: 2},
		{SourceRef: "g/doc#~0", Status: modelStatusActive, Fuse: 0.55, OriginalIndex: 3},
	}
	before := append([]Evidence(nil), input...)
	for _, order := range []string{"", EvidenceOrderFuseDesc, EvidenceOrderStatusGrouped, EvidenceOrderDomainGrouped} {
		got := OrderEvidence(input, order, "a")
		if !reflect.DeepEqual(input, before) {
			t.Fatalf("策略 %q 修改了输入", order)
		}
		counts := make(map[Evidence]int)
		for _, e := range input {
			counts[e]++
		}
		for _, e := range got {
			counts[e]--
		}
		for e, n := range counts {
			if n != 0 {
				t.Fatalf("策略 %q 未保留多重集: %+v 余额=%d", order, e, n)
			}
		}
	}
}

func TestOrderEvidenceDefaultGoldenBytesUnchanged(t *testing.T) {
	// 故意传入非 fuse 顺序：fuse_desc 必须还原既有 fuse 降序字节，而空策略必须原样保留。
	evidence := []Evidence{
		{SourceRef: "notes/alpha/meeting.txt#~1", Status: modelStatusHistorical, SourceType: "meeting", Text: "旧版用 go build。", Fuse: 0.8, OriginalIndex: 0},
		{SourceRef: "docs/alpha/build.md#构建与发布~0", Status: modelStatusActive, SourceType: "project_doc", Text: "构建命令为 make build。", Fuse: 0.9, OriginalIndex: 1},
	}
	fuseOrdered := OrderEvidence(evidence, EvidenceOrderFuseDesc, "proj-alpha")
	wantEvidence := []Evidence{evidence[1], evidence[0]}
	wantSys, wantUser := AssembleGenWithVersion(VersionGen, "项目", "proj-alpha", "project:proj-alpha", "问题", "A0", wantEvidence, nil, 0)
	gotSys, gotUser := AssembleGenWithVersion(VersionGen, "项目", "proj-alpha", "project:proj-alpha", "问题", "A0", fuseOrdered, nil, 0)
	if gotSys != wantSys || gotUser != wantUser {
		t.Fatal("默认 fuse_desc 排序未还原既有 GenL4/AssembleGenWithVersion 字节")
	}
	if GenL4(fuseOrdered) != GenL4(wantEvidence) {
		t.Fatal("默认 fuse_desc 排序未还原既有 GenL4 字节")
	}
	if GenL4(fuseOrdered) == GenL4(evidence) {
		t.Fatal("测试输入必须能区分 fuse_desc 与原顺序")
	}
	emptyOrdered := OrderEvidence(evidence, "", "proj-alpha")
	emptySys, emptyUser := AssembleGenWithVersion(VersionGen, "项目", "proj-alpha", "project:proj-alpha", "问题", "A0", emptyOrdered, nil, 0)
	originalSys, originalUser := AssembleGenWithVersion(VersionGen, "项目", "proj-alpha", "project:proj-alpha", "问题", "A0", evidence, nil, 0)
	if emptySys != originalSys || emptyUser != originalUser {
		t.Fatal("空策略必须保持未排序输入的既有 prompt 字节")
	}
}

func TestEvidenceOrderDiffUsesEvidenceIdentity(t *testing.T) {
	original := []Evidence{
		{SourceRef: "a", Text: "old", OriginalIndex: 0},
		{SourceRef: "b", OriginalIndex: 1},
		{SourceRef: "a", Text: "new", OriginalIndex: 2},
	}
	ordered := []Evidence{original[1], original[0], original[2]}
	count, refs := EvidenceOrderDiff(original, ordered)
	if count != 2 || !reflect.DeepEqual(refs, []string{"b", "a"}) {
		t.Fatalf("diff=(%d,%v), want (2,[b a])", count, refs)
	}
	duplicateSwap := []Evidence{original[2], original[1], original[0]}
	count, refs = EvidenceOrderDiff(original, duplicateSwap)
	if count != 2 || !reflect.DeepEqual(refs, []string{"a", "a"}) {
		t.Fatalf("同 SourceRef 多版本换位必须可识别: diff=(%d,%v)", count, refs)
	}
}

const (
	modelStatusActive     = "active"
	modelStatusPending    = "pending"
	modelStatusHistorical = "historical"
	modelStatusDeprecated = "deprecated"
)
