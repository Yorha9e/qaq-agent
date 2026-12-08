package feedback

import (
	"strings"
	"testing"
)

// resolverGateCandidates 是跨租户闸门测试用的候选集合：同一个 ref 在两个
// scope 里各有一个条目，另外还有一个「只有 entry_id 才知道」的外部条目。
func resolverGateCandidates() []EntryCandidate {
	return []EntryCandidate{
		{
			EntryID: "e_alpha", ContentHash: "hash_alpha", EntryVersion: 1,
			Scope: "project:proj-alpha", ProjectID: "proj-alpha",
			Ref: "docs/alpha.md#S~0", Doc: "docs/alpha.md", Status: EntryStatusActive,
		},
		{
			EntryID: "e_beta", ContentHash: "hash_beta", EntryVersion: 1,
			Scope: "project:proj-beta", ProjectID: "proj-beta",
			Ref: "docs/beta.md#S~0", Doc: "docs/beta.md", Status: EntryStatusActive,
		},
		{
			EntryID: "e_other", ContentHash: "hash_other", EntryVersion: 3,
			Scope: "project:proj-other", ProjectID: "proj-other",
			Ref: "docs/other.md#S~0", Doc: "docs/other.md", Status: EntryStatusActive,
		},
	}
}

// TestResolveTargetCrossTenantGates 覆盖复审 R1：共享 resolver 的跨租户闸门。
//
// 每一种越权入口都必须被拒绝（forbidden），不得因为「调用方没带 hint」就
// 放行：
//
//  1. chosen.Scope != feedback_scope；
//  2. ref 存在于别的 scope（调用方却在自己的 scope 里引用它）；
//  3. ProjectID hint 与 feedback_scope 推导出的 project 不一致；
//  4. 只给外部 entry_id、不带任何 hint —— 仍然必须 forbidden。
func TestResolveTargetCrossTenantGates(t *testing.T) {
	candidates := resolverGateCandidates()
	cases := []struct {
		name    string
		req     TargetRequest
		wantMsg string
	}{
		{
			name: "chosen scope differs",
			req: TargetRequest{
				EntryID: "e_other", Type: TypeUp,
			},
			wantMsg: "target scope project:proj-other does not match feedback_scope project:proj-alpha",
		},
		{
			name: "ref belongs to another scope",
			req: TargetRequest{
				Ref: "docs/beta.md#S~0", Type: TypeUp,
			},
			wantMsg: "target ref docs/beta.md#S~0 is not visible in scope project:proj-alpha",
		},
		{
			name: "project hint disagrees with the feedback scope",
			req: TargetRequest{
				Ref: "docs/alpha.md#S~0", EntryID: "e_alpha", ProjectID: "proj-beta", Type: TypeUp,
			},
			wantMsg: "target project_id proj-beta does not match feedback_scope project:proj-alpha",
		},
		{
			name: "scope hint disagrees with the feedback scope",
			req: TargetRequest{
				Ref: "docs/alpha.md#S~0", EntryID: "e_alpha", Scope: "project:proj-beta", Type: TypeUp,
			},
			wantMsg: "target scope project:proj-beta does not match feedback_scope project:proj-alpha",
		},
		{
			name: "external entry id without any hint",
			req: TargetRequest{
				EntryID: "e_other", Type: TypeUp,
			},
			wantMsg: "target scope project:proj-other does not match feedback_scope project:proj-alpha",
		},
		{
			name: "external entry id with a matching ref hint",
			req: TargetRequest{
				Ref: "docs/other.md#S~0", EntryID: "e_other", Type: TypeUp,
			},
			wantMsg: "target scope project:proj-other does not match feedback_scope project:proj-alpha",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			target, err := ResolveTarget(candidates, "project:proj-alpha", tc.req)
			if err == nil {
				t.Fatalf("the cross-tenant target must be rejected, got %+v", target)
			}
			if kind := TargetResolveKindOf(err); kind != TargetResolveForbidden {
				t.Fatalf("the cross-tenant target must be forbidden, got %q (%v)", kind, err)
			}
			if !strings.Contains(err.Error(), tc.wantMsg) {
				t.Fatalf("the rejection must name the reason: want %q got %q", tc.wantMsg, err.Error())
			}
		})
	}
}

// TestResolveTargetCrossTenantGatesAreNotHintDependent 覆盖复审 R1 的另一半：
// 闸门不能依赖调用方是否带 hint —— 同一个越权目标，带 hint 与不带 hint
// 必须得到同一个 forbidden 结论。
func TestResolveTargetCrossTenantGatesAreNotHintDependent(t *testing.T) {
	candidates := resolverGateCandidates()
	withHints := TargetRequest{
		Ref: "docs/other.md#S~0", EntryID: "e_other", ContentHash: "hash_other",
		EntryVersion: 3, Scope: "project:proj-other", ProjectID: "proj-other", Type: TypeUp,
	}
	withoutHints := TargetRequest{EntryID: "e_other", Type: TypeUp}
	for _, req := range []TargetRequest{withHints, withoutHints} {
		_, err := ResolveTarget(candidates, "project:proj-alpha", req)
		if err == nil {
			t.Fatalf("the external target must be rejected: %+v", req)
		}
		if kind := TargetResolveKindOf(err); kind != TargetResolveForbidden {
			t.Fatalf("the external target must be forbidden, got %q (%v)", kind, err)
		}
	}
}

