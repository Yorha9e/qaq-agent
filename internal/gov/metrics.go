package gov

import (
	"math"
	"sort"
)

// RateMetric 始终带覆盖度 n/N；N=0 时 rate=null，禁止用 0 冒充 0%。
type RateMetric struct {
	N     int      `json:"n"`
	Total int      `json:"N"`
	Rate  *float64 `json:"rate"`
}

func rate(n, total int) RateMetric {
	m := RateMetric{N: n, Total: total}
	if total > 0 {
		v := float64(n) / float64(total)
		m.Rate = &v
	}
	return m
}

// GovSummary 是 WP5 的覆盖与人工标签对照聚合；旧 benchmark 指标不在本结构重定义。
type GovSummary struct {
	SchemaVersion           string            `json:"schema_version"`
	TotalDocuments          int               `json:"total_documents"`
	TimelineProjectCoverage RateMetric        `json:"timeline_project_coverage"`
	AnchorBindingRate       RateMetric        `json:"anchor_binding_rate"`
	TrustComputableRate     RateMetric        `json:"trust_computable_rate"`
	FreshnessComputableRate RateMetric        `json:"freshness_computable_rate"`
	LivenessComputableRate  RateMetric        `json:"liveness_computable_rate"`
	NotCoveredRate          RateMetric        `json:"not_covered_rate"`
	UnknownRate             RateMetric        `json:"unknown_rate"`
	StateCounts             map[string]int    `json:"state_counts"`
	Projects                []ProjectCoverage `json:"projects"`
	Labels                  LabelMetrics      `json:"labels"`
}

// ProjectCoverage 按项目披露 Timeline 覆盖，避免单一项目均值掩盖缺口。
type ProjectCoverage struct {
	ProjectID        string `json:"project_id"`
	Documents        int    `json:"documents"`
	CoveredDocuments int    `json:"covered_documents"`
}

// LabelMetrics 的 quality 指标以人工标签为分母，并保留 n/N。
type LabelMetrics struct {
	Matched                      int               `json:"matched"`
	StableTotal                  int               `json:"stable_total"`
	StaleTotal                   int               `json:"stale_total"`
	KnownStableHits              RateMetric        `json:"known_stable_hits"`
	KnownStaleHits               RateMetric        `json:"known_stale_hits"`
	StableMislabelRate           RateMetric        `json:"stable_mislabel_rate"`
	StaleMissRate                RateMetric        `json:"stale_miss_rate"`
	SuspectPrecision             RateMetric        `json:"suspect_precision"`
	PredictedStableFalsePositive RateMetric        `json:"predicted_stable_false_positive_rate"`
	Details                      []LabelComparison `json:"details"`
}

// LabelComparison 保留逐标签机器/人工对照，便于报告审计。
type LabelComparison struct {
	ProjectID    string `json:"project_id"`
	DocPath      string `json:"doc_path"`
	HumanLabel   string `json:"human_label"`
	MachineState string `json:"machine_state"`
	Hit          bool   `json:"hit"`
}

// FuseObservation 是逐证据 Fuse 审计的最小视图。
type FuseObservation struct {
	DocPath      string `json:"doc_path"`
	MachineState string `json:"machine_state"`
	// TrustCoverage 是 Trust 组的覆盖状态（COVERED/NOT_COVERED）——先验能否生效看它。
	TrustCoverage string `json:"trust_coverage"`
	// FreshnessCoverage 是 Freshness 组的覆盖状态（Git 时间线是否有覆盖）。
	// 注意：它**不**参与治理覆盖分组——「无 Git 时间线」不等于「未治理」。
	FreshnessCoverage string `json:"freshness_coverage"`
	Fuse              Fuse   `json:"fuse"`
}

// notGovernedCovered 判定该证据是否属于「未治理覆盖」组：
// liveness 未判（NOT_COVERED/UNKNOWN）或 Trust 未覆盖（NOT_COVERED）。
//
// 这正是契约 §7「UNKNOWN/NOT_COVERED 中性」的适用范围：这类证据的
// trust_prior 必须为 0（不加分也不减分）——先验只由**治理覆盖**决定，
// 与 Freshness 覆盖无关（无 Git 时间线 ≠ 未治理）。
func (o FuseObservation) notGovernedCovered() bool {
	switch o.MachineState {
	case StateNotCovered, StateUnknown:
		return true
	}
	return o.TrustCoverage != "" && o.TrustCoverage == CoverageNotCovered
}

