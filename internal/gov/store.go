package gov

import (
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/Yorha9e/qaq-agent/internal/model"
)

const (
	// StoreSourceSystem 标识 manifest 来自现有 SQLite store，而不是 Git。
	StoreSourceSystem = "store"
	// StoreFreshnessMetricVersion 明确 store 不提供 Git 时间线，不能伪造距离。
	StoreFreshnessMetricVersion = "store-no-git-v1"
	// StoreAdapterVersion 记录聚合规则版本，便于实验复盘。
	StoreAdapterVersion = "store-governance-v1"
)

// StoreEntry/StoreRelation 是 gov adapter 需要的最小只读行视图。
// store.EntryRow/store.RelationRow 是这两个类型的别名，因此 StoreReader 可由
// *store.Store 直接满足，同时避免 store -> gov（manifest 持久化）与 gov -> store
// 形成 import cycle。
type StoreEntry struct {
	ID             string `db:"id"`
	ContentHash    string `db:"content_hash"`
	Path           string `db:"path"`
	Section        string `db:"section"`
	BlockIdx       int    `db:"block_idx"`
	QuotePrefix    string `db:"quote_prefix"`
	QuoteSuffix    string `db:"quote_suffix"`
	Text           string `db:"text"`
	Scope          string `db:"scope"`
	ProjectID      string `db:"project_id"`
	Status         string `db:"status"`
	SourceType     string `db:"source_type"`
	SourceFileHash string `db:"source_file_hash"`
	Version        int    `db:"version"`
	SupersedesID   string `db:"supersedes_id"`
	CreatedSeq     int64  `db:"created_seq"`
	UpdatedSeq     int64  `db:"updated_seq"`
}

type StoreRelation struct {
	FromID   string `db:"from_id"`
	Relation string `db:"relation"`
	ToID     string `db:"to_id"`
}

// StoreReader 是 CollectStore 需要的批量只读能力。AllRelations 必须一次读取，
//
//	adapter 不应按文档或条目发起 N+1 查询。
type StoreReader interface {
	AllEntries() ([]StoreEntry, error)
	AllRelations() ([]StoreRelation, error)
}

// CollectStore 按 entries.path 把 store 条目聚合成文档级 gov-v2 manifest。
// Freshness 始终显式 NOT_COVERED：store 没有 Git commit/tag/timeline。
func CollectStore(st StoreReader) ([]Manifest, error) {
	manifests, _, err := collectStore(st)
	return manifests, err
}

