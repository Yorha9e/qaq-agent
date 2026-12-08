package events

import (
	"strings"
	"testing"
)

func buildChain(n int) []Link {
	links := make([]Link, 0, n)
	prev := GenesisHash
	for i := 0; i < n; i++ {
		payload := "payload-" + string(rune('A'+i))
		h := Hash(payload, prev)
		links = append(links, Link{Seq: int64(i + 1), Payload: payload, PrevHash: prev, Hash: h})
		prev = h
	}
	return links
}

func TestVerifyOK(t *testing.T) {
	if err := Verify(buildChain(5)); err != nil {
		t.Fatalf("完整链应通过: %v", err)
	}
}

func TestVerifyTamperPayload(t *testing.T) {
	links := buildChain(4)
	links[2].Payload = "被篡改" // 改中间一环 payload，hash 不再匹配
	if err := Verify(links); err == nil {
		t.Fatal("篡改 payload 应校验失败")
	}
}

func TestVerifyBreakPrevHash(t *testing.T) {
	links := buildChain(4)
	links[3].PrevHash = "断链" // 断 prev_hash 环
	if err := Verify(links); err == nil {
		t.Fatal("断 prev_hash 应校验失败")
	}
}

func TestVerifySeqGap(t *testing.T) {
	links := buildChain(4)
	links[2].Seq = 99 // seq 跳号
	if err := Verify(links); err == nil {
		t.Fatal("seq 跳号应校验失败")
	}
}

func TestHashDeterministic(t *testing.T) {
	a := Hash("p", "prev")
	b := Hash("p", "prev")
	if a != b {
		t.Fatal("哈希应确定")
	}
	if len(a) != 64 {
		t.Fatalf("SHA256 hex 应 64 字符，得 %d", len(a))
	}
	// 不同 prev → 不同 hash（链式）
	if Hash("p", "x") == Hash("p", "y") {
		t.Fatal("不同 prev_hash 应得不同 hash")
	}
	// 防边界歧义：payload‖prev 与另一种组合不同
	if Hash("ab", "c") == Hash("a", "bc") {
		t.Fatal("payload/prev 边界应防歧义")
	}
}

func TestVerifyEmpty(t *testing.T) {
	if err := Verify(nil); err != nil {
		t.Fatalf("空链应通过: %v", err)
	}
}

func TestFirstPrevIsGenesis(t *testing.T) {
	links := buildChain(1)
	if !strings.HasPrefix(links[0].PrevHash, "") || links[0].PrevHash != GenesisHash {
		t.Fatalf("首条 prev_hash 应为 genesis 空，得 %q", links[0].PrevHash)
	}
}
