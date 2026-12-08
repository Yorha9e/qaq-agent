package bench

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"

	"github.com/Yorha9e/qaq-agent/internal/client"
	"github.com/Yorha9e/qaq-agent/internal/config"
	"github.com/Yorha9e/qaq-agent/internal/credit"
	"github.com/Yorha9e/qaq-agent/internal/gov"
	"github.com/Yorha9e/qaq-agent/internal/model"
	"github.com/Yorha9e/qaq-agent/internal/signals"
)

// GovProbeQuestion 是一题重放后的候选池；不调用 LLM。
type GovProbeQuestion struct {
	Question Question
	Hits     []model.Hit
	PoolSize int
}

// GovFusePoint 是一个 λ 点或 baseline 的治理探针指标。
// 所有质量指标都带 n/N；N=0 时 rate=null。
type GovFusePoint struct {
	Lambda                      float64                `json:"lambda"`
	ScoreMode                   string                 `json:"score_mode"`
	GTInFinal6                  gov.RateMetric         `json:"gt_in_final_6"`
	CrosstalkQuestionRate       gov.RateMetric         `json:"crosstalk_question_rate"`
	EvidenceOutDomainRate       gov.RateMetric         `json:"evidence_out_of_domain_rate"`
	HighRelLowTrustRecoveryRate gov.RateMetric         `json:"high_relevance_low_trust_recovery_rate"`
	LowRelNoiseEntryRate        gov.RateMetric         `json:"low_relevance_noise_entry_rate"`
	DropReasons                 map[string]int         `json:"drop_reasons"`
	CoveredNotCovered           gov.FuseQualityMetrics `json:"covered_not_covered"`
	// RankingChangedQuestions 是「与 baseline 的选中证据不同」的题数（集合或顺序变化都算）。
	RankingChangedQuestions int `json:"ranking_changed_questions"`
	// RankingSetChangedQuestions 是「集合变化」题数（选中的证据集合不同）。
	RankingSetChangedQuestions int `json:"ranking_set_changed_questions"`
	// RankingOrderOnlyQuestions 是「仅顺序变化」题数（集合相同、顺序不同）。
	RankingOrderOnlyQuestions int `json:"ranking_order_only_questions"`
	// RankingChangedVsGated 是与 gated 对照点的差异题数（集合或顺序变化都算）。
	RankingChangedVsGated int `json:"ranking_changed_vs_gated"`
	// RankingSetChangedVsGated / RankingOrderOnlyVsGated 是与 gated 的同口径拆分。
	RankingSetChangedVsGated int `json:"ranking_set_changed_vs_gated"`
	RankingOrderOnlyVsGated  int `json:"ranking_order_only_vs_gated"`
	SelectedEvidenceTotal    int `json:"selected_evidence_total"`
	CandidateTotal           int `json:"candidate_total"`
	observations             []gov.FuseObservation
}

// GovFuseScan 是 WP7 的单变量 λ 扫描；baseline 始终是原 credit fuse。
type GovFuseScan struct {
	SchemaVersion     string `json:"schema_version"`
	Scope             string `json:"scope"`
	ClaimsMode        string `json:"claims_mode"`
	K                 int    `json:"k"`
	Concurrency       int    `json:"concurrency"`
	Questions         int    `json:"questions"`
	QualificationMode string `json:"qualification_mode"`
	// ConflictScope 是本轮 conflict 语义：preserve（默认，生产语义=A3 双面）/
	// entry|doc（硬删对照臂）。
	ConflictScope  string         `json:"conflict_scope"`
	Baseline       GovFusePoint   `json:"baseline"`
	GatedBaseline  GovFusePoint   `json:"gated_baseline"`
	Points         []GovFusePoint `json:"points"`
	PrefilterDrops map[string]int `json:"prefilter_drops"`
	// PrefilterDroppedTotal 是**预筛剔除**的总条数（分母是检索池总量，不是入选候选数）。
	PrefilterDroppedTotal int `json:"prefilter_dropped_total"`
	// PoolTotal 是检索候选池总量（= 预筛剔除 + 进入评分的候选）。
	PoolTotal     int `json:"pool_total"`
	AdmittedTotal int `json:"admitted_total"`
	// DropAudit 是资格门 drop 的**可审计明细**：实例数 / 去重 ref / 去重文档 /
	// 受影响题数 / 被丢的 GT 数 / 题号 / 样例 ref。
	// 没有它，「整篇连坐」这类效应会被一个计数掩盖。
	DropAudit []GovDropAudit `json:"drop_audit,omitempty"`
	// Coverage 披露候选在 liveness / freshness 分支上的实际分布；
	// 未覆盖的分支必须在报告里显式说明「未检验」，不能静默。
	Coverage GovScanCoverage `json:"coverage"`
	// ProjectIDs 是 manifest 里出现过的 project_id（去重、≤20）——
	// 披露本轮用的是**真实 project_id**（不是 beta namespace）。
	ProjectIDs []string `json:"project_ids,omitempty"`
	Note       string   `json:"note"`
}

// GovDropAudit 是资格门 drop 的可审计明细（按 drop_reason 一条）。
type GovDropAudit struct {
	// Reason 是 drop 原因（如 unresolved_conflict）。
	Reason string `json:"reason"`
	// CandidateInstances 是被 drop 的候选实例数（同一 ref 在多题出现会重复计）。
	CandidateInstances int `json:"candidate_instances"`
	// UniqueSourceRefs 是去重后的 source_ref 数。
	UniqueSourceRefs int `json:"unique_source_refs"`
	// UniqueDocs 是去重后的文档数（doc 级口径下远小于 ref 数 = 连坐的证据）。
	UniqueDocs int `json:"unique_docs"`
	// AffectedQuestions 是受影响的题数。
	AffectedQuestions int `json:"affected_questions"`
	// GTDropped 是被 drop 的 **GT 证据实例数**（引用命中率因此下降）。
	GTDropped int `json:"gt_dropped"`
	// QuestionIDs 是受影响题号（升序）。
	QuestionIDs []string `json:"question_ids"`
	// SampleRefs 是去重后的样例 ref（≤20）。
	SampleRefs []string `json:"sample_refs"`
}

// GovScanCoverage 披露扫描实际覆盖到的分支（未覆盖分支 = 未检验，不是「没问题」）。
type GovScanCoverage struct {
	// CandidateTotal 是进入评分的候选总数（各分支之和）。
	CandidateTotal int `json:"candidate_total"`
	// LivenessStateCounts 是候选按 liveness 状态的分布（用**本轮生效**的状态）。
	LivenessStateCounts map[string]int `json:"liveness_state_counts"`
	// FreshnessCoverageCounts 是候选按 Freshness 覆盖状态的分布。
	FreshnessCoverageCounts map[string]int `json:"freshness_coverage_counts"`
	// TrustComputableCount 是 Trust 可计算的候选数。
	TrustComputableCount int `json:"trust_computable_count"`
	// QueryAwareTrustCount 是使用**查询级重算 Trust** 的候选数
	//（preserve/entry 口径恒为全部；doc 硬删对照臂恒为 0）。
	QueryAwareTrustCount int `json:"query_aware_trust_count"`
	// ConflictCandidateCount 是**处于 conflict 关系中**的候选数（冲突证据基）。
	// 冲突效应的一切结论都只建立在这条证据上——样本小就必须写小。
	ConflictCandidateCount int `json:"conflict_candidate_count"`
	// ConflictCandidateDocs 是上述冲突候选涉及的去重文档数。
	ConflictCandidateDocs int `json:"conflict_candidate_docs"`
	// AnchorStateCounts 是候选按条目 anchor_state 的分布（Trust.anchor 分量的来源）。
	AnchorStateCounts map[string]int `json:"anchor_state_counts"`
	// TrustAnchorCounts 是 Trust.anchor 分量的取值分布（键 = 分量值，形如 "1.000"）。
	// 只有一个键 = **零方差** → 本轮无法检验 anchor 差异（必须显式披露）。
	TrustAnchorCounts map[string]int `json:"trust_anchor_counts"`
}

// RetrieveGovProbePools 以 absent_rank_probe 的口径重放检索：Mode A 全域；
// Mode B 按题面域分别检索后按 sim 归并。并发硬上限 3。
//
// k 的默认值与生产 top_k 对齐（20）——探针的候选池深度必须与生产一致，
// 否则 dense 深度差异会让 λ 结论不可归因（§F10）。
func RetrieveGovProbePools(ctx context.Context, tools *client.ToolClient, questions []Question, claimsMode string, k, concurrency int) ([]GovProbeQuestion, error) {
	if claimsMode != ClaimsModeA && claimsMode != ClaimsModeB {
		return nil, fmt.Errorf("gov probe: claims mode must be modeA|modeB")
	}
	if k <= 0 {
		k = DefaultGovProbeK
	}
	if concurrency <= 0 {
		concurrency = 1
	}
	if concurrency > 3 {
		return nil, fmt.Errorf("gov probe: concurrency must be <=3")
	}
	out := make([]GovProbeQuestion, len(questions))
	errs := make([]error, len(questions))
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	jobs := make(chan int)
	var wg sync.WaitGroup
	for w := 0; w < concurrency; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-ctx.Done():
					return
				case i, ok := <-jobs:
					if !ok {
						return
					}
					pools, poolSize, err := retrieveOneGovProbe(ctx, tools, questions[i], claimsMode, k)
					if err != nil {
						errs[i] = err
						cancel()
						return
					}
					out[i] = GovProbeQuestion{Question: questions[i], Hits: pools, PoolSize: poolSize}
				}
			}
		}()
	}
sendLoop:
	for i := range questions {
		select {
		case <-ctx.Done():
			break sendLoop
		case jobs <- i:
		}
	}
	close(jobs)
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

