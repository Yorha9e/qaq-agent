package server

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/Yorha9e/qaq-agent/internal/anchor"
	"github.com/Yorha9e/qaq-agent/internal/model"
	"github.com/Yorha9e/qaq-agent/internal/recall"
	"github.com/Yorha9e/qaq-agent/internal/signals"
	"github.com/Yorha9e/qaq-agent/internal/store"
	"github.com/Yorha9e/qaq-agent/internal/vector"
)

// sortScored 稳定降序：sim 相等按 chunk_id 字典序（保证可复现）。
func sortScored(s []vector.Scored) {
	sort.SliceStable(s, func(i, j int) bool {
		if s[i].Sim != s[j].Sim {
			return s[i].Sim > s[j].Sim
		}
		return s[i].Item.ID < s[j].Item.ID
	})
}

// Retrieve 查询期 embedding 在服务端；Filter 硬执行（claims 谓词 ∧ 请求 filter）；
// 不支持的 filter 键→ErrUnsupported。返回原始候选（credit/fuse 在客户端做）。
func (svc *Service) Retrieve(ctx context.Context, cl Claims, req model.RetrieveRequest) (model.RetrieveResponse, error) {
	filt, err := vector.ParseFilter(req.Filter)
	if err != nil {
		return model.RetrieveResponse{}, err // ErrUnsupported
	}
	k := req.K
	if k <= 0 {
		k = svc.cfg.Retrieval.TopK
	}
	qvec, err := svc.embed.Embed(ctx, req.Query)
	if err != nil {
		return model.RetrieveResponse{}, fmt.Errorf("retrieve: 查询 embedding: %w", err)
	}

	// 多路召回：五路各自产出有序 chunkID → RRF 归并成候选池（融合后、折叠前）。
	pool := svc.multiRecall(req.Query, qvec, cl, filt, k)

	// 冲突集（未消解 conflict）+ 双向邻接
	conflictPairs, err := svc.store.ConflictPairs()
	if err != nil {
		return model.RetrieveResponse{}, err
	}

	hits := make([]model.Hit, 0, len(pool.scored))

	// 同 path 的当前生效条目（锚点状态比对源）+ 事件时间戳缓存
	actives, err := svc.activeByPath()
	if err != nil {
		return model.RetrieveResponse{}, err
	}
	tsCache := map[int64]int64{}

	// 折叠（据多样性）：同一正典组只留一个代表。代表选择：**正典优先于 alias**
	// （设计"引正典"；双胞胎 RRF 精确平手时旧实现按内容哈希字符串决胜 = 事故，2026-11-30 修），
	// 同类则留池内排名高者（pool 已按 RRF/sim 序）；正典缺席时保留 alias 代表——内容不丢。
	folded := 0
	type cand struct {
		s       vector.Scored
		e       *store.EntryRow
		gid     string
		isAlias bool
	}
	cands := make([]cand, 0, len(pool.scored))
	rep := make(map[string]int, len(pool.scored)) // gid → cands 下标（组代表）
	for _, s := range pool.scored {
		e, err := svc.store.GetEntryByID(chunkEntryID(s.Item.ID))
		if err != nil || e == nil {
			continue
		}
		canonID, _, _ := svc.store.CanonicalOf(e.ID)
		isAlias := canonID != "" && canonID != e.ID
		gid := e.ID
		if isAlias {
			gid = canonID
		}
		cands = append(cands, cand{s: s, e: e, gid: gid, isAlias: isAlias})
		if prev, ok := rep[gid]; ok {
			if cands[prev].isAlias && !isAlias {
				rep[gid] = len(cands) - 1 // 正典顶替 alias 代表
			}
			continue
		}
		rep[gid] = len(cands) - 1
	}
	for i, c := range cands {
		e := c.e
		s := c.s
		if rep[c.gid] != i {
			folded++
			continue
		}
		canonID, _, _ := svc.store.CanonicalOf(e.ID)
		isAlias := c.isAlias
		sref := anchor.MakeRef(e.Path, e.Section, e.BlockIdx)
		anchorState := anchorStateFor(e, actives)
		partners := conflictPairs[e.ID]
		cid := s.Item.ID
		hits = append(hits, model.Hit{
			ChunkID:  cid,
			EntryIDs: []string{e.ID},
			Text:     e.Text,
			Sim:      s.Sim,
			Meta: model.HitMeta{
				Status:       e.Status,
				SourceType:   e.SourceType,
				Auth:         signals.AuthFor(e.SourceType, isAlias),
				AnchorState:  anchorState,
				Scope:        e.Scope,
				ProjectID:    e.ProjectID,
				Conflict:     len(partners) > 0,
				ConflictWith: partners,
				Alias:        isAlias,
				CanonicalID:  canonID,
				Version:      e.Version,
				SourceRef:    sref,
				Date:         svc.entryDate(e, tsCache),
				// 多路召回元数据（轴 1）
				MatchedBy: pool.matchedBy[cid],
				RRF:       pool.rrf[cid],
				Bm25:      pool.bm25[cid],
				Qualified: pool.qualified(s.Sim, svc.cfg.Retrieval.MinSim, cid),
			},
		})
	}
	return model.RetrieveResponse{Hits: hits, Folded: folded, PoolSize: len(pool.scored)}, nil
}

