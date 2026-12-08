package server

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/Yorha9e/qaq-agent/internal/adapter"
	"github.com/Yorha9e/qaq-agent/internal/config"
	"github.com/Yorha9e/qaq-agent/internal/embed"
	"github.com/Yorha9e/qaq-agent/internal/model"
	"github.com/Yorha9e/qaq-agent/internal/recall"
	"github.com/Yorha9e/qaq-agent/internal/signals"
	"github.com/Yorha9e/qaq-agent/internal/store"
	"github.com/Yorha9e/qaq-agent/internal/vector"
)

// Service 是服务端核心逻辑（HTTP handler 与 seed 都调它）。
type Service struct {
	store  *store.Store
	embed  embed.Embedder
	index  *vector.Index
	recall *recall.Index // 多路召回词法索引（与 vector.Index 同生命周期）
	cfg    *config.Config
	log    *slog.Logger
	dedup  float64 // 近似重复 Jaccard 阈值
	// feedbackMu serializes validate -> project -> append within one Service.
	// Cross-process sequence safety is enforced by Store's IMMEDIATE transaction.
	feedbackMu sync.Mutex
	// feedbackCache 缓存反馈链的**增量投影**（只在 feedbackMu 下访问）：
	// 写路径不再每次完整 fold 整条链，只折叠 lastSeq 之后的新事件。
	feedbackCache feedbackProjectionCache
}

// New 建 Service（尚未加载索引，调 LoadIndex）。
func New(st *store.Store, emb embed.Embedder, idx *vector.Index, cfg *config.Config, log *slog.Logger) *Service {
	dense, bm25, entity, title, tm, pk, rrfK, poolCap, bqRank, theta := cfg.Recall.Resolved()
	rc := recall.NewIndex(recall.Config{
		Dense: dense, Bm25: bm25, Entity: entity, Title: title, Time: tm,
		PerChannelK: pk, Bm25K: cfg.Recall.Bm25K, RRFK: rrfK, PoolCap: poolCap,
		Bm25Theta: theta, Bm25QualifiedRank: bqRank,
	})
	return &Service{store: st, embed: emb, index: idx, recall: rc, cfg: cfg, log: log, dedup: 0.60}
}

// normalizeScope 归一化 scope：显式 project_id 但无 scope → project:<id>；否则 global。
func normalizeScope(scope, projectID string) string {
	if scope != "" {
		return scope
	}
	if projectID != "" {
		return model.ScopeProjPfx + projectID
	}
	return model.ScopeGlobal
}

// LoadIndex 从 chunks/vectors 重建内存扁平索引（可重建派生物）。
// 同趟重建多路召回词法索引（recall 与 vector 同生命周期）：共享 GetVector，
// date 由 entry.created_seq → 事件墙钟一次性解析。
func (svc *Service) LoadIndex() error {
	chunks, err := svc.store.AllChunks()
	if err != nil {
		return err
	}
	entries, err := svc.store.AllEntries()
	if err != nil {
		return err
	}
	entByID := make(map[string]*store.EntryRow, len(entries))
	for i := range entries {
		entByID[entries[i].ID] = &entries[i]
	}
	tsBySeq, err := svc.store.AllEventWallTs()
	if err != nil {
		return err
	}
	items := make([]vector.Item, 0, len(chunks))
	docs := make([]recall.Doc, 0, len(chunks))
	for _, c := range chunks {
		vec, err := svc.store.GetVector(c.ChunkID)
		if err != nil {
			return err
		}
		if vec == nil {
			continue // 有 chunk 无向量：跳过（可 rebuild-index 补）
		}
		items = append(items, vector.Item{
			ID: c.ChunkID, Vec: vec, Project: c.ProjectID, Scope: c.Scope, Status: c.Status,
		})
		// recall 文档：1 条目 = 1 chunk，取 entry_ids[0] 的 entry 元数据。
		eids := c.EntryIDList()
		if len(eids) == 0 {
			continue
		}
		e := entByID[eids[0]]
		if e == nil {
			continue
		}
		date := ""
		if e.CreatedSeq > 0 {
			if ts, ok := tsBySeq[e.CreatedSeq]; ok && ts > 0 {
				date = time.UnixMilli(ts).Format("2006-01-02")
			}
		}
		docs = append(docs, recall.Doc{
			ChunkID: c.ChunkID, Project: c.ProjectID, Scope: c.Scope, Status: c.Status,
			Version: e.Version, Date: date,
			Title: recall.TitleText(e.Path, e.Section), Text: c.Text,
		})
	}
	svc.index.Set(items)
	svc.recall.Build(docs)
	svc.log.Info("索引已加载", "chunks", len(chunks), "indexed", len(items), "recall", len(docs))
	return nil
}

