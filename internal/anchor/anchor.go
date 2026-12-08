// Package anchor 实现 SourceRef 的确定性解析（对应设计 §3.2）：
//
//	SourceRef = 路径#节路径~块序号 （+ 摘录前后缀指纹）
//
// 解析流程：路径定位 → 摘录比对 → 邻域搜索 → 失败报「锚点漂移」。
// 本包与 internal/vector（概率性）严格分离：这里是纯确定性，不碰向量。
package anchor

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/Yorha9e/qaq-agent/internal/model"
)

// 状态（对应 anchor 信号与 /v1/resolve 出参）。
const (
	StateResolved   = "resolved"   // 干净命中
	StateDrifted    = "drifted"    // 漂移后重定位（块序号/内容位移）
	StateUnresolved = "unresolved" // 解析失败（不可引用）
)

// Ref 是解析后的 SourceRef。
type Ref struct {
	Path     string
	Section  string
	BlockIdx int
}

// Parse 解析 "path#section~block_idx"；block_idx 缺省为 0。
func Parse(s string) (Ref, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return Ref{}, fmt.Errorf("anchor: 空 SourceRef")
	}
	path := s
	section := ""
	block := 0
	if i := strings.IndexByte(s, '#'); i >= 0 {
		path = s[:i]
		rest := s[i+1:]
		if j := strings.IndexByte(rest, '~'); j >= 0 {
			section = rest[:j]
			if n, err := strconv.Atoi(rest[j+1:]); err == nil {
				block = n
			}
		} else {
			section = rest
		}
	}
	if path == "" {
		return Ref{}, fmt.Errorf("anchor: SourceRef 缺路径: %q", s)
	}
	return Ref{Path: path, Section: section, BlockIdx: block}, nil
}

// String 还原为规范 SourceRef。
func (r Ref) String() string {
	if r.Section == "" && r.BlockIdx == 0 {
		return r.Path + "#~0"
	}
	return fmt.Sprintf("%s#%s~%d", r.Path, r.Section, r.BlockIdx)
}

// Entry 是参与解析的最小条目视图（服务端从 store 行映射而来）。
type Entry struct {
	ID          string
	Path        string
	Section     string
	BlockIdx    int
	Text        string
	QuotePrefix string
	QuoteSuffix string
	// Status 时效状态（active/pending/historical）：同一锚点多版本并存时用于择优。
	Status string
	// Version 版本号：同锚点多版本并存时用于择优（越大越新）。
	Version int
}

// Result 是解析结果。
type Result struct {
	Entry *Entry
	State string
	Note  string
}

