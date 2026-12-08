package recall

import (
	"fmt"
	"testing"
)

// benchDocs 合成 13.8k 量级语料（贴近真实分布：中文正文 + 标识符/版本/数值），
// 用于 `go test -bench` 复现构建与检索耗时（真实语料见 PERFORMANCE.md）。
func benchDocs(n int) []Doc {
	words := []string{"构建", "发布", "灾备", "审核", "限流", "超时", "灰度", "回滚", "监控", "告警"}
	idents := []string{"getUserName", "user_id", "rate-limit", "max_tokens", "bge-m3", "HTTP", "RTO", "SOC2", "v1.2.3"}
	docs := make([]Doc, 0, n)
	for i := 0; i < n; i++ {
		var b []byte
		for j := 0; j < 120; j++ {
			b = append(b, words[(i+j)%len(words)]...)
			b = append(b, ' ')
			b = append(b, idents[(i*3+j)%len(idents)]...)
			b = append(b, ' ')
			b = append(b, fmt.Sprintf("%d.%d", j%10, i%7)...)
			b = append(b, '\n')
		}
		docs = append(docs, Doc{
			ChunkID: fmt.Sprintf("c_%06d", i),
			Project: "p", Scope: "project:p", Status: "active",
			Title: TitleText(fmt.Sprintf("doc-%d.md", i), ""),
			Text:  string(b),
			Date:  "2024-03-15",
		})
	}
	return docs
}

// BenchmarkBuild13k 构建 13.8k chunk 语料的 recall 索引（构建期成本的主要项）。
func BenchmarkBuild13k(b *testing.B) {
	docs := benchDocs(13800)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		idx := NewIndex(Defaults())
		idx.Build(docs)
	}
}

// BenchmarkQuery13k 13.8k 语料下的四路词法检索（不含 dense 路；dense 在服务端算）。
func BenchmarkQuery13k(b *testing.B) {
	docs := benchDocs(13800)
	idx := NewIndex(Defaults())
	idx.Build(docs)
	vis := allVisible()
	queries := []string{"最新发布流程", "rate-limit 上限", "2024-03-15 生效版本", "getUserName 参数"}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		idx.Query(queries[i%len(queries)], nil, vis)
	}
}
