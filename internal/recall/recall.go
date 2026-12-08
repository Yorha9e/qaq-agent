package recall

import "sort"

// QueryResult 是五路融合后的候选池 + 供 HitMeta/trace 挂载的元数据。
type QueryResult struct {
	Pool      []string            // RRF 降序 chunkID 列表（并列 chunk_id），≤ pool_cap
	RRF       map[string]float64  // chunkID → rrf_score
	MatchedBy map[string][]string // chunkID → 认可它的通道（dense|bm25|entity|title|time）
	Bm25Score map[string]float64  // chunkID → BM25 分数（全量，供 Qualified 分数门槛）
	Bm25Rank  map[string]int      // chunkID → BM25 路内排名（1 起；未入 top-k 为 0）
	// TimeQual → 时间路**授予资格**的 chunkID（日期精确/邻近、版本匹配）。
	// 关键词+active 档（tier3）只召回不授予——否则时间关键词会把无关 active 文档洗成合格证据。
	TimeQual map[string]bool
}

// Query 跑前四路词法通道，与服务端传入的 dense 排名一起 RRF 归并。
// dense 路（⑤）由 server 用现有 searchVisible 产出（其可见性逻辑不变），此处只融合。
// 任一路认可即入候选；每路查询前都过 vis（claims ∧ filter）。
// 读锁保护：通道方法为无锁内部读（由本方法的 RLock 覆盖）；写路径（Add/Build 等）互斥。
func (idx *Index) Query(query string, denseRanked []string, vis Visibility) QueryResult {
	idx.mu.RLock()
	defer idx.mu.RUnlock()
	var channels [][]string
	matchedBy := map[string][]string{}
	bm25Score := map[string]float64{}
	bm25Rank := map[string]int{}
	timeQual := map[string]bool{}

	add := func(name string, ranked []string) {
		if len(ranked) == 0 {
			return
		}
		channels = append(channels, ranked)
		for _, cid := range ranked {
			matchedBy[cid] = append(matchedBy[cid], name)
		}
	}

	if idx.cfg.Dense {
		add("dense", denseRanked)
	}
	if idx.cfg.Entity {
		add("entity", idx.entityChannel(query, vis))
	}
	if idx.cfg.Title {
		add("title", idx.titleChannel(query, vis))
	}
	if idx.cfg.Time {
		ranked, qual := idx.timeChannel(query, vis)
		add("time", ranked)
		for cid := range qual {
			timeQual[cid] = true
		}
	}
	if idx.cfg.Bm25 {
		ranked, scores := idx.bm25Channel(query, vis)
		add("bm25", ranked)
		bm25Score = scores // 全量分数（含未入 top-k 的池成员）
		for rank, cid := range ranked {
			bm25Rank[cid] = rank + 1
		}
	}

	rrf := Fuse(channels, idx.cfg.RRFK)
	pool := TopK(rrf, idx.cfg.PoolCap)

	// 稳定 matched_by（通道派发序固定，排序仅为民览确定性）。
	for cid := range matchedBy {
		sort.Strings(matchedBy[cid])
	}
	return QueryResult{
		Pool: pool, RRF: rrf, MatchedBy: matchedBy,
		Bm25Score: bm25Score, Bm25Rank: bm25Rank,
		TimeQual: timeQual,
	}
}
