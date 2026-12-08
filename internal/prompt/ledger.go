package prompt

import (
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// gen-v3 的「证据核对」段（ledger）契约：每条证据一行，形如
//
//	用 1：支撑了构建命令
//	不用 2：历史结论，与本题无关
//
// F1：ledger 行只写**证据序号**，不写 SourceRef —— 引用抽取器按「答案文本里出现
// 该 source_ref」判定引用，若 ledger 行带 SourceRef，「不用 N」的行会被计成真实
// 引用（在答案根本没引它的情况下凭空多出一条引用）。
//
// 但抽取器不能只靠 prompt 约束：模型偶尔会把 SourceRef 写进「不用」的序号位，
// 形成各种漂移格式：
//
//	不用 other/doc#~0      （序号位直接写 SourceRef）
//	不用 2（other/doc#~0） （序号后跟括号里的 SourceRef）
//	不用 2，other/doc#~0   （序号后跟逗号 + SourceRef）
//	不用 [2](other/doc#~0)（markdown 链接写法）
//	不用 第2条 other/doc#~0（第 N 条 + SourceRef）
//
// 窄正则只认「不用 <数字>：」，覆盖不到上面这些写法 → 弃用证据被计成引用。
//
// StripUnusedLedger 因此分两条路径：
//
//  1. 主路径（按段边界）：答案里有 ①（证据核对段）与 ②（结论与依据段）标记时，
//     整段剥离 ①…② 之间的内容——ledger 条目无论写成哪种漂移格式，都进不到
//     引用扫描里；
//  2. 兜底路径（无段标记）：答案里没有 ①② 标记时，用正则剔除「不用 <标识>」条目
//     （旧的窄写法 + 上面的漂移写法）。
//
// 两条路径都不命中时原样返回：gen-v2 答案没有 ledger 段，抽取行为不变
// （唯一例外见 unusedLedgerRe 的副作用说明）。
// 边界：答案缺 ② 段标记（段落结构不完整）时只走兜底路径；段内条目若完全不是
// 「弃用词 + 标识符」的形状且没有 ledger 表头，仍按兜底路径处理。
//
// 主路径的护栏（复审 F1-P3，收紧）：①…② 区间**不是** ledger 段时不得剥离。
// gen-v2 正文里也会出现 ①② 序号（如「①…用 30秒…②…」），护栏过宽会把正文
// 连同区间里的唯一一条引用一起剥掉（引用凭空消失 → 引用准确率口径失真）。
// 收紧后的判定（ledgerRegionIsSection）：区间内出现「证据核对」表头，
// 或区间内存在**严格形态**的 ledger 条目行——
//
//	用/不用 <序号>：（序号位必须以冒号收尾）
//	用/不用 <path#anchor>（标识符含斜杠或 #，且不是方括号里的引用写法）
//
// 「用 30秒」「用 [ref]」「不用2个步骤」这类正文写法都不算 ledger 条目 →
// 区间不剥离，正文里的唯一引用不丢。

// ledgerSectionStartMarker 是 ① 段（证据核对）的起点标记。
const ledgerSectionStartMarker = "①"

// ledgerSectionEndMarkers 是 ① 段之后的段落边界（按优先级取第一个命中的）：
// ②标记 → 文本变体「结论与依据」。
//
// 只认「结论段」这一个边界：③credit_notes 在 ② 之后，若把 ③ 当边界，模型漏写
// ② 段时（结论段缺失）会把结论正文一起剥掉 → 真实引用被漏计。缺 ② 段时走兜底
// 路径（正则剔除「不用」条目），结论正文与真实引用都保留。
var ledgerSectionEndMarkers = []string{"②", "结论与依据"}

// ledgerHeaderRe 匹配 ① 段表头（「①证据核对：」「（一）证据核对」等变体）。
// 没有 ① 标记时用它定位 ledger 段起点。
var ledgerHeaderRe = regexp.MustCompile(`(?m)^[ \t]*(?:[①②③（(【\[]?[ \t]*(?:[0-9０-９一二三四五六七八九十]+[)）\.、:：]?[ \t]*)?)?证据核对`)

// ledgerHeaderKeyword 是 ledger 段的表头关键词（「证据核对」）。
const ledgerHeaderKeyword = "证据核对"

// ledgerDiscardWords 是 ledger 条目行开头的「采用 / 弃用」词。
// 长词在前：先匹配「不使用」「未使用」「未采用」「不采用」「不用」，最后才是裸的
// 「用」——避免「用户」「用量」这类普通词被当成条目开头。
var ledgerDiscardWords = []string{"不使用", "未使用", "未采用", "不采用", "不用", "弃用", "用"}

// ledgerEmphasisRe 匹配 markdown 强调标记（** / __）。
// 条目写成「**不用 2**：…」时形态仍是 ledger 条目——强调标记不算内容。
var ledgerEmphasisRe = regexp.MustCompile(`\*\*|__`)

// ledgerLinePrefixRe 匹配 ledger 条目行开头的列表前缀：段标记（①）、
// 项目符号（- * · • >）、条目序号（1. / 1、）。
var ledgerLinePrefixRe = regexp.MustCompile(`^[ \t]*(?:[①③][ \t]*)?(?:[-*·•>][ \t]*)*(?:[0-9０-９]+[.)、][ \t]*)?`)

// ledgerOrdinalTailRe 匹配「<序号>：」形态的条目正文（紧跟在采用/弃用词之后）。
//
// 序号允许「第 N 条」「#N」「(N)」等写法，但**必须以冒号收尾**——
// 「用 30秒」「不用2个步骤」这类正文写法因此不命中。
var ledgerOrdinalTailRe = regexp.MustCompile(`^[ \t]*(?:第[ \t]*)?[#＃]?[ \t]*[（(【\[]?[ \t]*[0-9０-９]+[ \t]*[）)】\]]?[ \t]*(?:条|项|号)?[ \t]*[:：]`)

// pathRefTokenRe 匹配一个路径标识符（path#anchor）：含斜杠或 #，且不含空白、
// 冒号与括号（方括号是答案段引用写法的一部分，不是标识符本身）。
var pathRefTokenRe = regexp.MustCompile(`[^\s：:，,、；;（）()【】\[\]]*[/#][^\s：:，,、；;（）()【】\[\]]*`)

// unusedLedgerRe 匹配「不用 <标识>」条目的起点（答案里没有 ①② 段标记时的兜底）。
//
// 三类写法：
//   - 旧窄写法：「不用 <序号>：」——序号允许半角/全角数字（证据包行首编号），
//     容忍「不用 第 2 条：」「不用 #2：」「不用（2）：」；
//   - 漂移写法 A（标识符跟在序号后面）：「不用 2（ref）」「不用 2，ref」
//     「不用 [2](ref)」「不用 第2条 ref」——序号后必须紧跟标点或条目词，
//     「不用 2 个」这种普通句子不命中；
//   - 漂移写法 B（SourceRef 写进序号位）：「不用 other/doc#~0」——标识符形如
//     path#anchor（证据引用串都是「路径#锚点」形）。
//
// B3 的标识符放宽到「含斜杠**或** #」的 path#anchor（复审 F1-P3）：
// 原来只认含斜杠的路径串，无斜杠的引用串（如 policy.md#~0）认不出 →
// 弃用证据被计成引用。含 # 的串同时覆盖「路径#锚点」与「文件名#锚点」两种形态。
//
// 弃用词与标识符之间只允许「空白 + 序号词 + 括号」这类分隔符，所以
// 「不用再改进了」「不用：历史结论」这类普通中文句子不会被误剔除。
//
// 副作用（有意为之，已披露）：gen-v2 答案里若出现「不使用 <路径串>」这类否定式
// 提及，该 source_ref 不再被计成引用——否定提及本就不是引用；但这确实是一处
// gen-v2 口径变化（旧窄正则只认「…：」写法，不会命中这种句子）。
var unusedLedgerRe = regexp.MustCompile(
	`(?:不用|不使用|弃用|未采用|未使用)` +
		`(?:` +
		// A：旧窄写法「不用 <序号>：」
		`\s*(?:第\s*)?[#＃]?\s*[（(【\[]?\s*[0-9０-９]+\s*[）)】\]]?\s*(?:条|项|号)?\s*[:：]` +
		`|` +
		// B：漂移写法（标识符跟在弃用词后面）
		`[\s第条项号#＃（(【\[]*` +
		`(?:` +
		// B1：序号（可带括号）后面必须紧跟标点
		`(?:第\s*)?[#＃]?\s*[（(【\[]?\s*[0-9０-９]+\s*[）)】\]]?\s*(?:条|项|号)?[:：，,、；;（(【\[{]` +
		`|` +
		// B2：「第 N 条 + 空格 + 标识符」
		`第\s*[0-9０-９]+\s*(?:条|项|号)\s` +
		`|` +
		// B3：路径型标识符（SourceRef 直接写在序号位）——含斜杠或 # 的 path#anchor
		`[^\s：:，,、；;（）()【】\[\]]*[/#][^\s：:，,、；;（）()【】\[\]]*` +
		`)` +
		`)`)

// sectionMarkerRe 匹配答案段落的起点标记（②/③）。
// 「不用 N：…」条目若与后一段落在同一行，剔除范围到该标记为止，避免误删答案段。
var sectionMarkerRe = regexp.MustCompile(`[②③]`)

// StripUnusedLedger 剔除答案文本中 gen-v3 ledger 的「不用」条目，
// 返回值用于引用扫描（字面 source_ref 与 [n] 两种判定都基于它）。
//
// 主路径：答案里有 ①（证据核对段）与 ②（结论与依据段）标记时，整段剥离 ①…②
// 之间的内容——ledger 段里「不用」条目无论写成「不用 2：」「不用 other/doc#~0」
// 「不用 2（ref）」「不用 2，ref」「不用 [2](ref)」「不用 第2条 ref」哪种漂移格式，
// 都不会进到引用扫描里。前提是 ①…② 区间**确实**是 ledger 段（护栏见
// ledgerRegionIsSection）——gen-v2 正文里的 ①② 序号区间不剥离，唯一引用不丢。
//
// 兜底路径：没有 ①② 标记时，用正则剔除「不用 <标识>」条目；剔除范围从「不用」起，
// 到该行行尾或下一个段落标记（②/③）之前（取先到者）。
//
// 非 ledger 文本原样返回（gen-v2 答案不受影响）。
func StripUnusedLedger(answer string) string {
	if answer == "" {
		return answer
	}
	if stripped, ok := stripLedgerSection(answer); ok {
		return stripped
	}
	return stripUnusedEntries(answer)
}

// stripLedgerSection 按段落边界整体剥离 gen-v3 的 ① 证据核对段。
//
// 起点：① 标记（契约写法）；没有 ① 标记时按表头「证据核对」定位（模型写成
// 「（一）证据核对」等变体）。终点：其后第一个结论段边界（② 标记，或文本变体
// 「结论与依据」）。
//
// 护栏（复审 F1-P3）：区间必须**确实**是 ledger 段才剥离——判定见
// ledgerRegionIsSection。gen-v2 正文里的 ①② 序号区间（正文写法「用 30秒」
// 「用 [ref]」「不用2个步骤」等）不满足判定 → 不剥离，区间里的唯一引用不丢。
func stripLedgerSection(answer string) (string, bool) {
	start := ledgerSectionStart(answer)
	if start < 0 {
		return answer, false
	}
	end := ledgerSectionEnd(answer, start)
	if end <= start {
		return answer, false
	}
	region := answer[start:end]
	if !ledgerRegionIsSection(region) {
		return answer, false
	}
	return answer[:start] + answer[end:], true
}

// ledgerRegionIsSection 判定 ①…② 区间是不是 gen-v3 的证据核对段（复审 F1-P3 收紧）。
//
// 判定口径（满足任一条即认）：
//  1. 区间里有 ledger 表头（「证据核对」）——契约写法；
//  2. 区间里有**严格形态**的 ledger 条目行（isLedgerEntryLine）：
//     「用/不用 <序号>：」（序号位以冒号收尾）或「用/不用 <path#anchor>」
//     （标识符含斜杠或 #，且不是方括号里的引用写法）。
//
// gen-v2 正文里的 ①② 序号区间不满足判定 → 不剥离（正文与区间里的引用都保留）。
func ledgerRegionIsSection(region string) bool {
	if strings.Contains(region, ledgerHeaderKeyword) {
		return true
	}
	for _, line := range strings.Split(region, "\n") {
		if isLedgerEntryLine(line) {
			return true
		}
	}
	return false
}

// isLedgerEntryLine 判定一行是不是 ledger 条目行（严格形态）。
//
// 只认两种形态：
//  1. 序号形态：「用 <序号>：」「不用 <序号>：」——序号位必须以冒号收尾，
//     容忍「第 N 条」「#N」「(N)」等写法；
//  2. 引用形态：「用/不用 <path#anchor>」——标识符含斜杠或 #，且不是方括号里
//     的引用写法（方括号里的是答案段的引用，不能当 ledger 条目）。
//
// gen-v2 正文里的「用 30秒」「用 [ref]」「不用2个步骤」都不命中 → ①…② 区间
// 不会被误剥，正文里的唯一引用不会丢。
func isLedgerEntryLine(line string) bool {
	line = ledgerEmphasisRe.ReplaceAllString(line, "")
	rest := ledgerLinePrefixRe.ReplaceAllString(line, "")
	tail, ok := splitLedgerWord(rest)
	if !ok {
		return false
	}
	if ledgerOrdinalTailRe.MatchString(tail) {
		return true
	}
	return hasBarePathRef(tail)
}

// splitLedgerWord 拆出行首的采用/弃用词与其后内容。
//
// 弃用词后必须紧跟分隔符（空白 / 冒号 / 数字 / 括号 / # / 第），否则只是普通
// 词的一部分（「用户」「用量」「用户手册」不算 ledger 条目）。
func splitLedgerWord(s string) (tail string, ok bool) {
	for _, w := range ledgerDiscardWords {
		if !strings.HasPrefix(s, w) {
			continue
		}
		rest := s[len(w):]
		if rest == "" {
			return "", false
		}
		r, _ := utf8.DecodeRuneInString(rest)
		if !isLedgerSeparator(r) {
			return "", false
		}
		return rest, true
	}
	return "", false
}

// isLedgerSeparator 判定字符是否是「采用/弃用词」之后合法的分隔符。
func isLedgerSeparator(r rune) bool {
	switch {
	case unicode.IsSpace(r):
		return true
	case r == ':' || r == '：' || r == '#' || r == '＃':
		return true
	case r >= '0' && r <= '9', r >= '０' && r <= '９':
		return true
	case r == '[' || r == '（' || r == '(' || r == '【':
		return true
	case r == '第':
		return true
	}
	return false
}

// hasBarePathRef 判断文本里有没有「裸」的 path#anchor 标识符：含斜杠或 #，
// 且不是被方括号包起来的引用写法（方括号里的是答案段引用，不能当 ledger 条目）。
//
// 含斜杠但没有 # 时，另要求最后一段路径里有 ASCII 字母/数字——
// 「30秒/分」这类计量单位不是路径串。
func hasBarePathRef(s string) bool {
	for _, loc := range pathRefTokenRe.FindAllStringIndex(s, -1) {
		start, end := loc[0], loc[1]
		token := s[start:end]
		if start > 0 && s[start-1] == '[' {
			continue // 方括号里的是答案段的引用写法
		}
		if end < len(s) && s[end] == ']' {
			continue
		}
		if !strings.Contains(token, "#") && !isPathLikeToken(token) {
			continue
		}
		return true
	}
	return false
}

// isPathLikeToken 判断含斜杠的标识符是否像路径串：最后一段里有 ASCII 字母或数字
// （「docs/alpha/build.md」像路径；「30秒/分」不是）。
func isPathLikeToken(token string) bool {
	seg := token
	if i := strings.LastIndex(token, "/"); i >= 0 {
		seg = token[i+1:]
	}
	for _, r := range seg {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
			return true
		}
	}
	return false
}

