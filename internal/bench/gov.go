package bench

import (
	"errors"
	"fmt"
	"strings"

	"github.com/Yorha9e/qaq-agent/internal/gov"
)

// GovEvidence 是逐证据的 beta 治理扩展；旧五信号/credit/硬护栏字段完全不变。
type GovEvidence struct {
	DocPath   string         `json:"doc_path"`
	Trust     *gov.Trust     `json:"trust,omitempty"`
	Freshness *gov.Freshness `json:"freshness,omitempty"`
	Liveness  *gov.Liveness  `json:"liveness,omitempty"`
	Fuse      *gov.Fuse      `json:"fuse,omitempty"`
}

// GovExtension 是 Result 的可选 gov 块。未注入 manifest 时不输出，旧结果形状不变。
type GovExtension struct {
	SchemaVersion string        `json:"schema_version"`
	Evidence      []GovEvidence `json:"evidence"`
}

// GovResultCoverage 披露逐题/逐证据治理字段的覆盖度。
type GovResultCoverage struct {
	ResultsWithGov        gov.RateMetric `json:"results_with_gov"`
	EvidenceWithTrust     gov.RateMetric `json:"evidence_with_trust"`
	EvidenceWithFreshness gov.RateMetric `json:"evidence_with_freshness"`
	EvidenceWithLiveness  gov.RateMetric `json:"evidence_with_liveness"`
	EvidenceWithFuse      gov.RateMetric `json:"evidence_with_fuse"`
}

// GovBenchMetrics 是 qaq-bench gov-metrics 的输出；不重定义任何旧 benchmark 指标。
type GovBenchMetrics struct {
	SchemaVersion  string                 `json:"schema_version"`
	Scope          string                 `json:"scope"`
	Summary        gov.GovSummary         `json:"summary"`
	ResultCoverage GovResultCoverage      `json:"result_coverage"`
	FuseScan       *GovFuseScan           `json:"fuse_scan,omitempty"`
	QualGate       *GovQualGateComparison `json:"qual_gate_comparison,omitempty"`
	// ManifestNotices 记录 manifest 的显式提示（旧 schema 降级等）；不静默。
	ManifestNotices []string `json:"manifest_notices,omitempty"`
}

// SetGovManifests 注入治理 manifest；只影响可选 gov 扩展块，不参与检索/排序/答案。
func (r *Runner) SetGovManifests(manifests []gov.Manifest) {
	r.govByPath = make(map[string]gov.Manifest, len(manifests))
	for i := range manifests {
		m := manifests[i]
		if err := m.Normalize(); err != nil {
			continue // 调用方已由 LoadManifestJSONL fail-closed；防御性跳过坏条目。
		}
		r.govByPath[m.DocPath] = m
	}
}

// EnableGovFuse 在 [beta] fuse_v0=true 时把同一份 manifest 接入 pipeline。
// pipeline 内部仍精确校验 [beta].namespace；默认关闭时调用方不会走到这里。
//
// 注意：**bench runner 路径（Mode A / Mode B 多域）不支持 gov fuse**——它固定用 credit fuse，
// 而 Mode B 单域走 pipeline 时可能用 gov fuse → 混合口径且结果无标记。
// 因此 runner 路径显式拒绝（见 GovFuseUnsupportedErr），Fuse 实验走离线扫描。
func (r *Runner) EnableGovFuse(lambda float64) error {
	if r.pipe == nil {
		return fmt.Errorf("bench: pipeline unavailable for gov fuse")
	}
	if len(r.govByPath) == 0 {
		return fmt.Errorf("bench: gov fuse requires -gov-manifest")
	}
	manifests := make([]gov.Manifest, 0, len(r.govByPath))
	for _, m := range r.govByPath {
		manifests = append(manifests, m)
	}
	if err := r.pipe.SetGovFuse(manifests, lambda); err != nil {
		return err
	}
	r.govFuseEnabled = true
	return nil
}

// GovFuseUnsupportedErr 说明 bench runner 路径为什么不支持 [beta] fuse_v0。
// 显式拒绝（不静默混口径），并指向离线扫描入口。
var GovFuseUnsupportedErr = errors.New("bench: [beta] fuse_v0=true 在 `qaq-bench run` 路径不受支持：" +
	"Mode A 与 Mode B 多域题走 runner（固定 credit fuse），Mode B 单域题走 pipeline（可能走 gov fuse）→ 混合口径且结果无标记。" +
	"请用 `qaq-bench gov-metrics -server ...` 做离线 Fuse 扫描（λ 扫描 + 资格门对照）")

