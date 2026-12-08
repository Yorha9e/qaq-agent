package server

import (
	"context"
	"strings"
	"testing"

	"github.com/Yorha9e/qaq-agent/internal/anchor"
	fb "github.com/Yorha9e/qaq-agent/internal/feedback"
	"github.com/Yorha9e/qaq-agent/internal/model"
)

// feedbackCandidatesFromStore 把 store 条目转成共享 resolver 的候选
// （与 internal/feedback/resolve.go 的候选形状一一对应）。
func feedbackCandidatesFromStore(t *testing.T, svc *Service) []fb.EntryCandidate {
	t.Helper()
	entries, err := svc.store.AllEntries()
	if err != nil {
		t.Fatal(err)
	}
	candidates := make([]fb.EntryCandidate, 0, len(entries))
	for _, entry := range entries {
		candidates = append(candidates, fb.EntryCandidate{
			EntryID: entry.ID, ContentHash: entry.ContentHash, EntryVersion: entry.Version,
			Scope: entry.Scope, ProjectID: entry.ProjectID,
			Ref: anchor.MakeRef(entry.Path, entry.Section, entry.BlockIdx), Doc: entry.Path,
			Status: entry.Status,
		})
	}
	return candidates
}

// TestFeedbackTargetResolutionSharedWithScenario 覆盖 code-critic F-01：
// 生产与 benchmark 必须共用同一套 target 解析语义：
//
//  1. entry_id 优先于 ref；
//  2. 已被 supersede 的 entry 允许入链（后续投影为 STALE_BINDING /
//     applied=false），不得提前用 VERSION_MISMATCH 拒绝；
//  3. 与解析结果矛盾的 hint 仍然是 409 冲突；
//  4. 生产解析结果与共享 resolver 逐字一致。
func TestFeedbackTargetResolutionSharedWithScenario(t *testing.T) {
	svc := newFeedbackTestService(t)
	claims := Claims{Identity: "alice", Projects: []string{"proj-alpha"}}
	old := ingestFeedbackEntry(t, svc, "proj-alpha", "docs/policy.md", "timeout = 60")
	current := ingestFeedbackEntry(t, svc, "proj-alpha", "docs/policy.md", "timeout = 120")

	oldRow, err := svc.store.GetEntryByID(old.ID)
	if err != nil || oldRow == nil {
		t.Fatalf("get superseded entry: %+v err=%v", oldRow, err)
	}
	if oldRow.Status != model.StatusHistorical {
		t.Fatalf("re-ingest must demote the old entry to historical: %+v", oldRow)
	}
	oldRef := anchor.MakeRef(oldRow.Path, oldRow.Section, oldRow.BlockIdx)
	currentRef := anchor.MakeRef(current.Path, current.Section, current.BlockIdx)
	if oldRef != currentRef {
		t.Fatalf("supersede must keep the anchor ref: old=%s current=%s", oldRef, currentRef)
	}

	// 1) entry_id 指向已被 supersede 的条目 → 允许入链，但投影为 STALE_BINDING。
	resp, err := svc.Feedback(context.Background(), claims, model.FeedbackRequest{
		TraceID: "trace-superseded", Type: fb.TypeUp, Content: "stale feedback",
		FeedbackScope: "project:proj-alpha", EntityID: "entity-timeout",
		IdempotencyKey: "superseded-key",
		TargetRefs: []model.FeedbackTargetRef{{
			Ref: oldRef, EntryID: oldRow.ID, ContentHash: oldRow.ContentHash,
			EntryVersion: oldRow.Version, Scope: oldRow.Scope, ProjectID: oldRow.ProjectID,
		}},
	})
	if err != nil {
		t.Fatalf("a superseded entry must be admitted, not rejected: %v", err)
	}
	if resp.Applied {
		t.Fatalf("a superseded entry must not be applied: %+v", resp)
	}
	if len(resp.ReasonCodes) != 1 || resp.ReasonCodes[0] != fb.ReasonStaleBinding {
		t.Fatalf("a superseded entry must be disclosed as STALE_BINDING: %+v", resp)
	}

	// 2) 与解析结果矛盾的 hint（entry_id 指向旧条目但 hash 是新条目的）→ 409。
	_, err = svc.Feedback(context.Background(), claims, model.FeedbackRequest{
		TraceID: "trace-conflict", Type: fb.TypeUp, Content: "conflicting hint",
		FeedbackScope: "project:proj-alpha", EntityID: "entity-timeout",
		IdempotencyKey: "conflict-key",
		TargetRefs: []model.FeedbackTargetRef{{
			Ref: oldRef, EntryID: oldRow.ID, ContentHash: current.ContentHash,
			EntryVersion: oldRow.Version, Scope: oldRow.Scope, ProjectID: oldRow.ProjectID,
		}},
	})
	if err == nil {
		t.Fatal("a hint that contradicts the resolved entry must be rejected")
	}
	apiErr, ok := err.(*apiError)
	if !ok || apiErr.code != "conflict" {
		t.Fatalf("a contradicting hint must be a 409 conflict, got %v", err)
	}

	// 3) 生产解析结果与共享 resolver 逐字一致（benchmark 用的是同一个函数）。
	candidates := feedbackCandidatesFromStore(t, svc)
	resolved, err := fb.ResolveTarget(candidates, "project:proj-alpha", fb.TargetRequest{
		Ref: oldRef, Doc: oldRow.Path, EntryID: oldRow.ID,
		ContentHash: oldRow.ContentHash, EntryVersion: oldRow.Version,
		Scope: oldRow.Scope, ProjectID: oldRow.ProjectID, Type: fb.TypeUp,
	})
	if err != nil {
		t.Fatalf("shared resolver must admit the superseded entry: %v", err)
	}
	if resolved.EntryID != oldRow.ID || resolved.ContentHash != oldRow.ContentHash ||
		resolved.EntryVersion != oldRow.Version || resolved.Ref != oldRef {
		t.Fatalf("shared resolver must bind the snapshot of the entry identified by entry_id: %+v", resolved)
	}
	// 4) 没有 entry_id 时，ref 解析到当前生效条目（不是历史条目）。
	current2, err := fb.ResolveTarget(candidates, "project:proj-alpha", fb.TargetRequest{
		Ref: oldRef, Doc: current.Path, Type: fb.TypeUp,
	})
	if err != nil {
		t.Fatalf("shared resolver must resolve the current entry by ref: %v", err)
	}
	if current2.EntryID != current.ID || current2.EntryVersion != current.Version {
		t.Fatalf("ref resolution must pick the current entry: %+v", current2)
	}
}

