package server

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/Yorha9e/qaq-agent/internal/anchor"
	fb "github.com/Yorha9e/qaq-agent/internal/feedback"
	"github.com/Yorha9e/qaq-agent/internal/model"
)

// TestFeedbackIncrementalCacheAvoidsRepeatedFullFold 覆盖 R-02：
// 写路径此前每次请求都**完整 fold 整条链两次**（读状态 + 投影 prospective），
// N 次反馈就是 O(N²) 次状态哈希计算。现在只折叠新增的那一条事件。
func TestFeedbackIncrementalCacheAvoidsRepeatedFullFold(t *testing.T) {
	svc := newFeedbackTestService(t)
	entry := ingestFeedbackEntry(t, svc, "proj-alpha", "alpha.md", "规则: 超时 = 60 秒")
	claims := Claims{Identity: "alice", Projects: []string{"proj-alpha"}}

	const n = 10
	for i := 0; i < n; i++ {
		req := feedbackRequest(entry, fb.TypeUp)
		req.IdempotencyKey = fmt.Sprintf("incremental-%d", i)
		resp, err := svc.Feedback(context.Background(), claims, req)
		if err != nil {
			t.Fatalf("feedback %d: %v", i, err)
		}
		if resp.StateVersion != int64(i+1) {
			t.Fatalf("feedback %d: state version must advance, got %d", i, resp.StateVersion)
		}
	}
	rebuilds, applied := svc.feedbackCacheStats()
	if rebuilds != 1 {
		t.Fatalf("连续反馈不得重复完整 fold：rebuilds=%d（期望 1）", rebuilds)
	}
	if applied != 0 {
		t.Fatalf("没有外部事件时不应有增量吸收：applied=%d", applied)
	}
	// 增量投影必须与完整重投影**逐字一致**。
	records, bindings, full, err := svc.loadFeedbackProjection()
	if err != nil {
		t.Fatal(err)
	}
	incremental, err := svc.loadFeedbackProjectionCached()
	if err != nil {
		t.Fatal(err)
	}
	cachedState, _ := incremental.StateFor(entry.Scope)
	fullState, _ := full.StateFor(entry.Scope)
	if cachedState.StateHash != fullState.StateHash || cachedState.StateVersion != fullState.StateVersion {
		t.Fatalf("增量投影与完整重投影不一致：cached=%s/%d full=%s/%d",
			cachedState.StateHash, cachedState.StateVersion, fullState.StateHash, fullState.StateVersion)
	}
	if len(records) == 0 || len(bindings) == 0 {
		t.Fatal("完整投影输入为空")
	}
}

// TestFeedbackCacheRebuildsAfterEntryEdit 覆盖 R-02 的失效路径：
// entry edit / re-ingest 改了「当前条目」→ 绑定指纹变化 → 缓存必须**重建**
// （整条历史重投影），此时老反馈变成 STALE_BINDING。
func TestFeedbackCacheRebuildsAfterEntryEdit(t *testing.T) {
	svc := newFeedbackTestService(t)
	entry := ingestFeedbackEntry(t, svc, "proj-alpha", "alpha.md", "规则: 超时 = 60 秒")
	claims := Claims{Identity: "alice", Projects: []string{"proj-alpha"}}

	first := feedbackRequest(entry, fb.TypeUp)
	first.IdempotencyKey = "cache-edit-1"
	if _, err := svc.Feedback(context.Background(), claims, first); err != nil {
		t.Fatal(err)
	}
	rebuildsBefore, _ := svc.feedbackCacheStats()
	if rebuildsBefore != 1 {
		t.Fatalf("首次请求应恰好一次完整 fold：rebuilds=%d", rebuildsBefore)
	}

	if _, err := svc.Entries(context.Background(), claims, model.EntriesRequest{
		Op: "edit", ID: entry.ID, Entry: &model.EntryView{Text: "规则: 超时 = 120 秒"},
	}); err != nil {
		t.Fatalf("entry edit: %v", err)
	}

	second := feedbackRequest(entry, fb.TypeUp)
	second.IdempotencyKey = "cache-edit-2"
	if _, err := svc.Feedback(context.Background(), claims, second); err != nil {
		t.Fatal(err)
	}
	rebuildsAfter, _ := svc.feedbackCacheStats()
	if rebuildsAfter != rebuildsBefore+1 {
		t.Fatalf("条目变化后缓存必须重建一次：rebuilds %d → %d", rebuildsBefore, rebuildsAfter)
	}

	// 老反馈已过期 → 不进状态，且必须显式披露 STALE_BINDING。
	stateAny, err := svc.FeedbackState(claims, entry.Scope, "", "")
	if err != nil {
		t.Fatal(err)
	}
	response, ok := stateAny.(feedbackStatesResponse)
	if !ok {
		t.Fatalf("unexpected state response %T", stateAny)
	}
	if len(response.States) != 1 || len(response.States[0].Refs) != 0 {
		t.Fatalf("过期反馈不得进入状态：%+v", response.States)
	}
	if len(response.StaleBindings) != 1 || response.StaleBindings[0].Reason != fb.ReasonStaleBinding {
		t.Fatalf("必须披露 STALE_BINDING：%+v", response.StaleBindings)
	}
}

