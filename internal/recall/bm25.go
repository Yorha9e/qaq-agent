package recall

import (
	"math"
	"sort"
)

// BM25Okapi 参数（契约 §2.4，逐字）。
const (
	bm25K1 = 1.2
	bm25B  = 0.75
)

// idf BM25 的 IDF：ln((N-df+0.5)/(df+0.5)+1)。
func (idx *Index) idf(df int) float64 {
	N := float64(idx.N)
	return math.Log((N-float64(df)+0.5)/(float64(df)+0.5) + 1)
}

// bm25Channel ④BM25 通道：doc-at-a-time 内存扫描（自建 token→chunkID 倒排做 df 统计与剪枝）。
// 返回有序 chunkID（≤ per_channel_k）与各 chunk 的 BM25 分数（供 Qualified 判定）。
func (idx *Index) bm25Channel(query string, vis Visibility) ([]string, map[string]float64) {
	// 去重 query token（保序无关，仅集合语义）。
	qtoks := Tokenize(query)
	if len(qtoks) == 0 {
		return nil, nil
	}
	seen := map[string]bool{}
	uniq := qtoks[:0:0]
	for _, t := range qtoks {
		if seen[t] {
			continue
		}
		seen[t] = true
		uniq = append(uniq, t)
	}
	if idx.N == 0 {
		return nil, nil
	}
	avgdl := float64(idx.totalLen) / float64(idx.N)
	if avgdl <= 0 {
		avgdl = 1
	}
	scores := map[string]float64{}
	for _, t := range uniq {
		postings := idx.bm25Inv[t]
		if len(postings) == 0 {
			continue
		}
		idf := idx.idf(idx.df[t])
		for _, cid := range postings {
			if !idx.visible(cid, vis) {
				continue
			}
			d := idx.docs[cid]
			tf := float64(d.tf[t])
			denom := tf + bm25K1*(1-bm25B+bm25B*float64(d.length)/avgdl)
			scores[cid] += idf * (tf * (bm25K1 + 1)) / denom
		}
	}
	if len(scores) == 0 {
		return nil, nil
	}
	type kv struct {
		id string
		s  float64
	}
	arr := make([]kv, 0, len(scores))
	for id, s := range scores {
		arr = append(arr, kv{id, s})
	}
	sort.Slice(arr, func(i, j int) bool {
		if arr[i].s != arr[j].s {
			return arr[i].s > arr[j].s
		}
		return arr[i].id < arr[j].id // 并列按 chunk_id 字典序（可复现）
	})
	k := idx.cfg.Bm25K // 分通道深度（WP1）：0 → 用 PerChannelK
	if k <= 0 {
		k = idx.cfg.PerChannelK
	}
	if k > 0 && len(arr) > k {
		arr = arr[:k]
	}
	out := make([]string, len(arr))
	for i := range arr {
		out[i] = arr[i].id
	}
	return out, scores
}
