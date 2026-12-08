package prompt

import (
	"os"
	"strings"
	"testing"
)

// promptSuitePath 是 prompts/prompt-suite-v1.md（相对 internal/prompt 的测试工作目录）。
const promptSuitePath = "../../prompts/prompt-suite-v1.md"

// readPromptSuite 读 prompt-suite 文档。
func readPromptSuite(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile(promptSuitePath)
	if err != nil {
		t.Fatalf("读 %s 失败: %v", promptSuitePath, err)
	}
	return string(data)
}

// codeBlockAfter 返回 marker 之后第一个围栏代码块的内容（去掉围栏语言标注与末尾换行）。
func codeBlockAfter(t *testing.T, doc, marker string) string {
	t.Helper()
	idx := strings.Index(doc, marker)
	if idx < 0 {
		t.Fatalf("文档缺少标记 %q", marker)
	}
	rest := doc[idx+len(marker):]
	start := strings.Index(rest, "```")
	if start < 0 {
		t.Fatalf("标记 %q 之后没有代码块", marker)
	}
	rest = rest[start+3:]
	nl := strings.IndexByte(rest, '\n')
	if nl < 0 {
		t.Fatalf("标记 %q 之后的代码块没有闭合", marker)
	}
	rest = rest[nl+1:]
	end := strings.Index(rest, "```")
	if end < 0 {
		t.Fatalf("标记 %q 之后的代码块没有闭合", marker)
	}
	return strings.TrimSuffix(rest[:end], "\n")
}

// TestPromptSuiteGenV2L1MatchesConstant 锁定 F4：
// prompt-suite-v1.md 的 gen-v2 L1 代码块必须与代码常量 genL1 **逐字一致**
// （文档与实现漂移 = 线上跑的 prompt 与契约文档不是同一个东西）。
func TestPromptSuiteGenV2L1MatchesConstant(t *testing.T) {
	doc := readPromptSuite(t)
	block := codeBlockAfter(t, doc, "**L1 system（全文固定）：**")
	if block != genL1 {
		t.Fatalf("prompt-suite-v1.md 的 gen-v2 L1 代码块与 genL1 常量不一致\n=== doc ===\n%s\n=== code ===\n%s", block, genL1)
	}
}

// TestPromptSuiteL1KeepsHistoryOutsideBlock 锁定 F4 的另一半：
// 旧 gen-v3 beta 四约束的说明必须留在文档里，但**不得**混进 L1 代码块
// （代码块 = 实际 system 正文，多一行注释就等于 prompt 变了）。
func TestPromptSuiteL1KeepsHistoryOutsideBlock(t *testing.T) {
	doc := readPromptSuite(t)
	block := codeBlockAfter(t, doc, "**L1 system（全文固定）：**")
	for _, banned := range []string{"<!--", "要点逐项覆盖", "限定条件不得丢", "逐字转写", "证据使用纪律"} {
		if strings.Contains(block, banned) {
			t.Fatalf("L1 代码块不得含历史说明 %q（应移到代码块外）:\n%s", banned, block)
		}
	}
	if !strings.Contains(doc, "要点逐项覆盖") {
		t.Fatal("历史四约束说明必须仍留在文档里（代码块之外）")
	}
}

// TestPromptSuiteGenV3OutputMatchesConstant 锁定 gen-v3 候选段与常量同步
// （F1 改了 ledger 写法，文档必须跟着改）。
func TestPromptSuiteGenV3OutputMatchesConstant(t *testing.T) {
	doc := readPromptSuite(t)
	block := codeBlockAfter(t, doc, "### 2.1 gen-v3 单轴 Evidence Ledger 实验")
	idx := strings.Index(genL1V3, "\n输出格式")
	if idx < 0 {
		t.Fatalf("genL1V3 缺少输出格式段:\n%s", genL1V3)
	}
	want := genL1V3[idx+1:]
	if block != want {
		t.Fatalf("prompt-suite-v1.md 的 gen-v3 输出段与 genL1V3 常量不一致\n=== doc ===\n%s\n=== code ===\n%s", block, want)
	}
}

// TestPromptSuiteGenV4RuleMatchesConstant 锁定 G1 候选规则与契约文档逐字一致。
func TestPromptSuiteGenV4RuleMatchesConstant(t *testing.T) {
	doc := readPromptSuite(t)
	block := codeBlockAfter(t, doc, "### 2.2 gen-v4 G1 断言—证据边界实验")
	if block != genL1V4Rule {
		t.Fatalf("prompt-suite-v1.md 的 gen-v4 规则与 genL1V4Rule 常量不一致\n=== doc ===\n%s\n=== code ===\n%s", block, genL1V4Rule)
	}
}

// TestPromptSuiteRouteMatchesConstant 顺带锁住 route-v1 的 system 块
// （同一条漂移防线）。
func TestPromptSuiteRouteMatchesConstant(t *testing.T) {
	doc := readPromptSuite(t)
	block := codeBlockAfter(t, doc, "**system（全文固定）：**")
	if block != routeSystem {
		t.Fatalf("prompt-suite-v1.md 的 route system 块与 routeSystem 常量不一致\n=== doc ===\n%s\n=== code ===\n%s", block, routeSystem)
	}
}