func retrieveOneGovProbe(ctx context.Context, tools *client.ToolClient, q Question, claimsMode string, k int) ([]model.Hit, int, error) {
	projects := []string{""}
	if claimsMode == ClaimsModeB {
		if domains := q.Domains(); len(domains) > 0 {
			projects = domains
		}
	}
	byRef := map[string]model.Hit{}
	poolSize := 0
	for _, project := range projects {
		res, err := tools.Retrieve(ctx, model.RetrieveRequest{Query: q.Question, Filter: model.BuildFilter(project, ""), K: k})
		if err != nil {
			return nil, 0, fmt.Errorf("gov probe %s: %w", q.ID, err)
		}
		if res.Degraded {
			return nil, 0, fmt.Errorf("gov probe %s: degraded snapshot is not valid for offline scan", q.ID)
		}
		poolSize += res.Resp.PoolSize
		if poolSize == 0 {
			poolSize += len(res.Resp.Hits)
		}
		for _, h := range res.Resp.Hits {
			ref := h.Meta.SourceRef
			old, ok := byRef[ref]
			if !ok || h.Sim > old.Sim {
				byRef[ref] = h
			}
		}
	}
	out := make([]model.Hit, 0, len(byRef))
	for _, h := range byRef {
		out = append(out, h)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Sim != out[j].Sim {
			return out[i].Sim > out[j].Sim
		}
		return out[i].Meta.SourceRef < out[j].Meta.SourceRef
	})
	return out, poolSize, nil
}

type govProbeCandidate struct {
	hit          model.Hit
	normSim      float64
	baselineFuse float64
	manifest     gov.Manifest
	// trust 是**本候选实际生效**的 Trust：
	//   - preserve/entry 口径：按条目事实（anchor/alias/conflict 来自 hit.Meta）+ 查询级对照项重算；
	//   - doc 口径：manifest 的静态审计值（Trust.Conflict 为文档级）。
	trust gov.Trust
	// liveness 是本候选实际生效的 liveness 状态：
	//   - preserve/entry 口径：条目 status 映射（文档级 CONFLICT **不连坐**）；
	//   - doc 口径：manifest 的文档级状态（连坐 = 旧行为）。
	liveness string
	// conflict 是本候选实际生效的 conflict 标记（entry=hit.Meta.Conflict；doc=hit.Meta.Conflict + 文档级状态）。
	conflict bool
	// conflictScope 是本候选生效的 conflict 口径（决定 conflict 是否构成 drop reason）。
	conflictScope ConflictScope
	// entryScope 是本候选生效的条目 scope（**条目事实**；缺失 → NOT_COVERED）。
	// baseline credit 与 gov Trust 用同一个值 —— 同一 scope 口径。
	entryScope string
	fuse       gov.Fuse
	gt         bool
}

// dropOnConflict 报告本轮的 conflict 口径是否**构成 drop reason**。
//
// preserve（生产语义）：false —— 冲突方保留，交给既有 A3 逻辑；
// entry/doc（硬删对照臂）：true —— 冲突方被剔除。
func (c *govProbeCandidate) dropOnConflict() bool {
	if c.conflictScope == "" {
		return conflictIsDropReason(ConflictScopePreserve)
	}
	return conflictIsDropReason(c.conflictScope)
}

// unresolvedConflict 报告本候选是否是「未消解冲突的一方」**且**本轮口径下 conflict
// 构成 drop reason。
//
// preserve（生产语义）：恒 false —— 冲突双方都保留（→ conflictFlag → A3 双面卡片）；
// entry/doc（硬删对照臂）：参与 conflict 的那条 entry 为 true。
func (c *govProbeCandidate) unresolvedConflict() bool {
	return c.conflict && c.dropOnConflict()
}

// GovQualGateComparison 是「旧门 / 新门」在**同一候选池**上的对照（§8 验收自证）。
//
// legacy 门 = raw `sim >= min_sim`（旧 benchmark 归档的冻结口径）；
// beta 门   = 服务端逐路资格（matched_by/qualified，与生产管道同口径）。
//
// 差异行 = 「服务端判合格但 raw sim 低于门槛」的命中：它们在 beta 门下进入证据集，
// 在 legacy 门下被挡掉——这正是 §8 统一会改变旧 benchmark evidence/answer_credit/
// citations 的机制，也是必须默认 legacy 冻结归档的原因。
type GovQualGateComparison struct {
	SchemaVersion    string   `json:"schema_version"`
	Questions        int      `json:"questions"`
	MinSim           float64  `json:"min_sim"`
	TotalHits        int      `json:"total_hits"`
	LegacyAdmitted   int      `json:"legacy_admitted"`
	BetaAdmitted     int      `json:"beta_admitted"`
	LegacyOnlyHits   int      `json:"legacy_only_hits"`
	BetaOnlyHits     int      `json:"beta_only_hits"`
	BothAdmitted     int      `json:"both_admitted"`
	NeitherAdmitted  int      `json:"neither_admitted"`
	MaxSimOfBetaOnly float64  `json:"max_sim_of_beta_only"`
	MinSimOfBetaOnly float64  `json:"min_sim_of_beta_only"`
	SampleBetaOnly   []string `json:"sample_beta_only_refs,omitempty"`
	Note             string   `json:"note"`
}

// CompareQualGatesOnPools 在同一批检索候选池上对照两种资格门。
func CompareQualGatesOnPools(cfg *config.Config, pools []GovProbeQuestion) GovQualGateComparison {
	out := GovQualGateComparison{
		SchemaVersion: "gov-qual-gate-compare-v1",
		Questions:     len(pools),
		Note: "legacy=raw sim>=min_sim（旧 benchmark 归档冻结口径）；beta=服务端逐路资格（生产管道口径）。" +
			"beta_only = 服务端判合格但 raw sim<min_sim 的命中——legacy 门下被挡掉、beta 门下进入证据集。",
	}
	minSim := 0.0
	if cfg != nil {
		minSim = cfg.Retrieval.MinSim
	}
	out.MinSim = minSim
	hasBetaOnly := false
	for _, p := range pools {
		for _, h := range p.Hits {
			out.TotalHits++
			legacyOK := signals.QualifiedFor(h, minSim, signals.QualModeLegacy)
			betaOK := signals.QualifiedFor(h, minSim, signals.QualModeBeta)
			switch {
			case legacyOK && betaOK:
				out.BothAdmitted++
			case legacyOK:
				out.LegacyOnlyHits++
			case betaOK:
				out.BetaOnlyHits++
				if !hasBetaOnly || h.Sim > out.MaxSimOfBetaOnly {
					out.MaxSimOfBetaOnly = h.Sim
				}
				if !hasBetaOnly || h.Sim < out.MinSimOfBetaOnly {
					out.MinSimOfBetaOnly = h.Sim
				}
				hasBetaOnly = true
				if len(out.SampleBetaOnly) < 20 {
					out.SampleBetaOnly = append(out.SampleBetaOnly, h.Meta.SourceRef)
				}
			default:
				out.NeitherAdmitted++
			}
		}
	}
	out.LegacyAdmitted = out.BothAdmitted + out.LegacyOnlyHits
	out.BetaAdmitted = out.BothAdmitted + out.BetaOnlyHits
	return out
}

// RenderGovQualGateReport 输出新旧门对照的可读表格。
func RenderGovQualGateReport(c GovQualGateComparison) string {
	var b strings.Builder
	fmt.Fprintln(&b, "## §8 资格门对照（同一候选池，legacy vs beta）")
	fmt.Fprintln(&b)
	fmt.Fprintf(&b, "- questions: %d；候选池命中总数: %d；min_sim: %.2f\n", c.Questions, c.TotalHits, c.MinSim)
	fmt.Fprintln(&b, "| 口径 | admitted | 占比 |")
	fmt.Fprintln(&b, "|---|---:|---:|")
	fmt.Fprintf(&b, "| legacy（raw sim>=min_sim，旧归档冻结口径） | %d | %.4f |\n", c.LegacyAdmitted, ratio(c.LegacyAdmitted, c.TotalHits))
	fmt.Fprintf(&b, "| beta（服务端逐路资格，生产管道口径） | %d | %.4f |\n", c.BetaAdmitted, ratio(c.BetaAdmitted, c.TotalHits))
	fmt.Fprintln(&b)
	fmt.Fprintf(&b, "- 两者都收: %d；仅 legacy 收: %d；**仅 beta 收**: %d；都不收: %d\n",
		c.BothAdmitted, c.LegacyOnlyHits, c.BetaOnlyHits, c.NeitherAdmitted)
	if c.BetaOnlyHits > 0 {
		fmt.Fprintf(&b, "- 仅 beta 收的命中的 raw sim 区间: [%.4f, %.4f]（都低于 min_sim=%.2f——服务端逐路资格放行、raw 门槛挡掉）\n",
			c.MinSimOfBetaOnly, c.MaxSimOfBetaOnly, c.MinSim)
		fmt.Fprintf(&b, "- 样例: `%v`\n", c.SampleBetaOnly)
	}
	fmt.Fprintln(&b, "- 结论：beta 门会把「仅 beta 收」的命中带进证据集 → evidence/answer_credit/citations/硬护栏输入都会变；")
	fmt.Fprintln(&b, "  因此旧 benchmark 归档**不能**用 beta 门重算（会破坏可复现性）。")
	return b.String()
}

func ratio(n, total int) float64 {
	if total == 0 {
		return 0
	}
	return float64(n) / float64(total)
}

// DefaultGovProbeK 是 gov 探针的默认检索深度（与生产 retrieval.top_k=20 对齐）。
const DefaultGovProbeK = 20

// ConflictScope 决定 conflict 判定的**粒度与语义**。
type ConflictScope string

