package recall

// titleChannel ②标题通道：query 分词与标题分词交集。
// 要求 query 至少 1 个显著 token（长度≥3 或含数字）；候选按交集数降序、chunk_id 打破并列。
// query 无显著 token → 空路。
func (idx *Index) titleChannel(query string, vis Visibility) []string {
	qtoks := Tokenize(query)
	if len(qtoks) == 0 {
		return nil
	}
	// query 侧显著 token 门槛（空 → 空路，不硬凑候选）。
	hasSig := false
	for _, t := range qtoks {
		if isSignificant(t) {
			hasSig = true
			break
		}
	}
	if !hasSig {
		return nil
	}
	// 去重 query token，按标题倒排累计交集中的 query token 数。
	seen := map[string]bool{}
	hits := map[string]int{}
	for _, t := range qtoks {
		if seen[t] {
			continue
		}
		seen[t] = true
		for _, cid := range idx.titleInv[t] {
			if !idx.visible(cid, vis) {
				continue
			}
			hits[cid]++
		}
	}
	return rankByCountThenID(hits, idx.cfg.PerChannelK)
}