// collectStore 读一次库、同时产出 manifest 与快照统计（避免二次全量读）。
func collectStore(st StoreReader) ([]Manifest, StoreCollectStats, error) {
	stats := StoreCollectStats{}
	if st == nil {
		return nil, stats, fmt.Errorf("gov: collect store: nil reader")
	}
	entries, err := st.AllEntries()
	if err != nil {
		return nil, stats, fmt.Errorf("gov: collect store entries: %w", err)
	}
	relations, err := st.AllRelations()
	if err != nil {
		return nil, stats, fmt.Errorf("gov: collect store relations: %w", err)
	}
	stats.Entries = len(entries)
	stats.Relations = len(relations)

	byPath := make(map[string][]StoreEntry)
	idToPath := make(map[string]string, len(entries))
	conflicted := map[string]bool{}
	for _, e := range entries {
		if strings.TrimSpace(e.Path) == "" {
			return nil, stats, fmt.Errorf("gov: collect store: entry %q has empty path", e.ID)
		}
		byPath[e.Path] = append(byPath[e.Path], e)
		idToPath[e.ID] = e.Path
	}
	stats.DistinctPaths = len(byPath)

	// 关系事实先按文档聚合一次：conflict 双向参与；alias/duplicate 按 from_id
	// 识别非正典指针（与 store.CanonicalOf 的关系方向一致）。
	//
	// **条目级事实必须留痕**：文档级 CONFLICT 不得连坐同文档的非冲突 chunk，
	// 所以这里同时记录冲突/alias 涉及的 entry ID，供扫描侧做条目级判定与审计。
	conflictCounts := map[string]int{}
	conflictEntries := map[string]map[string]bool{}
	aliasEntries := map[string]map[string]bool{}
	duplicateEntries := map[string]map[string]bool{}
	aliasRelationCounts := map[string]int{}
	duplicateRelationCounts := map[string]int{}
	for _, r := range relations {
		switch strings.ToLower(strings.TrimSpace(r.Relation)) {
		case model.RelConflict:
			fromPath, fromOK := idToPath[r.FromID]
			toPath, toOK := idToPath[r.ToID]
			if fromOK {
				conflictCounts[fromPath]++
				if conflictEntries[fromPath] == nil {
					conflictEntries[fromPath] = map[string]bool{}
				}
				conflictEntries[fromPath][r.FromID] = true
			}
			conflicted[r.FromID] = true
			conflicted[r.ToID] = true
			if toOK {
				if !fromOK || toPath != fromPath {
					conflictCounts[toPath]++
				}
				// 冲突是**双向**的：同文档内的冲突双方都要留痕（否则只记一方，
				// 审计时会漏掉「另一方也是冲突条目」的事实）。
				if conflictEntries[toPath] == nil {
					conflictEntries[toPath] = map[string]bool{}
				}
				conflictEntries[toPath][r.ToID] = true
			}
		case model.RelAlias, model.RelDuplicate:
			path, ok := idToPath[r.FromID]
			if !ok {
				continue
			}
			if strings.EqualFold(strings.TrimSpace(r.Relation), model.RelAlias) {
				aliasRelationCounts[path]++
				if aliasEntries[path] == nil {
					aliasEntries[path] = map[string]bool{}
				}
				aliasEntries[path][r.FromID] = true
			} else {
				duplicateRelationCounts[path]++
				if duplicateEntries[path] == nil {
					duplicateEntries[path] = map[string]bool{}
				}
				duplicateEntries[path][r.FromID] = true
			}
		}
	}

	paths := make([]string, 0, len(byPath))
	for path := range byPath {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	out := make([]Manifest, 0, len(paths))
	for _, path := range paths {
		docEntries := byPath[path]
		m, err := collectStoreDocument(path, docEntries, conflictCounts[path],
			conflictEntries[path], aliasEntries[path], duplicateEntries[path],
			aliasRelationCounts[path], duplicateRelationCounts[path])
		if err != nil {
			return nil, stats, fmt.Errorf("gov: collect store document %q: %w", path, err)
		}
		out = append(out, m)
	}
	stats.Documents = len(out)
	stats.ConflictEntries = len(conflicted)
	return out, stats, nil
}

// StoreCollectStats 是 collect-store 的快照统计（披露实际读到的规模）。
type StoreCollectStats struct {
	// Entries 是读到的条目行数。
	Entries int `json:"entries"`
	// Relations 是读到的关系行数。
	Relations int `json:"relations"`
	// DistinctPaths 是去重后的文档路径数（= manifest 条数）。
	DistinctPaths int `json:"distinct_paths"`
	// Documents 是聚合出的 manifest 条数。
	Documents int `json:"documents"`
	// ConflictEntries 是参与 conflict 关系的条目数（去重）。
	ConflictEntries int `json:"conflict_entries"`
}

// CollectStoreWithStats 与 CollectStore 相同，但额外返回快照统计
// （条目/关系/文档数与冲突条目数）——只读一次库，不重复全量扫描。
func CollectStoreWithStats(st StoreReader) ([]Manifest, StoreCollectStats, error) {
	return collectStore(st)
}

func collectStoreDocument(
	docPath string,
	entries []StoreEntry,
	conflictCount int,
	conflictSet, aliasSet, duplicateSet map[string]bool,
	aliasRelationCount, duplicateRelationCount int,
) (Manifest, error) {
	statusCounts := map[string]int{
		model.StatusActive: 0, model.StatusPending: 0,
		model.StatusHistorical: 0, model.StatusDeprecated: 0,
	}
	sourceTypeCounts := map[string]int{}
	scopeCounts := map[string]int{}
	projectIDCounts := map[string]int{}
	maxVersion := entries[0].Version
	for _, e := range entries {
		status := strings.ToLower(strings.TrimSpace(e.Status))
		if status == "" {
			status = CoverageNotCovered
		}
		statusCounts[status]++
		sourceTypeCounts[strings.TrimSpace(e.SourceType)]++
		scopeCounts[strings.TrimSpace(e.Scope)]++
		projectIDCounts[strings.TrimSpace(e.ProjectID)]++
		if e.Version > maxVersion {
			maxVersion = e.Version
		}
	}

	sourceType := selectStoreSourceType(sourceTypeCounts)
	scope := selectStoreScope(scopeCounts)
	queryProject := selectStoreProjectID(entries, scope)
	owner := queryProject
	if scope == model.ScopeGlobal {
		queryProject = ""
		owner = model.ScopeGlobal
	}
	if owner == "" {
		owner = CoverageNotCovered
	}
	projectID := scope
	if projectID == "" {
		projectID = CoverageNotCovered
	}

	active := statusCounts[model.StatusActive]
	anchorState := model.AnchorUnknown
	anchorBasis := "unknown:active_count=0"
	if active > 0 {
		anchorState = model.AnchorResolved
		anchorBasis = fmt.Sprintf("resolved:active_count=%d", active)
	}

	// aliasSet/duplicateSet 可能重叠；all-alias 判断按唯一 entry ID 去重。
	uniqueAliasEntries := map[string]bool{}
	for id := range aliasSet {
		uniqueAliasEntries[id] = true
	}
	for id := range duplicateSet {
		uniqueAliasEntries[id] = true
	}
	aliasEntryCount := len(uniqueAliasEntries)
	allAlias := len(entries) > 0 && aliasEntryCount == len(entries)
	conflict := conflictCount > 0

	m := NewManifest(projectID, StoreSourceSystem, StoreSourceSystem, docPath)
	m.DocID = docPath
	m.DocVersion = strconv.Itoa(maxVersion)
	m.AnchorCommit = CoverageNotCovered
	m.HeadCommit = CoverageNotCovered
	m.Owner = owner
	m.SourceType = sourceType
	m.Trust = ComputeTrust(TrustInput{
		SourceType: sourceType, Alias: allAlias, EntryScope: scope,
		QueryProject: queryProject, AnchorState: anchorState, Conflict: conflict,
	})
	m.Freshness = Freshness{
		AnchorCommit: CoverageNotCovered, HeadCommit: CoverageNotCovered,
		FreshnessCoverage: CoverageNotCovered, MetricVersion: StoreFreshnessMetricVersion,
	}
	m.Liveness = collectStoreLiveness(statusCounts, active, conflictCount, aliasEntryCount, len(entries), anchorState)

	projectProvenance := queryProject
	if scope == model.ScopeGlobal {
		projectProvenance = model.ScopeGlobal
	}
	if projectProvenance == "" {
		projectProvenance = CoverageNotCovered
	}
	m.Provenance.Raw["entry_count"] = strconv.Itoa(len(entries))
	m.Provenance.Raw["status_counts"] = formatStoreCounts(statusCounts)
	m.Provenance.Raw["source_type"] = valueOrStoreNotCovered(sourceType)
	m.Provenance.Raw["source_type_counts"] = formatStoreCounts(sourceTypeCounts)
	m.Provenance.Raw["scope"] = valueOrStoreNotCovered(scope)
	m.Provenance.Raw["scope_counts"] = formatStoreCounts(scopeCounts)
	m.Provenance.Raw["project_id"] = projectProvenance
	m.Provenance.Raw["project_id_counts"] = formatStoreCounts(projectIDCounts)
	m.Provenance.Raw["max_version"] = strconv.Itoa(maxVersion)
	m.Provenance.Raw["conflict_count"] = strconv.Itoa(conflictCount)
	// 条目级留痕：冲突/alias 涉及的 entry ID——扫描侧做条目级判定时用它做交叉校验，
	// 报告侧用它解释「为什么这条被 drop、那条没被 drop」。
	m.Provenance.Raw["conflict_entry_ids"] = joinStoreIDs(conflictSet)
	m.Provenance.Raw["conflict_entry_count"] = strconv.Itoa(len(conflictSet))
	m.Provenance.Raw["alias_count"] = strconv.Itoa(aliasEntryCount)
	m.Provenance.Raw["alias_entry_ids"] = joinStoreIDs(uniqueAliasEntries)
	m.Provenance.Raw["alias_entry_count"] = strconv.Itoa(aliasEntryCount)
	m.Provenance.Raw["alias_relation_count"] = strconv.Itoa(aliasRelationCount)
	m.Provenance.Raw["duplicate_relation_count"] = strconv.Itoa(duplicateRelationCount)
	m.Provenance.Raw["anchor_state"] = anchorBasis
	m.Provenance.Raw["adapter_version"] = StoreAdapterVersion
	m.Provenance.Raw["freshness"] = CoverageNotCovered + ":store_has_no_git_timeline"
	m.Provenance.Derived["liveness_rule"] = "store-status-precedence-v1"
	m.Provenance.Derived["alias_all_entries"] = strconv.FormatBool(allAlias)
	m.Provenance.Derived["trust"] = TrustMappingVersion
	// 静态审计值 vs 扫描值：manifest 的 Trust 用「文档自己的项目」当 scope_fit 对照项
	//（自我比较 → scope_fit 恒 1.0）；扫描侧必须用**查询级** Trust 重算。
	m.Provenance.Derived["trust_scope_fit_basis"] = "doc_own_project(static-audit-value; scan recomputes query-aware trust)"
	// trust_basis 显式登记：非扫描消费者（直接读 manifest 的下游）据此知道
	// 这份 Trust 是**文档级静态审计值**，不得当查询级先验用。
	m.Provenance.Derived["trust_basis"] = TrustBasisStaticAudit

	if sourceType == CoverageNotCovered {
		m.addNotice("store source_type missing：SourceType/Trust 显式降级为 NOT_COVERED")
	}
	if scope == CoverageNotCovered {
		m.addNotice("store scope missing：ProjectID/EntryScope/Trust 显式降级为 NOT_COVERED")
	}
	if conflict {
		m.addNotice("store conflict 为**文档级聚合**：本文件有 " + strconv.Itoa(len(conflictSet)) +
			" 个条目参与 conflict 关系 → 文档 Liveness=CONFLICT；同文档的**非冲突条目**不应连坐，" +
			"条目级判定请用 hit.meta.conflict（见 provenance.raw.conflict_entry_ids）")
	}
	if err := m.Normalize(); err != nil {
		return Manifest{}, err
	}
	return m, nil
}

func collectStoreLiveness(statusCounts map[string]int, active, conflictCount, aliasCount, entryCount int, anchorState string) Liveness {
	state := StateUnknown
	confidence := 0.40
	refs := []string{
		"status_counts:" + formatStoreCounts(statusCounts),
		fmt.Sprintf("relations:conflict=%d,alias_entries=%d", conflictCount, aliasCount),
		"anchor_state:" + anchorState,
	}
	switch {
	case active > 0 && conflictCount > 0:
		state, confidence = StateConflict, 0.99
		refs = append(refs, "conflict:unresolved")
	case active > 0:
		state, confidence = StateCurrent, 0.95
		refs = append(refs, "status:active")
	case statusCounts[model.StatusPending] > 0:
		state, confidence = StateSuspect, 0.85
		refs = append(refs, "status:pending")
	case statusCounts[model.StatusHistorical] > 0:
		state, confidence = StateStale, 0.90
		refs = append(refs, "status:historical")
	case statusCounts[model.StatusDeprecated] > 0 && statusCounts[model.StatusDeprecated] == entryCount:
		state, confidence = StateStale, 0.95
		refs = append(refs, "status:deprecated")
	default:
		refs = append(refs, "evidence:insufficient")
	}
	return Liveness{
		State: state, MachineState: state, Confidence: confidence,
		Source: SourceMachine, EvidenceRefs: refs,
	}
}

func selectStoreSourceType(counts map[string]int) string {
	if counts[""] > 0 {
		return CoverageNotCovered
	}
	best := ""
	bestRank := -1
	for sourceType := range counts {
		rank := storeSourceRank(sourceType)
		if rank > bestRank || (rank == bestRank && (best == "" || sourceType < best)) {
			best, bestRank = sourceType, rank
		}
	}
	return valueOrStoreNotCovered(best)
}

func storeSourceRank(sourceType string) int {
	switch sourceType {
	case model.SourceFormal:
		return 4
	case model.SourceProjectDoc:
		return 3
	case model.SourceMeeting:
		return 2
	case model.SourceChat:
		return 1
	default:
		return 0
	}
}

func selectStoreScope(counts map[string]int) string {
	if counts[""] > 0 {
		return CoverageNotCovered
	}
	best := ""
	bestRank := -1
	for scope := range counts {
		rank := storeScopeRank(scope)
		if rank > bestRank || (rank == bestRank && (best == "" || scope < best)) {
			best, bestRank = scope, rank
		}
	}
	return valueOrStoreNotCovered(best)
}

func storeScopeRank(scope string) int {
	switch {
	case strings.HasPrefix(scope, model.ScopeProjPfx):
		return 3
	case strings.HasPrefix(scope, model.ScopeOrgPfx):
		return 2
	case scope == model.ScopeGlobal:
		return 1
	default:
		return 0
	}
}

func selectStoreProjectID(entries []StoreEntry, scope string) string {
	if scope == model.ScopeGlobal {
		return ""
	}
	counts := map[string]int{}
	for _, e := range entries {
		if scope != CoverageNotCovered && strings.TrimSpace(e.Scope) != scope {
			continue
		}
		counts[strings.TrimSpace(e.ProjectID)]++
	}
	best := ""
	bestCount := -1
	for projectID, count := range counts {
		if count > bestCount || (count == bestCount && projectID < best) {
			best, bestCount = projectID, count
		}
	}
	return best
}

func formatStoreCounts(counts map[string]int) string {
	keys := make([]string, 0, len(counts))
	for key := range counts {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys)+1)
	for i, key := range keys {
		if i >= 12 {
			parts = append(parts, "...")
			break
		}
		label := key
		if label == "" {
			label = CoverageNotCovered
		}
		parts = append(parts, label+"="+strconv.Itoa(counts[key]))
	}
	out := strings.Join(parts, ",")
	if len(out) > 512 {
		out = out[:509] + "..."
	}
	return out
}

func valueOrStoreNotCovered(value string) string {
	if strings.TrimSpace(value) == "" {
		return CoverageNotCovered
	}
	return value
}

// joinStoreIDs 把 entry ID 集合排序后拼成逗号串（上限 32 个，超出截断并标注）。
// 空集合返回空串——调用方据此区分「没有该事实」与「事实为空」。
func joinStoreIDs(ids map[string]bool) string {
	if len(ids) == 0 {
		return ""
	}
	sorted := make([]string, 0, len(ids))
	for id := range ids {
		sorted = append(sorted, id)
	}
	sort.Strings(sorted)
	if len(sorted) > 32 {
		return strings.Join(sorted[:32], ",") + ",..."
	}
	return strings.Join(sorted, ",")
}