func (r *Runner) attachGov(result *Result) {
	if result == nil || len(r.govByPath) == 0 {
		return
	}
	ext := &GovExtension{SchemaVersion: gov.SchemaVersion, Evidence: []GovEvidence{}}
	seen := map[string]bool{}
	refs := append([]string(nil), result.EvidenceRefs...)
	if len(refs) == 0 && result.Signals != nil {
		for _, e := range result.Signals.Evidence {
			refs = append(refs, e.SourceRef)
		}
	}
	for _, ref := range refs {
		path := docPrefix(ref)
		if path == "" || seen[path] {
			continue
		}
		seen[path] = true
		m, ok := r.govByPath[path]
		if !ok {
			m = gov.NewManifest("project:beta-gov", "uncovered", "", path)
			m.Provenance.Raw["governance"] = gov.CoverageNotCovered + ":no_manifest"
			_ = m.Normalize()
		}
		trust, freshness, liveness := m.Trust, m.Freshness, m.Liveness
		ge := GovEvidence{DocPath: path, Trust: &trust, Freshness: &freshness, Liveness: &liveness}
		if m.Fuse != nil {
			f := *m.Fuse
			ge.Fuse = &f
		}
		ext.Evidence = append(ext.Evidence, ge)
	}
	result.Gov = ext
}

// SummarizeGovResults 只统计 gov 扩展块覆盖，不修改旧 Metrics/Summary。
func SummarizeGovResults(results []Result) GovResultCoverage {
	out := GovResultCoverage{}
	withGov, trustN, freshN, liveN, fuseN, evidenceTotal := 0, 0, 0, 0, 0, 0
	for i := range results {
		if results[i].Gov == nil {
			continue
		}
		withGov++
		for _, e := range results[i].Gov.Evidence {
			evidenceTotal++
			if e.Trust != nil && e.Trust.Computable() {
				trustN++
			}
			if e.Freshness != nil && e.Freshness.FreshnessCoverage == gov.CoverageCovered {
				freshN++
			}
			if e.Liveness != nil && e.Liveness.State != gov.StateNotCovered {
				liveN++
			}
			if e.Fuse != nil {
				fuseN++
			}
		}
	}
	out.ResultsWithGov = rateGov(withGov, len(results))
	out.EvidenceWithTrust = rateGov(trustN, evidenceTotal)
	out.EvidenceWithFreshness = rateGov(freshN, evidenceTotal)
	out.EvidenceWithLiveness = rateGov(liveN, evidenceTotal)
	out.EvidenceWithFuse = rateGov(fuseN, evidenceTotal)
	return out
}

// rateGov 在 bench 侧复用 gov.RateMetric；N=0 时 Rate=nil，不伪装 0%。
func rateGov(n, total int) gov.RateMetric {
	m := gov.RateMetric{N: n, Total: total}
	if total > 0 {
		v := float64(n) / float64(total)
		m.Rate = &v
	}
	return m
}