const (
	// ConflictScopePreserve 是**目标生产语义（A3）**：conflict **不是** drop reason。
	//
	// 冲突双方都保留在证据集里 → 冲突真正暴露给用户 → conflictFlag=true →
	// 触发 A3 双面卡片（甲/乙并列求确认）。这既是产品既有语义（§5 触发表：
	// 未消解冲突 → A3），也是**扫描与生产管道必须对齐**的口径。
	//
	// 硬删冲突方 = 把冲突从证据集里抹掉 → conflictFlag=false → A3 被抑制 →
	// 用户只看到单面结论（这正是本轮要修的缺陷）。
	ConflictScopePreserve ConflictScope = "preserve"
	// ConflictScopeEntry 是**条目级硬删对照**：只剔除**参与 conflict 的那一条 entry**
	// （同文档的其它 chunk 保留）。它**不是**生产语义，只作对照臂。
	ConflictScopeEntry ConflictScope = "entry"
	// ConflictScopeDoc 是**文档级硬删对照**（敏感性对照臂）：
	// manifest 标 CONFLICT 的整篇文档的所有 chunk 都被剔除（= 旧行为）。
	ConflictScopeDoc ConflictScope = "doc"
)

// ParseConflictScope 解析冲突口径。
//
// 空值默认 **entry**（条目级硬删对照臂）——**保持既有默认不变**（不静默改口径）。
// 要与**生产管道**对齐（目标生产语义：冲突保留 → A3）必须显式传 `preserve`。
func ParseConflictScope(s string) (ConflictScope, error) {
	switch ConflictScope(strings.ToLower(strings.TrimSpace(s))) {
	case "", ConflictScopeEntry:
		return ConflictScopeEntry, nil
	case ConflictScopePreserve:
		return ConflictScopePreserve, nil
	case ConflictScopeDoc:
		return ConflictScopeDoc, nil
	default:
		return "", fmt.Errorf("gov probe: unknown conflict scope %q (want preserve|entry|doc)", s)
	}
}

// GovProbeOptions 是 gov 探针的扫描口径开关（零值 = 默认口径 entry）。
type GovProbeOptions struct {
	// ConflictScope 决定 conflict 语义（preserve=目标生产语义 A3；entry/doc=硬删对照臂）。
	ConflictScope ConflictScope
}

// conflictScope 返回生效的冲突口径（空值 → entry = 条目级硬删对照臂）。
func (o GovProbeOptions) conflictScope() ConflictScope {
	if o.ConflictScope == "" {
		return ConflictScopeEntry
	}
	return o.ConflictScope
}

// conflictIsDropReason 报告本轮口径下 conflict 是否**构成 drop reason**。
//
// preserve（生产语义）：false —— 冲突双方保留，交给既有 A3 逻辑；
// entry/doc（硬删对照臂）：true —— 冲突方（或整篇文档）被剔除。
func conflictIsDropReason(scope ConflictScope) bool {
	return scope != ConflictScopePreserve
}

// govProbePrefilter 统计「进入候选池之前」各阶段被剔除的条数。
//
// 探针的候选池只收合格证据（与生产管道的剪枝前集合一致），因此资格门的
// not_qualified / deprecated / anchor_unresolved 三个分支在 FuseV0 的
// drop_reason 里**永远不会出现**。这里按阶段单独计数并写进报告，
// 避免 drop_reason 分布看起来只有 conflict（§F9）。
type govProbePrefilter struct {
	Deprecated       int
	AnchorUnresolved int
	NotQualified     int
	Total            int
}

func (p govProbePrefilter) reasons() map[string]int {
	return map[string]int{
		gov.DropDeprecated:       p.Deprecated,
		gov.DropAnchorUnresolved: p.AnchorUnresolved,
		gov.DropNotQualified:     p.NotQualified,
	}
}

// ScanGovFuse 对固定候选池扫描 λ∈{0,0.1,0.2,0.4,0.8}。
//
// baseline = 原 `0.6*norm_sim + 0.4*credit`（score_mode=baseline_credit_fuse）；
// 实验点 = `norm_sim + λ*(2*trust-1)`（score_mode=gov_fuse_v0(λ=…)）。
//
// **λ=0 同族对照点**（§F3）：纯 norm_sim、同一资格门、无 Trust 先验。
// 没有它就无法把「公式变了」与「资格门变了」两件事分开归因。
//
// 本函数用**默认口径**（conflict_scope=entry = 条目级硬删对照臂）；
// 要与**生产管道**对齐（目标生产语义：冲突保留 → A3）或需要 doc 硬删对照臂时，
// 用 ScanGovFuseWithOptions 显式指定 ConflictScope。
func ScanGovFuse(cfg *config.Config, pools []GovProbeQuestion, manifests []gov.Manifest, family Family, claimsMode string, lambdas []float64) (GovFuseScan, error) {
	return ScanGovFuseWithOptions(cfg, pools, manifests, family, claimsMode, lambdas, GovProbeOptions{})
}

