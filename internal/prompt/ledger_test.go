package prompt

import (
	"strings"
	"testing"
)

// ledgerDriftCases 覆盖模型把 SourceRef 写进「不用」的序号位的漂移格式
// （复审 F1-P2：窄正则只认「不用 <数字>：」，覆盖不到这些写法）。
//
// entry 是 ① 证据核对段里那一条「不用」条目；unusedRef 是条目里出现的引用串，
// 断言它不得被计为引用。
var ledgerDriftCases = []struct {
	name      string
	entry     string
	unusedRef string
}{
	{"序号位写 SourceRef", "不用 notes/alpha/meeting.txt#~1：历史结论，与本题无关", "notes/alpha/meeting.txt#~1"},
	{"序号后跟括号引用", "不用 2（notes/alpha/meeting.txt#~1）", "notes/alpha/meeting.txt#~1"},
	{"序号后跟逗号引用", "不用 2，notes/alpha/meeting.txt#~1", "notes/alpha/meeting.txt#~1"},
	{"markdown 链接写法", "不用 [2](notes/alpha/meeting.txt#~1)", "notes/alpha/meeting.txt#~1"},
	{"第 N 条加引用", "不用 第2条 notes/alpha/meeting.txt#~1", "notes/alpha/meeting.txt#~1"},
	{"占位引用串（括号）", "不用 2（ref）", "ref"},
	{"占位引用串（逗号）", "不用 2，ref", "ref"},
	{"占位引用串（链接）", "不用 [2](ref)", "ref"},
	{"占位引用串（第 N 条）", "不用 第2条 ref", "ref"},
	{"占位引用串（序号位）", "不用 other/doc#~0", "other/doc#~0"},
}

// TestStripUnusedLedgerRemovesLedgerSection 锁定 F1（复审 P2）的主路径：
// 答案里有 ①（证据核对段）与 ②（结论与依据段）标记时，**整体剥离** ① 段——
// ledger 条目里的引用串（无论哪种漂移写法）都不进引用扫描；② 段原样保留。
func TestStripUnusedLedgerRemovesLedgerSection(t *testing.T) {
	answer := strings.Join([]string{
		"①证据核对：",
		"用 1：支撑了构建命令",
		"不用 2：历史结论，与本题无关",
		"②结论与依据：",
		"构建命令是 make build [docs/alpha/build.md#构建与发布~0]",
	}, "\n")
	got := StripUnusedLedger(answer)
	if strings.Contains(got, "不用 2") {
		t.Fatalf("「不用 2」条目必须被剔除:\n%s", got)
	}
	if strings.Contains(got, "用 1：支撑了构建命令") {
		t.Fatalf("① 证据核对段整体剥离（主路径）:\n%s", got)
	}
	if !strings.Contains(got, "②结论与依据：") {
		t.Fatalf("② 结论与依据段必须保留:\n%s", got)
	}
	if !strings.Contains(got, "[docs/alpha/build.md#构建与发布~0]") {
		t.Fatalf("答案段必须保留:\n%s", got)
	}
}

// TestStripUnusedLedgerDriftFormats 有段标记（主路径）：五种漂移格式都要被整段剥掉。
func TestStripUnusedLedgerDriftFormats(t *testing.T) {
	for _, tc := range ledgerDriftCases {
		t.Run(tc.name, func(t *testing.T) {
			answer := strings.Join([]string{
				"①证据核对：",
				"用 1：支撑了构建命令",
				tc.entry,
				"②结论与依据：",
				"构建命令是 make build [docs/alpha/build.md#构建与发布~0]",
			}, "\n")
			got := StripUnusedLedger(answer)
			if strings.Contains(got, tc.unusedRef) {
				t.Fatalf("弃用条目里的引用串 %q 不得留在扫描文本里:\n%s", tc.unusedRef, got)
			}
			if !strings.Contains(got, "[docs/alpha/build.md#构建与发布~0]") {
				t.Fatalf("答案段必须保留:\n%s", got)
			}
		})
	}
}

// TestStripUnusedLedgerDriftFormatsFallback 无段标记（兜底路径）：
// 漂移格式同样要剔除，答案行保留。
func TestStripUnusedLedgerDriftFormatsFallback(t *testing.T) {
	for _, tc := range ledgerDriftCases {
		t.Run(tc.name, func(t *testing.T) {
			answer := strings.Join([]string{
				tc.entry,
				"结论：构建命令是 make build [docs/alpha/build.md#构建与发布~0]",
			}, "\n")
			got := StripUnusedLedger(answer)
			if strings.Contains(got, tc.unusedRef) {
				t.Fatalf("弃用条目里的引用串 %q 不得留在扫描文本里:\n%s", tc.unusedRef, got)
			}
			if !strings.Contains(got, "[docs/alpha/build.md#构建与发布~0]") {
				t.Fatalf("答案行必须保留:\n%s", got)
			}
		})
	}
}