// fusedPool 是多路召回 + RRF 融合后的候选池（含 HitMeta/trace 所需的归并元数据）。
type fusedPool struct {
	scored    []vector.Scored     // RRF 降序池（含 dense sim），融合后、折叠前
	matchedBy map[string][]string // chunkID → 认可它的通道
	rrf       map[string]float64  // chunkID → rrf_score
	bm25      map[string]float64  // chunkID → BM25 分数（全量）
	bm25Rank  map[string]int      // chunkID → BM25 路内排名（1 起）
	bm25Theta float64             // >0 用分数门槛
	bm25QRank int                 // 否则用排名门槛（默认 5）
	timeQual  map[string]bool     // chunkID → 时间路授予资格（日期精确/邻近、版本匹配）
}

// qualified 资格门槛（契约 §4）：
//
//	sim ≥ min_sim
//	∨ BM25 达线：theta>0 → 分数门槛；theta≤0 → 排名门槛（**二者互斥**，不并列或）
//	∨ matched_by 命中 entity/title
//	∨ matched_by 命中 time 且时间路授予资格（日期精确/邻近、版本匹配；
//	  关键词+active 档只召回不授予资格，否则无关 active 文档会被洗成合格证据、A4 失效）
func (fp fusedPool) qualified(sim, minSim float64, cid string) bool {
	if sim >= minSim {
		return true
	}
	// BM25 门槛二选一：theta>0 只看分数；theta≤0 只看排名（契约 §6 配置注释口径）。
	if fp.bm25Theta > 0 {
		if fp.bm25[cid] >= fp.bm25Theta {
			return true
		}
	} else if r := fp.bm25Rank[cid]; r >= 1 && r <= fp.bm25QRank {
		return true
	}
	for _, ch := range fp.matchedBy[cid] {
		switch ch {
		case "entity", "title":
			return true
		case "time":
			if fp.timeQual[cid] {
				return true
			}
		}
	}
	return false
}

// multiRecall 五路召回 → RRF 融合。dense 路（⑤）用现有 searchVisible（可见性逻辑不变），
// 其余四路走 recall 索引（每路都过 claims ∧ filter）。每个候选补算 dense sim（供客户端 fuse）。
func (svc *Service) multiRecall(query string, qvec []float32, cl Claims, filt vector.Filter, k int) fusedPool {
	dense, _, _, _, _, _, _, _, bqRank, theta := svc.cfg.Recall.Resolved()
	// 词法路的隔离谓词：claims 可见 ∧ filter 匹配（复用 vector.Filter 语义，禁穿透）。
	vis := recall.Visibility{
		CanSee: cl.CanSee,
		Match: func(project, scope, status string) bool {
			return filt.Match(vector.Item{Project: project, Scope: scope, Status: status})
		},
	}
	// ⑤ dense：余弦 top-k（K=请求 k），产出有序 chunkID。dense=false（消融）时跳过。
	var denseRanked []string
	if dense {
		for _, s := range svc.searchVisible(qvec, cl, filt, k) {
			denseRanked = append(denseRanked, s.Item.ID)
		}
	}
	qr := svc.recall.Query(query, denseRanked, vis)

	// 池内候选补算 dense sim（无论来自哪路；实体/标题/时间/BM25 命中的低 sim 是正常现象）。
	poolSet := make(map[string]bool, len(qr.Pool))
	for _, cid := range qr.Pool {
		poolSet[cid] = true
	}
	itemByID := make(map[string]vector.Item, len(poolSet))
	for _, it := range svc.index.All() {
		if poolSet[it.ID] {
			itemByID[it.ID] = it
		}
	}
	scored := make([]vector.Scored, 0, len(qr.Pool))
	for _, cid := range qr.Pool {
		it, ok := itemByID[cid]
		if !ok {
			continue // 无对应向量（异常）：无法算 sim，安全丢弃
		}
		scored = append(scored, vector.Scored{Item: it, Sim: vector.Cosine(qvec, it.Vec)})
	}
	return fusedPool{
		scored: scored, matchedBy: qr.MatchedBy, rrf: qr.RRF,
		bm25: qr.Bm25Score, bm25Rank: qr.Bm25Rank, bm25Theta: theta, bm25QRank: bqRank,
		timeQual: qr.TimeQual,
	}
}

