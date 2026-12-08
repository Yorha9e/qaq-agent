package prompt

import (
	"reflect"
	"strings"
	"testing"
)

func TestL4BaselineBytesAndCompatibilityEntriesUnchanged(t *testing.T) {
	evidence := []Evidence{
		{SourceRef: "alpha/rules.md#规则~0", Status: "active", SourceType: "project_doc", Text: "项目规则。", ProjectID: "proj-alpha", Conflict: true},
		{SourceRef: "notes/old.md#~1", Status: "historical", SourceType: "meeting", Text: "旧结论。"},
	}
	want := `[证据包] 共 2 条（SourceRef｜状态｜来源｜正文）
1. alpha/rules.md#规则~0 | 当前生效 | project_doc | 项目规则。
2. notes/old.md#~1 | ⚠️历史结论 | meeting | 旧结论。`
	for _, format := range []string{L4FormatBaseline, ""} {
		if got := GenL4WithFormat(evidence, format); got != want {
			t.Fatalf("baseline L4 字节变化: format=%q\n=== got ===\n%s\n=== want ===\n%s", format, got, want)
		}
	}
	if got := GenL4(evidence); got != want {
		t.Fatalf("GenL4 兼容入口字节变化:\n=== got ===\n%s\n=== want ===\n%s", got, want)
	}

	history := []Turn{{Q: "上轮", A: "回答"}}
	oldSys, oldUser := AssembleGenWithVersion(VersionGen, "Alpha", "proj-alpha", "project:proj-alpha", "问题", "A0", evidence, history, 4)
	newSys, newUser := AssembleGenWithVersionAndL4Format(VersionGen, L4FormatBaseline, "Alpha", "proj-alpha", "project:proj-alpha", "问题", "A0", evidence, history, 4)
	if oldSys != newSys || oldUser != newUser {
		t.Fatal("AssembleGenWithVersion 必须与显式 baseline 新入口逐字一致")
	}
}

func TestL4MetaHeaderAndMetaRoleExactRendering(t *testing.T) {
	evidence := []Evidence{
		{SourceRef: "alpha/rules.md#规则~0", Status: "active", SourceType: "project_doc", Text: "项目规则。"},
		{SourceRef: "beta/old.md#~1", Status: "historical", SourceType: "meeting", Text: "旧结论。", ProjectID: "proj-beta", Conflict: true},
	}
	wantHeader := `[证据包] 共 2 条（SourceRef｜状态｜来源｜正文）
1. SourceRef: alpha/rules.md#规则~0
   status: 当前生效 | source_type: project_doc | project_id: - | conflict: false
   项目规则。
2. SourceRef: beta/old.md#~1
   status: ⚠️历史结论 | source_type: meeting | project_id: proj-beta | conflict: true
   旧结论。`
	if got := GenL4WithFormat(evidence, L4FormatMetaHeader); got != wantHeader {
		t.Fatalf("meta_header 精确渲染不一致:\n=== got ===\n%s\n=== want ===\n%s", got, wantHeader)
	}

	wantRole := `[证据包] 共 2 条（SourceRef｜状态｜来源｜正文）
1. SourceRef: alpha/rules.md#规则~0
   role: CURRENT | status: 当前生效 | source_type: project_doc | project_id: - | conflict: false
   项目规则。
2. SourceRef: beta/old.md#~1
   role: CONFLICT_SIDE | status: ⚠️历史结论 | source_type: meeting | project_id: proj-beta | conflict: true
   旧结论。`
	if got := GenL4WithFormat(evidence, L4FormatMetaRole); got != wantRole {
		t.Fatalf("meta_role 精确渲染不一致:\n=== got ===\n%s\n=== want ===\n%s", got, wantRole)
	}
}

func TestEvidenceRolePriority(t *testing.T) {
	cases := []struct {
		name     string
		evidence Evidence
		want     string
	}{
		{name: "conflict before active", evidence: Evidence{Status: "active", Conflict: true}, want: "CONFLICT_SIDE"},
		{name: "conflict before historical", evidence: Evidence{Status: "historical", Conflict: true}, want: "CONFLICT_SIDE"},
		{name: "active", evidence: Evidence{Status: "active"}, want: "CURRENT"},
		{name: "historical", evidence: Evidence{Status: "historical"}, want: "HISTORICAL"},
		{name: "deprecated", evidence: Evidence{Status: "deprecated"}, want: "HISTORICAL"},
		{name: "pending", evidence: Evidence{Status: "pending"}, want: "BACKGROUND"},
		{name: "unknown", evidence: Evidence{Status: "unknown"}, want: "BACKGROUND"},
		{name: "empty", evidence: Evidence{}, want: "BACKGROUND"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := EvidenceRole(tc.evidence); got != tc.want {
				t.Fatalf("EvidenceRole(%+v)=%q, want %q", tc.evidence, got, tc.want)
			}
		})
	}
}

