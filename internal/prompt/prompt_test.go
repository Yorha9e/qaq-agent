package prompt

import (
	"flag"
	"os"
	"strings"
	"testing"
)

// updateGolden 重生成 golden（升版 prompt 后用）：go test ./internal/prompt/ -run Golden -update
var updateGolden = flag.Bool("update", false, "重生成 golden 文件")

// TestGenGolden 锁定 gen-v2 装配结果（当前默认）。改任何 prompt 模板必须升版本号并重跑本 golden。
func TestGenGolden(t *testing.T) {
	ev := []Evidence{
		{SourceRef: "docs/alpha/build.md#构建与发布~0", Status: "active", SourceType: "project_doc", Text: "构建命令为 make build，产物在 dist/。"},
		{SourceRef: "notes/alpha/meeting.txt#~1", Status: "historical", SourceType: "meeting", Text: "旧版用 go build ./... 全量编译。"},
	}
	hist := []Turn{
		{Q: "第一轮问题", A: "第一轮回答"},
		{Q: "第二轮问题", A: "第二轮回答"},
		{Q: "第三轮问题", A: "第三轮回答"},
		{Q: "第四轮问题", A: "第四轮回答"},
		{Q: "第五轮问题", A: "第五轮回答"},
	}
	sys, user := AssembleGen("智能广告平台", "proj-alpha", "project:proj-alpha", "发布流程是什么", "A0", ev, hist, 4)
	got := sys + "\n---USER---\n" + user

	if *updateGolden {
		if err := os.WriteFile("testdata/gen_golden.txt", []byte(got), 0o644); err != nil {
			t.Fatalf("写 golden 失败: %v", err)
		}
		return
	}
	golden, err := os.ReadFile("testdata/gen_golden.txt")
	if err != nil {
		t.Fatalf("读 golden 失败: %v", err)
	}
	if got != string(golden) {
		t.Errorf("gen 装配与 golden 不一致（升版后用 -update 重生成）。\n=== got ===\n%s\n=== want ===\n%s", got, string(golden))
	}
}

// TestGenV3Golden 锁定 gen-v3 单轴实验装配结果；user 部分必须与 gen-v2 完全一致。
func TestGenV3Golden(t *testing.T) {
	ev := []Evidence{
		{SourceRef: "docs/alpha/build.md#构建与发布~0", Status: "active", SourceType: "project_doc", Text: "构建命令为 make build，产物在 dist/。"},
		{SourceRef: "notes/alpha/meeting.txt#~1", Status: "historical", SourceType: "meeting", Text: "旧版用 go build ./... 全量编译。"},
	}
	hist := []Turn{
		{Q: "第一轮问题", A: "第一轮回答"},
		{Q: "第二轮问题", A: "第二轮回答"},
		{Q: "第三轮问题", A: "第三轮回答"},
		{Q: "第四轮问题", A: "第四轮回答"},
		{Q: "第五轮问题", A: "第五轮回答"},
	}
	sys, user := AssembleGenWithVersion(VersionGenV3, "智能广告平台", "proj-alpha", "project:proj-alpha", "发布流程是什么", "A0", ev, hist, 4)
	got := sys + "\n---USER---\n" + user
	golden, err := os.ReadFile("testdata/gen_v3_golden.txt")
	if err != nil {
		t.Fatalf("读 gen-v3 golden 失败: %v", err)
	}
	if got != string(golden) {
		t.Errorf("gen-v3 装配与 golden 不一致。\n=== got ===\n%s\n=== want ===\n%s", got, string(golden))
	}
}

// testGenV4Rule 独立锁定 BUILD-CONTRACT-G1.md §2 的逐字规则，避免实现与测试一起漂移。
const testGenV4Rule = `断言—证据边界：
1. 每个事实性断言、数字、日期、人名、版本、因果与来源归属都必须由当前证据直接支持；不得补充证据未给出的具体细节。
2. 引用只用于直接支撑当前断言；否定、弃答、背景说明不得堆叠不相关证据。
3. 证据支持的额外细节可以保留，但必须与断言一起引用；不得为了简短删除正确细节。
4. 解释项目例外或覆盖关系时可以引用 global 规则，但必须明确其与项目规则的关系。
5. 无法核验的断言应删除或明确标记“证据未说明/无法确认”，不得当作事实陈述。`

