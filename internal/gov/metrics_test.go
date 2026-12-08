package gov

import "testing"

func TestInferManifestScope(t *testing.T) {
	if got := InferManifestScope(nil); got != "unknown" {
		t.Fatalf("空集合 scope=%q", got)
	}
	storeManifest := NewManifest("global", StoreSourceSystem, "store", "a.md")
	if got := InferManifestScope([]Manifest{storeManifest, storeManifest}); got != StoreSourceSystem {
		t.Fatalf("单一来源 scope=%q", got)
	}
	gitManifest := NewManifest("project:p", "local_git", "r", "b.md")
	if got := InferManifestScope([]Manifest{storeManifest, gitManifest}); got != "mixed" {
		t.Fatalf("混合来源 scope=%q", got)
	}
}

func TestSummarizeManifestsCoverageAndLabels(t *testing.T) {
	covered := NewManifest("project:beta-gov", "local_git", "r", "docs/current.md")
	covered.Trust = ComputeTrust(TrustInput{SourceType: "project_doc", EntryScope: "project:beta-gov", QueryProject: "beta-gov", AnchorState: "resolved"})
	covered.AnchorCommit = "abc"
	covered.Freshness.AnchorCommit = "abc"
	d := 0
	covered.Freshness.CommitDistance = &d
	covered.Freshness.FreshnessCoverage = CoverageCovered
	covered.Liveness = EvaluateMachineLiveness(LivenessInput{Covered: true, Active: true, AnchorState: "resolved", CommitDistance: &d})
	nc := NewManifest("project:beta-gov", "local_git", "r", "docs/missing.md")
	labels := []HumanLabel{
		{ProjectID: "project:beta-gov", DocPath: "docs/current.md", HumanLabel: StateStable},
		{ProjectID: "project:beta-gov", DocPath: "docs/missing.md", HumanLabel: StateStale},
	}
	s := SummarizeManifests([]Manifest{covered, nc}, labels)
	if s.AnchorBindingRate.N != 1 || s.AnchorBindingRate.Total != 2 {
		t.Fatalf("anchor coverage wrong: %+v", s.AnchorBindingRate)
	}
	if s.FreshnessComputableRate.N != 1 || s.NotCoveredRate.N != 1 || s.Labels.Matched != 2 {
		t.Fatalf("coverage/labels wrong: %+v", s)
	}
	if s.Labels.KnownStableHits.N != 1 || s.Labels.KnownStableHits.Total != 1 || s.Labels.StaleMissRate.N != 1 {
		t.Fatalf("label comparison wrong: %+v", s.Labels)
	}
}

// TestSummarizeFuseNeutralMissingData 用**生产形态**的 Fuse 结果验证中性：
// Trust 可计算（不是 nil），但 Liveness 是 UNKNOWN / NOT_COVERED ——
// 按契约 §7 不得被降权（trust_prior=0）。
func TestSummarizeFuseNeutralMissingData(t *testing.T) {
	tr := ComputeTrust(TrustInput{
		SourceType: "formal", EntryScope: "project:p", QueryProject: "p", AnchorState: "resolved",
	})
	unknown := FuseV0(FuseInput{BaseSim: 0.7, Trust: &tr, LivenessState: StateUnknown,
		Qualified: true, AnchorResolvable: true, TrustWeight: 0.4})
	notCovered := FuseV0(FuseInput{BaseSim: 0.7, Trust: &tr, LivenessState: StateNotCovered,
		Qualified: true, AnchorResolvable: true, TrustWeight: 0.4})
	if unknown.TrustPrior != 0 || notCovered.TrustPrior != 0 {
		t.Fatalf("UNKNOWN/NOT_COVERED 的 trust_prior 必须为 0：%+v %+v", unknown, notCovered)
	}
	obs := []FuseObservation{
		{MachineState: StateUnknown, FreshnessCoverage: CoverageNotCovered, Fuse: unknown},
		{MachineState: StateNotCovered, FreshnessCoverage: CoverageNotCovered, Fuse: notCovered},
	}
	s := SummarizeFuse(obs)
	if s.UnknownFalseRejectRate.N != 0 || s.UnknownFalseRejectRate.Total != 1 || s.NotCoveredNonzeroPriorRate.N != 0 {
		t.Fatalf("missing data must be neutral: %+v", s)
	}
	if s.NotCoveredMeanScore == nil || *s.NotCoveredMeanScore != 0.7 {
		t.Fatalf("not-covered score wrong: %+v", s)
	}
}

// TestSummarizeFuseDetectsBothPriorSigns 覆盖 §P2-2：
// 中性违规 = **任何**非零先验（正偏置抬分 / 负偏置压分都要能查到），
// 不能只看负数（那会让指标恒真）。
func TestSummarizeFuseDetectsBothPriorSigns(t *testing.T) {
	obs := []FuseObservation{
		{MachineState: StateNotCovered, FreshnessCoverage: CoverageNotCovered,
			Fuse: Fuse{Eligible: true, TrustPrior: 0.4, FinalScore: 1.1}},
		{MachineState: StateNotCovered, FreshnessCoverage: CoverageNotCovered,
			Fuse: Fuse{Eligible: true, TrustPrior: -0.3, FinalScore: 0.7}},
		{MachineState: StateNotCovered, FreshnessCoverage: CoverageNotCovered,
			Fuse: Fuse{Eligible: true, TrustPrior: 0, FinalScore: 0.8}},
	}
	s := SummarizeFuse(obs)
	if s.NotCoveredNonzeroPriorRate.N != 2 || s.NotCoveredNonzeroPriorRate.Total != 3 {
		t.Fatalf("正负偏置都必须计入非零先验率：%+v", s.NotCoveredNonzeroPriorRate)
	}
	// 浮点噪声（|prior| <= 1e-9）不算非零。
	noise := []FuseObservation{
		{MachineState: StateNotCovered, FreshnessCoverage: CoverageNotCovered,
			Fuse: Fuse{Eligible: true, TrustPrior: TrustPriorEpsilon / 2, FinalScore: 0.8}},
	}
	if got := SummarizeFuse(noise).NotCoveredNonzeroPriorRate.N; got != 0 {
		t.Fatalf("浮点噪声不应计入：%d", got)
	}
}