func TestL4FormatValidationAndFailClosed(t *testing.T) {
	for _, format := range []string{L4FormatBaseline, L4FormatMetaHeader, L4FormatMetaRole} {
		if !ValidL4Format(format) {
			t.Fatalf("合法 L4 格式 %q 被拒绝", format)
		}
	}
	for _, format := range []string{"", "META_HEADER", " meta_header ", "meta"} {
		if ValidL4Format(format) {
			t.Fatalf("非法 L4 格式 %q 被接受", format)
		}
	}
	evidence := []Evidence{{SourceRef: "r.md#~0", Status: "active", SourceType: "project_doc", Text: "规则"}}
	if got := GenL4WithFormat(evidence, "invalid"); got != "" {
		t.Fatalf("非法 L4 格式必须 fail-closed，得 %q", got)
	}
	if sys, user := AssembleGenWithVersionAndL4Format(VersionGen, "invalid", "项目", "p", "project:p", "问题", "A0", evidence, nil, 0); sys != "" || user != "" {
		t.Fatalf("非法 L4 格式装配必须 fail-closed，得 system=%q user=%q", sys, user)
	}
}

func TestL4FormatsChangeOnlyL4AndPreserveSourceRefOrder(t *testing.T) {
	evidence := []Evidence{
		{SourceRef: "dup.md#~0", Status: "active", SourceType: "project_doc", Text: "第一版", ProjectID: "p", Fuse: 0.9, OriginalIndex: 0},
		{SourceRef: "dup.md#~0", Status: "historical", SourceType: "meeting", Text: "旧版", ProjectID: "p", Fuse: 0.8, OriginalIndex: 1},
		{SourceRef: "other.md#~0", Status: "pending", SourceType: "chat", Text: "待确认", Fuse: 0.7, OriginalIndex: 2},
	}
	before := append([]Evidence(nil), evidence...)
	formats := []string{L4FormatBaseline, L4FormatMetaHeader, L4FormatMetaRole}
	wantRefs := []string{"dup.md#~0", "dup.md#~0", "other.md#~0"}
	for _, format := range formats {
		rendered := GenL4WithFormat(evidence, format)
		if got := renderedSourceRefs(rendered); !reflect.DeepEqual(got, wantRefs) {
			t.Fatalf("%s SourceRef 顺序/多重集变化: got=%v want=%v", format, got, wantRefs)
		}
	}
	if !reflect.DeepEqual(evidence, before) {
		t.Fatal("L4 渲染不得修改输入证据")
	}

	history := []Turn{{Q: "上轮", A: "回答"}}
	for _, version := range []string{VersionGen, VersionGenV3, VersionGenV4} {
		var baselineSystem, baselineNormalized string
		for i, format := range formats {
			system, user := AssembleGenWithVersionAndL4Format(version, format, "项目", "p", "project:p", "问题", "A0", evidence, history, 4)
			l4 := GenL4WithFormat(evidence, format)
			normalized := strings.Replace(user, l4, "<L4>", 1)
			if i == 0 {
				baselineSystem, baselineNormalized = system, normalized
				continue
			}
			if system != baselineSystem || normalized != baselineNormalized {
				t.Fatalf("%s/%s 改变了 L4 之外字节", version, format)
			}
		}
	}
}

func TestFillIsSinglePassAndDeterministic(t *testing.T) {
	if got := fill("{a}|{b}", map[string]string{"a": "{b}", "b": "B"}); got != "{b}|B" {
		t.Fatalf("fill 不得二次替换插入值: %q", got)
	}
	evidence := []Evidence{{
		SourceRef: "r.md#~0", Status: "active", SourceType: "formal",
		Text: "占位 {status} / {text} / {source_ref}",
	}}
	want := `[证据包] 共 1 条（SourceRef｜状态｜来源｜正文）
1. r.md#~0 | 当前生效 | formal | 占位 {status} / {text} / {source_ref}`
	for i := 0; i < 1000; i++ {
		if got := GenL4WithFormat(evidence, L4FormatBaseline); got != want {
			t.Fatalf("第 %d 次 baseline 渲染不稳定或二次替换:\n=== got ===\n%s\n=== want ===\n%s", i, got, want)
		}
	}
}

func renderedSourceRefs(rendered string) []string {
	var refs []string
	for _, line := range strings.Split(rendered, "\n") {
		_, rest, ok := strings.Cut(line, ". ")
		if !ok || rest == "" || line[0] < '0' || line[0] > '9' {
			continue
		}
		if strings.HasPrefix(rest, "SourceRef: ") {
			refs = append(refs, strings.TrimPrefix(rest, "SourceRef: "))
			continue
		}
		ref, _, ok := strings.Cut(rest, " | ")
		if ok {
			refs = append(refs, ref)
		}
	}
	return refs
}