// TestGenV4Golden 锁定 gen-v4：system 仅追加 exact rule，user 与 gen-v2 逐字一致。
func TestGenV4Golden(t *testing.T) {
	ev := []Evidence{
		{SourceRef: "docs/alpha/build.md#构建与发布~0", Status: "active", SourceType: "project_doc", Text: "构建命令为 make build，产物在 dist/。"},
		{SourceRef: "notes/alpha/meeting.txt#~1", Status: "historical", SourceType: "meeting", Text: "旧版用 go build ./... 全量编译。"},
	}
	hist := []Turn{
		{Q: "第一轮问题", A: "第一轮回答"},
		{Q: "第二轮问题", A: "第二轮回答"},
		{Q: "第三轮问题", A: "第三轮回答"},
		{Q: "第四轮问题", A: "第四轮回答"},
		{Q: "第五轮问题", A: "第五轮回答"},
	}
	v2Sys, v2User := AssembleGenWithVersion(VersionGen, "智能广告平台", "proj-alpha", "project:proj-alpha", "发布流程是什么", "A0", ev, hist, 4)
	v4Sys, v4User := AssembleGenWithVersion(VersionGenV4, "智能广告平台", "proj-alpha", "project:proj-alpha", "发布流程是什么", "A0", ev, hist, 4)
	if genL1V4Rule != testGenV4Rule {
		t.Fatalf("gen-v4 rule 与 G1 契约不一致\n=== got ===\n%s\n=== want ===\n%s", genL1V4Rule, testGenV4Rule)
	}
	if want := v2Sys + "\n" + testGenV4Rule; v4Sys != want {
		t.Fatalf("gen-v4 system 必须等于 gen-v2 system + 单个换行 + exact rule\n=== got ===\n%s\n=== want ===\n%s", v4Sys, want)
	}
	if v4User != v2User {
		t.Fatalf("gen-v4 user 必须与 gen-v2 逐字一致\n=== gen-v4 ===\n%s\n=== gen-v2 ===\n%s", v4User, v2User)
	}
	got := v4Sys + "\n---USER---\n" + v4User
	if *updateGolden {
		if err := os.WriteFile("testdata/gen_v4_golden.txt", []byte(got), 0o644); err != nil {
			t.Fatalf("写 gen-v4 golden 失败: %v", err)
		}
		return
	}
	golden, err := os.ReadFile("testdata/gen_v4_golden.txt")
	if err != nil {
		t.Fatalf("读 gen-v4 golden 失败: %v", err)
	}
	if got != string(golden) {
		t.Errorf("gen-v4 装配与 golden 不一致。\n=== got ===\n%s\n=== want ===\n%s", got, string(golden))
	}
}