// ingestItem 是一条待落库的 条目+块。
type ingestItem struct {
	entry store.EntryRow
	block adapter.Block
}

// Ingest 接入一份源文件：adapter→条目→chunk→embed→入库；source_file_hash 幂等；
// 内容变更→supersede 新版本；近似重复→alias 指向正典。
//
// 权限硬门槛：落库前校验 claims 写权限（CanWriteScope）——不满足→403；
// global 层必须显式授权（claims.Global）。
func (svc *Service) Ingest(ctx context.Context, cl Claims, req model.IngestRequest) (model.IngestResponse, error) {
	if req.Path == "" {
		return model.IngestResponse{}, fmt.Errorf("ingest: path 必填")
	}
	scope := normalizeScope(req.Scope, req.ProjectID)
	if !cl.CanWriteScope(scope, req.ProjectID) {
		return model.IngestResponse{}, errForbidden()
	}
	blocks, err := adapter.Parse(req.Format, req.Content)
	if err != nil {
		return model.IngestResponse{}, err
	}
	sfh := store.SourceFileHash(req.Content)

	// 幂等：同 path + 同 source_file_hash 且存在生效条目 → 直接返回。
	if prev, err := svc.store.EntriesBySourceFile(req.Path, sfh); err == nil && hasActive(prev) {
		ids := entryIDs(prev)
		svc.log.Info("ingest 幂等命中", "path", req.Path, "sfh", sfh[:12], "entries", len(ids))
		return model.IngestResponse{EntryIDs: ids, ChunkCount: len(ids), Idempotent: true}, nil
	}

	// 计算新版本号
	nextVer := 1
	if all, err := svc.store.AllEntriesByPath(req.Path); err == nil {
		for _, e := range all {
			if e.Version >= nextVer {
				nextVer = e.Version + 1
			}
		}
	}

	// 构造新条目（按 content_hash 去重）
	var news []ingestItem
	seen := map[string]bool{}
	for _, b := range blocks {
		ch := store.ContentHash(scope, req.ProjectID, req.Path, b.Section, b.BlockIdx, b.Text)
		if seen[ch] {
			continue
		}
		seen[ch] = true
		if exist, _ := svc.store.GetEntryByContentHash(ch); exist != nil {
			continue // 内容已存在（精确去重）
		}
		eid := store.EntryID(ch)
		news = append(news, ingestItem{
			entry: store.EntryRow{
				ID: eid, ContentHash: ch, Path: req.Path, Section: b.Section, BlockIdx: b.BlockIdx,
				QuotePrefix: b.QuotePrefix, QuoteSuffix: b.QuoteSuffix, Text: b.Text,
				Scope: scope, ProjectID: req.ProjectID, Status: model.StatusActive,
				SourceType: req.SourceType, SourceFileHash: sfh, Version: nextVer,
			},
			block: b,
		})
	}

	// 新文件全部内容哈希（含被精确去重的行），用于判定旧版哪些行仍在
	newHashes := map[string]bool{}
	for _, b := range blocks {
		newHashes[store.ContentHash(scope, req.ProjectID, req.Path, b.Section, b.BlockIdx, b.Text)] = true
	}

	// supersede：旧生效条目中，内容已不在新文件的才降级为历史结论；
	// 仍在的（未变更行）保持生效，仅刷新 source_file_hash 溯源。
	var superseded, kept []string
	if prevActive, err := svc.store.ActiveEntriesByPath(req.Path); err == nil && len(prevActive) > 0 {
		newSections := map[string]string{} // section -> new entry id
		for _, p := range news {
			newSections[p.entry.Section] = p.entry.ID
		}
		for _, old := range prevActive {
			if newHashes[old.ContentHash] {
				kept = append(kept, old.ID)
				continue
			}
			superseded = append(superseded, old.ID)
			// 版本谱系：同 section 的新版 supersede 旧版；否则挂到首条新版
			link := ""
			if nid, ok := newSections[old.Section]; ok {
				link = nid
			} else if len(news) > 0 {
				link = news[0].entry.ID
			}
			if link != "" {
				_ = svc.store.AddRelation(link, model.RelSupersede, old.ID)
			}
		}
	}
	if len(kept) > 0 {
		_ = svc.store.SetEntrySourceFile(kept, sfh)
	}

	// 落库新条目 + chunk + 向量
	lastSeq, _ := svc.store.LastEventSeq()
	var entryIDsOut []string
	for _, p := range news {
		inserted, err := svc.store.InsertEntry(p.entry)
		if err != nil {
			return model.IngestResponse{}, err
		}
		if !inserted {
			continue
		}
		entryIDsOut = append(entryIDsOut, p.entry.ID)
		vec, err := svc.embed.Embed(ctx, p.block.Text)
		if err != nil {
			return model.IngestResponse{}, fmt.Errorf("ingest: embedding %s: %w", p.entry.ID, err)
		}
		cid := store.ChunkID(p.entry.ID)
		if err := svc.store.UpsertChunk(store.ChunkRow{
			ChunkID: cid, Text: p.block.Text, EntryIDs: store.ChunkEntryIDsJSON([]string{p.entry.ID}),
			ProjectID: req.ProjectID, Scope: scope, Status: model.StatusActive,
		}); err != nil {
			return model.IngestResponse{}, err
		}
		if err := svc.store.UpsertVector(cid, vec); err != nil {
			return model.IngestResponse{}, err
		}
		svc.index.Add(vector.Item{ID: cid, Vec: vec, Project: req.ProjectID, Scope: scope, Status: model.StatusActive})
		svc.recall.Add(recall.Doc{
			ChunkID: cid, Project: req.ProjectID, Scope: scope, Status: model.StatusActive,
			Version: p.entry.Version, Date: "",
			Title: recall.TitleText(p.entry.Path, p.entry.Section), Text: p.block.Text,
		})
	}

	// 降级旧版（含其 chunk/index 状态）
	if len(superseded) > 0 {
		if _, err := svc.store.SetEntryStatus(superseded, model.StatusHistorical, lastSeq); err != nil {
			return model.IngestResponse{}, err
		}
		for _, oid := range superseded {
			cid := store.ChunkID(oid)
			if c, _ := svc.store.GetChunk(cid); c != nil {
				c.Status = model.StatusHistorical
				_ = svc.store.UpsertChunk(*c)
			}
			svc.index.SetStatus(cid, model.StatusHistorical) // 保留向量，仅改状态
			svc.recall.SetStatus(cid, model.StatusHistorical)
		}
	}

	// 近似重复 → alias 指向正典（坑1：会议 vs 正式文档）
	aliases := svc.detectAliases(news, req.ProjectID)

	// 事件入哈希链
	payload := map[string]any{
		"op": "ingest", "path": req.Path, "source_file_hash": sfh, "format": req.Format,
		"scope": scope, "project_id": req.ProjectID, "source_type": req.SourceType,
		"entry_ids": entryIDsOut, "version": nextVer, "superseded": superseded, "aliases": aliases,
	}
	ev, err := svc.appendEvent(cl.Identity, payload)
	if err != nil {
		return model.IngestResponse{}, err
	}
	// 回填 created_seq（指向使其生效的事件）→ 条目时间戳可回查
	if len(entryIDsOut) > 0 {
		_ = svc.store.SetEntryCreatedSeq(entryIDsOut, ev.Seq)
		// 同步回填 recall 索引的 date（ingest 时 created_seq 未定，事后方可据事件墙钟补）。
		if ts, found, _ := svc.store.EventWallTs(ev.Seq); found && ts > 0 {
			date := time.UnixMilli(ts).Format("2006-01-02")
			for _, eid := range entryIDsOut {
				svc.recall.SetDate(store.ChunkID(eid), date)
			}
		}
	}

	svc.log.Info("ingest 完成", "path", req.Path, "entries", len(entryIDsOut),
		"superseded", len(superseded), "aliases", len(aliases), "seq", ev.Seq)
	return model.IngestResponse{
		EntryIDs: entryIDsOut, ChunkCount: len(entryIDsOut), EventSeq: ev.Seq,
		Superseded: superseded,
	}, nil
}

