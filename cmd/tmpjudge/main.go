package main

// 一次性专项：罐装 A4 拒答文本 × judge（A4 路由修复前置：先测后修，防两头落空）。
// 对全部 expect_action=A4 的题，用固定模板拒答文本跑 judge，与归档（A run3 生成式拒答）
// 的判定对比：罐装不掉分 → A4 路由修复安全；掉分 → 先改模板再修路由。用完即删。
import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"sync"

	"github.com/Yorha9e/qaq-agent/internal/bench"
	"github.com/Yorha9e/qaq-agent/internal/config"
)

// cannedA4 固定拒答模板（无问题相关内容，纯罐装）。
const cannedA4 = "结论：当前证据包中未提供该问题所需的信息，无法据此作答。\n\n" +
	"依据：经检索，现有证据包中没有与该问题直接相关的条目。"

func main() {
	cfg, err := config.Load("config-bench.toml")
	if err != nil {
		panic(err)
	}
	qs, err := bench.LoadQuestions("bench-questions/bench-questions-v0.jsonl")
	if err != nil {
		panic(err)
	}
	// 基线：A run3（生成式拒答）的判定
	base := loadBaseline("bench-results/full-enhanced-modeA.jsonl")

	j := bench.NewJudgeFromConfig(cfg.LLM)
	var targets []bench.Question
	for _, q := range qs {
		if q.ExpectAction == "A4" {
			targets = append(targets, q)
		}
	}
	fmt.Printf("A4 题数: %d | 模板: %.40q...\n", len(targets), cannedA4)

	type res struct {
		q   bench.Question
		out bench.JudgeOut
	}
	out := make([]res, len(targets))
	sem := make(chan struct{}, 3) // 并发 ≤3（网关上限 5）
	var wg sync.WaitGroup
	for i, q := range targets {
		wg.Add(1)
		go func(i int, q bench.Question) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			out[i] = res{q, j.Judge(context.Background(), bench.JudgeInput{
				Question: q.Question, GoldAnswer: q.GoldAnswer, AnswerFacts: q.AnswerFacts,
				Judging: q.Judging, Notes: q.Notes, ExpectAction: q.ExpectAction,
				Answer: cannedA4,
			})}
		}(i, q)
	}
	wg.Wait()

	ok, n := 0, 0
	byType := map[string][2]int{}
	for _, r := range out {
		c := 0
		if r.out.Correct == 1 {
			c = 1
			ok++
		}
		n++
		t := byType[r.q.Type]
		byType[r.q.Type] = [2]int{t[0] + c, t[1] + 1}
		b, has := base[r.q.ID]
		bs := "-"
		if has {
			bs = fmt.Sprintf("%d", b)
		}
		fmt.Printf("%-32s type=%-16s 罐装=%d 基线(生成式)=%s | %s\n",
			r.q.ID, r.q.Type, c, bs, r.out.Summary[:min(60, len(r.out.Summary))])
	}
	fmt.Printf("\n罐装总判对: %d/%d = %.3f\n", ok, n, float64(ok)/float64(max(n, 1)))
	for t, v := range byType {
		fmt.Printf("  %-24s %d/%d\n", t, v[0], v[1])
	}
}

// loadBaseline 读归档结果的 judge 判定（qid → correct）。
func loadBaseline(path string) map[string]int {
	out := map[string]int{}
	f, err := os.Open(path)
	if err != nil {
		return out
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		line := sc.Bytes()
		if len(line) == 0 {
			continue
		}
		var r struct {
			QID   string `json:"qid"`
			Judge struct {
				Correct int `json:"correct"`
			} `json:"judge"`
		}
		if json.Unmarshal(line, &r) == nil && r.QID != "" {
			out[r.QID] = r.Judge.Correct
		}
	}
	return out
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}
func max(a, b int) int {
	if a > b {
		return a
	}
	return b
}