// ScanGovFuseWithOptions 带口径开关的扫描入口。
//
// opts.ConflictScope：
//   - preserve（**目标生产语义**）：conflict **不**当 drop reason——冲突双方都保留，
//     交给既有 A3 逻辑（conflictFlag=true → A3 双面卡片）；liveness 用**条目 status** 映射，
//     不用 manifest 的文档级 CONFLICT；Trust 按**条目事实 + 查询级对照项**重算。
//   - entry（**条目级硬删对照**，默认）：只剔除参与 conflict 的那一条 entry；其余同上。
//   - doc（文档级硬删对照）：保留旧行为（manifest 文档级 CONFLICT → 整篇剔除；
//     Trust 用 manifest 静态审计值），作为敏感性对照臂。
func ScanGovFuseWithOptions(cfg *config.Config, pools []GovProbeQuestion, manifests []gov.Manifest, family Family, claimsMode string, lambdas []float64, opts GovProbeOptions) (GovFuseScan, error) {
	if cfg == nil {
		return GovFuseScan{}, fmt.Errorf("gov probe: nil config（探针需要 retrieval.min_sim / credit 权重）")
	}
	if len(lambdas) == 0 {
		lambdas = []float64{0.1, 0.2, 0.4, 0.8}
	}
	for _, λ := range lambdas {
		if λ != 0 && λ != 0.1 && λ != 0.2 && λ != 0.4 && λ != 0.8 {
			return GovFuseScan{}, fmt.Errorf("gov probe: unsupported lambda %g", λ)
		}
	}
	if claimsMode != ClaimsModeA && claimsMode != ClaimsModeB {
		return GovFuseScan{}, fmt.Errorf("gov probe: claims mode must be modeA|modeB")
	}
	conflictScope := opts.conflictScope()
	// 探针候选池的资格门口径：默认按生产管道的 beta 语义（服务端逐路资格）构造。
	// 来源唯一：[bench].gov_probe_qualification_mode（CLI flag 只在显式给出时覆盖它）。
	// 配置未给（空串）→ 探针默认 beta；**不**读 bench runner 的键（那是冻结口径）。
	qualMode := signals.QualModeBeta
	if strings.TrimSpace(cfg.Bench.GovProbeQualificationMode) != "" {
		mode, err := signals.ParseQualMode(cfg.Bench.GovProbeQualificationMode)
		if err != nil {
			return GovFuseScan{}, err
		}
		qualMode = mode
	}
	calc := credit.NewCalculator(cfg)
	byPath := make(map[string]gov.Manifest, len(manifests))
	projectIDs := map[string]bool{}
	for i := range manifests {
		m := manifests[i]
		if err := m.Normalize(); err != nil {
			return GovFuseScan{}, err
		}
		byPath[m.DocPath] = m
		projectIDs[m.ProjectID] = true
	}
	scan := GovFuseScan{
		SchemaVersion: "gov-fuse-scan-v4", Scope: gov.InferManifestScope(manifests), ClaimsMode: claimsMode,
		Questions: len(pools), QualificationMode: string(qualMode),
		ConflictScope:  string(conflictScope),
		Baseline:       GovFusePoint{ScoreMode: ScoreModeBaseline, Lambda: -1, DropReasons: map[string]int{}},
		GatedBaseline:  GovFusePoint{ScoreMode: ScoreModeCreditFuseGated, Lambda: -1, DropReasons: map[string]int{}},
		PrefilterDrops: map[string]int{},
		Coverage: GovScanCoverage{
			LivenessStateCounts:     map[string]int{},
			FreshnessCoverageCounts: map[string]int{},
			AnchorStateCounts:       map[string]int{},
			TrustAnchorCounts:       map[string]int{},
		},
		ProjectIDs: sortedProjectIDs(projectIDs, 20),
		Note: "零 LLM；同一检索候选池、同一 context_budget=6；Freshness 不进 Fuse；" +
			"UNKNOWN/NOT_COVERED 中性（trust_prior=0，FinalScore=BaseSim）。" +
			"低相关=norm_sim<0.5 且非 GT；高相关低 Trust=baseline GT 缺席但候选含 Trust<0.7 的 GT。" +
			"score_mode 区分三个层次：baseline_credit_fuse（**beta 准入门**、**无 Gov 资格门**）、" +
			"credit_fuse_gated（**beta 准入门** + Gov 资格门）、gov_fuse_v0(λ=…)（beta 准入门 + Gov 资格门 + V0 公式）；" +
			"λ=0 是同族对照点（纯 norm_sim、同资格门、无先验）。" +
			"baseline_credit_fuse **不是** legacy 归档 baseline（legacy=raw sim>=min_sim）；" +
			"三个臂都在**同一道 beta 准入门**上，差别只在 Gov 资格门与打分公式。" +
			"drop_reason 分母：预筛剔除用检索池总量，Fuse 资格门用进入评分的候选数。",
	}
	// λ=0 同族对照点永远排第一：它是「只换公式、不换资格门」的基线。
	scan.Points = append(scan.Points, GovFusePoint{Lambda: 0, ScoreMode: ScoreModeGov(0), DropReasons: map[string]int{}})
	for _, λ := range lambdas {
		if λ == 0 {
			continue // λ=0 已在对照点里
		}
		scan.Points = append(scan.Points, GovFusePoint{Lambda: λ, ScoreMode: ScoreModeGov(λ), DropReasons: map[string]int{}})
	}

	dropAudit := newGovDropAuditSet()
	conflictDocs := map[string]bool{}
	for _, p := range pools {
		q := p.Question
		candidates, pre := buildGovProbeCandidates(cfg, calc, q, p.Hits, byPath, family, claimsMode, qualMode, conflictScope)
		scan.Baseline.CandidateTotal += len(candidates)
		scan.GatedBaseline.CandidateTotal += len(candidates)
		scan.PrefilterDroppedTotal += pre.Total
		scan.PoolTotal += pre.Total + len(candidates)
		for k, v := range pre.reasons() {
			scan.PrefilterDrops[k] += v
		}
		for pi := range scan.Points {
			scan.Points[pi].CandidateTotal += len(candidates)
		}
		// 覆盖度统计（未覆盖分支必须在报告里显式说明「未检验」）。
		scan.Coverage.CandidateTotal += len(candidates)
		for i := range candidates {
			c := &candidates[i]
			scan.Coverage.LivenessStateCounts[c.liveness]++
			scan.Coverage.FreshnessCoverageCounts[c.manifest.Freshness.FreshnessCoverage]++
			if c.trust.Computable() {
				scan.Coverage.TrustComputableCount++
			}
			if conflictScope != ConflictScopeDoc {
				// preserve / entry：Trust 按条目事实 + 查询级对照项重算。
				scan.Coverage.QueryAwareTrustCount++
			}
			// 冲突证据基：冲突候选数 + 涉及文档数（结论的样本量）。
			if c.conflict {
				scan.Coverage.ConflictCandidateCount++
				conflictDocs[c.manifest.DocPath] = true
			}
			// anchor 分量的方差（零方差 = 本轮未检验 anchor 差异）。
			scan.Coverage.AnchorStateCounts[c.hit.Meta.AnchorState]++
			scan.Coverage.TrustAnchorCounts[fmt.Sprintf("%.3f", c.trust.Anchor)]++
		}
		baseline := append([]govProbeCandidate(nil), candidates...)
		sort.SliceStable(baseline, func(i, j int) bool {
			if baseline[i].baselineFuse != baseline[j].baselineFuse {
				return baseline[i].baselineFuse > baseline[j].baselineFuse
			}
			return baseline[i].hit.Meta.SourceRef < baseline[j].hit.Meta.SourceRef
		})
		baseline = topGovCandidates(baseline, 6)
		baselineGT := anyGovGT(baseline)
		applyGovPoint(&scan.Baseline, q, candidates, baseline, baselineGT, baselineGT, nil)

		// 资格门（FuseV0 的 eligible 判定与 λ 无关）——所有点共用同一道门。
		scored := append([]govProbeCandidate(nil), candidates...)
		gateDrops := map[string]int{}
		gateObservations := make([]gov.FuseObservation, 0, len(scored))
		for i := range scored {
			c := &scored[i]
			c.fuse = gov.FuseV0(gov.FuseInput{
				BaseSim: c.normSim, Trust: &c.trust, LivenessState: c.liveness,
				Qualified: true, Deprecated: c.hit.Meta.Status == model.StatusDeprecated,
				AnchorResolvable: c.hit.Meta.AnchorState != model.AnchorUnresolved,
				CurrentIntent:    gov.IsCurrentIntent(q.Question), UnresolvedConflict: c.unresolvedConflict(),
				TrustWeight: 0,
			})
			if c.fuse.DropReason != "" {
				gateDrops[c.fuse.DropReason]++
				dropAudit.add(q.ID, c)
			}
			gateObservations = append(gateObservations, gov.FuseObservation{
				DocPath: c.manifest.DocPath, MachineState: c.liveness,
				TrustCoverage:     c.trust.Coverage,
				FreshnessCoverage: c.manifest.Freshness.FreshnessCoverage, Fuse: c.fuse,
			})
		}
		eligible := make([]govProbeCandidate, 0, len(scored))
		for _, c := range scored {
			if c.fuse.Eligible {
				eligible = append(eligible, c)
			}
		}
		// 对照点：credit_fuse + 新资格门 —— 隔离「资格门」与「公式」两种影响。
		gated := append([]govProbeCandidate(nil), eligible...)
		sort.SliceStable(gated, func(i, j int) bool {
			if gated[i].baselineFuse != gated[j].baselineFuse {
				return gated[i].baselineFuse > gated[j].baselineFuse
			}
			return gated[i].hit.Meta.SourceRef < gated[j].hit.Meta.SourceRef
		})
		gated = topGovCandidates(gated, 6)
		for reason, n := range gateDrops {
			scan.GatedBaseline.DropReasons[reason] += n
		}
		// 与 λ 点一样带 observations：covered_not_covered 块不能是空的（否则对照点无法审计中性）。
		// 这里用的是**门级** fuse 值（TrustWeight=0），与 λ=0 点一致。
		applyGovPoint(&scan.GatedBaseline, q, candidates, gated, anyGovGT(gated), baselineGT, gateObservations)
		applyGovRankingDelta(&scan.GatedBaseline, baseline, gated)

		for pi := range scan.Points {
			λ := scan.Points[pi].Lambda
			// observations 覆盖**全部**候选（含被门剔除的）——否则 unknown_false_reject_rate
			// 看不到被拒的 UNKNOWN 文档，会变成恒真指标。
			pointScored := append([]govProbeCandidate(nil), scored...)
			observations := make([]gov.FuseObservation, 0, len(pointScored))
			for i := range pointScored {
				c := &pointScored[i]
				c.fuse = gov.FuseV0(gov.FuseInput{
					BaseSim: c.normSim, Trust: &c.trust, LivenessState: c.liveness,
					Qualified: true, Deprecated: c.hit.Meta.Status == model.StatusDeprecated,
					AnchorResolvable: c.hit.Meta.AnchorState != model.AnchorUnresolved,
					CurrentIntent:    gov.IsCurrentIntent(q.Question), UnresolvedConflict: c.unresolvedConflict(),
					TrustWeight: λ,
				})
				observations = append(observations, gov.FuseObservation{
					DocPath: c.manifest.DocPath, MachineState: c.liveness,
					TrustCoverage:     c.trust.Coverage,
					FreshnessCoverage: c.manifest.Freshness.FreshnessCoverage, Fuse: c.fuse,
				})
			}
			for reason, n := range gateDrops {
				scan.Points[pi].DropReasons[reason] += n
			}
			eligiblePoint := make([]govProbeCandidate, 0, len(pointScored))
			for _, c := range pointScored {
				if c.fuse.Eligible {
					eligiblePoint = append(eligiblePoint, c)
				}
			}
			sort.SliceStable(eligiblePoint, func(i, j int) bool {
				if eligiblePoint[i].fuse.FinalScore != eligiblePoint[j].fuse.FinalScore {
					return eligiblePoint[i].fuse.FinalScore > eligiblePoint[j].fuse.FinalScore
				}
				return eligiblePoint[i].hit.Meta.SourceRef < eligiblePoint[j].hit.Meta.SourceRef
			})
			eligibleTop := topGovCandidates(eligiblePoint, 6)
			applyGovPoint(&scan.Points[pi], q, candidates, eligibleTop, anyGovGT(eligibleTop), baselineGT, observations)
			applyGovRankingDelta(&scan.Points[pi], baseline, eligibleTop)
			applyGovRankingDeltaVsGated(&scan.Points[pi], gated, eligibleTop)
		}
	}
	scan.AdmittedTotal = scan.Baseline.CandidateTotal
	scan.Coverage.ConflictCandidateDocs = len(conflictDocs)
	scan.DropAudit = dropAudit.audits()
	finalizeGovPoint(&scan.Baseline)
	finalizeGovPoint(&scan.GatedBaseline)
	for i := range scan.Points {
		finalizeGovPoint(&scan.Points[i])
	}
	return scan, nil
}

// score_mode 词汇：三个层次必须能一眼区分（表格里不再把 baseline 标成 λ=0）。
const (
	// ScoreModeBaseline 是原 credit fuse、无资格门（生产旧口径）。
	ScoreModeBaseline = "baseline_credit_fuse"
	// ScoreModeCreditFuseGated 是「原 credit fuse + 新资格门」对照点：
	// 与 baseline 的差 = 资格门影响；与 gov_fuse_v0(λ=0) 的差 = 公式影响。
	ScoreModeCreditFuseGated = "credit_fuse_gated"
)

// ScoreModeGov 返回 V0 家族的 score_mode 标签。
func ScoreModeGov(lambda float64) string {
	return fmt.Sprintf("gov_fuse_v0(λ=%.1f)", lambda)
}