// TestStripUnusedLedgerFallbackKeepsUsedEntries 锁定兜底路径（无 ①② 段标记）：
// 「不用 N：」条目整段剔除，其余 ledger 行（用 N）原样保留。
func TestStripUnusedLedgerFallbackKeepsUsedEntries(t *testing.T) {
	answer := strings.Join([]string{
		"用 1：支撑了构建命令",
		"不用 2：历史结论，与本题无关",
		"结论：构建命令是 make build [docs/alpha/build.md#构建与发布~0]",
	}, "\n")
	got := StripUnusedLedger(answer)
	if strings.Contains(got, "不用 2") {
		t.Fatalf("「不用 2」条目必须被剔除:\n%s", got)
	}
	if !strings.Contains(got, "用 1：支撑了构建命令") {
		t.Fatalf("「用 1」条目必须保留:\n%s", got)
	}
	if !strings.Contains(got, "[docs/alpha/build.md#构建与发布~0]") {
		t.Fatalf("答案行必须保留:\n%s", got)
	}
}

// TestStripUnusedLedgerKeepsGenV2Answers 锁定 gen-v2 行为不变：
// 没有 ledger 条目的答案原样返回。
func TestStripUnusedLedgerKeepsGenV2Answers(t *testing.T) {
	answer := "结论：构建命令是 make build [docs/alpha/build.md#构建与发布~0]\ncredit_notes: 使用 docs/alpha/build.md#构建与发布~0"
	if got := StripUnusedLedger(answer); got != answer {
		t.Fatalf("gen-v2 答案必须原样返回:\ngot=%q\nwant=%q", got, answer)
	}
}

// TestStripUnusedLedgerKeepsInlineCircledNumbers 锁定 gen-v2 安全：
// 正文里的 ①② 序号不是段落边界（段内没有 ledger 条目）→ 不得被剥离。
func TestStripUnusedLedgerKeepsInlineCircledNumbers(t *testing.T) {
	cases := []struct {
		name, answer string
	}{
		{"单行", "操作步骤：①打开控制台 [docs/alpha/build.md#构建与发布~0] ②点击提交"},
		{"分行", "操作步骤：\n①打开控制台 [docs/alpha/build.md#构建与发布~0]\n②点击提交"},
		{"段内没有 ledger 条目", "①随便写点\n②结论：结论 [docs/alpha/build.md#构建与发布~0]"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := StripUnusedLedger(tc.answer); got != tc.answer {
				t.Fatalf("正文里的 ①② 序号不得当成段落边界:\ngot=%q\nwant=%q", got, tc.answer)
			}
		})
	}
}

// TestStripUnusedLedgerWithoutConclusionSection 锁定边界：答案缺 ② 段标记时
// 走兜底路径——「不用」条目（漂移写法）仍被剔除，结论正文与真实引用保留。
func TestStripUnusedLedgerWithoutConclusionSection(t *testing.T) {
	answer := strings.Join([]string{
		"①证据核对：",
		"用 1：支撑了构建命令",
		"不用 notes/alpha/meeting.txt#~1：历史结论",
		"结论：构建命令是 make build [docs/alpha/build.md#构建与发布~0]",
	}, "\n")
	got := StripUnusedLedger(answer)
	if strings.Contains(got, "notes/alpha/meeting.txt#~1") {
		t.Fatalf("弃用条目里的引用串不得留在扫描文本里:\n%s", got)
	}
	if !strings.Contains(got, "[docs/alpha/build.md#构建与发布~0]") {
		t.Fatalf("结论正文必须保留:\n%s", got)
	}
}

