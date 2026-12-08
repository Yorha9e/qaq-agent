package bench

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/Yorha9e/qaq-agent/internal/client"
	"github.com/Yorha9e/qaq-agent/internal/config"
	"github.com/Yorha9e/qaq-agent/internal/credit"
	"github.com/Yorha9e/qaq-agent/internal/model"
	"github.com/Yorha9e/qaq-agent/internal/signals"
)

// 证据集差异的分类（报告里必须区分，不能笼统说「换位」）。
const (
	// DiffKindSwap：归档与重放各差一条（同一位置换了一篇文档）。
	DiffKindSwap = "swap"
	// DiffKindMissingOnly：归档有、重放没有（重放更少）。
	DiffKindMissingOnly = "missing_only"
	// DiffKindExtraOnly：重放有、归档没有（重放更多）。
	DiffKindExtraOnly = "extra_only"
	// DiffKindMixed：两者都有且不止一条。
	DiffKindMixed = "mixed"
)

// EvidenceReplayRow 是逐题证据集重放结果。
type EvidenceReplayRow struct {
	QID        string `json:"qid"`
	Baseline   string `json:"baseline"`
	ClaimsMode string `json:"claims_mode"`
	Archived   int    `json:"archived_evidence"`
	Replayed   int    `json:"replayed_evidence"`
	Matched    bool   `json:"matched"`
	// DiffKind 分类缺失/多出的形态（matched 时为空）。
	DiffKind string   `json:"diff_kind,omitempty"`
	Missing  []string `json:"missing,omitempty"` // 归档里有、重放没有
	Extra    []string `json:"extra,omitempty"`   // 重放有、归档里没有
	// MissingStillInCorpus 逐条校验缺失的 source_ref 是否仍在库（服务端 resolve）。
	// nil=未校验；true/false=仍在/已不在库。
	MissingStillInCorpus []bool `json:"missing_still_in_corpus,omitempty"`
}

// EvidenceReplayReport 是「用当前代码重放归档题目的检索与资格门」的结果。
//
// 这是 §8 的**证据集级**自证：归档行只存最终证据集（没有 hits），因此普通 rescore
// （只重算机判 metrics）无法证明证据集未变；本报告用**同一套评估代码**重放检索，
// 直接比对证据集——legacy 门应当复现归档，beta 门应当复现不出来。
type EvidenceReplayReport struct {
	SchemaVersion string         `json:"schema_version"`
	Gate          string         `json:"gate"`
	ResultsFile   string         `json:"results_file"`
	Rows          int            `json:"rows"`
	Matched       int            `json:"matched"`
	Mismatched    int            `json:"mismatched"`
	Skipped       int            `json:"skipped"`
	DiffKinds     map[string]int `json:"diff_kinds"`
	// ByDomainCount 按题面域数量分组的一致率（none/single/multi）。
	//
	// 关键：归档是**混合口径**的产物——
	//   - Mode A 与 Mode B 多域题走 bench runner → 旧口径（legacy）；
	//   - Mode B 单域题走 internal/pipeline → 服务端逐路资格（beta）。
	// 所以「哪种门复现归档」必须按组看，不能只看整体数字。
	ByDomainCount map[string]GroupStat `json:"by_domain_count"`
	MissingRefs   int                  `json:"missing_refs"`
	MissingInDB   int                  `json:"missing_refs_still_in_corpus"`
	MissingGone   int                  `json:"missing_refs_not_in_corpus"`
	CorpusChecked bool                 `json:"corpus_existence_checked"`
	Detail        []EvidenceReplayRow  `json:"detail"`
	Note          string               `json:"note"`
}

// GroupStat 是一组题目的匹配统计。
type GroupStat struct {
	Matched int `json:"matched"`
	Total   int `json:"total"`
}