// Resolve 对一组条目解析 ref（expectQuote 为调用方提供的期望摘录，可空）。
//
//	路径定位 → 同锚点多版本择优(section+block+摘录指纹比对) → 邻域(section 命中但块位移 / 摘录重定位) → unresolved
//
// 同锚点（section+block）可能有多版本并存（supersede 后新旧两版同时在库）：
// 无摘录时优先当前生效版；有摘录时用摘录指纹消歧，若摘录命中的是历史版本 → drifted
// （引用指向了已被 supersede 的旧结论，锚点已漂移到新版）。
func Resolve(entries []Entry, ref Ref, expectQuote string) Result {
	// 1. 路径定位
	var samePath []*Entry
	for i := range entries {
		if entries[i].Path == ref.Path {
			samePath = append(samePath, &entries[i])
		}
	}
	if len(samePath) == 0 {
		return Result{State: StateUnresolved, Note: "路径不存在"}
	}
	// 2. 同锚点候选（可能多版本并存）
	var atAnchor []*Entry
	for _, e := range samePath {
		if e.Section == ref.Section && e.BlockIdx == ref.BlockIdx {
			atAnchor = append(atAnchor, e)
		}
	}
	if len(atAnchor) > 0 {
		if expectQuote == "" {
			best := pickCurrent(atAnchor)
			return Result{Entry: best, State: StateResolved, Note: "精确命中（当前生效版本）"}
		}
		// 有期望摘录：先用摘录指纹在同锚点内消歧
		var quoted []*Entry
		for _, e := range atAnchor {
			if quoteMatch(e, expectQuote) {
				quoted = append(quoted, e)
			}
		}
		if len(quoted) > 0 {
			best := pickCurrent(quoted)
			if cur := pickCurrent(atAnchor); cur.ID != best.ID {
				return Result{Entry: best, State: StateDrifted, Note: "摘录命中历史版本，当前生效版本已更新"}
			}
			return Result{Entry: best, State: StateResolved, Note: "精确命中"}
		}
		// 摘录在别处命中 → 跨块重定位（先于"内容已变"）
		for _, e := range samePath {
			if quoteMatch(e, expectQuote) {
				return Result{Entry: e, State: StateDrifted, Note: "按摘录重定位到相邻块"}
			}
		}
		// 块序号对上但期望摘录不符（内容被改）
		return Result{Entry: pickCurrent(atAnchor), State: StateDrifted, Note: "摘录与正文不符（内容已变）"}
	}
	// 3. 邻域：section 命中但块序号位移（漂移重定位）
	var sameSection []*Entry
	for _, e := range samePath {
		if e.Section == ref.Section {
			sameSection = append(sameSection, e)
		}
	}
	if len(sameSection) > 0 {
		e := pickCurrent(sameSection)
		return Result{Entry: e, State: StateDrifted, Note: fmt.Sprintf("块序号 %d→%d 已重定位", ref.BlockIdx, e.BlockIdx)}
	}
	// 4. 邻域：按期望摘录跨块重定位
	if expectQuote != "" {
		for _, e := range samePath {
			if quoteMatch(e, expectQuote) {
				return Result{Entry: e, State: StateDrifted, Note: "按摘录重定位到相邻块"}
			}
		}
	}
	return Result{State: StateUnresolved, Note: "路径存在但节/块/摘录均不符"}
}

// quoteMatch 摘录指纹匹配：期望摘录与条目前指纹逐字相等（最强信号），
// 或期望摘录出现在正文中（宽松信号）。
func quoteMatch(e *Entry, quote string) bool {
	if quote == "" {
		return true
	}
	if e.QuotePrefix != "" && e.QuotePrefix == quote {
		return true
	}
	return containsQuote(e.Text, quote)
}

// pickCurrent 在同锚点/同节的多个版本中择优：当前生效 > 待确认 > 历史结论；同档取版本号大者。
func pickCurrent(list []*Entry) *Entry {
	if len(list) == 0 {
		return nil
	}
	best := list[0]
	for _, e := range list[1:] {
		if betterVersion(e, best) {
			best = e
		}
	}
	return best
}

// betterVersion 比较两个候选版本谁更新（生效 > 待确认 > 历史；同档版本号大者更新）。
func betterVersion(a, b *Entry) bool {
	ra, rb := statusRank(a.Status), statusRank(b.Status)
	if ra != rb {
		return ra < rb
	}
	return a.Version > b.Version
}

// statusRank 时效状态排序位（越小越新）。
func statusRank(status string) int {
	switch status {
	case model.StatusActive:
		return 0
	case model.StatusPending:
		return 1
	case model.StatusHistorical:
		return 2
	default:
		return 3
	}
}

// containsQuote 判断正文是否包含期望摘录。
func containsQuote(text, quote string) bool {
	if quote == "" {
		return true
	}
	return strings.Contains(text, quote)
}

// ResolveRef 便捷入口：直接传 SourceRef 字符串（无期望摘录）。
func ResolveRef(entries []Entry, sourceRef string) Result {
	return ResolveRefQuote(entries, sourceRef, "")
}

// ResolveRefQuote 便捷入口：传 SourceRef + 期望摘录。
func ResolveRefQuote(entries []Entry, sourceRef, expectQuote string) Result {
	ref, err := Parse(sourceRef)
	if err != nil {
		return Result{State: StateUnresolved, Note: err.Error()}
	}
	return Resolve(entries, ref, expectQuote)
}

// MakeRef 由条目字段构造 SourceRef。
func MakeRef(path, section string, blockIdx int) string {
	return Ref{Path: path, Section: section, BlockIdx: blockIdx}.String()
}