// TestStripUnusedLedgerVariants 覆盖模型可能的写法变体；
// 没有编号/冒号的普通中文句子不得被误剔除。
func TestStripUnusedLedgerVariants(t *testing.T) {
	cases := []struct {
		name, answer, wantAbsent, wantPresent string
	}{
		{
			name: "全角冒号", answer: "不用 2：历史结论\n结论 [a#~0]",
			wantAbsent: "不用 2", wantPresent: "结论 [a#~0]",
		},
		{
			name: "第N条写法", answer: "不用第 2 条：历史结论\n结论 [a#~0]",
			wantAbsent: "不用第 2 条", wantPresent: "结论 [a#~0]",
		},
		{
			name: "同段落后续答案", answer: "不用 2：历史结论 ②结论与依据：结论 [a#~0]",
			wantAbsent: "不用 2", wantPresent: "结论 [a#~0]",
		},
		{
			name: "普通中文不受影响", answer: "这个规则不用再改进了 [a#~0]",
			wantAbsent: "", wantPresent: "不用再改进了 [a#~0]",
		},
		{
			name: "无编号不剔除", answer: "不用：历史结论 [a#~0]",
			wantAbsent: "", wantPresent: "不用：历史结论 [a#~0]",
		},
		{
			name: "井号写法", answer: "不用 #2：历史结论\n结论 [a#~0]",
			wantAbsent: "不用 #2", wantPresent: "结论 [a#~0]",
		},
		{
			name: "括号写法", answer: "不用（2）：历史结论\n结论 [a#~0]",
			wantAbsent: "不用（2）", wantPresent: "结论 [a#~0]",
		},
		{
			name: "不使用写法", answer: "不使用 2：历史结论\n结论 [a#~0]",
			wantAbsent: "不使用 2", wantPresent: "结论 [a#~0]",
		},
		{
			name: "弃用写法", answer: "弃用 2：历史结论\n结论 [a#~0]",
			wantAbsent: "弃用 2", wantPresent: "结论 [a#~0]",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := StripUnusedLedger(tc.answer)
			if tc.wantAbsent != "" && strings.Contains(got, tc.wantAbsent) {
				t.Fatalf("不应保留 %q:\n%s", tc.wantAbsent, got)
			}
			if tc.wantPresent != "" && !strings.Contains(got, tc.wantPresent) {
				t.Fatalf("应保留 %q:\n%s", tc.wantPresent, got)
			}
		})
	}
}

// ledgerGenV2BodyCases 是 gen-v2 正文里的 ①② 区间反例（复审 F1-P3）。
//
// 旧护栏（只要区间里有「用/不用 + 数字或 [」就当 ledger 段）会把这些正文区间
// 整段剥掉 → 区间里的**唯一**引用凭空消失（引用准确率口径失真）。
// 收紧后的判定：区间没有「证据核对」表头、也没有严格形态的 ledger 条目 →
// 不剥离，正文与引用都原样保留。
//
// 每条对应一种正文写法：「用 30秒」「用 [ref]」「不用2个步骤」「用 30秒/分」。
var ledgerGenV2BodyCases = []struct {
	name   string
	answer string
}{
	{
		name: "用 30秒",
		answer: strings.Join([]string{
			"①依据",
			"用 30秒完成核验 [docs/alpha/build.md#构建与发布~0]",
			"②结论：构建命令是 make build",
		}, "\n"),
	},
	{
		name: "用 [ref]",
		answer: strings.Join([]string{
			"①依据",
			"用 [docs/alpha/build.md#构建与发布~0] 支撑结论",
			"②结论：构建命令是 make build",
		}, "\n"),
	},
	{
		name: "不用2个步骤",
		answer: strings.Join([]string{
			"①依据",
			"不用2个步骤即可完成 [docs/alpha/build.md#构建与发布~0]",
			"②结论：构建命令是 make build",
		}, "\n"),
	},
	{
		name: "用 30秒/分",
		answer: strings.Join([]string{
			"①依据",
			"用 30秒/分 完成核验 [docs/alpha/build.md#构建与发布~0]",
			"②结论：构建命令是 make build",
		}, "\n"),
	},
	{
		name: "区间里只有唯一一条引用",
		answer: strings.Join([]string{
			"①依据 [docs/alpha/build.md#构建与发布~0]",
			"②结论：构建命令是 make build",
		}, "\n"),
	},
}

// TestStripUnusedLedgerKeepsGenV2BodySection 锁定复审 F1-P3（收紧主路径护栏）：
// gen-v2 正文里的 ①② 区间不得被剥离，区间里的唯一引用不得丢失。
func TestStripUnusedLedgerKeepsGenV2BodySection(t *testing.T) {
	const keepRef = "[docs/alpha/build.md#构建与发布~0]"
	for _, tc := range ledgerGenV2BodyCases {
		t.Run(tc.name, func(t *testing.T) {
			got := StripUnusedLedger(tc.answer)
			if got != tc.answer {
				t.Fatalf("gen-v2 正文 ①② 区间不得被剥离:\ngot=%q\nwant=%q", got, tc.answer)
			}
			if !strings.Contains(got, keepRef) {
				t.Fatalf("唯一引用 %q 不得丢失:\n%s", keepRef, got)
			}
		})
	}
}