// ledgerSectionStart 定位 ① 段起点；找不到返回 -1。
func ledgerSectionStart(answer string) int {
	if i := strings.Index(answer, ledgerSectionStartMarker); i >= 0 {
		return i
	}
	if loc := ledgerHeaderRe.FindStringIndex(answer); loc != nil {
		return loc[0]
	}
	return -1
}

// ledgerSectionEnd 定位 ① 段终点（结论段边界的起点）；找不到返回 -1。
func ledgerSectionEnd(answer string, start int) int {
	rest := answer[start:]
	for _, marker := range ledgerSectionEndMarkers {
		if i := strings.Index(rest, marker); i >= 0 {
			return start + i
		}
	}
	return -1
}

// stripUnusedEntries 兜底路径：剔除答案文本里「不用 <标识>」条目。
//
// 剔除范围：从「不用」起，到该行行尾或下一个段落标记（②/③）之前（取先到者）。
// 没有命中时原样返回。
func stripUnusedEntries(answer string) string {
	if answer == "" || !strings.Contains(answer, "用") {
		return answer
	}
	matches := unusedLedgerRe.FindAllStringIndex(answer, -1)
	if len(matches) == 0 {
		return answer
	}
	var b strings.Builder
	prev := 0
	for _, m := range matches {
		start, end := m[0], m[1]
		if start < prev {
			continue // 已被前一个条目覆盖
		}
		stop := len(answer)
		if idx := strings.IndexByte(answer[end:], '\n'); idx >= 0 {
			stop = end + idx
		}
		if loc := sectionMarkerRe.FindStringIndex(answer[end:]); loc != nil && end+loc[0] < stop {
			stop = end + loc[0]
		}
		b.WriteString(answer[prev:start])
		prev = stop
	}
	b.WriteString(answer[prev:])
	return b.String()
}
