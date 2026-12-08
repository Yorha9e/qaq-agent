package server

import (
	"context"
	"fmt"
	"strings"

	"github.com/Yorha9e/qaq-agent/internal/model"
	"github.com/Yorha9e/qaq-agent/internal/recall"
	"github.com/Yorha9e/qaq-agent/internal/store"
	"github.com/Yorha9e/qaq-agent/internal/vector"
)

// Entries 条目读写：op=get|search|upsert|edit。写路径带 owner/claims 校验；edit=supersede。
func (svc *Service) Entries(ctx context.Context, cl Claims, req model.EntriesRequest) (model.EntriesResponse, error) {
	switch req.Op {
	case "get":
		return svc.entryGet(cl, req.ID)
	case "search":
		return svc.entrySearch(cl, req)
	case "upsert":
		return svc.entryUpsert(ctx, cl, req)
	case "edit":
		return svc.entryEdit(ctx, cl, req)
	default:
		return model.EntriesResponse{}, fmt.Errorf("entries: 未知 op %q（get|search|upsert|edit）", req.Op)
	}
}

func (svc *Service) entryGet(cl Claims, id string) (model.EntriesResponse, error) {
	e, err := svc.store.GetEntryByID(id)
	if err != nil {
		return model.EntriesResponse{}, err
	}
	if e == nil || !cl.CanSee(e.Scope, e.ProjectID) {
		return model.EntriesResponse{}, errForbidden()
	}
	ev := toEntryView(e)
	return model.EntriesResponse{Entry: &ev, Version: e.Version}, nil
}

func (svc *Service) entrySearch(cl Claims, req model.EntriesRequest) (model.EntriesResponse, error) {
	rows, err := svc.store.AllActiveEntries()
	if err != nil {
		return model.EntriesResponse{}, err
	}
	q := strings.ToLower(strings.TrimSpace(req.Query))
	var out []model.EntryView
	for i := range rows {
		e := &rows[i]
		if !cl.CanSee(e.Scope, e.ProjectID) {
			continue
		}
		if req.ProjectID != "" && e.ProjectID != req.ProjectID {
			continue
		}
		if q != "" && !strings.Contains(strings.ToLower(e.Text), q) {
			continue
		}
		out = append(out, toEntryView(e))
	}
	return model.EntriesResponse{Entries: out}, nil
}

// entryUpsert 直接新建/更新一条条目（演示写路径；生产应由 ingest 统一入口）。
func (svc *Service) entryUpsert(ctx context.Context, cl Claims, req model.EntriesRequest) (model.EntriesResponse, error) {
	if req.Entry == nil {
		return model.EntriesResponse{}, fmt.Errorf("entries: upsert 需 entry")
	}
	in := req.Entry
	scope := normalizeScope(scopeOf(in.Scope, in.ProjectID), in.ProjectID)
	if !cl.CanWriteScope(scope, in.ProjectID) {
		return model.EntriesResponse{}, errForbidden()
	}
	ch := store.ContentHash(scope, in.ProjectID, in.Path, in.Section, in.BlockIdx, in.Text)
	eid := store.EntryID(ch)
	ver := 1
	if old, _ := svc.store.GetEntryByID(eid); old != nil {
		ver = old.Version
	}
	row := store.EntryRow{
		ID: eid, ContentHash: ch, Path: in.Path, Section: in.Section, BlockIdx: in.BlockIdx,
		Text: in.Text, Scope: scope, ProjectID: in.ProjectID,
		Status: orDefault(in.Status, model.StatusActive), SourceType: in.SourceType,
		Version: ver,
	}
	// 先 embedding 后写库：embed 是外部调用，先落 entry 会在 embed 失败时留下
	// 「entry 在、chunk/向量双缺」的孤儿条目（0093 案：检索永远不可见）。
	vec, err := svc.embed.Embed(ctx, in.Text)
	if err != nil {
		return model.EntriesResponse{}, err
	}
	if _, err := svc.store.InsertEntry(row); err != nil {
		return model.EntriesResponse{}, err
	}
	cid := store.ChunkID(eid)
	if err := svc.store.UpsertChunk(store.ChunkRow{ChunkID: cid, Text: in.Text,
		EntryIDs: store.ChunkEntryIDsJSON([]string{eid}), ProjectID: in.ProjectID, Scope: scope, Status: row.Status}); err != nil {
		return model.EntriesResponse{}, err
	}
	if err := svc.store.UpsertVector(cid, vec); err != nil {
		return model.EntriesResponse{}, err
	}
	svc.index.Add(indexItem(cid, in.ProjectID, scope, row.Status, vec))
	svc.recall.Add(recall.Doc{
		ChunkID: cid, Project: in.ProjectID, Scope: scope, Status: row.Status,
		Version: row.Version, Date: "",
		Title: recall.TitleText(row.Path, row.Section), Text: in.Text,
	})
	_, _ = svc.appendEvent(cl.Identity, map[string]any{"op": "entry_upsert", "id": eid, "path": in.Path})
	ev := toEntryView(&row)
	return model.EntriesResponse{Entry: &ev, Version: ver}, nil
}