// activeByPath 取当前生效/待确认条目并按 path 归组（锚点状态比对源）。
func (svc *Service) activeByPath() (map[string][]store.EntryRow, error) {
	rows, err := svc.store.ActivePendingEntries()
	if err != nil {
		return nil, err
	}
	m := map[string][]store.EntryRow{}
	for i := range rows {
		m[rows[i].Path] = append(m[rows[i].Path], rows[i])
	}
	return m, nil
}

// entryDate 取条目时间戳（生效事件日期 YYYY-MM-DD）；无溯源则空串。
func (svc *Service) entryDate(e *store.EntryRow, cache map[int64]int64) string {
	if e.CreatedSeq <= 0 {
		return ""
	}
	ts, ok := cache[e.CreatedSeq]
	if !ok {
		v, found, err := svc.store.EventWallTs(e.CreatedSeq)
		if err != nil || !found {
			cache[e.CreatedSeq] = 0
			return ""
		}
		ts = v
		cache[e.CreatedSeq] = v
	}
	if ts <= 0 {
		return ""
	}
	return time.UnixMilli(ts).Format("2006-01-02")
}

// searchVisible 对「claims 可见 ∧ 请求 filter 匹配」的单元算余弦，降序取前 k。
func (svc *Service) searchVisible(qvec []float32, cl Claims, filt vector.Filter, k int) []vector.Scored {
	items := svc.index.All()
	out := make([]vector.Scored, 0, k)
	for _, it := range items {
		if !cl.CanSee(it.Scope, it.Project) {
			continue
		}
		if !filt.Match(it) {
			continue
		}
		out = append(out, vector.Scored{Item: it, Sim: vector.Cosine(qvec, it.Vec)})
	}
	sortScored(out)
	if len(out) > k {
		out = out[:k]
	}
	return out
}

// anchorStateFor 判定条目锚点状态（确定性）：与同 path 的当前生效条目做摘录指纹比对。
//
//	resolved：条目本身即当前生效版（或同锚点内容未变）
//	drifted：同 path 有生效版但摘录指纹不一致（内容已变/块位移）→ 漂移重定位
//	unknown：同 path 无生效版可比（无可比源）→ 锚点完整性无法判定
func anchorStateFor(e *store.EntryRow, actives map[string][]store.EntryRow) string {
	list := actives[e.Path]
	if len(list) == 0 {
		return model.AnchorUnknown // 无可比源
	}
	for i := range list {
		if list[i].ID == e.ID {
			return model.AnchorResolved // 自身即当前生效版
		}
	}
	for i := range list {
		a := &list[i]
		if a.Section == e.Section && a.BlockIdx == e.BlockIdx {
			if sameFingerprint(a, e) {
				return model.AnchorResolved // 同锚点、内容未变
			}
			return model.AnchorDrifted // 同锚点、内容已变
		}
	}
	for i := range list {
		if sameFingerprint(&list[i], e) {
			return model.AnchorDrifted // 内容在、位置位移 → 漂移重定位
		}
	}
	return model.AnchorDrifted
}

// sameFingerprint 比较两条目的摘录指纹（前缀+后缀）；无指纹时退化为正文比较。
func sameFingerprint(a, b *store.EntryRow) bool {
	if a.QuotePrefix != "" && b.QuotePrefix != "" {
		return a.QuotePrefix == b.QuotePrefix && a.QuoteSuffix == b.QuoteSuffix
	}
	return strings.TrimSpace(a.Text) == strings.TrimSpace(b.Text)
}

func toAnchorEntry(e *store.EntryRow) anchor.Entry {
	return anchor.Entry{
		ID: e.ID, Path: e.Path, Section: e.Section, BlockIdx: e.BlockIdx,
		Text: e.Text, QuotePrefix: e.QuotePrefix, QuoteSuffix: e.QuoteSuffix,
		Status: e.Status, Version: e.Version,
	}
}

// chunkEntryID 由 chunk_id 还原 entry_id（chunk_id = "c_"+entryID[2:]）。
func chunkEntryID(chunkID string) string {
	if len(chunkID) > 2 && chunkID[:2] == "c_" {
		return "e_" + chunkID[2:]
	}
	return chunkID
}