// TestGenVersionSelection 固化兼容入口、显式版本选择与非法版本 fail-closed。
func TestGenVersionSelection(t *testing.T) {
	ev := []Evidence{{SourceRef: "r.md#~0", Status: "active", SourceType: "project_doc", Text: "规则"}}
	hist := []Turn{{Q: "上轮", A: "回答"}}
	v2Sys, v2User := AssembleGen("项目", "p", "project:p", "问题", "A0", ev, hist, 4)
	explicitSys, explicitUser := AssembleGenWithVersion(VersionGen, "项目", "p", "project:p", "问题", "A0", ev, hist, 4)
	if explicitSys != v2Sys || explicitUser != v2User {
		t.Fatal("显式 gen-v2 必须与 AssembleGen 兼容入口逐字一致")
	}
	defaultSys, defaultUser := AssembleGenWithVersion("", "项目", "p", "project:p", "问题", "A0", ev, hist, 4)
	if defaultSys != v2Sys || defaultUser != v2User {
		t.Fatal("空版本必须兼容默认 gen-v2")
	}
	v3Sys, v3User := AssembleGenWithVersion(VersionGenV3, "项目", "p", "project:p", "问题", "A0", ev, hist, 4)
	if v3Sys == v2Sys || v3User != v2User {
		t.Fatal("gen-v3 只能替换 L1，user(L2-L6) 必须不变")
	}
	v2Prefix, _, _ := strings.Cut(v2Sys, "\n输出：")
	v3Prefix, _, _ := strings.Cut(v3Sys, "\n输出格式")
	if v2Prefix != v3Prefix {
		t.Fatal("gen-v3 前 4 条硬约束必须与 gen-v2 逐字一致")
	}
	for _, banned := range []string{"要点逐项覆盖", "限定条件不得丢", "逐字转写", "证据使用纪律"} {
		if strings.Contains(v3Sys, banned) {
			t.Fatalf("gen-v3 不得恢复旧 beta 四约束: %q", banned)
		}
	}
	if !ValidGenVersion(VersionGenV4) {
		t.Fatal("gen-v4 必须是受支持版本")
	}
	v4Sys, v4User := AssembleGenWithVersion(VersionGenV4, "项目", "p", "project:p", "问题", "A0", ev, hist, 4)
	if v4Sys != v2Sys+"\n"+testGenV4Rule || v4User != v2User {
		t.Fatal("gen-v4 只能追加 exact rule，user(L2-L6) 必须不变")
	}
	for _, version := range []string{"gen-v1", "gen-v5", "GEN-V3", " gen-v3 "} {
		if ValidGenVersion(version) {
			t.Fatalf("非法版本 %q 不得被 ValidGenVersion 接受", version)
		}
		if sys, user := AssembleGenWithVersion(version, "项目", "p", "project:p", "问题", "A0", ev, hist, 4); sys != "" || user != "" {
			t.Fatalf("非法版本必须 fail-closed，得 system=%q user=%q", sys, user)
		}
	}
}

func TestRouteGolden(t *testing.T) {
	got := RouteSystem() + "\n---USER---\n" + RouteUser(
		"proj-alpha(智能广告平台), proj-beta(推荐引擎), proj-gamma(数据平台)",
		"用户: 上轮问构建\n助手: 用 make build", "发布流程是什么")
	golden, err := os.ReadFile("testdata/route_golden.txt")
	if err != nil {
		t.Fatalf("读 golden 失败: %v", err)
	}
	if got != string(golden) {
		t.Errorf("route-v1 装配与 golden 不一致。\n=== got ===\n%s\n=== want ===\n%s", got, string(golden))
	}
}

// TestTemplatesVerbatim 抽查关键模板逐字包含 prompt-suite 规定字样。
func TestTemplatesVerbatim(t *testing.T) {
	mustContain := []struct{ name, tmpl, sub string }{
		{"genL1硬约束1", genL1, "只依据[证据包]作答"},
		{"genL1硬约束4", genL1, "项目规则与通用规则冲突时按\"项目优先\"裁决"},
		{"genL1输出", genL1, "末行输出 credit_notes:"},
		{"genL2分隔符", genL2, "｜优先级：项目规则>部门>集团"},
		{"genL4头", genL4Header, "共 {n} 条（SourceRef｜状态｜来源｜正文）"},
		{"genL6-A0", directiveA0, "直接作答。"},
		{"genL6-A1", directiveA1, "作答，但必须明确标注保留与不确定来源。"},
		{"route系统", routeSystem, "只输出 JSON，不要解释"},
	}
	for _, mc := range mustContain {
		if !contains(mc.tmpl, mc.sub) {
			t.Errorf("%s: 模板应包含 %q", mc.name, mc.sub)
		}
	}
}

func TestA4Template(t *testing.T) {
	got := A4Gap("abc123")
	if got != "知识库中无可靠依据回答该问题（未编造）。已登记知识缺口 #GAP-abc123，补充材料后可重新提问。" {
		t.Fatalf("A4 模板错: %q", got)
	}
}

func contains(s, sub string) bool {
	return len(sub) == 0 || indexOf(s, sub) >= 0
}
func indexOf(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}