// entryEdit = supersede：旧版降历史结论，写新版本，永不原地覆盖。
func (svc *Service) entryEdit(ctx context.Context, cl Claims, req model.EntriesRequest) (model.EntriesResponse, error) {
	if req.ID == "" || req.Entry == nil {
		return model.EntriesResponse{}, fmt.Errorf("entries: edit 需 id + entry")
	}
	old, err := svc.store.GetEntryByID(req.ID)
	if err != nil {
		return model.EntriesResponse{}, err
	}
	if old == nil {
		return model.EntriesResponse{}, fmt.Errorf("entries: 条目 %s 不存在", req.ID)
	}
	if !cl.CanWriteScope(old.Scope, old.ProjectID) {
		return model.EntriesResponse{}, errForbidden()
	}
	in := req.Entry
	newText := orDefault(in.Text, old.Text)
	newSection := in.Section
	if newSection == "" {
		newSection = old.Section
	}
	ch := store.ContentHash(old.Scope, old.ProjectID, old.Path, newSection, old.BlockIdx, newText)
	nid := store.EntryID(ch)
	newRow := store.EntryRow{
		ID: nid, ContentHash: ch, Path: old.Path, Section: newSection, BlockIdx: old.BlockIdx,
		Text: newText, Scope: old.Scope, ProjectID: old.ProjectID,
		Status: model.StatusActive, SourceType: orDefault(in.SourceType, old.SourceType),
		Version: old.Version + 1, SupersedesID: old.ID,
	}
	// 先 embedding 后写库（同 entryUpsert：embed 失败不留孤儿条目）。
	vec, err := svc.embed.Embed(ctx, newText)
	if err != nil {
		return model.EntriesResponse{}, err
	}
	if _, err := svc.store.InsertEntry(newRow); err != nil {
		return model.EntriesResponse{}, err
	}
	_ = svc.store.AddRelation(nid, model.RelSupersede, old.ID)
	lastSeq, _ := svc.store.LastEventSeq()
	_, _ = svc.store.SetEntryStatus([]string{old.ID}, model.StatusHistorical, lastSeq)
	// 更新 chunk/index：旧 chunk 历史，新 chunk 生效
	if c, _ := svc.store.GetChunk(store.ChunkID(old.ID)); c != nil {
		c.Status = model.StatusHistorical
		_ = svc.store.UpsertChunk(*c)
	}
	cid := store.ChunkID(nid)
	if err := svc.store.UpsertChunk(store.ChunkRow{ChunkID: cid, Text: newText,
		EntryIDs: store.ChunkEntryIDsJSON([]string{nid}), ProjectID: old.ProjectID, Scope: old.Scope, Status: model.StatusActive}); err != nil {
		return model.EntriesResponse{}, err
	}
	if err := svc.store.UpsertVector(cid, vec); err != nil {
		return model.EntriesResponse{}, err
	}
	svc.index.SetStatus(store.ChunkID(old.ID), model.StatusHistorical) // 保留旧向量，仅改状态
	svc.recall.SetStatus(store.ChunkID(old.ID), model.StatusHistorical)
	svc.index.Add(indexItem(cid, old.ProjectID, old.Scope, model.StatusActive, vec))
	svc.recall.Add(recall.Doc{
		ChunkID: cid, Project: old.ProjectID, Scope: old.Scope, Status: model.StatusActive,
		Version: newRow.Version, Date: "",
		Title: recall.TitleText(old.Path, newSection), Text: newText,
	})
	_, _ = svc.appendEvent(cl.Identity, map[string]any{"op": "entry_edit", "from": old.ID, "to": nid, "version": newRow.Version})
	ev := toEntryView(&newRow)
	return model.EntriesResponse{Entry: &ev, Version: newRow.Version}, nil
}

// Projects 路由候选源（受 claims 可见性约束）。
func (svc *Service) Projects(cl Claims) ([]model.ProjectView, error) {
	rows, err := svc.store.ListProjects()
	if err != nil {
		return nil, err
	}
	var out []model.ProjectView
	for _, p := range rows {
		if !cl.CanSee(p.Scope, p.ID) {
			continue
		}
		out = append(out, model.ProjectView{ID: p.ID, Name: p.Name, Scope: p.Scope})
	}
	return out, nil
}

// RebuildIndex 从 chunks 重算（重嵌入）向量索引（索引=可重建派生物）。
func (svc *Service) RebuildIndex(ctx context.Context) (int, error) {
	chunks, err := svc.store.AllChunks()
	if err != nil {
		return 0, err
	}
	n := 0
	for _, c := range chunks {
		vec, err := svc.embed.Embed(ctx, c.Text)
		if err != nil {
			return n, err
		}
		if err := svc.store.UpsertVector(c.ChunkID, vec); err != nil {
			return n, err
		}
		n++
	}
	if err := svc.LoadIndex(); err != nil {
		return n, err
	}
	return n, nil
}

func indexItem(cid, project, scope, status string, vec []float32) vector.Item {
	return vector.Item{ID: cid, Project: project, Scope: scope, Status: status, Vec: vec}
}

func scopeOf(scope, project string) string {
	if scope != "" {
		return scope
	}
	return normalizeScope("", project)
}

func orDefault(v, def string) string {
	if v == "" {
		return def
	}
	return v
}

func errForbidden() error {
	return &apiError{code: "forbidden", msg: "越权：claims 可见性不满足"}
}