// ReplayEvidenceSets 用当前检索 + 当前资格门重放归档结果的证据集。
//
// 只处理 enhanced 基线（bare-llm/naive-rag 没有 credit 剪枝后的证据集语义）。
// 检索是零 LLM 的（复用服务端召回），因此可重复执行。
//
// 检索计划必须与归档运行时一致：
//   - Mode A：全域检索（planGlobal）；
//   - Mode B：按题面域过滤（planScoped）——**单域题也要按域过滤**（生产走 pipeline 的
//     project filter），用 global 计划会造成系统性假失配（R1）。
//     无域（project_domain=null）的 Mode B 题依赖 P1 路由（LLM 推断），离线不可复现 → 跳过。
func ReplayEvidenceSets(ctx context.Context, cfg *config.Config, results []Result, questions []Question,
	tools *client.ToolClient, gate signals.QualMode) (EvidenceReplayReport, error) {
	byQID := make(map[string]Question, len(questions))
	for _, q := range questions {
		byQID[q.ID] = q
	}
	runner := &Runner{cfg: cfg, calc: credit.NewCalculator(cfg), tools: tools}
	report := EvidenceReplayReport{
		SchemaVersion: "gov-evidence-replay-v2",
		Gate:          string(gate),
		Rows:          len(results),
		Detail:        []EvidenceReplayRow{},
		DiffKinds:     map[string]int{},
		ByDomainCount: map[string]GroupStat{},
		Note: "用当前检索 + 当前资格门重放归档题目的证据集（零 LLM）。" +
			"检索计划与归档运行时一致（Mode A 全域；Mode B 按题面域过滤；无域 Mode B 依赖 LLM 路由 → 跳过）。" +
			"归档是混合口径产物：Mode A 与 Mode B 多域题走 bench runner（旧口径 legacy）；" +
			"Mode B 单域题走 internal/pipeline（服务端逐路资格 beta）——因此要按域数量分组看一致率。" +
			"差异分类：swap=各差一条；missing_only=归档多出；extra_only=重放多出；mixed=两者都多条。" +
			"missing_still_in_corpus 逐条校验缺失的 source_ref 是否仍在库（服务端 resolve）。",
	}
	for i := range results {
		row := results[i]
		if row.Baseline != BaselineEnhanced {
			report.Skipped++
			continue
		}
		q, ok := byQID[row.QID]
		if !ok {
			report.Skipped++
			continue
		}
		plan, ok := replayPlan(q, row.ClaimsMode)
		if !ok {
			// 无域 Mode B 题依赖 LLM 路由 → 离线不可复现，跳过并计入 skipped。
			report.Skipped++
			continue
		}
		hits, degraded, pool, err := runner.retrieveHits(ctx, q.Question, plan)
		if err != nil {
			return report, fmt.Errorf("evidence replay %s: %w", q.ID, err)
		}
		scopeProjects := plan.scopeProjects(q)
		asmt := runner.assessHitsWithGate(hits, degraded, pool, scopeProjects, gate)
		replayed := make([]string, 0, len(asmt.scored))
		for _, s := range asmt.scored {
			replayed = append(replayed, s.hit.Meta.SourceRef)
		}
		archived := append([]string(nil), row.EvidenceRefs...)
		missing, extra := diffRefs(archived, replayed)
		matched := len(missing) == 0 && len(extra) == 0
		detail := EvidenceReplayRow{
			QID: row.QID, Baseline: row.Baseline, ClaimsMode: row.ClaimsMode,
			Archived: len(archived), Replayed: len(replayed), Matched: matched,
			Missing: missing, Extra: extra,
		}
		if !matched {
			detail.DiffKind = classifyDiff(missing, extra)
			report.DiffKinds[detail.DiffKind]++
			// 缺失的 source_ref 是否仍在库？（服务端 resolve：unresolved=不在库/不可见）
			still, err := checkRefsInCorpus(ctx, tools, missing)
			if err == nil {
				detail.MissingStillInCorpus = still
				report.CorpusChecked = true
				for _, ok := range still {
					report.MissingRefs++
					if ok {
						report.MissingInDB++
					} else {
						report.MissingGone++
					}
				}
			}
		}
		report.Detail = append(report.Detail, detail)
		if matched {
			report.Matched++
		} else {
			report.Mismatched++
		}
		group := domainCountGroup(q)
		st := report.ByDomainCount[group]
		st.Total++
		if matched {
			st.Matched++
		}
		report.ByDomainCount[group] = st
	}
	sort.SliceStable(report.Detail, func(i, j int) bool { return report.Detail[i].QID < report.Detail[j].QID })
	return report, nil
}

// replayPlan 给出与归档运行时一致的检索计划。
// ok=false 表示该题离线不可复现（无域 Mode B：依赖 P1 路由）。
func replayPlan(q Question, claimsMode string) (assemblePlan, bool) {
	if claimsMode != ClaimsModeB {
		return planGlobal, true
	}
	domains := q.Domains()
	if len(domains) == 0 {
		// project_domain=null → 生产走 P1 路由（LLM 推断项目），离线不可复现。
		return assemblePlan{}, false
	}
	// Mode B（含单域）一律按题面域过滤：单域生产走 pipeline 的 project filter，
	// 用 global 计划会造成系统性假失配（R1）。
	return planScoped(domains), true
}

// domainCountGroup 把题按题面域数量分组（none/single/multi）。
func domainCountGroup(q Question) string {
	switch n := len(q.Domains()); {
	case n == 0:
		return "none"
	case n == 1:
		return "single"
	default:
		return "multi"
	}
}

