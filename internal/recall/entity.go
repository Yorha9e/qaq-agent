package recall

import (
	"regexp"
	"sort"
	"strings"
)

// 实体/标识符抽取正则（query 与文档同一套，小写归一；对应契约 §2.1）。
// 六类形态各自一条正则（顺序即优先级，但因是并集去重，顺序仅影响可读性）。
var entityRegexes = []*regexp.Regexp{
	regexp.MustCompile(`[a-z]+[A-Z][A-Za-z0-9]*`),        // 驼峰 camelCase
	regexp.MustCompile(`[a-z0-9]+(?:_[a-z0-9]+)+`),       // 蛇形 snake_case
	regexp.MustCompile(`[A-Za-z0-9]+(?:-[A-Za-z0-9]+)+`), // 连字符 id
	regexp.MustCompile(`\d+\.\d+(?:\.\d+)*`),             // 版本/数值
	regexp.MustCompile(`[A-Z]{2,}`),                      // 大写缩写
	regexp.MustCompile(`[A-Za-z0-9]*\d[A-Za-z0-9_.\-]*`), // 含数字标识符
}

// S = 上述六条正则可能命中的字符全集（[A-Za-z0-9_.\-]）。
// 每条正则的字符集都是 S 的子集 ⟹ 任何命中必落在单个「极大 S-run」内，
// 故「逐 S-run 扫描」与「全文扫描」命中的集合**完全等价**（可证：命中不跨 run 边界）。
const (
	sCamel    = 0 // 驼峰 camelCase
	sSnake    = 1 // 蛇形 snake_case
	sHyphen   = 2 // 连字符 id
	sVersion  = 3 // 版本/数值
	sAbbrev   = 4 // 大写缩写
	sDigit    = 5 // 含数字标识符
	sPatternN = 6
)

// ExtractEntities 抽取文本中的实体/标识符 token 集合（小写归一）。
//
// 实现（S-run 切分 + 触发字符过滤）：六条正则的字符集 ⊂ S，故命中不跨 S-run 边界；
// 于是把正文切成极大 S-run，只把「含该形态触发字符」的 run 送进对应正则——
// 命中集合与全文扫描逐字等价，但正则实际扫描的文本量从「全文 × 6」降到「命中 run 之和」
// （13.8k chunk / 48MB 正文实测：4.96s → 0.56s）。
//
// 触发字符（必要条件，缺它该形态必不命中）：驼峰=小写紧邻大写、蛇形='_'、
// 连字符='-'、版本='.'、缩写=连续两个大写、含数字=数字。
func ExtractEntities(text string) map[string]bool {
	set := map[string]bool{}
	fillEntities(text, func(e string) { set[e] = true })
	return set
}

// fillEntities 抽取实体 token 集合并逐个回调（小写归一）。
func fillEntities(text string, add func(string)) {
	if len(text) == 0 {
		return
	}
	// 每个形态一个缓冲：只装「可能命中」的 S-run（以 '\n' 分隔——'\n' ∉ S，命中不会跨界）。
	var bufs [sPatternN]strings.Builder
	n := len(text)
	i := 0
	for i < n {
		for i < n && !isSChar(text[i]) {
			i++ // 跳过非 S 字符（汉字/标点/空白）
		}
		if i >= n {
			break
		}
		start := i
		var trig [sPatternN]bool
		for i < n && isSChar(text[i]) {
			c := text[i]
			if i > start {
				p := text[i-1]
				if isLower(p) && isUpper(c) {
					trig[sCamel] = true
				}
				if isUpper(p) && isUpper(c) {
					trig[sAbbrev] = true
				}
			}
			switch {
			case c == '_':
				trig[sSnake] = true
			case c == '-':
				trig[sHyphen] = true
			case c == '.':
				trig[sVersion] = true
			case isDigit(c):
				trig[sDigit] = true
			}
			i++
		}
		run := text[start:i]
		for k := 0; k < sPatternN; k++ {
			if trig[k] {
				bufs[k].WriteString(run)
				bufs[k].WriteByte('\n')
			}
		}
	}
	for k := 0; k < sPatternN; k++ {
		if bufs[k].Len() == 0 {
			continue
		}
		for _, m := range entityRegexes[k].FindAllString(bufs[k].String(), -1) {
			if e := strings.ToLower(m); e != "" {
				add(e)
			}
		}
	}
}

// isSChar 是否属于 S=[A-Za-z0-9_.\-]。
func isSChar(c byte) bool {
	return isASCIILetter(c) || isDigit(c) || c == '_' || c == '.' || c == '-'
}

// isLower ASCII 小写字母。
func isLower(c byte) bool { return c >= 'a' && c <= 'z' }

// isUpper ASCII 大写字母。
func isUpper(c byte) bool { return c >= 'A' && c <= 'Z' }

// entityChannel ①实体/标识符通道：query 实体命中的 chunk 为候选，
// 按（命中实体数降序，同数按 chunk_id）排序；query 无实体 token → 空路。
func (idx *Index) entityChannel(query string, vis Visibility) []string {
	qent := ExtractEntities(query)
	if len(qent) == 0 {
		return nil
	}
	hits := map[string]int{} // chunkID → 命中实体数
	for ent := range qent {
		for _, cid := range idx.entityInv[ent] {
			if !idx.visible(cid, vis) {
				continue
			}
			hits[cid]++
		}
	}
	return rankByCountThenID(hits, idx.cfg.PerChannelK)
}

// rankByCountThenID 按计数降序、并列按 chunk_id 字典序，取前 k。
func rankByCountThenID(counts map[string]int, k int) []string {
	if len(counts) == 0 {
		return nil
	}
	type kv struct {
		id string
		n  int
	}
	arr := make([]kv, 0, len(counts))
	for id, n := range counts {
		arr = append(arr, kv{id: id, n: n})
	}
	sort.Slice(arr, func(i, j int) bool {
		if arr[i].n != arr[j].n {
			return arr[i].n > arr[j].n
		}
		return arr[i].id < arr[j].id
	})
	if k > 0 && len(arr) > k {
		arr = arr[:k]
	}
	out := make([]string, len(arr))
	for i := range arr {
		out[i] = arr[i].id
	}
	return out
}
