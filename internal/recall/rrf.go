package recall

import "sort"

// Fuse RRF 融合：rrf_score(d) = Σ_{ch: d ∈ topK_ch} 1/(rrf_k + rank_ch(d))，rank 从 1 起。
// 任一路认可即入候选（并集去重）——明令禁 min-score（AND 语义）或任何"分数取最小"的融合。
func Fuse(channels [][]string, rrfK int) map[string]float64 {
	scores := map[string]float64{}
	for _, ranked := range channels {
		for i, cid := range ranked {
			scores[cid] += 1.0 / (float64(rrfK) + float64(i+1))
		}
	}
	return scores
}

// TopK 按 rrf_score 降序、并列按 chunk_id 字典序，取前 pool_cap（可复现）。
func TopK(scores map[string]float64, poolCap int) []string {
	if len(scores) == 0 {
		return nil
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
		return arr[i].id < arr[j].id
	})
	if poolCap > 0 && len(arr) > poolCap {
		arr = arr[:poolCap]
	}
	out := make([]string, len(arr))
	for i := range arr {
		out[i] = arr[i].id
	}
	return out
}