// FuseQualityMetrics 对应 WP5 的 UNKNOWN/NOT_COVERED 中性验收。
//
// 分组口径 = **治理覆盖**（liveness 状态 + Trust 覆盖），不是 Freshness 覆盖：
//   - 未治理覆盖组（liveness ∈ {NOT_COVERED, UNKNOWN} 或 Trust 未覆盖）必须中性；
//   - 中性违规 = 拿到**任何**非零先验（正偏置抬分 / 负偏置压分都算）。
type FuseQualityMetrics struct {
	UnknownFalseRejectRate RateMetric `json:"unknown_false_reject_rate"`
	// NotCoveredNonzeroPriorRate 是「未治理覆盖文档拿到非零 Trust 先验」的比例；
	// 期望值 0（中性：不加分也不减分）。
	NotCoveredNonzeroPriorRate RateMetric     `json:"not_covered_nonzero_prior_rate"`
	CoveredMeanScore           *float64       `json:"covered_mean_score"`
	NotCoveredMeanScore        *float64       `json:"not_covered_mean_score"`
	CoveredScoreDelta          *float64       `json:"covered_not_covered_score_delta"`
	DropReasons                map[string]int `json:"drop_reasons"`
}

// TrustPriorEpsilon 是判定「先验非零」的阈值（浮点噪声容差）。
const TrustPriorEpsilon = 1e-9

// SummarizeManifests 计算覆盖类与人工标签质量类指标。
func SummarizeManifests(manifests []Manifest, labels []HumanLabel) GovSummary {
	s := GovSummary{
		SchemaVersion:  SchemaVersion,
		TotalDocuments: len(manifests),
		StateCounts: map[string]int{
			StateNotCovered: 0, StateUnknown: 0, StateCurrent: 0, StateStable: 0,
			StateSuspect: 0, StateStale: 0, StateConflict: 0,
		},
	}
	labelByKey := make(map[string]HumanLabel, len(labels))
	for _, l := range labels {
		labelByKey[labelKey(l.ProjectID, l.DocPath)] = l
	}
	projectDocs := map[string]int{}
	projectCovered := map[string]int{}
	anchorN, trustN, freshN, liveN, notCoveredN, unknownN := 0, 0, 0, 0, 0, 0
	stableMislabel, stableTotal, staleMiss, staleTotal := 0, 0, 0, 0
	suspectTP, suspectPredicted := 0, 0
	predictedStable, predictedStableFP := 0, 0
	knownStable, knownStableHits, knownStale, knownStaleHits := 0, 0, 0, 0

	for i := range manifests {
		m := &manifests[i]
		projectDocs[m.ProjectID]++
		if m.Freshness.FreshnessCoverage == CoverageCovered {
			projectCovered[m.ProjectID]++
			freshN++
		}
		if m.AnchorCommit != "" && m.AnchorCommit != CoverageNotCovered {
			anchorN++
		}
		if m.Trust.Computable() {
			trustN++
		}
		machine := m.Liveness.MachineState
		if machine == "" {
			machine = m.Liveness.State
		}
		if machine != StateNotCovered {
			liveN++
		}
		if machine == StateNotCovered {
			notCoveredN++
		}
		if machine == StateUnknown {
			unknownN++
		}
		s.StateCounts[machine]++

		label, ok := labelByKey[labelKey(m.ProjectID, m.DocPath)]
		if !ok {
			continue
		}
		s.Labels.Matched++
		hit := false
		switch label.HumanLabel {
		case StateStable:
			stableTotal++
			knownStable++
			hit = machine == StateStable || machine == StateCurrent
			if hit {
				knownStableHits++
			}
			if machine == StateStale || machine == StateConflict {
				stableMislabel++
			}
		case StateStale:
			staleTotal++
			knownStale++
			hit = machine == StateStale
			if hit {
				knownStaleHits++
			}
			if machine != StateStale {
				staleMiss++
			}
		}
		if machine == StateSuspect {
			suspectPredicted++
			if label.HumanLabel == StateStale {
				suspectTP++
			}
		}
		if machine == StateStable {
			predictedStable++
			if label.HumanLabel == StateStale {
				predictedStableFP++
			}
		}
		s.Labels.Details = append(s.Labels.Details, LabelComparison{
			ProjectID: m.ProjectID, DocPath: m.DocPath,
			HumanLabel: label.HumanLabel, MachineState: machine, Hit: hit,
		})
	}

	projects := make([]string, 0, len(projectDocs))
	for p := range projectDocs {
		projects = append(projects, p)
	}
	sort.Strings(projects)
	coveredProjects := 0
	for _, p := range projects {
		pc := ProjectCoverage{ProjectID: p, Documents: projectDocs[p], CoveredDocuments: projectCovered[p]}
		if pc.CoveredDocuments > 0 {
			coveredProjects++
		}
		s.Projects = append(s.Projects, pc)
	}
	s.TimelineProjectCoverage = rate(coveredProjects, len(projects))
	s.AnchorBindingRate = rate(anchorN, len(manifests))
	s.TrustComputableRate = rate(trustN, len(manifests))
	s.FreshnessComputableRate = rate(freshN, len(manifests))
	s.LivenessComputableRate = rate(liveN, len(manifests))
	s.NotCoveredRate = rate(notCoveredN, len(manifests))
	s.UnknownRate = rate(unknownN, len(manifests))
	s.Labels.StableTotal = stableTotal
	s.Labels.StaleTotal = staleTotal
	s.Labels.KnownStableHits = rate(knownStableHits, knownStable)
	s.Labels.KnownStaleHits = rate(knownStaleHits, knownStale)
	s.Labels.StableMislabelRate = rate(stableMislabel, stableTotal)
	s.Labels.StaleMissRate = rate(staleMiss, staleTotal)
	s.Labels.SuspectPrecision = rate(suspectTP, suspectPredicted)
	s.Labels.PredictedStableFalsePositive = rate(predictedStableFP, predictedStable)
	sort.Slice(s.Labels.Details, func(i, j int) bool {
		if s.Labels.Details[i].ProjectID != s.Labels.Details[j].ProjectID {
			return s.Labels.Details[i].ProjectID < s.Labels.Details[j].ProjectID
		}
		return s.Labels.Details[i].DocPath < s.Labels.Details[j].DocPath
	})
	return s
}