// RenderGovBenchReport 输出覆盖度、分组质量与可选 Fuse 曲线；旧硬护栏不在此重定义。
func RenderGovBenchReport(m GovBenchMetrics) string {
	var b strings.Builder
	fmt.Fprintln(&b, "# Beta Gov Benchmark Extension")
	fmt.Fprintln(&b)
	fmt.Fprintf(&b, "- schema_version: %s\n- scope: %s\n- documents: %d\n", m.SchemaVersion, m.Scope, m.Summary.TotalDocuments)
	fmt.Fprintln(&b)
	fmt.Fprintln(&b, "## 覆盖类（n/N）")
	fmt.Fprintln(&b)
	fmt.Fprintln(&b, "| metric | n/N | rate |")
	fmt.Fprintln(&b, "|---|---:|---:|")
	writeGovBenchRate(&b, "Timeline 项目覆盖率", m.Summary.TimelineProjectCoverage)
	writeGovBenchRate(&b, "anchor_commit 绑定率", m.Summary.AnchorBindingRate)
	writeGovBenchRate(&b, "Trust 可计算率", m.Summary.TrustComputableRate)
	writeGovBenchRate(&b, "Freshness 可计算率", m.Summary.FreshnessComputableRate)
	writeGovBenchRate(&b, "Liveness 已检查率", m.Summary.LivenessComputableRate)
	writeGovBenchRate(&b, "NOT_COVERED 占比", m.Summary.NotCoveredRate)
	writeGovBenchRate(&b, "UNKNOWN 占比", m.Summary.UnknownRate)
	writeGovBenchRate(&b, "结果 gov 块覆盖率", m.ResultCoverage.ResultsWithGov)
	writeGovBenchRate(&b, "逐证据 Trust 覆盖率", m.ResultCoverage.EvidenceWithTrust)
	writeGovBenchRate(&b, "逐证据 Freshness 覆盖率", m.ResultCoverage.EvidenceWithFreshness)
	writeGovBenchRate(&b, "逐证据 Liveness 覆盖率", m.ResultCoverage.EvidenceWithLiveness)
	writeGovBenchRate(&b, "逐证据 Fuse 覆盖率", m.ResultCoverage.EvidenceWithFuse)
	fmt.Fprintln(&b)
	fmt.Fprintln(&b, "## 人工标签质量类（n/N）")
	fmt.Fprintln(&b)
	writeGovBenchRate(&b, "known-stable 命中", m.Summary.Labels.KnownStableHits)
	writeGovBenchRate(&b, "known-stale 命中", m.Summary.Labels.KnownStaleHits)
	writeGovBenchRate(&b, "STABLE 误标率", m.Summary.Labels.StableMislabelRate)
	writeGovBenchRate(&b, "STALE 漏判率", m.Summary.Labels.StaleMissRate)
	writeGovBenchRate(&b, "SUSPECT 精确率", m.Summary.Labels.SuspectPrecision)
	fmt.Fprintln(&b)
	fmt.Fprintln(&b, "## 状态分布")
	for _, state := range []string{gov.StateNotCovered, gov.StateUnknown, gov.StateCurrent, gov.StateStable, gov.StateSuspect, gov.StateStale, gov.StateConflict} {
		fmt.Fprintf(&b, "- %s: %d\n", state, m.Summary.StateCounts[state])
	}
	if len(m.ManifestNotices) > 0 {
		fmt.Fprintln(&b)
		fmt.Fprintln(&b, "## manifest 显式提示（旧 schema 降级等；不静默）")
		for _, n := range m.ManifestNotices {
			fmt.Fprintf(&b, "- %s\n", n)
		}
	}
	if m.QualGate != nil {
		fmt.Fprintln(&b)
		fmt.Fprintln(&b, RenderGovQualGateReport(*m.QualGate))
	}
	if m.FuseScan != nil {
		fmt.Fprintln(&b)
		fmt.Fprintln(&b, RenderGovFuseReport(*m.FuseScan))
	}
	fmt.Fprintln(&b)
	fmt.Fprintln(&b, "## 口径与边界（避免误读）")
	fmt.Fprintln(&b)
	fmt.Fprintln(&b, "- **baseline 标签**：`baseline_credit_fuse` = 原 `0.6*norm_sim + 0.4*credit`，但**准入门仍是 beta**、只是**没有 Gov 资格门**；")
	fmt.Fprintln(&b, "  它**不是** legacy 归档 baseline（legacy = raw `sim>=min_sim`）。两者不可混称。")
	if m.FuseScan != nil {
		fmt.Fprintf(&b, "- 本轮 conflict_scope = **%s**（%s）。\n", m.FuseScan.ConflictScope, govConflictScopeNote(m.FuseScan.ConflictScope))
		if len(m.FuseScan.ProjectIDs) > 0 {
			fmt.Fprintf(&b, "- manifest 使用的 project_id：%v\n", m.FuseScan.ProjectIDs)
			fmt.Fprintln(&b, "  → 这是**真实 project_id**（不是 `project:beta-*`），因此生产的 `[beta].namespace` 闸**不会**直接启用它；本轮仅离线扫描。")
		}
	}
	// 人工标签：标签属 git 语料；store 语料 manifest 匹配不上 → 显式说明「不适用」。
	if m.Summary.Labels.Matched == 0 {
		fmt.Fprintln(&b, "- 人工标签对照：matched=0 → **不适用**（人工标签属 git 语料；本轮 manifest 不是那套语料，")
		fmt.Fprintln(&b, "  指标不成立，不要把 0/0 读成「质量为 0」）。")
	} else {
		fmt.Fprintf(&b, "- 人工标签对照：matched=%d（其余见上表）。\n", m.Summary.Labels.Matched)
	}
	// 结果级覆盖度：没注入 -results 时全为 0/0 —— 必须写明「未测」，不能读成「质量 0」。
	if m.ResultCoverage.ResultsWithGov.Total == 0 {
		fmt.Fprintln(&b, "- 结果级覆盖度（结果 gov 块 / 逐证据 Trust·Freshness·Liveness·Fuse）本轮全为 **0/0** →")
		fmt.Fprintln(&b, "  **本轮未注入 -results**（结果级覆盖度**未检验**，不是「质量为 0」）。")
	}
	fmt.Fprintln(&b, "- manifest 的 Trust 是**静态审计值**（trust_basis=`static-audit`：query_project 取文档自己的项目 → scope_fit 恒 1.0）；")
	fmt.Fprintln(&b, "  扫描使用**条目级 + 查询级**重算的 Trust（trust_basis=`evidence-recomputed`：anchor/alias/conflict 来自 hit.Meta，scope_fit 对照题目域）。")
	fmt.Fprintln(&b)
	fmt.Fprintln(&b, "> 原 benchmark 硬护栏（gt_cited/gt_absent/在场未用/串扰/外域/machine_ok/B5/延迟/token）口径未修改；本报告只增加 gov 命名空间字段与分组。")
	return b.String()
}

func writeGovBenchRate(b *strings.Builder, name string, m gov.RateMetric) {
	rate := "null"
	if m.Rate != nil {
		rate = fmt.Sprintf("%.4f", *m.Rate)
	}
	fmt.Fprintf(b, "| %s | %d/%d | %s |\n", name, m.N, m.Total, rate)
}

// ValidateGovManifestPath 防止 CLI 把目录当 JSONL。
func ValidateGovManifestPath(path string) error {
	if path == "" {
		return fmt.Errorf("gov: manifest path required")
	}
	return nil
}