// TestResolveTargetVisibilityPredicate 覆盖复审 R2：resolver 必须执行调用方的
// 可见性谓词（claims CanSee）。谓词拒绝时必须是 forbidden，而不是放行。
func TestResolveTargetVisibilityPredicate(t *testing.T) {
	candidates := resolverGateCandidates()
	_, err := ResolveTarget(candidates, "project:proj-alpha", TargetRequest{
		Ref: "docs/alpha.md#S~0", EntryID: "e_alpha", Type: TypeUp,
		CanSee: func(scope, projectID string) bool { return false },
	})
	if err == nil {
		t.Fatal("an invisible target must be rejected")
	}
	if kind := TargetResolveKindOf(err); kind != TargetResolveForbidden {
		t.Fatalf("an invisible target must be forbidden, got %q (%v)", kind, err)
	}
	if !strings.Contains(err.Error(), "not visible to the caller") {
		t.Fatalf("the rejection must name the visibility predicate: %v", err)
	}

	// 谓词放行时不得改变解析结果。
	target, err := ResolveTarget(candidates, "project:proj-alpha", TargetRequest{
		Ref: "docs/alpha.md#S~0", EntryID: "e_alpha", Type: TypeUp,
		CanSee: func(scope, projectID string) bool {
			return scope == "project:proj-alpha" && projectID == "proj-alpha"
		},
	})
	if err != nil {
		t.Fatalf("a visible target must resolve: %v", err)
	}
	if target.EntryID != "e_alpha" || target.Scope != "project:proj-alpha" || target.ProjectID != "proj-alpha" {
		t.Fatalf("the visible target must resolve to the entry snapshot: %+v", target)
	}
}

// TestResolveTargetEntryVersionConflict 覆盖 P3：entry_version hint 与解析结果
// 矛盾时必须是冲突（不是 not found、也不是静默接受）。
func TestResolveTargetEntryVersionConflict(t *testing.T) {
	candidates := resolverGateCandidates()
	_, err := ResolveTarget(candidates, "project:proj-alpha", TargetRequest{
		Ref: "docs/alpha.md#S~0", EntryID: "e_alpha", EntryVersion: 2, Type: TypeUp,
	})
	if err == nil {
		t.Fatal("a contradicting entry_version must be rejected")
	}
	if kind := TargetResolveKindOf(err); kind != TargetResolveConflict {
		t.Fatalf("a contradicting entry_version must be a conflict, got %q (%v)", kind, err)
	}
	if !strings.Contains(err.Error(), "entry_version") {
		t.Fatalf("the conflict must name the entry_version: %v", err)
	}
}

// TestResolveTargetRefConflict 覆盖 P3：ref hint 与 entry_id 指向的条目快照
// 矛盾时必须是冲突。
func TestResolveTargetRefConflict(t *testing.T) {
	candidates := resolverGateCandidates()
	_, err := ResolveTarget(candidates, "project:proj-alpha", TargetRequest{
		Ref: "docs/beta.md#S~0", EntryID: "e_alpha", Type: TypeUp,
	})
	if err == nil {
		t.Fatal("a contradicting ref must be rejected")
	}
	if kind := TargetResolveKindOf(err); kind != TargetResolveConflict {
		t.Fatalf("a contradicting ref must be a conflict, got %q (%v)", kind, err)
	}
	if !strings.Contains(err.Error(), "target ref does not match entry snapshot") {
		t.Fatalf("the conflict must name the ref: %v", err)
	}
}

// TestResolveTargetEntryIDNotFound 覆盖 P3：非 gap 的 entry_id 不存在时必须
// not found（gap 仍然允许引用不存在的 ref）。
func TestResolveTargetEntryIDNotFound(t *testing.T) {
	candidates := resolverGateCandidates()
	_, err := ResolveTarget(candidates, "project:proj-alpha", TargetRequest{
		EntryID: "e_missing", Type: TypeUp,
	})
	if err == nil {
		t.Fatal("a missing entry_id must be rejected for a non-gap feedback")
	}
	if kind := TargetResolveKindOf(err); kind != TargetResolveNotFound {
		t.Fatalf("a missing entry_id must be not found, got %q (%v)", kind, err)
	}
	if !strings.Contains(err.Error(), "entry_id not found") {
		t.Fatalf("the rejection must name the missing entry: %v", err)
	}

	// gap 允许引用不存在的 ref（只登记缺口）。
	target, err := ResolveTarget(candidates, "project:proj-alpha", TargetRequest{
		Ref: "docs/missing.md#S~0", Doc: "docs/missing.md", Type: TypeGap,
	})
	if err != nil {
		t.Fatalf("a gap may reference a missing ref: %v", err)
	}
	if target.EntryID != "" || target.Ref != "docs/missing.md#S~0" || target.Scope != "project:proj-alpha" {
		t.Fatalf("the gap target must stay audit-only: %+v", target)
	}
}