// TestFeedbackTargetResolutionForbiddenMatchesScenario 覆盖跨 scope 的拒绝口径：
// 生产返回 403，benchmark 归类为 CROSS_SCOPE（同一套分类）。
func TestFeedbackTargetResolutionForbiddenMatchesScenario(t *testing.T) {
	svc := newFeedbackTestService(t)
	claims := Claims{Identity: "alice", Projects: []string{"proj-alpha"}}
	alpha := ingestFeedbackEntry(t, svc, "proj-alpha", "alpha.md", "规则: 超时 = 60 秒")
	beta := ingestFeedbackEntry(t, svc, "proj-beta", "beta.md", "规则: 超时 = 30 秒")

	req := model.FeedbackRequest{
		TraceID: "trace-cross-scope", Type: fb.TypeUp, Content: "cross scope",
		FeedbackScope: "project:proj-alpha", EntityID: "entity-timeout",
		IdempotencyKey: "cross-scope-key",
		TargetRefs: []model.FeedbackTargetRef{{
			Ref: anchor.MakeRef(beta.Path, beta.Section, beta.BlockIdx), EntryID: beta.ID,
			ContentHash: beta.ContentHash, EntryVersion: beta.Version,
			Scope: beta.Scope, ProjectID: beta.ProjectID,
		}},
	}
	_, err := svc.Feedback(context.Background(), claims, req)
	if err == nil {
		t.Fatal("a cross-scope target must be rejected")
	}
	apiErr, ok := err.(*apiError)
	if !ok || apiErr.code != "forbidden" {
		t.Fatalf("a cross-scope target must be a 403, got %v", err)
	}

	// 同一个输入在共享 resolver 里必须归类为 forbidden（benchmark → CROSS_SCOPE）。
	candidates := feedbackCandidatesFromStore(t, svc)
	_, resolveErr := fb.ResolveTarget(candidates, "project:proj-alpha", fb.TargetRequest{
		Ref: anchor.MakeRef(beta.Path, beta.Section, beta.BlockIdx), EntryID: beta.ID,
		ContentHash: beta.ContentHash, EntryVersion: beta.Version,
		Scope: beta.Scope, ProjectID: beta.ProjectID, Type: fb.TypeUp,
	})
	if fb.TargetResolveKindOf(resolveErr) != fb.TargetResolveForbidden {
		t.Fatalf("cross-scope resolution must be forbidden, got %v (%s)", resolveErr, fb.TargetResolveKindOf(resolveErr))
	}
	if !strings.Contains(resolveErr.Error(), "scope") {
		t.Fatalf("cross-scope resolution must name the scope: %v", resolveErr)
	}
	_ = alpha
}