// detectAliases 近似重复检测：新条目与既有"当前生效/待确认"条目 Jaccard≥阈值 → 低权威方 alias→高权威方正典。
// 只与 active/pending 比：历史结论（supersede 旧版）不是重复正典，避免把新版本误 alias 到旧版本。
func (svc *Service) detectAliases(news []ingestItem, projectID string) []string {
	var aliases []string
	existing, err := svc.store.ActivePendingEntries()
	if err != nil {
		return aliases
	}
	for _, p := range news {
		newAuth := signals.AuthFor(p.entry.SourceType, false)
		bestID := ""
		bestSim := 0.0
		bestAuth := -1.0
		for i := range existing {
			e := &existing[i]
			if e.ID == p.entry.ID {
				continue
			}
			// 只在同项目或 global 基座内判重（不跨项目 alias）
			if e.ProjectID != projectID && e.Scope != model.ScopeGlobal {
				continue
			}
			sim := jaccardBigram(p.entry.Text, e.Text)
			if sim < svc.dedup {
				continue
			}
			ea := signals.AuthFor(e.SourceType, false)
			if sim > bestSim || (sim == bestSim && ea > bestAuth) {
				bestSim, bestID, bestAuth = sim, e.ID, ea
			}
		}
		if bestID == "" {
			continue
		}
		// 正典政策：权威高者为正典
		if newAuth > bestAuth {
			_ = svc.store.AddRelation(bestID, model.RelAlias, p.entry.ID) // 旧的 alias→新正典
			aliases = append(aliases, bestID)
		} else {
			_ = svc.store.AddRelation(p.entry.ID, model.RelAlias, bestID) // 新方 alias→正典
			aliases = append(aliases, p.entry.ID)
		}
	}
	return aliases
}

