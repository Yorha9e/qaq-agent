// Package adapter 是多源格式适配器（对应设计 §3.1 三粒度分离）：
// 源文件 → []Block（段落=语法边界）；Block 再由 server 聚合成条目(entry)与块(chunk)。
// 闭环必做三格式：md / 纯文本·会议记录 / 结构化条目。OCR/ASR = 演进（此处不实现）。
package adapter

import (
	"fmt"
	"strings"
)

// Format 枚举。
const (
	FormatMD         = "md"
	FormatText       = "text"
	FormatStructured = "structured"
)

// SupportedFormats 返回支持的格式集。
func SupportedFormats() []string { return []string{FormatMD, FormatText, FormatStructured} }

// Block 是一个语法段落（adapter 天然边界），后续成为条目/chunk。
type Block struct {
	Section     string // md=标题文本；text/structured=空（靠 block_idx 定位）
	BlockIdx    int    // 文件内序号
	Text        string // 正文
	QuotePrefix string // 摘录前指纹（前 quoteLen 字符）
	QuoteSuffix string // 摘录后指纹（后 quoteLen 字符）
}

const quoteLen = 16

func fingerprint(text string) (string, string) {
	text = strings.TrimSpace(text)
	if len(text) <= quoteLen {
		return text, text
	}
	// 按字符而非字节截断，避免中文被切坏。
	r := []rune(text)
	if len(r) <= quoteLen {
		return string(r), string(r)
	}
	return string(r[:quoteLen]), string(r[len(r)-quoteLen:])
}

// Parse 按格式切块。未知格式返回错误（调用方转 400，不静默）。
func Parse(format, content string) ([]Block, error) {
	switch format {
	case FormatMD:
		return parseMD(content), nil
	case FormatText:
		return parseText(content), nil
	case FormatStructured:
		return parseStructured(content), nil
	default:
		return nil, fmt.Errorf("adapter: 不支持的格式 %q（支持 %v）", format, SupportedFormats())
	}
}

// parseMD 按标题树切节：每个有正文的标题成为一条 Block。
func parseMD(content string) []Block {
	lines := strings.Split(content, "\n")
	var blocks []Block
	section := ""
	var body []string
	idx := 0
	flush := func() {
		text := strings.TrimSpace(strings.Join(body, "\n"))
		if text != "" {
			p, s := fingerprint(text)
			blocks = append(blocks, Block{Section: section, BlockIdx: idx, Text: text, QuotePrefix: p, QuoteSuffix: s})
			idx++
		}
		body = nil
	}
	for _, ln := range lines {
		t := strings.TrimSpace(ln)
		if strings.HasPrefix(t, "#") {
			// 新标题：先flush上一节
			flush()
			section = strings.TrimSpace(strings.TrimLeft(t, "#"))
			continue
		}
		body = append(body, ln)
	}
	flush()
	return blocks
}

// parseText 会议记录/纯文本：按空行分段，每段一条 Block。
func parseText(content string) []Block {
	paras := splitParagraphs(content)
	var blocks []Block
	for i, p := range paras {
		text := strings.TrimSpace(p)
		if text == "" {
			continue
		}
		pre, suf := fingerprint(text)
		blocks = append(blocks, Block{Section: "", BlockIdx: len(blocks), Text: text, QuotePrefix: pre, QuoteSuffix: suf})
		_ = i
	}
	return blocks
}

// parseStructured 结构化：一行一条 Block（跳过空行与 # 注释行）。
func parseStructured(content string) []Block {
	var blocks []Block
	for _, ln := range strings.Split(content, "\n") {
		t := strings.TrimSpace(ln)
		if t == "" || strings.HasPrefix(t, "#") {
			continue
		}
		pre, suf := fingerprint(t)
		blocks = append(blocks, Block{Section: "", BlockIdx: len(blocks), Text: t, QuotePrefix: pre, QuoteSuffix: suf})
	}
	return blocks
}

// splitParagraphs 按一个或多个空行分段。
func splitParagraphs(content string) []string {
	content = strings.ReplaceAll(content, "\r\n", "\n")
	raw := strings.Split(content, "\n\n")
	// 也处理 3+ 连续换行
	var out []string
	for _, chunk := range raw {
		for _, sub := range strings.Split(chunk, "\n\n\n") {
			out = append(out, sub)
		}
	}
	return out
}