// TestStripUnusedLedgerStrictEntriesWithoutHeader 锁定收紧后的主路径仍有效：
// 没有「证据核对」表头，但条目严格形如「用 <序号>：」或带 path#anchor 标识符
// → ① 段仍整段剥离（gen-v3 主路径不因护栏收紧而失效）。
func TestStripUnusedLedgerStrictEntriesWithoutHeader(t *testing.T) {
	cases := []struct {
		name       string
		answer     string
		wantAbsent string
	}{
		{
			name: "序号形态",
			answer: strings.Join([]string{
				"①",
				"用 1：支撑了构建命令",
				"不用 2：历史结论，与本题无关",
				"②结论与依据：",
				"构建命令是 make build [docs/alpha/build.md#构建与发布~0]",
			}, "\n"),
			wantAbsent: "不用 2",
		},
		{
			name: "path#anchor 形态",
			answer: strings.Join([]string{
				"①",
				"不用 notes/alpha/meeting.txt#~1：历史结论，与本题无关",
				"②结论与依据：",
				"构建命令是 make build [docs/alpha/build.md#构建与发布~0]",
			}, "\n"),
			wantAbsent: "notes/alpha/meeting.txt#~1",
		},
		{
			name: "无斜杠的 path#anchor 形态",
			answer: strings.Join([]string{
				"①",
				"不用 policy.md#~0：历史结论，与本题无关",
				"②结论与依据：",
				"构建命令是 make build [docs/alpha/build.md#构建与发布~0]",
			}, "\n"),
			wantAbsent: "policy.md#~0",
		},
		{
			name: "markdown 粗体条目",
			answer: strings.Join([]string{
				"①",
				"**不用 2**：历史结论，与本题无关",
				"②结论与依据：",
				"构建命令是 make build [docs/alpha/build.md#构建与发布~0]",
			}, "\n"),
			wantAbsent: "不用 2",
		},
		{
			name: "项目符号条目",
			answer: strings.Join([]string{
				"①",
				"- 不用 2：历史结论，与本题无关",
				"②结论与依据：",
				"构建命令是 make build [docs/alpha/build.md#构建与发布~0]",
			}, "\n"),
			wantAbsent: "不用 2",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := StripUnusedLedger(tc.answer)
			if strings.Contains(got, tc.wantAbsent) {
				t.Fatalf("① 段必须整段剥离（%q 不得残留）:\n%s", tc.wantAbsent, got)
			}
			if !strings.Contains(got, "[docs/alpha/build.md#构建与发布~0]") {
				t.Fatalf("答案段必须保留:\n%s", got)
			}
		})
	}
}

// TestStripUnusedLedgerFallbackHashPathRef 锁定兜底 B3 放宽（复审 F1-P3）：
// 无段标记时，含 # 的 path#anchor（含无斜杠的 policy.md#~0）也要被剔除，
// 答案行保留。
func TestStripUnusedLedgerFallbackHashPathRef(t *testing.T) {
	cases := []struct {
		name, entry, ref string
	}{
		{"无斜杠带锚点", "不用 policy.md#~0：历史结论，与本题无关", "policy.md#~0"},
		{"带斜杠带锚点", "不用 notes/alpha/meeting.txt#~1：历史结论，与本题无关", "notes/alpha/meeting.txt#~1"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			answer := strings.Join([]string{
				tc.entry,
				"结论：构建命令是 make build [docs/alpha/build.md#构建与发布~0]",
			}, "\n")
			got := StripUnusedLedger(answer)
			if strings.Contains(got, tc.ref) {
				t.Fatalf("弃用条目里的引用串 %q 不得留在扫描文本里:\n%s", tc.ref, got)
			}
			if !strings.Contains(got, "[docs/alpha/build.md#构建与发布~0]") {
				t.Fatalf("答案行必须保留:\n%s", got)
			}
		})
	}
}

// TestGenV3LedgerUsesEvidenceOrdinal 锁定 F1 的 prompt 契约：
// ① 段只写证据序号（不写 SourceRef），② 段仍按原规则写 SourceRef。
func TestGenV3LedgerUsesEvidenceOrdinal(t *testing.T) {
	constraints, output, ok := strings.Cut(genL1V3, "\n输出格式")
	if !ok {
		t.Fatalf("gen-v3 缺少输出格式段:\n%s", genL1V3)
	}
	if !strings.Contains(constraints, "1. 只依据[证据包]作答") {
		t.Fatalf("前 4 条硬约束缺失:\n%s", constraints)
	}
	ledgerLine := ""
	for _, line := range strings.Split(output, "\n") {
		if strings.HasPrefix(line, "①证据核对") {
			ledgerLine = line
			break
		}
	}
	if ledgerLine == "" {
		t.Fatalf("缺少 ① 证据核对行:\n%s", output)
	}
	if !strings.Contains(ledgerLine, "用 <证据序号>：<支撑了什么>") ||
		!strings.Contains(ledgerLine, "不用 <证据序号>：<原因>") {
		t.Fatalf("① 段必须写证据序号:\n%s", ledgerLine)
	}
	if strings.Contains(ledgerLine, "SourceRef") {
		t.Fatalf("① 段不得出现 SourceRef（会被抽取器计成引用）:\n%s", ledgerLine)
	}
	if !strings.Contains(output, "方括号内照抄证据行 SourceRef 原值") {
		t.Fatalf("② 段必须仍写 SourceRef:\n%s", output)
	}
}
