// Package bench 是 QAQ 评测 runner：三层基线对照 + 四指标 + 路由质量指标，
// 以及风险路由后处理实验台（bands 扫描 / 信号消融 / 权重校准，全部事后计算零 LLM）。
//
// 契约：BUILD-CONTRACT-BENCH.md（唯一契约）。本包是 internal/server、internal/pipeline、
// internal/credit、internal/prompt、internal/client 等既有包的**消费者**，不改其对外行为。
//
//	question.go       题集 schema + 载入 + 分层抽样
//	judge.go          judge-v2 prompt + 输出解析 + 留证
//	evidencetext.go   证据 sidecar / SourceRef / manifest + SQLite 精确只读导出
//	judge_v3.go       独立证据感知 judge-v3 prompt + 契约 + 留证
//	scorer.go         指标（串扰/可回查/升级精准率含可接受动作集）+ 引用抽取 + 成本模型
//	runner.go      三基线执行编排 + 结果 JSONL
//	postprocess.go bands 扫描 / 成本比敏感性 / 信号消融 / 权重校准（纯后处理）
package bench

import (
	"bufio"
	"encoding/json"
	"fmt"
	"math/rand"
	"os"
	"sort"
	"strings"
)

// Question 是 bench-questions-v0.jsonl 的一条（12 字段，字段序固定）。
type Question struct {
	ID            string          `json:"id"`
	Origin        string          `json:"origin"`
	Type          string          `json:"type"`
	Question      string          `json:"question"`
	ProjectDomain json.RawMessage `json:"project_domain"` // string | []string | null
	ExpectAction  string          `json:"expect_action"`
	ExpectRefs    []string        `json:"expect_refs"`
	GoldAnswer    string          `json:"gold_answer"`
	AnswerFacts   []string        `json:"answer_facts"`
	Judging       string          `json:"judging"`
	Split         string          `json:"split"`
	Notes         string          `json:"notes"`
}

// Domains 解析 project_domain 为字符串列表（单源→1 元素；多源→多元素；null→空）。
func (q *Question) Domains() []string {
	raw := strings.TrimSpace(string(q.ProjectDomain))
	if raw == "" || raw == "null" {
		return nil
	}
	var s string
	if err := json.Unmarshal(q.ProjectDomain, &s); err == nil {
		if s == "" {
			return nil
		}
		return []string{s}
	}
	var list []string
	if err := json.Unmarshal(q.ProjectDomain, &list); err == nil {
		return list
	}
	return nil
}

// PrimaryDomain 返回首选项目域（列表取首个；null 返回空）。
func (q *Question) PrimaryDomain() string {
	d := q.Domains()
	if len(d) == 0 {
		return ""
	}
	return d[0]
}

// IsRubric 是否为 rubric 判题。
func (q *Question) IsRubric() bool { return q.Judging == "rubric" }

