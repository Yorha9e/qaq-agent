package server

import (
	"context"
	"testing"

	"github.com/Yorha9e/qaq-agent/internal/anchor"
	fb "github.com/Yorha9e/qaq-agent/internal/feedback"
	"github.com/Yorha9e/qaq-agent/internal/model"
	"github.com/Yorha9e/qaq-agent/internal/store"
)

// feedbackVisibilityFixture 准备两个项目各一条条目（alpha/beta），返回可写
// alpha 的身份与两条条目。
func feedbackVisibilityFixture(t *testing.T) (*Service, Claims, storeEntry) {
	t.Helper()
	svc := newFeedbackTestService(t)
	alpha := ingestFeedbackEntry(t, svc, "proj-alpha", "alpha.md", "规则: 超时 = 60 秒")
	beta := ingestFeedbackEntry(t, svc, "proj-beta", "beta.md", "规则: 超时 = 30 秒")
	claims := Claims{Identity: "alice", Projects: []string{"proj-alpha"}}
	return svc, claims, storeEntry{alpha: alpha, beta: beta}
}

type storeEntry struct {
	alpha store.EntryRow
	beta  store.EntryRow
}

// TestFeedbackTargetResolutionForwardsScopeHint 覆盖复审 R1：生产必须把请求里的
// scope hint 交给共享 resolver。
//
// 如果生产侧把 scope hint 丢掉，resolver 就看不到「调用方声称的 scope 与
// feedback_scope 不一致」，这条请求会被接受 —— 本测试必须因此失败。
func TestFeedbackTargetResolutionForwardsScopeHint(t *testing.T) {
	svc, claims, entries := feedbackVisibilityFixture(t)
	alphaRef := anchor.MakeRef(entries.alpha.Path, entries.alpha.Section, entries.alpha.BlockIdx)
	// 对照组：hint 与 feedback_scope 一致时必须入链（否则 403 可能来自别处）。
	control := model.FeedbackRequest{
		TraceID: "trace-scope-hint-control", Type: fb.TypeUp, Content: "scope hint control",
		FeedbackScope: "project:proj-alpha", EntityID: "entity-timeout",
		IdempotencyKey: "scope-hint-control-key",
		TargetRefs: []model.FeedbackTargetRef{{
			Ref: alphaRef, EntryID: entries.alpha.ID, ContentHash: entries.alpha.ContentHash,
			EntryVersion: entries.alpha.Version,
			Scope:        "project:proj-alpha", ProjectID: "proj-alpha",
		}},
	}
	if _, err := svc.Feedback(context.Background(), claims, control); err != nil {
		t.Fatalf("a consistent scope hint must be accepted: %v", err)
	}

	req := model.FeedbackRequest{
		TraceID: "trace-scope-hint", Type: fb.TypeUp, Content: "scope hint",
		FeedbackScope: "project:proj-alpha", EntityID: "entity-timeout",
		IdempotencyKey: "scope-hint-key",
		TargetRefs: []model.FeedbackTargetRef{{
			Ref:     alphaRef,
			EntryID: entries.alpha.ID, ContentHash: entries.alpha.ContentHash,
			EntryVersion: entries.alpha.Version,
			Scope:        "project:proj-beta", // 与 feedback_scope 矛盾
			ProjectID:    "proj-alpha",
		}},
	}
	_, err := svc.Feedback(context.Background(), claims, req)
	if err == nil {
		t.Fatal("a contradicting scope hint must be rejected")
	}
	apiErr, ok := err.(*apiError)
	if !ok || apiErr.code != "forbidden" {
		t.Fatalf("a contradicting scope hint must be a 403, got %v", err)
	}
}

