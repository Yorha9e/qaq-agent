package gov

import (
	"math"
	"testing"

	"github.com/Yorha9e/qaq-agent/internal/model"
)

// coveredTrust 造一条「Trust 可计算」的信任（生产形态：注册字段齐全）。
func coveredTrust(t *testing.T) *Trust {
	t.Helper()
	tr := ComputeTrust(TrustInput{
		SourceType: model.SourceFormal, EntryScope: "project:p", QueryProject: "p",
		AnchorState: model.AnchorResolved,
	})
	if !tr.Computable() || tr.TrustScore <= 0 {
		t.Fatalf("测试前提失败：trust 应可计算：%+v", tr)
	}
	return &tr
}

// TestFuseV0NotCoveredIsNeutralWithComputableTrust 是生产形态的中性测试：
// Trust **可计算**（不是 nil），但 Liveness 是 NOT_COVERED/UNKNOWN ——
// 此时不得加先验（契约 §7：UNKNOWN/NOT_COVERED 中性）。
func TestFuseV0NotCoveredIsNeutralWithComputableTrust(t *testing.T) {
	tr := coveredTrust(t)
	for _, state := range []string{StateNotCovered, StateUnknown, ""} {
		f := FuseV0(FuseInput{
			BaseSim: 0.7, Trust: tr, LivenessState: state,
			Qualified: true, AnchorResolvable: true, TrustWeight: 0.4,
		})
		if !f.Eligible {
			t.Fatalf("state=%q 不该被资格门拦下：%+v", state, f)
		}
		if f.TrustPrior != 0 {
			t.Fatalf("state=%q 的 trust_prior 必须为 0（中性），得 %v", state, f.TrustPrior)
		}
		if math.Abs(f.FinalScore-0.7) > 1e-9 {
			t.Fatalf("state=%q 的 FinalScore 必须等于 BaseSim：%+v", state, f)
		}
	}
}

// TestFuseV0MissingTrustIsNeutral 是「完全缺失」对照：连 Trust 都没有。
func TestFuseV0MissingTrustIsNeutral(t *testing.T) {
	f := FuseV0(FuseInput{
		BaseSim: 0.55, Trust: nil, LivenessState: StateNotCovered,
		Qualified: true, AnchorResolvable: true, TrustWeight: 0.8,
	})
	if f.TrustPrior != 0 || math.Abs(f.FinalScore-0.55) > 1e-9 {
		t.Fatalf("完全缺失必须中性：%+v", f)
	}
}

// TestFuseV0GovernedStateUsesTrustPrior 是「已治理覆盖」的正例：
// 只有 CURRENT/STABLE/SUSPECT/STALE/CONFLICT 才允许 Trust 先验。
func TestFuseV0GovernedStateUsesTrustPrior(t *testing.T) {
	tr := coveredTrust(t)
	want := 2*tr.TrustScore - 1
	for _, state := range []string{StateCurrent, StateStable, StateSuspect, StateConflict} {
		f := FuseV0(FuseInput{
			BaseSim: 0.7, Trust: tr, LivenessState: state,
			Qualified: true, AnchorResolvable: true, TrustWeight: 0.4,
		})
		if math.Abs(f.TrustPrior-want) > 1e-9 {
			t.Fatalf("state=%q 应使用 Trust 先验：%+v", state, f)
		}
		if math.Abs(f.FinalScore-(0.7+0.4*want)) > 1e-9 {
			t.Fatalf("state=%q 的 FinalScore 公式错：%+v", state, f)
		}
	}
}

// TestFuseV0StaleHistoricalStillUsesPrior：历史意图下的 STALE 允许进终，但先验照常。
func TestFuseV0StaleHistoricalStillUsesPrior(t *testing.T) {
	tr := coveredTrust(t)
	f := FuseV0(FuseInput{
		BaseSim: 0.7, Trust: tr, LivenessState: StateStale,
		Qualified: true, AnchorResolvable: true, CurrentIntent: false, TrustWeight: 0.4,
	})
	if !f.Eligible || f.DropReason != "" {
		t.Fatalf("历史意图的 STALE 不该被拦：%+v", f)
	}
	if math.Abs(f.TrustPrior-(2*tr.TrustScore-1)) > 1e-9 {
		t.Fatalf("STALE 治理态应使用先验：%+v", f)
	}
}

// TestFuseV0DropReasons 用生产形态覆盖资格门各分支。
func TestFuseV0DropReasons(t *testing.T) {
	tr := coveredTrust(t)
	base := FuseInput{BaseSim: 0.7, Trust: tr, LivenessState: StateCurrent, Qualified: true, AnchorResolvable: true, TrustWeight: 0.4}
	cases := []struct {
		name   string
		mutate func(*FuseInput)
		reason string
	}{
		{"not_qualified", func(i *FuseInput) { i.Qualified = false }, DropNotQualified},
		{"deprecated", func(i *FuseInput) { i.Deprecated = true }, DropDeprecated},
		{"anchor_unresolved", func(i *FuseInput) { i.AnchorResolvable = false }, DropAnchorUnresolved},
		{"stale", func(i *FuseInput) { i.LivenessState = StateStale; i.CurrentIntent = true }, DropStaleCurrentIntent},
		{"conflict", func(i *FuseInput) { i.UnresolvedConflict = true }, DropUnresolvedConflict},
	}
	for _, c := range cases {
		in := base
		c.mutate(&in)
		f := FuseV0(in)
		if f.Eligible || f.DropReason != c.reason {
			t.Fatalf("%s 分支 drop_reason 错：%+v", c.name, f)
		}
	}
}

// TestTrustPriorAllowed 覆盖状态白名单。
func TestTrustPriorAllowed(t *testing.T) {
	for _, s := range []string{StateCurrent, StateStable, StateSuspect, StateStale, StateConflict} {
		if !TrustPriorAllowed(s) {
			t.Fatalf("%s 应允许 Trust 先验", s)
		}
	}
	for _, s := range []string{StateUnknown, StateNotCovered, "", "whatever"} {
		if TrustPriorAllowed(s) {
			t.Fatalf("%s 必须中性（不允许 Trust 先验）", s)
		}
	}
}
