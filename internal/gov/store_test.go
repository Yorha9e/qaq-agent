package gov_test

import (
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/Yorha9e/qaq-agent/internal/gov"
	"github.com/Yorha9e/qaq-agent/internal/model"
	"github.com/Yorha9e/qaq-agent/internal/store"
)

func TestCollectStoreAggregation(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "gov-store.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	addStoreEntry(t, st, "c1", "docs/current.md", model.StatusActive, model.SourceProjectDoc, "project:alpha", "alpha", 2)
	addStoreEntry(t, st, "c2", "docs/current.md", model.StatusActive, model.SourceProjectDoc, "project:alpha", "alpha", 7)
	addStoreEntry(t, st, "c3", "docs/current.md", model.StatusPending, model.SourceProjectDoc, "project:alpha", "alpha", 1)
	if err := st.AddRelation("c1", model.RelAlias, "canonical"); err != nil {
		t.Fatal(err)
	}

	addStoreEntry(t, st, "p1", "docs/pending.md", model.StatusPending, model.SourceProjectDoc, "project:alpha", "alpha", 1)
	addStoreEntry(t, st, "p2", "docs/pending.md", model.StatusHistorical, model.SourceProjectDoc, "project:alpha", "alpha", 1)

	addStoreEntry(t, st, "h1", "docs/historical.md", model.StatusHistorical, model.SourceMeeting, "project:alpha", "alpha", 3)
	addStoreEntry(t, st, "h2", "docs/historical.md", model.StatusDeprecated, model.SourceMeeting, "project:alpha", "alpha", 2)

	addStoreEntry(t, st, "d1", "docs/deprecated.md", model.StatusDeprecated, model.SourceChat, "project:alpha", "alpha", 1)

	addStoreEntry(t, st, "x1", "docs/conflict.md", model.StatusActive, model.SourceFormal, "project:alpha", "alpha", 1)
	addStoreEntry(t, st, "x2", "docs/conflict.md", model.StatusActive, model.SourceFormal, "project:alpha", "alpha", 1)
	if err := st.AddRelation("x1", model.RelConflict, "x2"); err != nil {
		t.Fatal(err)
	}

	addStoreEntry(t, st, "a1", "docs/all-alias.md", model.StatusActive, model.SourceProjectDoc, "project:alpha", "alpha", 1)
	addStoreEntry(t, st, "a2", "docs/all-alias.md", model.StatusActive, model.SourceProjectDoc, "project:alpha", "alpha", 1)
	if err := st.AddRelation("a1", model.RelAlias, "canonical"); err != nil {
		t.Fatal(err)
	}
	if err := st.AddRelation("a2", model.RelDuplicate, "canonical"); err != nil {
		t.Fatal(err)
	}

	addStoreEntry(t, st, "g1", "docs/global.md", model.StatusActive, model.SourceFormal, model.ScopeGlobal, "", 4)
	addStoreEntry(t, st, "m1", "docs/missing.md", model.StatusActive, "", "", "", 1)
	addStoreEntry(t, st, "s1", "docs/mixed-source.md", model.StatusActive, model.SourceChat, "project:alpha", "alpha", 1)
	addStoreEntry(t, st, "s2", "docs/mixed-source.md", model.StatusActive, model.SourceFormal, "project:alpha", "alpha", 2)
	addStoreEntry(t, st, "u1", "docs/unknown-status.md", "mystery", model.SourceChat, "project:alpha", "alpha", 1)

	manifests, err := gov.CollectStore(st)
	if err != nil {
		t.Fatal(err)
	}
	if len(manifests) != 10 {
		t.Fatalf("文档数错: %d", len(manifests))
	}
	paths := make([]string, len(manifests))
	byPath := make(map[string]gov.Manifest, len(manifests))
	for i, m := range manifests {
		paths[i] = m.DocPath
		byPath[m.DocPath] = m
		assertStoreFreshnessNotCovered(t, m)
	}
	if !sort.StringsAreSorted(paths) {
		t.Fatalf("manifest 必须稳定排序: %v", paths)
	}

	current := byPath["docs/current.md"]
	if current.Liveness.State != gov.StateCurrent || current.Liveness.MachineState != gov.StateCurrent {
		t.Fatalf("active 应 CURRENT: %+v", current.Liveness)
	}
	if current.Trust.Alias {
		t.Fatal("部分 alias 不得惩罚整个文档")
	}
	if current.Provenance.Raw["alias_count"] != "1" || current.DocVersion != "7" {
		t.Fatalf("当前文档聚合错: version=%s provenance=%+v", current.DocVersion, current.Provenance)
	}
	if current.Trust.Registration.AnchorState != model.AnchorResolved || current.ProjectID != "project:alpha" {
		t.Fatalf("真实 scope/anchor 错: %+v", current)
	}

	if got := byPath["docs/pending.md"].Liveness.State; got != gov.StateSuspect {
		t.Fatalf("无 active 但有 pending 应 SUSPECT: %s", got)
	}
	if got := byPath["docs/historical.md"].Liveness.State; got != gov.StateStale {
		t.Fatalf("historical 应 STALE: %s", got)
	}
	deprecated := byPath["docs/deprecated.md"]
	if deprecated.Liveness.State != gov.StateStale || !strings.Contains(strings.Join(deprecated.Liveness.EvidenceRefs, ","), "status:deprecated") {
		t.Fatalf("仅 deprecated 应带证据 STALE: %+v", deprecated.Liveness)
	}
	conflict := byPath["docs/conflict.md"]
	if !conflict.Trust.Conflict || conflict.Liveness.State != gov.StateConflict {
		t.Fatalf("conflict 文档错: %+v", conflict)
	}
	allAlias := byPath["docs/all-alias.md"]
	if !allAlias.Trust.Alias || !allAlias.Trust.Registration.Alias || allAlias.Provenance.Raw["alias_count"] != "2" {
		t.Fatalf("全部 alias/duplicate 才应置 Alias: %+v", allAlias)
	}

	global := byPath["docs/global.md"]
	if global.ProjectID != model.ScopeGlobal || global.Trust.Registration.EntryScope != model.ScopeGlobal ||
		global.Trust.Registration.QueryProject != "" || global.Owner != model.ScopeGlobal {
		t.Fatalf("global scope 错: %+v", global)
	}

	missing := byPath["docs/missing.md"]
	if missing.SourceType != gov.CoverageNotCovered || missing.ProjectID != gov.CoverageNotCovered ||
		missing.Trust.Registration.SourceType != gov.CoverageNotCovered ||
		missing.Trust.Registration.EntryScope != gov.CoverageNotCovered ||
		missing.Trust.Coverage != gov.CoverageNotCovered || missing.Trust.Computable() {
		t.Fatalf("缺字段必须显式 NOT_COVERED: %+v", missing)
	}
	if len(missing.Notices) == 0 {
		t.Fatal("缺字段必须有显式 notice")
	}

	mixed := byPath["docs/mixed-source.md"]
	if mixed.SourceType != model.SourceFormal || mixed.Trust.Registration.SourceType != model.SourceFormal {
		t.Fatalf("多 source_type 应选最高权威: %+v", mixed)
	}
	if !strings.Contains(mixed.Provenance.Raw["source_type_counts"], "formal=1") ||
		!strings.Contains(mixed.Provenance.Raw["source_type_counts"], "chat=1") {
		t.Fatalf("source_type 分布未记录: %+v", mixed.Provenance)
	}
	if got := byPath["docs/unknown-status.md"].Liveness.State; got != gov.StateUnknown {
		t.Fatalf("未知状态应 UNKNOWN: %s", got)
	}
}