func (svc *Service) appendEvent(actor string, payload map[string]any) (store.EventRow, error) {
	b, _ := json.Marshal(payload)
	return svc.store.AppendEvent(actor, string(b))
}

func hasActive(rows []store.EntryRow) bool {
	for _, e := range rows {
		if e.Status == model.StatusActive || e.Status == model.StatusPending {
			return true
		}
	}
	return false
}

func entryIDs(rows []store.EntryRow) []string {
	out := make([]string, 0, len(rows))
	for _, e := range rows {
		out = append(out, e.ID)
	}
	return out
}

// jaccardBigram 归一化文本的字符二元组 Jaccard 相似度（近似重复）。
func jaccardBigram(a, b string) float64 {
	na := normalizeText(a)
	nb := normalizeText(b)
	sa := bigramSet(na)
	sb := bigramSet(nb)
	if len(sa) == 0 || len(sb) == 0 {
		return 0
	}
	inter := 0
	for g := range sa {
		if sb[g] {
			inter++
		}
	}
	union := len(sa) + len(sb) - inter
	if union == 0 {
		return 0
	}
	return float64(inter) / float64(union)
}

func normalizeText(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	var b strings.Builder
	for _, r := range s {
		switch r {
		case ' ', '\t', '\n', '\r', '。', '，', '；', '：', '、', '.', ',', ';', ':', '（', '）', '(', ')', '「', '」':
			// 去标点/空白
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

func bigramSet(s string) map[string]bool {
	r := []rune(s)
	set := map[string]bool{}
	if len(r) < 2 {
		if len(r) == 1 {
			set[string(r)] = true
		}
		return set
	}
	for i := 0; i+1 < len(r); i++ {
		set[string(r[i:i+2])] = true
	}
	return set
}