// LoadQuestions 载入题集 JSONL（UTF-8，逐行一条）。
func LoadQuestions(path string) ([]Question, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	var out []Question
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	line := 0
	for sc.Scan() {
		line++
		t := strings.TrimSpace(sc.Text())
		if t == "" {
			continue
		}
		var q Question
		if err := json.Unmarshal([]byte(t), &q); err != nil {
			return nil, fmt.Errorf("bench: 解析题集第 %d 行失败: %w", line, err)
		}
		out = append(out, q)
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// FilterSplit 按 split 过滤（tune/valid；空则全取）。
func FilterSplit(qs []Question, split string) []Question {
	if split == "" {
		return qs
	}
	var out []Question
	for _, q := range qs {
		if q.Split == split {
			out = append(out, q)
		}
	}
	return out
}

// FilterExpectAction 按 expect_action 过滤（空则全取）。
func FilterExpectAction(qs []Question, action string) []Question {
	if action == "" {
		return qs
	}
	var out []Question
	for _, q := range qs {
		if q.ExpectAction == action {
			out = append(out, q)
		}
	}
	return out
}

// FilterOrigins 按 origin 过滤（空则全取）。
func FilterOrigins(qs []Question, origin string) []Question {
	if origin == "" {
		return qs
	}
	var out []Question
	for _, q := range qs {
		if q.Origin == origin {
			out = append(out, q)
		}
	}
	return out
}

// StratifiedSample 按 key 函数分层抽样，取 n 条（seed 固定可复现）。
//
// 分配用最大余数法（largest remainder）：
//   - n ≥ 层数：每个非空层至少 1 条，余数大的层多取；
//   - n < 层数：层数多于配额，无法「每层至少 1」——按层大小取前 n 层（各 1 条），
//     保证返回条数**恰好** n（F13：此前会返回 > n）。
//
// 层内用 seed 随机选取。返回保序（按原题集顺序）以便执行编排稳定。
func StratifiedSample(qs []Question, n int, key func(Question) string, seed int64) []Question {
	if n <= 0 || n >= len(qs) {
		return append([]Question(nil), qs...)
	}
	// 分组（保持组内原序）
	groups := map[string][]Question{}
	var order []string
	for _, q := range qs {
		k := key(q)
		if _, ok := groups[k]; !ok {
			order = append(order, k)
		}
		groups[k] = append(groups[k], q)
	}
	total := len(qs)
	quota := map[string]int{}
	remainders := map[string]float64{}
	assigned := 0
	if len(order) <= n {
		// 每非空层至少 1（n ≥ 层数）
		for _, k := range order {
			exact := float64(n) * float64(len(groups[k])) / float64(total)
			base := int(exact)
			if base < 1 {
				base = 1
			}
			if base > len(groups[k]) {
				base = len(groups[k])
			}
			quota[k] = base
			remainders[k] = exact - float64(int(exact))
			assigned += base
		}
		// 超配：按余数从小到大减（但不低于 1）
		for assigned > n {
			minK := ""
			for _, k := range order {
				if quota[k] > 1 {
					if minK == "" || remainders[k] < remainders[minK] {
						minK = k
					}
				}
			}
			if minK == "" {
				break
			}
			quota[minK]--
			assigned--
		}
		// 欠配：按余数从大到加（不超过组大小）
		for assigned < n {
			maxK := ""
			for _, k := range order {
				if quota[k] < len(groups[k]) {
					if maxK == "" || remainders[k] > remainders[maxK] {
						maxK = k
					}
				}
			}
			if maxK == "" {
				break
			}
			quota[maxK]++
			assigned++
		}
	} else {
		// 层数 > n：无法每层至少 1 → 按层大小取前 n 层（并列时余数大者优先），各取 1 条。
		ranked := append([]string(nil), order...)
		sort.SliceStable(ranked, func(i, j int) bool {
			ri := float64(n) * float64(len(groups[ranked[i]])) / float64(total)
			rj := float64(n) * float64(len(groups[ranked[j]])) / float64(total)
			if ri != rj {
				return ri > rj
			}
			return ranked[i] < ranked[j] // 稳定：同余数按层名（确定性）
		})
		for _, k := range ranked[:n] {
			quota[k] = 1
			assigned++
		}
	}
	// 组内随机选
	picked := map[string]bool{}
	for _, k := range order {
		g := groups[k]
		want := quota[k]
		if want <= 0 {
			continue
		}
		if want >= len(g) {
			for _, q := range g {
				picked[q.ID] = true
			}
			continue
		}
		r := rand.New(rand.NewSource(seed + int64(len(k)))) // 每层独立但确定性
		perm := r.Perm(len(g))
		for i := 0; i < want; i++ {
			picked[g[perm[i]].ID] = true
		}
	}
	// 保序返回
	out := make([]Question, 0, n)
	for _, q := range qs {
		if picked[q.ID] {
			out = append(out, q)
		}
	}
	return out
}

// OrderGrouped 按 project_domain 主域分组排序（同域聚在一起，测缓存复用）。
// 空域排最后；组内保原序。域的首现次序按题集原序确定（非排序比较次序）。
func OrderGrouped(qs []Question) []Question {
	out := append([]Question(nil), qs...)
	// 先按原序首现确定每个域的 rank（避免依赖排序比较次序）
	rank := map[string]int{}
	next := 0
	for _, q := range qs {
		d := q.PrimaryDomain()
		if d == "" {
			continue
		}
		if _, ok := rank[d]; !ok {
			rank[d] = next
			next++
		}
	}
	rankOf := func(q Question) int {
		if q.PrimaryDomain() == "" {
			return 1 << 30
		}
		return rank[q.PrimaryDomain()]
	}
	// 稳定排序：按域 rank，域内保原序（用 index  tie-break）
	idx := map[string]int{}
	for i, q := range qs {
		idx[q.ID] = i
	}
	// 简单插入按 (rank, 原 index) 排序
	sortByKey(out, func(a, b Question) bool {
		ra, rb := rankOf(a), rankOf(b)
		if ra != rb {
			return ra < rb
		}
		return idx[a.ID] < idx[b.ID]
	})
	return out
}

// OrderInterleaved 题集原序打散（seed=42）——与 grouped 对照测缓存/延迟差异。
func OrderInterleaved(qs []Question, seed int64) []Question {
	out := append([]Question(nil), qs...)
	r := rand.New(rand.NewSource(seed))
	r.Shuffle(len(out), func(i, j int) { out[i], out[j] = out[j], out[i] })
	return out
}

// sortByKey 稳定选择排序（题集规模小，O(n^2) 可接受；避免引入 sort 包的额外语义）。
func sortByKey(qs []Question, less func(a, b Question) bool) {
	for i := 1; i < len(qs); i++ {
		for j := i; j > 0 && less(qs[j], qs[j-1]); j-- {
			qs[j], qs[j-1] = qs[j-1], qs[j]
		}
	}
}