func TestCollectStoreRejectsNilStore(t *testing.T) {
	var st *store.Store
	if _, err := gov.CollectStore(st); err == nil {
		t.Fatal("nil store 必须报错")
	}
}

// TestCollectStoreRecordsEntryLevelFacts 覆盖 §P0-1 / §P1-4：
// 文档级 CONFLICT 必须显式提示「不得连坐」，并留痕冲突/alias 的 entry ID
// （否则条目级判定与审计都没有依据）。
func TestCollectStoreRecordsEntryLevelFacts(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "entry-level.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	addStoreEntry(t, st, "c1", "docs/conflict.md", model.StatusActive, model.SourceFormal, "project:p", "p", 1)
	addStoreEntry(t, st, "c2", "docs/conflict.md", model.StatusActive, model.SourceFormal, "project:p", "p", 1)
	addStoreEntry(t, st, "c3", "docs/conflict.md", model.StatusActive, model.SourceFormal, "project:p", "p", 1)
	if err := st.AddRelation("c1", model.RelConflict, "c2"); err != nil {
		t.Fatal(err)
	}
	if err := st.AddRelation("c3", model.RelAlias, "canonical"); err != nil {
		t.Fatal(err)
	}
	manifests, stats, err := gov.CollectStoreWithStats(st)
	if err != nil {
		t.Fatal(err)
	}
	if stats.Entries != 3 || stats.Relations != 2 || stats.DistinctPaths != 1 || stats.Documents != 1 {
		t.Fatalf("快照统计错：%+v", stats)
	}
	if stats.ConflictEntries != 2 {
		t.Fatalf("冲突条目数应按参与方计（c1+c2）：%+v", stats)
	}
	m := manifests[0]
	if m.Liveness.State != gov.StateConflict {
		t.Fatalf("文档级应为 CONFLICT：%+v", m.Liveness)
	}
	// 冲突双方都要留痕（否则审计会漏一方）。
	if got := m.Provenance.Raw["conflict_entry_ids"]; !strings.Contains(got, "c1") || !strings.Contains(got, "c2") {
		t.Fatalf("冲突 entry ID 必须双向留痕：%q", got)
	}
	if m.Provenance.Raw["conflict_entry_count"] != "2" {
		t.Fatalf("冲突 entry 数错：%+v", m.Provenance.Raw)
	}
	// alias 粒度：只有 c3 是 alias 指针（文档不是「全 alias」）。
	if m.Trust.Alias {
		t.Fatal("部分 alias 不得把整篇标成 alias")
	}
	if m.Provenance.Raw["alias_entry_ids"] != "c3" || m.Provenance.Raw["alias_entry_count"] != "1" {
		t.Fatalf("alias entry ID 必须留痕供审计：%+v", m.Provenance.Raw)
	}
	// 文档级 CONFLICT 的显式提示（不得连坐）。
	joined := strings.Join(m.Notices, " ")
	if !strings.Contains(joined, "连坐") {
		t.Fatalf("文档级 conflict 必须显式提示不连坐：%+v", m.Notices)
	}
	// 静态审计值的口径说明（scope_fit 自我比较）也要留痕。
	if !strings.Contains(m.Provenance.Derived["trust_scope_fit_basis"], "static-audit-value") {
		t.Fatalf("必须标注 manifest Trust 是静态审计值：%+v", m.Provenance.Derived)
	}
}