// TestFeedbackCacheInvalidatedOnSeqConflict 覆盖 R-02 的失效路径：
// append 时链已被其他进程推进 → seq 前置条件失败（conflict）→ 缓存必须失效
// （缓存里的 prospective 事件并没有入链）。
func TestFeedbackCacheInvalidatedOnSeqConflict(t *testing.T) {
	svc := newFeedbackTestService(t)
	entry := ingestFeedbackEntry(t, svc, "proj-alpha", "alpha.md", "规则: 超时 = 60 秒")
	claims := Claims{Identity: "alice", Projects: []string{"proj-alpha"}}

	first := feedbackRequest(entry, fb.TypeUp)
	first.IdempotencyKey = "conflict-1"
	if _, err := svc.Feedback(context.Background(), claims, first); err != nil {
		t.Fatal(err)
	}

	svc.feedbackMu.Lock()
	projection, err := svc.loadFeedbackProjectionCached()
	if err != nil {
		svc.feedbackMu.Unlock()
		t.Fatal(err)
	}
	// 模拟另一个进程在「读缓存」与「append」之间追加了一条事件。
	external := fb.Event{
		Op: fb.OpFeedback, SchemaVersion: fb.SchemaVersion, Type: fb.TypeUp,
		TraceID: "trace-race", EntityID: "entity-race", FeedbackScope: entry.Scope,
		TargetRefs: []fb.TargetRef{{
			Ref: anchor.MakeRef(entry.Path, entry.Section, entry.BlockIdx), EntryID: entry.ID,
			ContentHash: entry.ContentHash, EntryVersion: entry.Version,
			Scope: entry.Scope, ProjectID: entry.ProjectID, Doc: entry.Path,
		}},
		Actor: "other-process",
	}
	payload, err := json.Marshal(external)
	if err != nil {
		svc.feedbackMu.Unlock()
		t.Fatal(err)
	}
	if _, _, err := svc.store.AppendEventIdempotent(entry.Scope, "race-key", "other-process", string(payload)); err != nil {
		svc.feedbackMu.Unlock()
		t.Fatal(err)
	}

	event := fb.Event{
		Op: fb.OpFeedback, SchemaVersion: fb.SchemaVersion, Type: fb.TypeUp,
		FeedbackScope: entry.Scope, Actor: "alice", IdempotencyKey: "conflict-2",
		TargetRefs: []fb.TargetRef{{
			Ref: anchor.MakeRef(entry.Path, entry.Section, entry.BlockIdx), EntryID: entry.ID,
			ContentHash: entry.ContentHash, EntryVersion: entry.Version,
			Scope: entry.Scope, ProjectID: entry.ProjectID, Doc: entry.Path,
		}},
	}
	_, _, _, err = svc.appendProjectedFeedbackEvent(projection, event, entry.Scope, "alice")
	if err == nil {
		svc.feedbackMu.Unlock()
		t.Fatal("链被外部推进后 append 必须冲突")
	}
	valid := svc.feedbackCache.valid
	svc.feedbackMu.Unlock()
	if valid {
		t.Fatal("append 失败后缓存必须失效")
	}

	// 下一次请求必须重建缓存并自愈（吸收外部事件）。
	second := feedbackRequest(entry, fb.TypeUp)
	second.IdempotencyKey = "conflict-3"
	if _, err := svc.Feedback(context.Background(), claims, second); err != nil {
		t.Fatalf("缓存失效后下一次请求必须自愈：%v", err)
	}
	rebuilds, _ := svc.feedbackCacheStats()
	if rebuilds < 2 {
		t.Fatalf("缓存失效后必须重建：rebuilds=%d", rebuilds)
	}
}