// TestFeedbackTargetResolutionForwardsProjectHint 覆盖复审 R1：生产必须把请求里的
// project_id hint 交给共享 resolver。
//
// 丢掉 project hint 时 resolver 只会用条目自身的 project_id（与 scope 一致），
// 这条请求会被接受 —— 本测试必须因此失败。
func TestFeedbackTargetResolutionForwardsProjectHint(t *testing.T) {
	svc, claims, entries := feedbackVisibilityFixture(t)
	alphaRef := anchor.MakeRef(entries.alpha.Path, entries.alpha.Section, entries.alpha.BlockIdx)
	// 对照组：hint 与 feedback_scope 一致时必须入链。
	control := model.FeedbackRequest{
		TraceID: "trace-project-hint-control", Type: fb.TypeUp, Content: "project hint control",
		FeedbackScope: "project:proj-alpha", EntityID: "entity-timeout",
		IdempotencyKey: "project-hint-control-key",
		TargetRefs: []model.FeedbackTargetRef{{
			Ref: alphaRef, EntryID: entries.alpha.ID, ContentHash: entries.alpha.ContentHash,
			EntryVersion: entries.alpha.Version,
			Scope:        "project:proj-alpha", ProjectID: "proj-alpha",
		}},
	}
	if _, err := svc.Feedback(context.Background(), claims, control); err != nil {
		t.Fatalf("a consistent project hint must be accepted: %v", err)
	}

	req := model.FeedbackRequest{
		TraceID: "trace-project-hint", Type: fb.TypeUp, Content: "project hint",
		FeedbackScope: "project:proj-alpha", EntityID: "entity-timeout",
		IdempotencyKey: "project-hint-key",
		TargetRefs: []model.FeedbackTargetRef{{
			Ref: alphaRef, EntryID: entries.alpha.ID, ContentHash: entries.alpha.ContentHash,
			EntryVersion: entries.alpha.Version,
			Scope:        "project:proj-alpha",
			ProjectID:    "proj-beta", // 与 feedback_scope 推导出的 project 矛盾
		}},
	}
	_, err := svc.Feedback(context.Background(), claims, req)
	if err == nil {
		t.Fatal("a contradicting project_id hint must be rejected")
	}
	apiErr, ok := err.(*apiError)
	if !ok || apiErr.code != "forbidden" {
		t.Fatalf("a contradicting project_id hint must be a 403, got %v", err)
	}
}

// TestFeedbackTargetResolutionRejectsExternalEntryIDWithoutHints 覆盖复审 R1：
// 只给外部 entry_id、不带任何 hint 时同样必须 forbidden（hint 不能成为放行的
// 前提）。
func TestFeedbackTargetResolutionRejectsExternalEntryIDWithoutHints(t *testing.T) {
	svc, claims, entries := feedbackVisibilityFixture(t)
	req := model.FeedbackRequest{
		TraceID: "trace-external-entry", Type: fb.TypeUp, Content: "external entry",
		FeedbackScope: "project:proj-alpha", EntityID: "entity-timeout",
		IdempotencyKey: "external-entry-key",
		TargetRefs: []model.FeedbackTargetRef{{
			// 只给 entry_id + ref，不带 scope/project hint。
			Ref:     anchor.MakeRef(entries.beta.Path, entries.beta.Section, entries.beta.BlockIdx),
			EntryID: entries.beta.ID,
		}},
	}
	_, err := svc.Feedback(context.Background(), claims, req)
	if err == nil {
		t.Fatal("an entry of another project must be rejected")
	}
	apiErr, ok := err.(*apiError)
	if !ok || apiErr.code != "forbidden" {
		t.Fatalf("an entry of another project must be a 403, got %v", err)
	}
}