// buildGovProbeCandidates 构造本轮的候选集（含预筛、Trust/liveness/conflict 口径、credit 基线分）。
//
// claimsMode 只影响**检索计划**（Mode B 按域过滤、Mode A 全域），不影响本函数的
// scope_fit 口径——scope_fit 衡量「条目 scope 是否贴合这个问题」，两者是两件事。
func buildGovProbeCandidates(cfg *config.Config, calc *credit.Calculator, q Question, hits []model.Hit, byPath map[string]gov.Manifest, family Family, claimsMode string, qualMode signals.QualMode, conflictScope ConflictScope) ([]govProbeCandidate, govProbePrefilter) {
	var candidates []govProbeCandidate
	var sims []float64
	pre := govProbePrefilter{}
	// 查询级对照项：题目声明的项目域（多域题传多个）。
	// **不看 claimsMode**——scope_fit 衡量的是「条目 scope 是否贴合这个问题」，
	// 与检索是否按域过滤是两件事；Mode A 全域检索也一样按题面域算贴合度。
	queryProjects := q.Domains()
	for _, h := range hits {
		// 预筛：与生产管道同序（已失效 → 锚点不可引用 → 资格门）。
		if h.Meta.Status == model.StatusDeprecated {
			pre.Deprecated++
			pre.Total++
			continue
		}
		if h.Meta.AnchorState == model.AnchorUnresolved {
			pre.AnchorUnresolved++
			pre.Total++
			continue
		}
		if !signals.QualifiedFor(h, cfg.Retrieval.MinSim, qualMode) {
			pre.NotQualified++
			pre.Total++
			continue
		}
		path := docPrefix(h.Meta.SourceRef)
		m, ok := byPath[path]
		if !ok {
			m = gov.NewManifest("project:beta-gov", "uncovered", "", path)
			m.Provenance.Raw["governance"] = gov.CoverageNotCovered + ":no_manifest"
			_ = m.Normalize()
		}
		gt := false
		for _, expect := range q.ExpectRefs {
			if refMatchedWithFamily(expect, h.Meta.SourceRef, family) {
				gt = true
				break
			}
		}
		c := govProbeCandidate{hit: h, manifest: m, gt: gt, conflictScope: conflictScope}
		c.entryScope = resolveGovEntryScope(m, h)
		c.trust, c.liveness, c.conflict = resolveGovEvidenceTrust(m, h, c.entryScope, queryProjects, conflictScope)
		candidates = append(candidates, c)
		sims = append(sims, h.Sim)
	}
	norms := credit.NormalizeSims(sims)
	for i := range candidates {
		candidates[i].normSim = norms[i]
		candidates[i].baselineFuse = calc.Fuse(norms[i], calc.Evidence(credit.Signal{
			Fresh: signals.FreshFor(candidates[i].hit.Meta.Status), Auth: signals.AuthFor(candidates[i].hit.Meta.SourceType, candidates[i].hit.Meta.Alias),
			ScopeFit: signals.ScopeFitForProjects(candidates[i].entryScope, queryProjects),
			Anchor:   signals.AnchorFor(candidates[i].hit.Meta.AnchorState),
			Conflict: b2f(candidates[i].hit.Meta.Conflict),
		}))
	}
	return candidates, pre
}

// resolveGovEvidenceTrust 决定「本候选实际用哪份 Trust / liveness / conflict」。
//
// doc 口径（文档级硬删对照臂）：**逐字保留旧行为**——Trust 用 manifest 静态审计值、
// liveness 用 manifest 状态、conflict 用 hit.Meta.Conflict（文档级 CONFLICT 靠
// liveness 状态连坐整篇）。
//
// preserve 口径（默认 = 生产语义）：
//   - Trust：条目事实（anchor/alias/conflict 来自 hit.Meta）+ 查询级对照项
//     （题目域集合）重算——**不**拿「文档自己的项目」自我比较（那会让 scope_fit 恒 1.0）。
//   - liveness：**条目 status 映射**（active→CURRENT / pending→SUSPECT /
//     historical|deprecated→STALE / 其它→UNKNOWN）；manifest 的文档级 CONFLICT
//     **不连坐**同文档的正常条目。
//   - conflict：hit.Meta.Conflict（但 preserve 口径下它**不是** drop reason）。
//
// entry 口径（条目级硬删对照臂）：与 preserve 同源，区别只在 conflict 构成 drop reason。
func resolveGovEvidenceTrust(m gov.Manifest, h model.Hit, entryScope string, queryProjects []string, scope ConflictScope) (gov.Trust, string, bool) {
	switch scope {
	case ConflictScopeDoc:
		// 文档级硬删对照：逐字保留旧行为。
		return m.Trust, m.Liveness.State, h.Meta.Conflict
	case ConflictScopePreserve, ConflictScopeEntry, "":
		return resolveGovEntryTrust(m, h, entryScope, queryProjects)
	default:
		return resolveGovEntryTrust(m, h, entryScope, queryProjects)
	}
}

// resolveGovEntryTrust 按「条目事实 + 查询级对照项」重算本候选生效的 Trust，
// 并给出**条目级** liveness 状态（preserve / entry 口径共用）。
func resolveGovEntryTrust(m gov.Manifest, h model.Hit, entryScope string, queryProjects []string) (gov.Trust, string, bool) {
	state := govEntryLivenessState(m, h)
	reg := m.Trust.Registration
	if !reg.Complete() {
		// 没有注册事实（未覆盖文档 / 缺 source_type|entry_scope）→ 保持 manifest 的
		// 显式未覆盖状态：不拿 hit 的便利值冒充「已治理」（否则中性审计会失真）。
		// conflict 仍按条目级判定（与生产管道一致）。
		return m.Trust, state, h.Meta.Conflict
	}
	// source_type：**条目事实优先**（hit.Meta），注册字段兜底。
	//
	// 为什么不是「一律用 manifest registration」：registration 是**文档级**注册事实
	// （store adapter 按文档聚合；collection 级 adapter 甚至只登记了一个命名空间），
	// 直接拿它当条目事实 = 把文档级口径漏进条目级 Trust（同 P0-1 的连坐问题）。
	// store adapter 的 registration 与条目事实一致，因此两种取法在 store 语料上等价。
	sourceType := strings.TrimSpace(h.Meta.SourceType)
	if sourceType == "" {
		sourceType = reg.SourceType
	}
	if strings.TrimSpace(entryScope) == "" || entryScope == gov.CoverageNotCovered {
		// 条目 scope 未知 → **不**回落文档级 registration.entry_scope（那是文档级事实）。
		// 显式按 NOT_COVERED 处理：宁可未知，也不假装知道（否则又是文档级连坐）。
		// gov Trust 因此**不覆盖**（中性，无先验）；baseline credit 走邻域档（credit 公式
		// 没有「未知」档位，属冻结面，不能改）。
		return govTrustNotCovered(m.Trust), state, h.Meta.Conflict
	}
	trust := gov.TrustForEvidence(gov.TrustRegistration{
		SourceType: sourceType, EntryScope: entryScope,
	}, queryProjects, h.Meta.AnchorState, h.Meta.Alias, h.Meta.Conflict)
	return trust, state, h.Meta.Conflict
}

// govTrustNotCovered 把一份 manifest Trust 降级为显式 NOT_COVERED（中性）。
//
// 用途：条目事实缺失时不得拿 manifest 的**自我比较**静态值冒充条目级 Trust。
func govTrustNotCovered(base gov.Trust) gov.Trust {
	base.Coverage = gov.CoverageNotCovered
	base.Auth, base.ScopeFit, base.Anchor = 0, 0, 0
	base.TrustScore = 0
	base.TrustExplanation = gov.CoverageNotCovered
	return base
}

// govEntryLivenessState 决定「本候选生效的 liveness 状态」（preserve / entry 口径共用）。
//
// 口径与生产管道一致（gov.EntryLivenessState 是唯一实现）：
//   - 文档级 CONFLICT **不连坐** → 条目 status 映射；
//   - 文档级审计结论（STABLE/STALE）与 UNKNOWN/NOT_COVERED 保留；
//   - 其余用条目 status 映射。
func govEntryLivenessState(m gov.Manifest, h model.Hit) string {
	return gov.EntryLivenessState(m, h.Meta.Status)
}

// resolveGovEntryScope 解析本候选生效的**条目 scope**。
//
// 口径：条目 scope 是**条目事实**（hit.Meta.Scope，服务端按 entry.scope 回填）。
//
// manifest 的 trust.registration.entry_scope 是**文档级注册事实**（store adapter 按文档
// 聚合），拿它当条目 scope = 把文档级口径漏进条目级 Trust/credit（同 P0-1 的连坐问题）。
// 因此命中条目没有 scope 时**不**回落文档级 scope：显式记 NOT_COVERED
// （宁可未知，也不假装知道）。
//
// baseline credit 与 gov Trust 必须用**同一个** scope 值 + 同一个项目集合（同一口径）。
func resolveGovEntryScope(m gov.Manifest, h model.Hit) string {
	if s := strings.TrimSpace(h.Meta.Scope); s != "" {
		return s
	}
	return gov.CoverageNotCovered
}

// entryLivenessState 由**条目 status** 推导 liveness 状态（entry 口径专用）。
// 与 store adapter 的状态优先级一致（去掉 conflict 维度）。
// 实现委托给 gov.EntryLivenessStatus（与生产管道同一份口径）。
func entryLivenessState(status string) string {
	return gov.EntryLivenessStatus(status)
}

func applyGovPoint(point *GovFusePoint, q Question, all, selected []govProbeCandidate, selectedGT, baselineGT bool, observations []gov.FuseObservation) {
	if len(q.ExpectRefs) > 0 {
		point.GTInFinal6.Total++
		if selectedGT {
			point.GTInFinal6.N++
		}
	}
	domains := q.Domains()
	crosstalk := false
	for _, c := range selected {
		if len(domains) > 0 {
			point.SelectedEvidenceTotal++
			point.EvidenceOutDomainRate.Total++
			if Crosstalk(Citation{Domain: DomainOf(c.hit.Meta.SourceRef)}, domains) {
				point.EvidenceOutDomainRate.N++
				crosstalk = true
			}
		}
	}
	if len(domains) > 0 {
		point.CrosstalkQuestionRate.Total++
		if crosstalk {
			point.CrosstalkQuestionRate.N++
		}
	}
	for _, c := range all {
		if !c.gt && c.normSim < 0.5 {
			point.LowRelNoiseEntryRate.Total++
			if containsGovCandidate(selected, c.hit.Meta.SourceRef) {
				point.LowRelNoiseEntryRate.N++
			}
		}
	}
	if observations != nil && !baselineGT {
		lowTrustGT := false
		for _, c := range all {
			if c.gt && c.trust.Computable() && c.trust.TrustScore < 0.7 {
				lowTrustGT = true
				break
			}
		}
		if lowTrustGT {
			point.HighRelLowTrustRecoveryRate.Total++
			recovered := false
			for _, c := range selected {
				if c.gt && c.trust.Computable() && c.trust.TrustScore < 0.7 {
					recovered = true
					break
				}
			}
			if recovered {
				point.HighRelLowTrustRecoveryRate.N++
			}
		}
	}
	point.observations = append(point.observations, observations...)
}

