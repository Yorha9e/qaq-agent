package credit

import (
	"sort"
	"strings"

	"github.com/Yorha9e/qaq-agent/internal/config"
)

const (
	// SelectionFuseDesc 保留既有行为：按 fuse 降序取前 budget 条。
	SelectionFuseDesc = config.CreditSelectionFuseDesc
	// SelectionDocumentDiverse 先取每个文档的最高 fuse 条目，再按 fuse 补齐；最终仍按 fuse 排序。
	SelectionDocumentDiverse = config.CreditSelectionDocumentDiverse
	// BaselineContextBudget 是 recall budget probe 的固定 baseline top-k。
	BaselineContextBudget = 6
)

// EvidenceCandidate 是纯选择器的最小输入；调用方保留完整 hit/score 载荷。
type EvidenceCandidate struct {
	SourceRef string
	Fuse      float64
}

// SelectEvidence 返回选中候选、相对 baseline top-6 被替换的 refs、新增 refs。
// strategy 为空/未知时按 fuse_desc，保证默认路径与历史 top-budget 顺序逐字一致。
func SelectEvidence(candidates []EvidenceCandidate, budget int, strategy string) ([]EvidenceCandidate, []string, []string) {
	if budget <= 0 {
		budget = BaselineContextBudget
	}
	sorted := append([]EvidenceCandidate(nil), candidates...)
	sort.SliceStable(sorted, func(i, j int) bool {
		if sorted[i].Fuse != sorted[j].Fuse {
			return sorted[i].Fuse > sorted[j].Fuse
		}
		return sorted[i].SourceRef < sorted[j].SourceRef
	})

	baselineCount := len(sorted)
	if baselineCount > BaselineContextBudget {
		baselineCount = BaselineContextBudget
	}
	baselineRefs := uniqueCandidateRefs(sorted[:baselineCount])

	selected := make([]EvidenceCandidate, 0, budget)
	if strategy != SelectionDocumentDiverse {
		if len(sorted) > budget {
			selected = append(selected, sorted[:budget]...)
		} else {
			selected = append(selected, sorted...)
		}
	} else {
		selectedIndices := make([]int, 0, budget)
		seenDocs := make(map[string]bool)
		for i, candidate := range sorted {
			doc := documentKey(candidate.SourceRef)
			if seenDocs[doc] {
				continue
			}
			seenDocs[doc] = true
			selectedIndices = append(selectedIndices, i)
			if len(selectedIndices) == budget {
				break
			}
		}
		if len(selectedIndices) < budget {
			chosen := make(map[int]bool, len(selectedIndices))
			for _, i := range selectedIndices {
				chosen[i] = true
			}
			for i := range sorted {
				if chosen[i] {
					continue
				}
				chosen[i] = true
				selectedIndices = append(selectedIndices, i)
				if len(selectedIndices) == budget {
					break
				}
			}
		}
		selected = make([]EvidenceCandidate, 0, len(selectedIndices))
		for _, i := range selectedIndices {
			selected = append(selected, sorted[i])
		}
		sort.SliceStable(selected, func(i, j int) bool {
			if selected[i].Fuse != selected[j].Fuse {
				return selected[i].Fuse > selected[j].Fuse
			}
			return selected[i].SourceRef < selected[j].SourceRef
		})
	}

	baselineSet := make(map[string]bool, len(baselineRefs))
	for _, ref := range baselineRefs {
		baselineSet[ref] = true
	}
	selectedSet := make(map[string]bool, len(selected))
	for _, candidate := range selected {
		selectedSet[candidate.SourceRef] = true
	}
	replaced := make([]string, 0)
	for _, ref := range baselineRefs {
		if !selectedSet[ref] {
			replaced = append(replaced, ref)
		}
	}
	added := make([]string, 0)
	addedSet := make(map[string]bool)
	for _, candidate := range selected {
		if baselineSet[candidate.SourceRef] || addedSet[candidate.SourceRef] {
			continue
		}
		addedSet[candidate.SourceRef] = true
		added = append(added, candidate.SourceRef)
	}
	return selected, replaced, added
}

func documentKey(sourceRef string) string {
	if i := strings.IndexByte(sourceRef, '#'); i >= 0 {
		return sourceRef[:i]
	}
	return sourceRef
}

func uniqueCandidateRefs(candidates []EvidenceCandidate) []string {
	refs := make([]string, 0, len(candidates))
	seen := make(map[string]bool, len(candidates))
	for _, candidate := range candidates {
		if seen[candidate.SourceRef] {
			continue
		}
		seen[candidate.SourceRef] = true
		refs = append(refs, candidate.SourceRef)
	}
	return refs
}
