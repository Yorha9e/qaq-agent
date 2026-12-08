package feishu

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDedupSeenOnce(t *testing.T) {
	d, err := NewDedup(16, "")
	if err != nil {
		t.Fatal(err)
	}
	if d.Seen("m1") {
		t.Errorf("首次应返回 false")
	}
	if !d.Seen("m1") {
		t.Errorf("重复应返回 true（幂等）")
	}
	if d.Seen("m2") {
		t.Errorf("不同 id 应返回 false")
	}
	if d.Size() != 2 {
		t.Errorf("Size 应为 2, got %d", d.Size())
	}
}

func TestDedupEviction(t *testing.T) {
	d, _ := NewDedup(3, "")
	_ = d.Seen("a")
	_ = d.Seen("b")
	_ = d.Seen("c")
	// 容量 3，再加入 d 驱逐最旧 a
	_ = d.Seen("d")
	if d.Size() != 3 {
		t.Errorf("Size 应封顶 3, got %d", d.Size())
	}
	if d.Seen("a") {
		t.Errorf("a 应已被驱逐（返回 false）")
	}
	if !d.Seen("d") {
		t.Errorf("d 应在集合内")
	}
}

func TestDedupEmptyIDNeverBlocks(t *testing.T) {
	d, _ := NewDedup(4, "")
	if d.Seen("") {
		t.Errorf("空 id 不应判定为重复（不阻断）")
	}
}

func TestDedupDiskPersistence(t *testing.T) {
	path := filepath.Join(t.TempDir(), "seen.jsonl")
	d, err := NewDedup(16, path)
	if err != nil {
		t.Fatal(err)
	}
	_ = d.Seen("persist-1")
	_ = d.Seen("persist-2")
	d.Close() // 异步落盘：Close 时 flush 队列

	// 重开（模拟重启）：应回填 seen-set
	d2, err := NewDedup(16, path)
	if err != nil {
		t.Fatal(err)
	}
	if !d2.Seen("persist-1") {
		t.Errorf("重启后应识别已见 msg_id（落盘回填）")
	}
	if !d2.Seen("persist-2") {
		t.Errorf("重启后应识别已见 msg_id（落盘回填）")
	}
	if d2.Seen("fresh-3") {
		t.Errorf("新 id 应返回 false")
	}
	d2.Close()
}

// F7：落盘改异步——内存判定立即返回（不阻塞 ACK 路径），落盘由后台批量完成。
func TestDedupAsyncPersistenceIdempotent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "seen.jsonl")
	d, err := NewDedup(16, path)
	if err != nil {
		t.Fatal(err)
	}
	// 内存判定同步生效：同一 id 立即判重
	if d.Seen("m-async") {
		t.Errorf("首次应返回 false")
	}
	if !d.Seen("m-async") {
		t.Errorf("重复应立即返回 true（内存判定，不等落盘）")
	}
	// 后台落盘：轮询直到文件出现（异步但最终一致）
	deadline := time.Now().Add(2 * time.Second)
	found := false
	for time.Now().Before(deadline) {
		if b, err := os.ReadFile(path); err == nil && strings.Contains(string(b), "m-async") {
			found = true
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	d.Close()
	if !found {
		t.Fatalf("后台落盘应最终写入 msg_id（文件=%s）", path)
	}
	// 重启后回填
	d2, err := NewDedup(16, path)
	if err != nil {
		t.Fatal(err)
	}
	defer d2.Close()
	if !d2.Seen("m-async") {
		t.Errorf("重启后应识别已见 msg_id")
	}
}

// F7：异步落盘不应丢 id（批量追加后逐行可读）。
func TestDedupAsyncBatchWritesAllIDs(t *testing.T) {
	path := filepath.Join(t.TempDir(), "seen.jsonl")
	d, err := NewDedup(1024, path)
	if err != nil {
		t.Fatal(err)
	}
	const n = 200
	for i := 0; i < n; i++ {
		_ = d.Seen(fmt.Sprintf("m-%d", i))
	}
	d.Close()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(b)), string([]byte{10}))
	if len(lines) != n {
		t.Errorf("落盘行数=%d want %d", len(lines), n)
	}
}