// applyGovRankingDelta 记录「与 baseline 的排序差异」并**拆成集合变化 / 仅顺序变化**。
//
// 只报一个「排序变化题数」会把「证据集合换了」和「同一批证据换了顺序」混在一起——
// 两者的风险完全不同（前者会改引用命中率，后者只改呈现次序）。
//
// RankingChangedQuestions 保持「任何差异都算」的旧语义（向后兼容）；
// RankingSetChangedQuestions / RankingOrderOnlyQuestions 是它的互斥拆分
// （集合变化 + 仅顺序变化 = 排序变化题数）。
func applyGovRankingDelta(point *GovFusePoint, base, selected []govProbeCandidate) {
	if !sameGovRefs(base, selected) {
		point.RankingChangedQuestions++
	}
	if sameGovRefSet(base, selected) {
		if !sameGovRefs(base, selected) {
			point.RankingOrderOnlyQuestions++
		}
		return
	}
	point.RankingSetChangedQuestions++
}

// applyGovRankingDeltaVsGated 记录「与 gated 对照点的排序差异」（同样拆分）。
func applyGovRankingDeltaVsGated(point *GovFusePoint, gated, selected []govProbeCandidate) {
	if !sameGovRefs(gated, selected) {
		point.RankingChangedVsGated++
	}
	if sameGovRefSet(gated, selected) {
		if !sameGovRefs(gated, selected) {
			point.RankingOrderOnlyVsGated++
		}
		return
	}
	point.RankingSetChangedVsGated++
}

func finalizeGovPoint(point *GovFusePoint) {
	point.GTInFinal6.Rate = govRatePtr(point.GTInFinal6.N, point.GTInFinal6.Total)
	point.CrosstalkQuestionRate.Rate = govRatePtr(point.CrosstalkQuestionRate.N, point.CrosstalkQuestionRate.Total)
	point.EvidenceOutDomainRate.Rate = govRatePtr(point.EvidenceOutDomainRate.N, point.EvidenceOutDomainRate.Total)
	point.HighRelLowTrustRecoveryRate.Rate = govRatePtr(point.HighRelLowTrustRecoveryRate.N, point.HighRelLowTrustRecoveryRate.Total)
	point.LowRelNoiseEntryRate.Rate = govRatePtr(point.LowRelNoiseEntryRate.N, point.LowRelNoiseEntryRate.Total)
	point.CoveredNotCovered = gov.SummarizeFuse(point.observations)
	point.observations = nil
}

func govRatePtr(n, total int) *float64 {
	if total == 0 {
		return nil
	}
	v := float64(n) / float64(total)
	return &v
}

func topGovCandidates(in []govProbeCandidate, n int) []govProbeCandidate {
	if len(in) <= n {
		return in
	}
	return in[:n]
}

func anyGovGT(candidates []govProbeCandidate) bool {
	for _, c := range candidates {
		if c.gt {
			return true
		}
	}
	return false
}

func containsGovCandidate(candidates []govProbeCandidate, ref string) bool {
	for _, c := range candidates {
		if c.hit.Meta.SourceRef == ref {
			return true
		}
	}
	return false
}

func sameGovRefs(a, b []govProbeCandidate) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].hit.Meta.SourceRef != b[i].hit.Meta.SourceRef {
			return false
		}
	}
	return true
}

// sameGovRefSet 比较两个候选列表的 **source_ref 集合**（忽略顺序与重复）。
func sameGovRefSet(a, b []govProbeCandidate) bool {
	set := map[string]bool{}
	for _, c := range a {
		set[c.hit.Meta.SourceRef] = true
	}
	for _, c := range b {
		if !set[c.hit.Meta.SourceRef] {
			return false
		}
	}
	return len(set) == len(govRefSet(b))
}

func govRefSet(in []govProbeCandidate) map[string]bool {
	set := map[string]bool{}
	for _, c := range in {
		set[c.hit.Meta.SourceRef] = true
	}
	return set
}

// sortedProjectIDs 返回去重排序后的 project_id 列表（上限 limit 个）。
func sortedProjectIDs(ids map[string]bool, limit int) []string {
	out := make([]string, 0, len(ids))
	for id := range ids {
		out = append(out, id)
	}
	sort.Strings(out)
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out
}

// govDropAuditSet 汇总资格门 drop 的可审计明细。
type govDropAuditSet struct {
	byReason map[string]*govDropAuditAcc
}

type govDropAuditAcc struct {
	reason     string
	instances  int
	refs       map[string]bool
	docs       map[string]bool
	questions  map[string]bool
	gtDropped  int
	sampleRefs []string
}

func newGovDropAuditSet() *govDropAuditSet {
	return &govDropAuditSet{byReason: map[string]*govDropAuditAcc{}}
}

// add 记录一条被 drop 的候选（按 drop_reason 归类）。
func (s *govDropAuditSet) add(questionID string, c *govProbeCandidate) {
	reason := c.fuse.DropReason
	if reason == "" {
		return
	}
	acc, ok := s.byReason[reason]
	if !ok {
		acc = &govDropAuditAcc{
			reason: reason, refs: map[string]bool{}, docs: map[string]bool{},
			questions: map[string]bool{},
		}
		s.byReason[reason] = acc
	}
	acc.instances++
	ref := c.hit.Meta.SourceRef
	if !acc.refs[ref] {
		acc.refs[ref] = true
		if len(acc.sampleRefs) < 20 {
			acc.sampleRefs = append(acc.sampleRefs, ref)
		}
	}
	acc.docs[c.manifest.DocPath] = true
	if questionID != "" {
		acc.questions[questionID] = true
	}
	if c.gt {
		acc.gtDropped++
	}
}

