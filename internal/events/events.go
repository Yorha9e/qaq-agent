// Package events 实现 append-only 事件流的哈希链：
//
//	hash = SHA256(payload ‖ prev_hash)
//
// 排序靠 seq（逻辑序号），墙钟只做展示。威胁模型：防回改检测，不防全量重写。
// 本包只做纯函数（哈希/校验），持久化在 internal/store。
package events

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
)

// GenesisHash 是首条事件的 prev_hash（空链的前置）。
const GenesisHash = ""

// Link 是链条上一环的最小视图。
type Link struct {
	Seq      int64
	Payload  string
	PrevHash string
	Hash     string
}

// Hash 计算一环的哈希：SHA256(payload ‖ prev_hash)。
// 分隔用 0x1f（unit separator）防payload/prev_hash边界歧义。
func Hash(payload, prevHash string) string {
	h := sha256.New()
	h.Write([]byte(payload))
	h.Write([]byte{0x1f})
	h.Write([]byte(prevHash))
	return hex.EncodeToString(h.Sum(nil))
}

// Verify 校验一段连续事件链：seq 严格递增、hash 正确、prev_hash 环环相扣。
// 首条 prev_hash 须等于 GenesisHash。任一环断裂即返回错误（fail-closed）。
func Verify(links []Link) error {
	if len(links) == 0 {
		return nil
	}
	var prev string = GenesisHash
	for i, l := range links {
		if l.Seq != int64(i)+links[0].Seq {
			return fmt.Errorf("events: seq 不连续于 %d（期望 %d，实际 %d）", links[0].Seq, int64(i)+links[0].Seq, l.Seq)
		}
		if l.PrevHash != prev {
			return fmt.Errorf("events: seq=%d prev_hash 断链", l.Seq)
		}
		want := Hash(l.Payload, l.PrevHash)
		if l.Hash != want {
			return fmt.Errorf("events: seq=%d 哈希不符（疑似回改）", l.Seq)
		}
		prev = l.Hash
	}
	return nil
}
