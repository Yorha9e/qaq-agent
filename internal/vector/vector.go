// Package vector 实现向量索引层（对应设计 §6.2 / 硬约束 1·2·4）：
// flat 暴力 + 余弦 + Filter 预过滤（float32）。
//
// 正交铁律：本包只做「概率性检索」，与 internal/anchor（确定性）严格分离。
// 向量索引 = 可重建派生物：事实源在 SQLite 条目/块，索引删除不丢事实。
// Filter 只下推 project_id / scope 两个键；出现其他键→ErrUnsupported（绝不静默忽略）。
package vector

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"

	"github.com/Yorha9e/qaq-agent/internal/model"
)

// ErrUnsupported 是 Filter 不支持的哨兵错误（项目隔离/视图不可绕过靠它）。
var ErrUnsupported = errors.New("vector: filter 键或操作不支持")

// Item 是参与检索的一个向量单元（一个 chunk）。
type Item struct {
	ID      string
	Vec     []float32
	Project string // project_id
	Scope   string
	Status  string
}

// Filter 是请求期下推的检索过滤器（仅 project_id / scope）。
type Filter struct {
	ProjectID string
	Scope     string
}

// allowedFilterKeys 是向量层唯一支持的下推键集合。
var allowedFilterKeys = map[string]bool{"project_id": true, "scope": true}

// ParseFilter 从原始 filter JSON 解析；出现非白名单键即返回 ErrUnsupported。
func ParseFilter(raw json.RawMessage) (Filter, error) {
	var f Filter
	if len(raw) == 0 || string(raw) == "null" {
		return f, nil
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return f, fmt.Errorf("%w: filter 非对象: %v", ErrUnsupported, err)
	}
	for k := range m {
		if !allowedFilterKeys[k] {
			return f, fmt.Errorf("%w: %q", ErrUnsupported, k)
		}
	}
	if v, ok := m["project_id"]; ok {
		s, err := parseFilterString(v, "project_id")
		if err != nil {
			return Filter{}, err
		}
		f.ProjectID = s
	}
	if v, ok := m["scope"]; ok {
		s, err := parseFilterString(v, "scope")
		if err != nil {
			return Filter{}, err
		}
		f.Scope = s
	}
	return f, nil
}

// parseFilterString 解析 filter 的字符串值：类型不符（数字/布尔/数组/对象/null）一律 ErrUnsupported。
// 绝不静默吞掉——项目隔离靠 filter 生效，静默失效等于隔离失效（硬约束 4）。
func parseFilterString(raw json.RawMessage, key string) (string, error) {
	if strings.TrimSpace(string(raw)) == "null" {
		return "", fmt.Errorf("%w: %q 不能为 null", ErrUnsupported, key)
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return "", fmt.Errorf("%w: %q 必须是字符串（收到 %s）", ErrUnsupported, key, kindOf(raw))
	}
	return s, nil
}

// kindOf 粗判 JSON 值类型（用于错误信息，不做完整解析）。
func kindOf(raw json.RawMessage) string {
	t := strings.TrimSpace(string(raw))
	switch {
	case t == "":
		return "空"
	case t == "null":
		return "null"
	case t == "true" || t == "false":
		return "布尔"
	case strings.HasPrefix(t, "["):
		return "数组"
	case strings.HasPrefix(t, "{"):
		return "对象"
	case strings.HasPrefix(t, `"`):
		return "字符串"
	default:
		return "数字"
	}
}

// Match 判断条目是否满足请求 filter（不含 claims 可见性，也不含失效硬过滤）。
// project_id 过滤包含 global 共享基座（项目域召回通用规则）。
func (f Filter) Match(it Item) bool {
	if it.Status == model.StatusDeprecated {
		return false // 已失效：硬过滤，绝不出现在 hits
	}
	if f.ProjectID != "" {
		if it.Project != f.ProjectID && it.Scope != model.ScopeGlobal {
			return false
		}
	}
	if f.Scope != "" && it.Scope != f.Scope {
		return false
	}
	return true
}

// Cosine 计算两个 float32 向量的余弦相似度；零向量返回 0。
func Cosine(a, b []float32) float64 {
	if len(a) != len(b) || len(a) == 0 {
		return 0
	}
	var dot, na, nb float64
	for i := range a {
		dot += float64(a[i]) * float64(b[i])
		na += float64(a[i]) * float64(a[i])
		nb += float64(b[i]) * float64(b[i])
	}
	if na == 0 || nb == 0 {
		return 0
	}
	return dot / (math.Sqrt(na) * math.Sqrt(nb))
}

// Scored 是一条命中。
type Scored struct {
	Item Item
	Sim  float64
}

// Index 是内存扁平索引（可随时从 chunks/vectors 重建）。
type Index struct {
	items []Item
}

// New 建空索引。
func New() *Index { return &Index{} }

// Set 全量替换索引内容。
func (idx *Index) Set(items []Item) { idx.items = items }

// Add 追加/更新一个单元（按 ID）。
func (idx *Index) Add(it Item) {
	for i := range idx.items {
		if idx.items[i].ID == it.ID {
			idx.items[i] = it
			return
		}
	}
	idx.items = append(idx.items, it)
}

// SetStatus 仅更新某单元状态，保留其余字段（尤其向量，避免抹掉 embedding）。
func (idx *Index) SetStatus(id, status string) {
	for i := range idx.items {
		if idx.items[i].ID == id {
			idx.items[i].Status = status
			return
		}
	}
}

// Len 返回索引单元数。
func (idx *Index) Len() int { return len(idx.items) }

// All 返回全部单元（调用方只读，勿改）。
func (idx *Index) All() []Item { return idx.items }

// Search 暴力召回：对通过 filter 的单元算余弦，按 sim 降序取前 k。
func (idx *Index) Search(queryVec []float32, f Filter, k int) []Scored {
	if k <= 0 {
		k = 20
	}
	out := make([]Scored, 0, k)
	for _, it := range idx.items {
		if !f.Match(it) {
			continue
		}
		out = append(out, Scored{Item: it, Sim: Cosine(queryVec, it.Vec)})
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Sim != out[j].Sim {
			return out[i].Sim > out[j].Sim
		}
		return out[i].Item.ID < out[j].Item.ID // 稳定次序：sim 相等按 ID
	})
	if len(out) > k {
		out = out[:k]
	}
	return out
}

// SourceRefOf 由 chunk 元数据拼一个占位 SourceRef（实际由 server 用 entry 字段拼）。
func SourceRefOf(path, section string, block int) string {
	if section == "" {
		section = "~"
	}
	return strings.TrimSuffix(path, "#") + "#" + section + "~" + fmt.Sprintf("%d", block)
}