// audits 输出按 drop_reason 排序的审计明细。
func (s *govDropAuditSet) audits() []GovDropAudit {
	out := make([]GovDropAudit, 0, len(s.byReason))
	for _, acc := range s.byReason {
		qids := make([]string, 0, len(acc.questions))
		for id := range acc.questions {
			qids = append(qids, id)
		}
		sort.Strings(qids)
		refs := make([]string, 0, len(acc.refs))
		for ref := range acc.refs {
			refs = append(refs, ref)
		}
		sort.Strings(refs)
		out = append(out, GovDropAudit{
			Reason:             acc.reason,
			CandidateInstances: acc.instances,
			UniqueSourceRefs:   len(acc.refs),
			UniqueDocs:         len(acc.docs),
			AffectedQuestions:  len(acc.questions),
			GTDropped:          acc.gtDropped,
			QuestionIDs:        qids,
			SampleRefs:         acc.sampleRefs,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CandidateInstances != out[j].CandidateInstances {
			return out[i].CandidateInstances > out[j].CandidateInstances
		}
		return out[i].Reason < out[j].Reason
	})
	return out
}

// RenderGovFuseReport 输出 λ 曲线表，供 beta 报告直接引用。
func RenderGovFuseReport(scan GovFuseScan) string {
	var b strings.Builder
	conflictScope := scan.ConflictScope
	if conflictScope == "" {
		conflictScope = string(ConflictScopeEntry)
	}
	fmt.Fprintln(&b, "# Beta Gov Fuse V0 λ Scan")
	fmt.Fprintln(&b)
	fmt.Fprintf(&b, "- scope: %s\n- questions: %d\n- claims_mode: %s\n- k: %d\n- concurrency: %d\n",
		scan.Scope, scan.Questions, scan.ClaimsMode, scan.K, scan.Concurrency)
	fmt.Fprintf(&b, "- qualification_mode: %s（候选池准入门口径；**所有臂**都在这道门上）\n", scan.QualificationMode)
	fmt.Fprintf(&b, "- conflict_scope: **%s**（%s）\n", conflictScope, govConflictScopeNote(conflictScope))
	if conflictScope == string(ConflictScopePreserve) {
		fmt.Fprintln(&b, "  → 本臂与**生产管道**同口径：冲突双方都保留（`unresolved_conflict` 恒 0），A3 双面卡片由既有 conflictFlag 逻辑触发；")
		fmt.Fprintln(&b, "    `entry` / `doc` 臂是**硬删对照**（把冲突方从证据集里抹掉 → conflictFlag=false → A3 被抑制），只作敏感性对照。")
	} else {
		fmt.Fprintln(&b, "  → 本臂是**硬删对照**，**不是**生产语义（conflict 被当 drop reason → conflictFlag 可能为 false → A3 被抑制）；")
		fmt.Fprintln(&b, "    要复现生产管道口径请显式跑 `-conflict-scope preserve`（冲突保留 → A3 双面卡片）。")
	}
	fmt.Fprintln(&b, "- baseline（`baseline_credit_fuse`）= 原 `0.6*norm_sim + 0.4*credit`，但**准入门仍是 beta**、只是**没有 Gov 资格门**。")
	fmt.Fprintln(&b, "  ⚠️ 它**不是** legacy 归档 baseline（legacy = raw `sim>=min_sim`，admitted 3729）；两者不可混称、不可互相替代。")
	fmt.Fprintln(&b, "- 实验点: `norm_sim + λ*(2*trust-1)`（score_mode=`gov_fuse_v0(λ=…)`）；λ=0 是**同族对照点**（纯 norm_sim、同资格门、无先验）。")
	fmt.Fprintf(&b, "- 指标定义: %s\n", scan.Note)
	fmt.Fprintln(&b)
	fmt.Fprintln(&b, "| score_mode | λ | GT进终6 | 串扰题率 | 证据外域率 | 高相关低Trust恢复率 | 低相关噪声进入率 | 排序变化(集合/仅顺序) |")
	fmt.Fprintln(&b, "|---|---:|---:|---:|---:|---:|---:|---:|")
	writeFusePointRow(&b, scan.Baseline)
	writeFusePointRow(&b, scan.GatedBaseline)
	for _, p := range scan.Points {
		writeFusePointRow(&b, p)
	}
	fmt.Fprintln(&b)
	fmt.Fprintln(&b, "## 三个层次的归因（排序变化题数：集合变化 / 仅顺序变化）")
	fmt.Fprintf(&b, "- `baseline_credit_fuse` → `credit_fuse_gated`：%d 题（集合变化 %d / 仅顺序变化 %d）—— **资格门**（含 %d 条 unresolved_conflict 剔除）的影响。\n",
		scan.GatedBaseline.RankingChangedQuestions, scan.GatedBaseline.RankingSetChangedQuestions,
		scan.GatedBaseline.RankingOrderOnlyQuestions, scan.GatedBaseline.DropReasons[gov.DropUnresolvedConflict])
	if len(scan.Points) > 0 {
		fmt.Fprintf(&b, "- `credit_fuse_gated` → `gov_fuse_v0(λ=0.0)`：%d 题（集合变化 %d / 仅顺序变化 %d）—— **公式**（credit fuse → 纯 norm_sim）的影响。\n",
			scan.Points[0].RankingChangedVsGated, scan.Points[0].RankingSetChangedVsGated,
			scan.Points[0].RankingOrderOnlyVsGated)
		fmt.Fprintf(&b, "- `baseline_credit_fuse` → `gov_fuse_v0(λ=0.0)`：%d 题（集合变化 %d / 仅顺序变化 %d）—— 两者合计。\n",
			scan.Points[0].RankingChangedQuestions, scan.Points[0].RankingSetChangedQuestions,
			scan.Points[0].RankingOrderOnlyQuestions)
	}
	fmt.Fprintln(&b)
	fmt.Fprintln(&b, "## 资格门 drop_reason 分布（分母各自明确）")
	fmt.Fprintf(&b, "- **预筛剔除**（进入候选池前；分母 = 检索池总量 %d）：\n", scan.PoolTotal)
	for _, reason := range []string{gov.DropDeprecated, gov.DropAnchorUnresolved, gov.DropNotQualified} {
		fmt.Fprintf(&b, "  - `%s`: %d\n", reason, scan.PrefilterDrops[reason])
	}
	fmt.Fprintf(&b, "  - 预筛剔除合计: %d\n", scan.PrefilterDroppedTotal)
	fmt.Fprintf(&b, "- **Fuse 资格门**（进入评分后；分母 = 进入评分的候选 %d）：\n", scan.AdmittedTotal)
	for _, p := range scan.Points {
		dropped := 0
		for _, n := range p.DropReasons {
			dropped += n
		}
		fmt.Fprintf(&b, "  - %s: `%v`（drop %d/%d）\n", p.ScoreMode, p.DropReasons, dropped, scan.AdmittedTotal)
	}
	fmt.Fprintln(&b)
	renderGovDropAudit(&b, scan)
	fmt.Fprintln(&b, "## 中性审计（未治理覆盖组：liveness ∈ {NOT_COVERED, UNKNOWN} 或 Trust 未覆盖）")
	fmt.Fprintln(&b)
	fmt.Fprintln(&b, "| score_mode | 未治理覆盖候选 | 非零先验 | 非零先验率 | 未治理覆盖均分 | 治理覆盖均分 | 得分差 |")
	fmt.Fprintln(&b, "|---|---:|---:|---:|---:|---:|---:|")
	writeFuseNeutralityRow(&b, scan.GatedBaseline)
	for _, p := range scan.Points {
		writeFuseNeutralityRow(&b, p)
	}
	fmt.Fprintln(&b)
	fmt.Fprintln(&b, "- `baseline_credit_fuse` 不带 Gov 资格门（只有 beta 准入门），无门级中性审计 → 该行不出现。")
	fmt.Fprintln(&b, "- 非零先验率期望为 0：未治理覆盖的证据按契约 §7 中性（不加分也不减分）；正负偏置都计入。")
	fmt.Fprintln(&b)
	renderGovScanBoundaries(&b, scan)
	renderGovLambdaConclusion(&b, scan)
	fmt.Fprintln(&b, "## 已知边界")
	fmt.Fprintf(&b, "- 本结果为 %s 范围的离线探针，不是企业试点结论。\n", scan.Scope)
	fmt.Fprintln(&b, "- covered/not_covered 得分差只在对应候选存在时报告；无覆盖组为 null，不伪装 0。")
	fmt.Fprintln(&b, "- Freshness 不进入 Fuse；UNKNOWN/NOT_COVERED 的 trust_prior=0 且不自动否决（FinalScore=BaseSim）。")
	fmt.Fprintln(&b, "- `baseline_credit_fuse`（beta 准入门 + 无 Gov 资格门）、`credit_fuse_gated`（beta 准入门 + Gov 资格门）、`gov_fuse_v0(λ=0)`（beta 准入门 + Gov 资格门 + 纯相似度）三者互不等价，见上面归因。")
	fmt.Fprintln(&b, "- manifest 里的 Trust 是**静态审计值**（trust_basis=`static-audit`：其 query_project 取文档自己的项目 → scope_fit 恒 1.0）；")
	fmt.Fprintln(&b, "  扫描用的是**条目级 + 查询级重算**的 Trust（trust_basis=`evidence-recomputed`：anchor/alias/conflict 来自 hit.Meta，scope_fit 对照题目域）。")
	fmt.Fprintln(&b, "- scope_fit 口径：baseline credit 与 gov Trust 用**同一个**条目 scope 值（**条目事实** hit.Meta；缺失 → NOT_COVERED，")
	fmt.Fprintln(&b, "  **不**回落文档级 registration.entry_scope）+ **同一个**题目域集合（多域题命中任一域即贴合）；Mode A 也按题面域算贴合度（与检索是否按域过滤无关）。")
	if len(scan.ProjectIDs) > 0 {
		fmt.Fprintf(&b, "- manifest 使用的 project_id：%v —— **真实 project_id**（不是 `project:beta-*`），"+
			"因此生产的 `[beta].namespace` 闸**不会**直接启用它；本轮仅离线扫描。\n", scan.ProjectIDs)
	}
	return b.String()
}

// govConflictScopeNote 说明本轮 conflict 语义。
func govConflictScopeNote(scope string) string {
	switch scope {
	case string(ConflictScopeDoc):
		return "文档级**硬删对照**：manifest 标 CONFLICT 的**整篇**文档被剔除（旧行为，敏感性对照臂）"
	case string(ConflictScopeEntry):
		return "条目级**硬删对照**：只剔除**参与 conflict 的那一条 entry**（同文档其它 chunk 保留）；不是生产语义"
	default:
		return "**目标生产语义（A3）**：conflict **不**当 drop reason，冲突双方都保留 → conflictFlag=true → A3 双面卡片"
	}
}

// renderGovDropAudit 输出资格门 drop 的可审计明细（实例/去重 ref/去重文档/题数/GT）。
func renderGovDropAudit(b *strings.Builder, scan GovFuseScan) {
	fmt.Fprintln(b, "## 资格门 drop 审计（连坐效应可见）")
	fmt.Fprintln(b)
	if len(scan.DropAudit) == 0 {
		fmt.Fprintln(b, "- 本轮没有任何候选被 Gov 资格门剔除（空集，未发生连坐）。")
		return
	}
	fmt.Fprintln(b, "| drop_reason | 候选实例 | 去重 source_ref | 去重文档 | 受影响题数 | 被丢 GT |")
	fmt.Fprintln(b, "|---|---:|---:|---:|---:|---:|")
	for _, a := range scan.DropAudit {
		fmt.Fprintf(b, "| `%s` | %d | %d | %d | %d | %d |\n",
			a.Reason, a.CandidateInstances, a.UniqueSourceRefs, a.UniqueDocs, a.AffectedQuestions, a.GTDropped)
	}
	fmt.Fprintln(b)
	for _, a := range scan.DropAudit {
		fmt.Fprintf(b, "- `%s`：受影响题号 %s\n", a.Reason, govQuestionList(a.QuestionIDs))
		if len(a.SampleRefs) > 0 {
			fmt.Fprintf(b, "  - 样例 ref：%v\n", a.SampleRefs)
		}
	}
	fmt.Fprintln(b, "- 「被丢 GT」是**证据实例**数；题级指标按**题**计——同族替代引用（family 映射）")
	fmt.Fprintln(b, "  可让该题仍命中 GT → 两者不必相等，差距不是矛盾。")
	for _, a := range scan.DropAudit {
		if a.UniqueSourceRefs > a.UniqueDocs {
			fmt.Fprintf(b, "- ⚠️ `%s`：去重 ref（%d）> 去重文档（%d）→ 同一文档的多个 chunk 被连坐（doc 口径的典型特征）。\n",
				a.Reason, a.UniqueSourceRefs, a.UniqueDocs)
		}
	}
}

// govQuestionList 把题号列表压成可读串（超过 12 个截断并给出总数）。
func govQuestionList(ids []string) string {
	if len(ids) == 0 {
		return "（无）"
	}
	if len(ids) <= 12 {
		return strings.Join(ids, ", ")
	}
	return fmt.Sprintf("%s …（共 %d 题）", strings.Join(ids[:12], ", "), len(ids))
}

// renderGovScanBoundaries 输出「效应集中度 / 未覆盖分支」小节：
// 未被样本覆盖的分支必须显式写「未检验」，不能让人误读成「没问题」。
func renderGovScanBoundaries(b *strings.Builder, scan GovFuseScan) {
	fmt.Fprintln(b, "## 效应集中度 / 未覆盖分支（哪些结论有样本、哪些没测）")
	fmt.Fprintln(b)
	// 1) conflict drop 的效应集中度
	for _, a := range scan.DropAudit {
		if a.Reason != gov.DropUnresolvedConflict {
			continue
		}
		fmt.Fprintf(b, "- **conflict drop 效应集中度**：候选实例 %d（去重 ref %d / 去重文档 %d）→ 影响 %d 题；其中 **GT 被丢 %d 条**（引用命中率因此下降）。\n",
			a.CandidateInstances, a.UniqueSourceRefs, a.UniqueDocs, a.AffectedQuestions, a.GTDropped)
		fmt.Fprintf(b, "  - 受影响题号：%s\n", govQuestionList(a.QuestionIDs))
		if a.UniqueSourceRefs > a.UniqueDocs {
			fmt.Fprintf(b, "  - ⚠️ 去重 ref（%d）> 去重文档（%d）→ 存在**同文档多 chunk 连坐**；entry 口径下应显著小于该比例。\n",
				a.UniqueSourceRefs, a.UniqueDocs)
		}
	}
	// 1b) 冲突证据基：结论的样本量本身有多小。
	fmt.Fprintf(b, "- **冲突证据基**：进入评分的候选里，处于 conflict 关系的候选 %d 条（涉及去重文档 %d 篇）；"+
		"冲突效应的全部结论只建立在这条证据上——样本极小，结论不得外推。\n",
		scan.Coverage.ConflictCandidateCount, scan.Coverage.ConflictCandidateDocs)
	// 1c) anchor 分量的方差：零方差 = 本轮未检验 anchor 差异。
	renderGovTrustAnchorVariance(b, scan)
	// 2) liveness 分支覆盖
	counts := scan.Coverage.LivenessStateCounts
	for _, state := range []string{gov.StateStale, gov.StateSuspect, gov.StateUnknown} {
		if counts[state] == 0 {
			fmt.Fprintf(b, "- liveness 分支 `%s`：样本量 **0** → 本轮**未检验**该分支（不是「没发现问题」）。\n", state)
		}
	}
	// 3) Freshness 覆盖
	freshCovered := scan.Coverage.FreshnessCoverageCounts[gov.CoverageCovered]
	if freshCovered == 0 {
		fmt.Fprintln(b, "- Freshness：全部候选 `NOT_COVERED` → **本轮不测 Freshness**（store 语料无 Git 时间线）。")
	} else {
		fmt.Fprintf(b, "- Freshness：覆盖 %d / %d 候选。\n", freshCovered, scan.Coverage.CandidateTotal)
	}
	// 4) 中性审计空集
	if scan.GatedBaseline.CoveredNotCovered.NotCoveredNonzeroPriorRate.Total == 0 {
		fmt.Fprintln(b, "- 中性审计：未治理覆盖组 **N=0**（空集，**未检验**）——本轮候选全部落在「已治理覆盖」组。")
	}
	// 5) 高相关低 Trust 恢复率分母
	if scan.GatedBaseline.HighRelLowTrustRecoveryRate.Total == 0 {
		fmt.Fprintln(b, "- 高相关低 Trust 恢复率：分母 **0** → **指标无适用样本**（本轮没有「baseline 缺席但候选含低 Trust GT」的题）。")
	}
	// 6) λ 噪声边界
	renderGovLambdaNoise(b, scan)
}

// renderGovLambdaConclusion 写 λ 的结论口径：区分「排序 churn」与「聚合指标分辨率」。
//
// 排序 churn 大 ≠ 有增量：若各 λ 点的**聚合指标**（GT 进终 6 / 串扰 / 外域）完全一致，
// 说明当前语料与指标集对该变量**没有分辨率** → 结论只能写「无可测增量（≠无作用）」。
func renderGovLambdaConclusion(b *strings.Builder, scan GovFuseScan) {
	if len(scan.Points) == 0 {
		return
	}
	base := scan.Points[0]
	maxChurn := 0
	for _, p := range scan.Points {
		if p.RankingChangedQuestions > maxChurn {
			maxChurn = p.RankingChangedQuestions
		}
	}
	sameAggregate := true
	for _, p := range scan.Points {
		if p.GTInFinal6.N != base.GTInFinal6.N ||
			p.CrosstalkQuestionRate.N != base.CrosstalkQuestionRate.N ||
			p.EvidenceOutDomainRate.N != base.EvidenceOutDomainRate.N {
			sameAggregate = false
			break
		}
	}
	fmt.Fprintln(b, "## λ 结论口径（排序 churn ≠ 聚合指标增量）")
	fmt.Fprintln(b)
	fmt.Fprintf(b, "- **排序 churn**：λ 各点与 λ=0 的排序差异最大 %d 题（集合变化/仅顺序变化见上表）——排序层面确实动了。\n", maxChurn)
	if sameAggregate {
		fmt.Fprintf(b, "- **聚合指标无分辨率**：各 λ 点的 GT 进终 6（%d/%d）、串扰题率（%d/%d）、证据外域率（%d/%d）**完全一致**。\n",
			base.GTInFinal6.N, base.GTInFinal6.Total,
			base.CrosstalkQuestionRate.N, base.CrosstalkQuestionRate.Total,
			base.EvidenceOutDomainRate.N, base.EvidenceOutDomainRate.Total)
		fmt.Fprintln(b, "- 结论：**在本语料 / 本指标集上无可测增量（≠无作用）**——「测不出」只说明当前样本与指标没有分辨力，")
		fmt.Fprintln(b, "  不能推出 Trust 先验无用；也不能由排序 churn 推出行为变好。")
	} else {
		fmt.Fprintln(b, "- **聚合指标有差异**：各 λ 点的 GT 进终 6 / 串扰 / 外域不完全一致（见上表）→ 差异幅度需结合题级样本量判断。")
	}
}

// renderGovTrustAnchorVariance 披露 Trust.anchor 分量的方差：
// 只有一个取值 = **零方差** → 本轮无法检验 anchor 差异（必须写「未检验」）。
func renderGovTrustAnchorVariance(b *strings.Builder, scan GovFuseScan) {
	if scan.Coverage.CandidateTotal == 0 {
		return
	}
	anchorCounts := scan.Coverage.AnchorStateCounts
	resolved := anchorCounts[model.AnchorResolved]
	if len(scan.Coverage.TrustAnchorCounts) <= 1 && resolved == scan.Coverage.CandidateTotal {
		fmt.Fprintf(b, "- **anchor 分量零方差**：候选 %d/%d 的 anchor_state=`resolved` → Trust.anchor 恒为 1.000"+
			"（取值分布 %v）→ **本轮未检验 anchor 差异**（anchor 对先验无区分力，不是「anchor 无用」）。\n",
			resolved, scan.Coverage.CandidateTotal, scan.Coverage.TrustAnchorCounts)
		return
	}
	fmt.Fprintf(b, "- anchor 分量分布：条目 anchor_state %v；Trust.anchor 取值分布 %v（取值数 %d）。\n",
		anchorCounts, scan.Coverage.TrustAnchorCounts, len(scan.Coverage.TrustAnchorCounts))
}

// renderGovLambdaNoise 标出 λ 点之间的**单条证据级**差异——不足以据此定 λ。
func renderGovLambdaNoise(b *strings.Builder, scan GovFuseScan) {
	if len(scan.Points) < 2 {
		return
	}
	base := scan.Points[0]
	for _, p := range scan.Points[1:] {
		diff := p.GTInFinal6.N - base.GTInFinal6.N
		if diff == 0 {
			continue
		}
		fmt.Fprintf(b, "- λ=%.1f 与 λ=0.0 的 GT 进终 6 差 **%d** 条（题级样本 %d）→ 单条证据级差异，**按噪声处理，不足以定 λ**。\n",
			p.Lambda, diff, base.GTInFinal6.Total)
	}
}

// writeFuseNeutralityRow 输出一个点的中性审计行。
func writeFuseNeutralityRow(b *strings.Builder, p GovFusePoint) {
	c := p.CoveredNotCovered
	covered := "null"
	if c.CoveredMeanScore != nil {
		covered = fmt.Sprintf("%.4f", *c.CoveredMeanScore)
	}
	nc := "null"
	if c.NotCoveredMeanScore != nil {
		nc = fmt.Sprintf("%.4f", *c.NotCoveredMeanScore)
	}
	delta := "null"
	if c.CoveredScoreDelta != nil {
		delta = fmt.Sprintf("%+.4f", *c.CoveredScoreDelta)
	}
	fmt.Fprintf(b, "| %s | %d | %d | %s | %s | %s | %s |\n", p.ScoreMode,
		c.NotCoveredNonzeroPriorRate.Total, c.NotCoveredNonzeroPriorRate.N,
		formatGovRate(c.NotCoveredNonzeroPriorRate), nc, covered, delta)
}

func writeFusePointRow(b *strings.Builder, p GovFusePoint) {
	lambda := "—"
	if p.Lambda >= 0 {
		lambda = fmt.Sprintf("%.1f", p.Lambda)
	}
	fmt.Fprintf(b, "| %s | %s | %s | %s | %s | %s | %s | %d (%d/%d) |\n", p.ScoreMode, lambda,
		formatGovRate(p.GTInFinal6), formatGovRate(p.CrosstalkQuestionRate), formatGovRate(p.EvidenceOutDomainRate),
		formatGovRate(p.HighRelLowTrustRecoveryRate), formatGovRate(p.LowRelNoiseEntryRate),
		p.RankingChangedQuestions, p.RankingSetChangedQuestions, p.RankingOrderOnlyQuestions)
}

func formatGovRate(m gov.RateMetric) string {
	if m.Rate == nil {
		return fmt.Sprintf("null (%d/%d)", m.N, m.Total)
	}
	return fmt.Sprintf("%.4f (%d/%d)", *m.Rate, m.N, m.Total)
}