// TestFeedbackCacheAbsorbsExternalEvents 覆盖 R-02 的增量吸收路径：
// // 其他进程（CLI feedback-gate / feedback-rollback）追加的事件，必须被服务器
// **增量**吸收（不触发完整 fold），且增量投影与完整重投影一致。
func TestFeedbackCacheAbsorbsExternalEvents(t *testing.T) {
	svc := newFeedbackTestService(t)
	entry := ingestFeedbackEntry(t, svc, "proj-alpha", "alpha.md", "规则: 超时 = 60 秒")
	claims := Claims{Identity: "alice", Projects: []string{"proj-alpha"}}

	first := feedbackRequest(entry, fb.TypeUp)
	first.IdempotencyKey = "absorb-1"
	if _, err := svc.Feedback(context.Background(), claims, first); err != nil {
		t.Fatal(err)
	}
	rebuildsBefore, appliedBefore := svc.feedbackCacheStats()

	// 模拟外部进程（CLI）追加一条反馈事件。
	external := fb.Event{
		Op: fb.OpFeedback, SchemaVersion: fb.SchemaVersion, Type: fb.TypeUp,
		TraceID: "trace-external", EntityID: "entity-external", FeedbackScope: entry.Scope,
		TargetRefs: []fb.TargetRef{{
			Ref: anchor.MakeRef(entry.Path, entry.Section, entry.BlockIdx), EntryID: entry.ID,
			ContentHash: entry.ContentHash, EntryVersion: entry.Version,
			Scope: entry.Scope, ProjectID: entry.ProjectID, Doc: entry.Path,
		}},
		Actor: "cli-operator",
	}
	payload, err := json.Marshal(external)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := svc.store.AppendEventIdempotent(entry.Scope, "external-key", "cli-operator", string(payload)); err != nil {
		t.Fatal(err)
	}

	second := feedbackRequest(entry, fb.TypeConfirm)
	second.IdempotencyKey = "absorb-2"
	if _, err := svc.Feedback(context.Background(), claims, second); err != nil {
		t.Fatal(err)
	}
	rebuildsAfter, appliedAfter := svc.feedbackCacheStats()
	if rebuildsAfter != rebuildsBefore {
		t.Fatalf("外部事件不得触发完整 fold：rebuilds %d → %d", rebuildsBefore, rebuildsAfter)
	}
	if appliedAfter != appliedBefore+1 {
		t.Fatalf("外部事件必须被增量吸收：applied %d → %d", appliedBefore, appliedAfter)
	}

	// 增量投影 == 完整重投影。
	_, _, full, err := svc.loadFeedbackProjection()
	if err != nil {
		t.Fatal(err)
	}
	incremental, err := svc.loadFeedbackProjectionCached()
	if err != nil {
		t.Fatal(err)
	}
	cachedState, _ := incremental.StateFor(entry.Scope)
	fullState, _ := full.StateFor(entry.Scope)
	if cachedState.StateHash != fullState.StateHash {
		t.Fatalf("增量投影与完整重投影不一致：cached=%s full=%s", cachedState.StateHash, fullState.StateHash)
	}
	ref := anchor.MakeRef(entry.Path, entry.Section, entry.BlockIdx)
	// 三条反馈（本地 up + 外部 up + 本地 confirm）都进入同一 ref。
	if cachedState.Refs[ref] == nil || cachedState.Refs[ref].FeedbackCount != 3 {
		t.Fatalf("外部事件的贡献必须进入状态：%+v", cachedState.Refs[ref])
	}
	if cachedState.Entities["entity-external"] == nil {
		t.Fatalf("外部事件的实体必须进入状态：%+v", cachedState.Entities)
	}
}