// SummarizeFuse 计算机器状态中性与覆盖组得分差。
func SummarizeFuse(obs []FuseObservation) FuseQualityMetrics {
	out := FuseQualityMetrics{DropReasons: map[string]int{}}
	unknownRejected, unknownTotal := 0, 0
	ncNonzeroPrior, ncTotal := 0, 0
	var coveredSum, ncSum float64
	coveredN, ncN := 0, 0
	for _, o := range obs {
		if o.MachineState == StateUnknown {
			unknownTotal++
			if !o.Fuse.Eligible {
				unknownRejected++
			}
		}
		if o.notGovernedCovered() {
			ncTotal++
			// 中性违规 = 拿到**任何**非零先验（正偏置/负偏置都算）。
			if math.Abs(o.Fuse.TrustPrior) > TrustPriorEpsilon {
				ncNonzeroPrior++
			}
			ncSum += o.Fuse.FinalScore
			ncN++
		} else {
			coveredSum += o.Fuse.FinalScore
			coveredN++
		}
		if o.Fuse.DropReason != "" {
			out.DropReasons[o.Fuse.DropReason]++
		}
	}
	out.UnknownFalseRejectRate = rate(unknownRejected, unknownTotal)
	out.NotCoveredNonzeroPriorRate = rate(ncNonzeroPrior, ncTotal)
	if coveredN > 0 {
		v := coveredSum / float64(coveredN)
		out.CoveredMeanScore = &v
	}
	if ncN > 0 {
		v := ncSum / float64(ncN)
		out.NotCoveredMeanScore = &v
	}
	if out.CoveredMeanScore != nil && out.NotCoveredMeanScore != nil {
		v := *out.CoveredMeanScore - *out.NotCoveredMeanScore
		out.CoveredScoreDelta = &v
	}
	return out
}