func TestCollectStoreConflictMarksBothDocuments(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "conflict.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	addStoreEntry(t, st, "a", "a.md", model.StatusActive, model.SourceFormal, "project:p", "p", 1)
	addStoreEntry(t, st, "b", "b.md", model.StatusActive, model.SourceFormal, "project:p", "p", 1)
	if err := st.AddRelation("a", model.RelConflict, "b"); err != nil {
		t.Fatal(err)
	}
	manifests, err := gov.CollectStore(st)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range manifests {
		if !m.Trust.Conflict || m.Liveness.State != gov.StateConflict {
			t.Fatalf("conflict 另一端也必须标记: %+v", m)
		}
	}
}

func assertStoreFreshnessNotCovered(t *testing.T, m gov.Manifest) {
	t.Helper()
	if m.Freshness.FreshnessCoverage != gov.CoverageNotCovered || m.Freshness.MetricVersion != gov.StoreFreshnessMetricVersion {
		t.Fatalf("Freshness 必须显式 NOT_COVERED: %+v", m.Freshness)
	}
	if m.Freshness.CommitDistance != nil || m.Freshness.ChangedLOCDistance != nil ||
		m.Freshness.ReleaseDistance != nil || m.Freshness.WallTimeDistance != nil {
		t.Fatalf("store 不得伪造 Git/时间距离: %+v", m.Freshness)
	}
	if m.Freshness.AnchorCommit != gov.CoverageNotCovered || m.Freshness.HeadCommit != gov.CoverageNotCovered ||
		m.AnchorCommit != gov.CoverageNotCovered || m.HeadCommit != gov.CoverageNotCovered {
		t.Fatalf("store 不得伪造 commit: %+v", m)
	}
	if m.Provenance.Raw["freshness"] != "NOT_COVERED:store_has_no_git_timeline" {
		t.Fatalf("Freshness provenance 错: %+v", m.Provenance)
	}
}

func addStoreEntry(t *testing.T, st *store.Store, id, path, status, sourceType, scope, projectID string, version int) {
	t.Helper()
	text := id + ":" + path + ":" + status
	entry := store.EntryRow{
		ID: id, ContentHash: store.ContentHash(scope, projectID, path, id, version, text),
		Path: path, Section: id, BlockIdx: version, Text: text,
		Scope: scope, ProjectID: projectID, Status: status, SourceType: sourceType, Version: version,
	}
	if _, err := st.InsertEntry(entry); err != nil {
		t.Fatal(err)
	}
}
