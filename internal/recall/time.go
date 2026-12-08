package recall

import (
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/Yorha9e/qaq-agent/internal/model"
)

// query 时间线索正则（契约 §2.3）。
var (
	dateRe  = regexp.MustCompile(`(\d{4})-(\d{1,2})-(\d{1,2})`)
	cnMonRe = regexp.MustCompile(`(\d{4})年(\d{1,2})月`)
	verRe   = regexp.MustCompile(`v?(\d+\.\d+(?:\.\d+)*)`)
)

// timeKeywords 时间关键词（现行|最新|生效|历史|旧版|当前|current|latest|version|deprecated）。
var timeKeywords = []string{
	"现行", "最新", "生效", "历史", "旧版", "当前",
	"current", "latest", "version", "deprecated",
}

// timeTier 命中档位（越小越优）：日期精确 > 日期邻近 > 版本匹配 > active 关键词。
const (
	tierDateExact = 0
	tierDateAdj   = 1
	tierVersion   = 2
	tierActive    = 3
)

// timeChannel ③时间通道：query 时间线索 → 命中条件 =
// 条目 Date 等于/邻近 query 日期、或条目 Version 匹配、或（关键词语境下）status=active。
// 无任何线索 → 空路（不硬凑候选）。排序：日期精确 > 版本匹配 > active 优先 > Date 新→旧，chunk_id 收尾。
//
// 返回 (有序 chunkID, 授予「合格证据」资格的 chunkID 集合)：
// tier3（关键词 + active）只进候选池（召回价值），**不**授予资格——否则任意 active 条目
// 都会被时间关键词洗成合格证据，零合格证据→A4 的 fail-closed 语义失效（契约 §2.3/§4）。
// 只有日期精确/邻近（tier0/1）与版本匹配（tier2）才授予资格。
func (idx *Index) timeChannel(query string, vis Visibility) ([]string, map[string]bool) {
	dateKey, hasDate := extractDateKey(query)
	verKey, hasVer := extractVersionKey(query)
	hasKw := hasTimeKeyword(query)
	if !hasDate && !hasVer && !hasKw {
		return nil, nil // 无任何时间线索：空路
	}

	type cand struct {
		id     string
		tier   int
		active bool
		date   string
	}
	var cands []cand
	var qual map[string]bool
	for _, cid := range idx.order {
		d := idx.docs[cid]
		if !idx.visible(cid, vis) {
			continue
		}
		active := d.status == model.StatusActive || d.status == model.StatusPending
		tier := -1
		if hasDate {
			if t := dateTier(d.date, dateKey); t >= 0 {
				tier = t // 0 精确 / 1 邻近
			}
		}
		if tier < 0 && hasVer && d.entities[verKey] {
			tier = tierVersion // 版本 token 命中（与实体抽取同一归一）
		}
		if tier < 0 && hasKw && active {
			tier = tierActive
		}
		if tier >= 0 {
			cands = append(cands, cand{id: cid, tier: tier, active: active, date: d.date})
			if tier < tierActive {
				// 日期精确/邻近、版本匹配 → 授予资格（tier3 关键词+active 不授予）。
				if qual == nil {
					qual = map[string]bool{}
				}
				qual[cid] = true
			}
		}
	}
	// 排序：tier 升序 → active 优先 → Date 新→旧 → chunk_id 收尾（可复现）。
	sort.Slice(cands, func(i, j int) bool {
		a, b := &cands[i], &cands[j]
		if a.tier != b.tier {
			return a.tier < b.tier
		}
		if a.active != b.active {
			return a.active // active 优先
		}
		if a.date != b.date {
			return a.date > b.date // 新→旧（YYYY-MM-DD 字典序=时间序）
		}
		return a.id < b.id
	})
	k := idx.cfg.PerChannelK
	if k > 0 && len(cands) > k {
		cands = cands[:k]
	}
	out := make([]string, len(cands))
	for i := range cands {
		out[i] = cands[i].id
	}
	return out, qual
}

// extractDateKey 取 query 首个日期线索，归一为 "YYYY-MM-DD" 或 "YYYY-MM"。
func extractDateKey(q string) (string, bool) {
	if m := dateRe.FindStringSubmatch(q); m != nil {
		return fmt.Sprintf("%04s-%02s-%02s", m[1], pad2(m[2]), pad2(m[3])), true
	}
	if m := cnMonRe.FindStringSubmatch(q); m != nil {
		return fmt.Sprintf("%04s-%02s", m[1], pad2(m[2])), true
	}
	return "", false
}

// pad2 月份/日期补零（%02s 不补零，手动处理）。
func pad2(s string) string {
	if len(s) == 1 {
		return "0" + s
	}
	return s
}

// extractVersionKey 取 query 首个版本线索，去 v 前缀（与实体版本 token 同一归一）。
func extractVersionKey(q string) (string, bool) {
	if m := verRe.FindStringSubmatch(q); m != nil {
		return m[1], true
	}
	return "", false
}

// hasTimeKeyword 是否含时间关键词（英文大小写不敏感）。
func hasTimeKeyword(q string) bool {
	lq := strings.ToLower(q)
	for _, kw := range timeKeywords {
		if strings.Contains(lq, kw) {
			return true
		}
	}
	return false
}

// dateTier 判 doc.Date 与 query dateKey 的匹配档：-1 不匹配，0 精确，1 邻近（同年月不同日）。
func dateTier(docDate, qKey string) int {
	if docDate == "" || qKey == "" {
		return -1
	}
	if docDate == qKey {
		return tierDateExact
	}
	// doc.Date 形如 YYYY-MM-DD；比较年到月。
	if len(docDate) >= 7 && len(qKey) >= 7 && docDate[:7] == qKey[:7] {
		if len(qKey) == 7 {
			return tierDateExact // query 只给到月：同年月即精确
		}
		return tierDateAdj // query 给到日、doc 同年月异日 → 邻近
	}
	return -1
}