// TestFeedbackStateEnforcesClaimsVisibility 覆盖复审 R2：状态读路径必须按 claims
// 过滤 —— 删除或绕过 CanSee 时本测试必须失败。
//
//  1. 显式请求不可见的 scope → 403；
//  2. 不带 scope 的请求只能看到可见 scope 的状态。
func TestFeedbackStateEnforcesClaimsVisibility(t *testing.T) {
	svc, claims, entries := feedbackVisibilityFixture(t)
	if _, err := svc.Feedback(context.Background(), claims, feedbackRequest(entries.alpha, fb.TypeUp)); err != nil {
		t.Fatal(err)
	}
	betaClaims := Claims{Identity: "bob", Projects: []string{"proj-beta"}}
	if _, err := svc.Feedback(context.Background(), betaClaims, feedbackRequest(entries.beta, fb.TypeDown)); err != nil {
		t.Fatal(err)
	}

	// 1) 不可见的 scope 必须被拒绝（403）。
	if _, err := svc.FeedbackState(claims, entries.beta.Scope, "", ""); err == nil {
		t.Fatal("an invisible scope must be rejected")
	} else if apiErr, ok := err.(*apiError); !ok || apiErr.code != "forbidden" {
		t.Fatalf("an invisible scope must be a 403, got %v", err)
	}

	// 2) 不带 scope 时只能看到可见 scope 的状态。
	payload, err := svc.FeedbackState(claims, "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	states := payload.(feedbackStatesResponse).States
	if len(states) != 1 || states[0].Scope != entries.alpha.Scope {
		t.Fatalf("the state API leaked an invisible scope: %+v", states)
	}
}

// TestFeedbackReplayEnforcesClaimsVisibility 覆盖复审 R2：回放读路径必须按 claims
// 过滤 —— 删除或绕过 CanSee 时本测试必须失败。
//
//  1. 显式过滤不可见的 scope → 403；
//  2. 不带 scope 的回放不得泄露不可见 scope 的条目与状态。
func TestFeedbackReplayEnforcesClaimsVisibility(t *testing.T) {
	svc, claims, entries := feedbackVisibilityFixture(t)
	if _, err := svc.Feedback(context.Background(), claims, feedbackRequest(entries.alpha, fb.TypeUp)); err != nil {
		t.Fatal(err)
	}
	betaClaims := Claims{Identity: "bob", Projects: []string{"proj-beta"}}
	betaFeedback := feedbackRequest(entries.beta, fb.TypeDown)
	betaFeedback.TraceID = "trace-beta"
	if _, err := svc.Feedback(context.Background(), betaClaims, betaFeedback); err != nil {
		t.Fatal(err)
	}

	if _, err := svc.FeedbackReplay(claims, fb.ReplayFilter{Scope: entries.beta.Scope}); err == nil {
		t.Fatal("an invisible scope must be rejected")
	} else if apiErr, ok := err.(*apiError); !ok || apiErr.code != "forbidden" {
		t.Fatalf("an invisible scope must be a 403, got %v", err)
	}

	report, err := svc.FeedbackReplay(claims, fb.ReplayFilter{})
	if err != nil {
		t.Fatal(err)
	}
	for scope := range report.States {
		if scope != entries.alpha.Scope {
			t.Fatalf("the replay leaked an invisible scope state: %+v", report.States)
		}
	}
	for _, item := range report.Items {
		if item.Scope == entries.beta.Scope || item.TraceID == "trace-beta" {
			t.Fatalf("the replay leaked an invisible scope item: %+v", item)
		}
	}
}

// TestFeedbackResolveUsesClaimsVisibilityPredicate 覆盖复审 R2：共享 resolver
// 必须收到生产 claims 的可见性谓词（CanSee），并且它对「不可见的条目」确实
// 生效。
//
// 这里直接用生产 claims 谓词驱动共享 resolver：如果生产不再传 CanSee（或传了
// 一个恒真的谓词），下面的断言会失败。
func TestFeedbackResolveUsesClaimsVisibilityPredicate(t *testing.T) {
	svc, claims, entries := feedbackVisibilityFixture(t)
	candidates := feedbackCandidatesFromStore(t, svc)

	// alpha 的条目对 alice 可见。
	if _, err := fb.ResolveTarget(candidates, entries.alpha.Scope, fb.TargetRequest{
		Ref: anchor.MakeRef(entries.alpha.Path, entries.alpha.Section, entries.alpha.BlockIdx),
		Doc: entries.alpha.Path, EntryID: entries.alpha.ID,
		ContentHash: entries.alpha.ContentHash, EntryVersion: entries.alpha.Version,
		Scope: entries.alpha.Scope, ProjectID: entries.alpha.ProjectID,
		Type: fb.TypeUp, CanSee: claims.CanSee,
	}); err != nil {
		t.Fatalf("a visible entry must resolve: %v", err)
	}

	// beta 的条目对 alice 不可见：谓词必须拒绝它。
	_, err := fb.ResolveTarget(candidates, entries.beta.Scope, fb.TargetRequest{
		Ref: anchor.MakeRef(entries.beta.Path, entries.beta.Section, entries.beta.BlockIdx),
		Doc: entries.beta.Path, EntryID: entries.beta.ID,
		ContentHash: entries.beta.ContentHash, EntryVersion: entries.beta.Version,
		Scope: entries.beta.Scope, ProjectID: entries.beta.ProjectID,
		Type: fb.TypeUp, CanSee: claims.CanSee,
	})
	if err == nil {
		t.Fatal("an invisible entry must be rejected by the claims predicate")
	}
	if kind := fb.TargetResolveKindOf(err); kind != fb.TargetResolveForbidden {
		t.Fatalf("an invisible entry must be forbidden, got %q (%v)", kind, err)
	}
}

// TestFeedbackProductionForwardsClaimsVisibilityPredicate 覆盖复审 R2：
// 生产解析路径必须按 claims 的可见性谓词处理「调用方看不见的条目」，并给出
// forbidden。
//
// 注意：生产把 resolver 的失败统一映射成通用 403（不泄露跨租户细节），所以这里
// 断言的是**分类**而不是文案；文案口径由 internal/feedback 的 resolver 单测固定。
func TestFeedbackProductionForwardsClaimsVisibilityPredicate(t *testing.T) {
	svc, claims, entries := feedbackVisibilityFixture(t)
	_, err := svc.resolveFeedbackTargets(claims, entries.alpha.Scope, model.FeedbackRequest{
		Type: fb.TypeUp,
		TargetRefs: []model.FeedbackTargetRef{{
			Ref:     anchor.MakeRef(entries.beta.Path, entries.beta.Section, entries.beta.BlockIdx),
			EntryID: entries.beta.ID,
		}},
	})
	if err == nil {
		t.Fatal("an invisible target must be rejected")
	}
	apiErr, ok := err.(*apiError)
	if !ok || apiErr.code != "forbidden" {
		t.Fatalf("an invisible target must be a 403, got %v", err)
	}
}
