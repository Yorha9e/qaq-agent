package recall

import (
	"fmt"
	"sync"
	"testing"
)

// TestIndexConcurrentReadWrite 并发 Query（读锁）+ Add/SetStatus/SetDate（写锁）不得触发
// map 并发读写（-race 下验证）。ingest 写与 retrieve 读互斥。
func TestIndexConcurrentReadWrite(t *testing.T) {
	idx := NewIndex(fullCfg())
	idx.Build([]Doc{
		{ChunkID: "c1", Project: "p", Scope: "project:p", Status: "active", Text: "构建 rate-limit 配置"},
		{ChunkID: "c2", Project: "p", Scope: "project:p", Status: "active", Text: "超时 60 秒"},
	})
	var wg sync.WaitGroup
	// 8 个并发读（检索）。
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 150; j++ {
				_ = idx.Query("rate-limit 构建", []string{"c1"}, allVisible())
				_ = idx.Len()
			}
		}()
	}
	// 1 个并发写（ingest / supersede / date 回填）。
	wg.Add(1)
	go func() {
		defer wg.Done()
		for j := 0; j < 150; j++ {
			idx.Add(Doc{ChunkID: fmt.Sprintf("c_new_%d", j), Project: "p", Scope: "project:p", Status: "active", Text: "新文档 rate-limit"})
			idx.SetStatus("c2", "historical")
			idx.SetDate("c1", "2024-01-01")
		}
	}()
	wg.Wait()
}