// classifyDiff 给差异形态分类（swap / missing_only / extra_only / mixed）。
func classifyDiff(missing, extra []string) string {
	switch {
	case len(missing) > 0 && len(extra) > 0:
		if len(missing) == 1 && len(extra) == 1 {
			return DiffKindSwap
		}
		return DiffKindMixed
	case len(missing) > 0:
		return DiffKindMissingOnly
	case len(extra) > 0:
		return DiffKindExtraOnly
	default:
		return ""
	}
}

// checkRefsInCorpus 逐条校验 source_ref 是否仍在语料库（服务端 resolve）。
// unresolved = 不在库（或对当前身份不可见）。
func checkRefsInCorpus(ctx context.Context, tools *client.ToolClient, refs []string) ([]bool, error) {
	out := make([]bool, 0, len(refs))
	for _, ref := range refs {
		rr, err := tools.Resolve(ctx, model.ResolveRequest{SourceRef: ref})
		if err != nil {
			return nil, err
		}
		out = append(out, rr.State == model.AnchorResolved || rr.State == model.AnchorDrifted)
	}
	return out, nil
}

// diffRefs 比较归档证据集与重放证据集（按 source_ref 精确比对）。
func diffRefs(archived, replayed []string) (missing, extra []string) {
	inReplay := map[string]bool{}
	for _, r := range replayed {
		inReplay[r] = true
	}
	inArchived := map[string]bool{}
	for _, a := range archived {
		inArchived[a] = true
		if !inReplay[a] {
			missing = append(missing, a)
		}
	}
	for _, r := range replayed {
		if !inArchived[r] {
			extra = append(extra, r)
		}
	}
	sort.Strings(missing)
	sort.Strings(extra)
	return missing, extra
}

// RenderEvidenceReplayReport 输出证据集重放的可读报告（按文件 × 资格门）。
func RenderEvidenceReplayReport(files map[string]map[string]EvidenceReplayReport) string {
	var b strings.Builder
	fmt.Fprintln(&b, "## §8 证据集级重放（当前检索 + 当前资格门 vs 归档）")
	fmt.Fprintln(&b)
	for _, path := range sortedKeys(files) {
		gates := files[path]
		for _, name := range []string{"legacy", "beta"} {
			r, ok := gates[name]
			if !ok {
				continue
			}
			fmt.Fprintf(&b, "### %s · gate=%s\n", path, name)
			fmt.Fprintf(&b, "- rows=%d，证据集逐行一致=%d，不一致=%d，跳过=%d\n", r.Rows, r.Matched, r.Mismatched, r.Skipped)
			if len(r.DiffKinds) > 0 {
				parts := make([]string, 0, len(r.DiffKinds))
				for _, k := range []string{DiffKindSwap, DiffKindMissingOnly, DiffKindExtraOnly, DiffKindMixed} {
					if n, ok := r.DiffKinds[k]; ok {
						parts = append(parts, fmt.Sprintf("%s=%d", k, n))
					}
				}
				fmt.Fprintf(&b, "- 差异形态：%s\n", strings.Join(parts, ", "))
			}
			if r.CorpusChecked {
				fmt.Fprintf(&b, "- 缺失 source_ref 的在库校验：共 %d 条，仍在库 %d 条，已不在库 %d 条\n",
					r.MissingRefs, r.MissingInDB, r.MissingGone)
			}
			if len(r.ByDomainCount) > 0 {
				parts := make([]string, 0, len(r.ByDomainCount))
				for _, g := range []string{"none", "single", "multi"} {
					if st, ok := r.ByDomainCount[g]; ok {
						parts = append(parts, fmt.Sprintf("%s=%d/%d", g, st.Matched, st.Total))
					}
				}
				fmt.Fprintf(&b, "- 按题面域数量分组的一致率：%s（none=无域，依赖 LLM 路由，已跳过；single=Mode B 单域，生产走 pipeline）\n",
					strings.Join(parts, ", "))
			}
			fmt.Fprintln(&b)
		}
	}
	fmt.Fprintln(&b, "- 结论：归档是**混合口径**产物——Mode A 与 Mode B 多域题走 bench runner（旧口径 legacy），")
	fmt.Fprintln(&b, "  Mode B 单域题走 internal/pipeline（服务端逐路资格 beta）。因此「哪种门复现归档」必须按组看；")
	fmt.Fprintln(&b, "  现行实现正是如此：runner=legacy（复现 runner 归档行）、pipeline=beta（复现 pipeline 归档行）。")
	return b.String()
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