// TestResolveTargetCandidateTieBreak 覆盖 P3：候选排序（candidateBetter）
// 必须是确定性的：状态优先，其次版本更高，最后 entry_id 更小。
func TestResolveTargetCandidateTieBreak(t *testing.T) {
	ref := "docs/tie.md#S~0"
	scope := "project:proj-alpha"
	base := EntryCandidate{
		ContentHash: "hash", EntryVersion: 1, Scope: scope, ProjectID: "proj-alpha",
		Ref: ref, Doc: "docs/tie.md", Status: EntryStatusActive,
	}
	cases := []struct {
		name     string
		first    EntryCandidate
		second   EntryCandidate
		wantID   string
		wantSame bool
	}{
		{
			name:   "active wins over pending",
			first:  EntryCandidate{EntryID: "e_pending", ContentHash: "hash", EntryVersion: 9, Scope: scope, ProjectID: "proj-alpha", Ref: ref, Status: EntryStatusPending},
			second: EntryCandidate{EntryID: "e_active", ContentHash: "hash", EntryVersion: 1, Scope: scope, ProjectID: "proj-alpha", Ref: ref, Status: EntryStatusActive},
			wantID: "e_active",
		},
		{
			name:   "active wins over historical",
			first:  EntryCandidate{EntryID: "e_hist", ContentHash: "hash", EntryVersion: 9, Scope: scope, ProjectID: "proj-alpha", Ref: ref, Status: EntryStatusHistorical},
			second: EntryCandidate{EntryID: "e_active", ContentHash: "hash", EntryVersion: 1, Scope: scope, ProjectID: "proj-alpha", Ref: ref, Status: EntryStatusActive},
			wantID: "e_active",
		},
		{
			name:   "higher version wins inside the same status",
			first:  EntryCandidate{EntryID: "e_v1", ContentHash: "hash", EntryVersion: 1, Scope: scope, ProjectID: "proj-alpha", Ref: ref, Status: EntryStatusActive},
			second: EntryCandidate{EntryID: "e_v2", ContentHash: "hash", EntryVersion: 2, Scope: scope, ProjectID: "proj-alpha", Ref: ref, Status: EntryStatusActive},
			wantID: "e_v2",
		},
		{
			name:   "lower entry id wins on a full tie",
			first:  EntryCandidate{EntryID: "e_b", ContentHash: "hash", EntryVersion: 1, Scope: scope, ProjectID: "proj-alpha", Ref: ref, Status: EntryStatusActive},
			second: EntryCandidate{EntryID: "e_a", ContentHash: "hash", EntryVersion: 1, Scope: scope, ProjectID: "proj-alpha", Ref: ref, Status: EntryStatusActive},
			wantID: "e_a",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			candidates := []EntryCandidate{tc.first, tc.second}
			target, err := ResolveTarget(candidates, scope, TargetRequest{Ref: ref, Type: TypeUp})
			if err != nil {
				t.Fatalf("resolve: %v", err)
			}
			if target.EntryID != tc.wantID {
				t.Fatalf("the deterministic winner must be %s, got %s", tc.wantID, target.EntryID)
			}
			// 候选顺序不得影响结果（折叠必须与输入顺序无关）。
			reversed := []EntryCandidate{tc.second, tc.first}
			other, err := ResolveTarget(reversed, scope, TargetRequest{Ref: ref, Type: TypeUp})
			if err != nil {
				t.Fatalf("resolve reversed: %v", err)
			}
			if other.EntryID != target.EntryID {
				t.Fatalf("the winner must not depend on the candidate order: %s vs %s", other.EntryID, target.EntryID)
			}
			// candidateBetter 本身必须与 BuildBindings 的口径一致。
			if !candidateBetter(&tc.second, &tc.first) {
				t.Fatalf("candidateBetter must prefer %s over %s", tc.second.EntryID, tc.first.EntryID)
			}
		})
	}
	// 完全相同的候选（entry_id 也相同）不得 panic，且结果稳定。
	same := base
	same.EntryID = "e_same"
	target, err := ResolveTarget([]EntryCandidate{same, same}, scope, TargetRequest{Ref: ref, Type: TypeUp})
	if err != nil {
		t.Fatalf("identical candidates must resolve: %v", err)
	}
	if target.EntryID != "e_same" {
		t.Fatalf("identical candidates must resolve to the entry: %+v", target)
	}
}
