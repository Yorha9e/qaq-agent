// Package recall 实现多路召回 v1（轴 1：五路召回 + RRF）。
//
// 五路独立通道——①实体/标识符 ②标题 ③时间 ④BM25 ⑤密集向量——各自产出有序
// chunkID 列表，RRF 归并成候选池（任一路认可即入候选，禁 min-score/AND 语义）。
//
// 本包负责前四路（词法通道）与 RRF 融合、分词、门槛判定所需的倒排/统计结构；
// 第⑤路（密集向量余弦）复用 server 侧现有 searchVisible，其可见性逻辑不变。
// query 侧与文档侧共用同一分词器（tokenizer.go）。
//
// 零第三方依赖；13.8k 规模内存扫描，禁 ANN/倒排库。
package recall

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// stopwords 英文极简停用词表（CJK 不设停用词，bigram 天然稀释）。
var stopwords = map[string]bool{
	"the": true, "a": true, "an": true, "of": true, "to": true,
	"and": true, "or": true, "is": true, "are": true, "was": true,
	"were": true, "for": true, "on": true, "in": true, "with": true,
	"that": true, "this": true,
}

// Tokenize 把文本切为 token 序列（query 与文档共用）：
//   - 英文/标识符：小写归一，去停用词，长度≥2；
//   - 数字/版本：原样（小写无关）；
//   - CJK：连续汉字 run → 二元组（run 长 1 取该字），不停用、不缩窄。
//
// 实现：手工字节扫描，语义逐字等价于契约 §2.0 的正则
//
//	[A-Za-z][A-Za-z0-9_.\-]* | [0-9]+(?:\.[0-9]+)+ | [0-9]+ | [\p{Han}]+
//
// 换手工扫描有两个实测收益（13.8k chunk / 48MB 正文）：① 免掉 RE2 的 NFA 扫描
// （正则版 2.31s → 手工版 ~0.2s）；② token 以「原文字符串切片」给出，零分配
// （构建期由驻留池只复制唯一 token，见 doc.go internPool）。
// 差分单测（tokenizer_equiv_test.go）用正则参考实现逐条比对，防语义漂移。
func Tokenize(text string) []string {
	var out []string
	n := len(text)
	i := 0
	for i < n {
		c := text[i]
		switch {
		case isASCIILetter(c):
			// 标识符：[A-Za-z][A-Za-z0-9_.\-]*
			j := i + 1
			for j < n && isTokenCont(text[j]) {
				j++
			}
			t := strings.ToLower(text[i:j])
			if len(t) >= 2 && !stopwords[t] {
				out = append(out, t)
			}
			i = j
		case isDigit(c):
			// 数值：[0-9]+(\.[0-9]+)*（点后须有数字，否则点不成 token）
			j := i
			for j < n && isDigit(text[j]) {
				j++
			}
			for j < n && text[j] == '.' && j+1 < n && isDigit(text[j+1]) {
				j += 2
				for j < n && isDigit(text[j]) {
					j++
				}
			}
			t := text[i:j]
			if len(t) >= 2 { // 停用词表只含英文，数值不受停用词影响
				out = append(out, t)
			}
			i = j
		case c >= utf8.RuneSelf:
			r, size := utf8.DecodeRuneInString(text[i:])
			if !unicode.Is(unicode.Han, r) {
				i += size // 非汉字的其它字符：无 token，跳过
				continue
			}
			// 汉字 run：[\p{Han}]+ → 二元组
			j := i
			for j < n {
				r2, s2 := utf8.DecodeRuneInString(text[j:])
				if !unicode.Is(unicode.Han, r2) {
					break
				}
				j += s2
			}
			out = append(out, cjkBigrams(text[i:j])...)
			i = j
		default:
			i++ // 分隔符/标点/空白：无 token
		}
	}
	return out
}

// cjkBigrams 连续汉字 run → 二元组；run 长 1 则取该字。
// 用原文字符串切片给出（零分配；内容与 string(r[i:i+2]) 逐字相同）。
func cjkBigrams(run string) []string {
	out := make([]string, 0, len(run)/3+1)
	prevStart, prevEnd, cnt := -1, -1, 0
	for i := 0; i < len(run); {
		_, size := utf8.DecodeRuneInString(run[i:])
		if prevStart >= 0 {
			out = append(out, run[prevStart:i+size]) // 前一字起点 → 当前字终点
		}
		prevStart, prevEnd = i, i+size
		cnt++
		i += size
	}
	if cnt == 1 {
		out = append(out, run[prevStart:prevEnd])
	}
	return out
}

// isASCIILetter ASCII 字母。
func isASCIILetter(c byte) bool {
	return (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z')
}

// isDigit ASCII 数字。
func isDigit(c byte) bool { return c >= '0' && c <= '9' }

// isTokenCont 标识符续接字符：[A-Za-z0-9_.\-]。
func isTokenCont(c byte) bool {
	return isASCIILetter(c) || isDigit(c) || c == '_' || c == '.' || c == '-'
}

// isSignificant 显著 token：长度≥3 或含数字（标题通道的门槛判定用）。
func isSignificant(tok string) bool {
	if len(tok) >= 3 {
		return true
	}
	for _, r := range tok {
		if r >= '0' && r <= '9' {
			return true
		}
	}
	return false
}

// TitleText 组标题文本 = path 文件名（去扩展名）+ section 标题。
func TitleText(path, section string) string {
	return baseName(path) + " " + section
}

// baseName 取路径末段并去扩展名（兼容 / 与 \ 分隔）。
func baseName(p string) string {
	if i := strings.LastIndexAny(p, "/\\"); i >= 0 {
		p = p[i+1:]
	}
	if j := strings.LastIndexByte(p, '.'); j > 0 {
		p = p[:j]
	}
	return p
}
