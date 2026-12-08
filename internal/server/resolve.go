package server

import (
	"context"
	"strings"

	"github.com/Yorha9e/qaq-agent/internal/anchor"
	"github.com/Yorha9e/qaq-agent/internal/model"
	"github.com/Yorha9e/qaq-agent/internal/store"
)

// Resolve 锚点解析（确定性：路径定位→摘录比对→邻域搜→漂移上报）。
//
// 权限硬门槛（服务端 claims）：锚点命中后校验可见性——不可见→403（不泄露正文）。
// 多候选（同锚点多版本并存）先按可见性过滤再择优。
func (svc *Service) Resolve(ctx context.Context, cl Claims, req model.ResolveRequest) (model.ResolveResponse, error) {
	ref, err := anchor.Parse(req.SourceRef)
	if err != nil {
		return model.ResolveResponse{State: model.AnchorUnresolved}, nil
	}
	rows, err := svc.store.AllEntriesByPath(ref.Path)
	if err != nil {
		return model.ResolveResponse{}, err
	}
	visible, hidden := splitVisible(rows, cl)

	// 多候选先过滤（可见）再选；可见集里选不出再看不可见集 → 403（而非静默 unresolved）
	res := resolveIn(visible, ref, req.Quote)
	if res.Entry == nil && len(hidden) > 0 {
		if r2 := resolveIn(hidden, ref, req.Quote); r2.Entry != nil {
			return model.ResolveResponse{}, errForbidden()
		}
	}
	out := model.ResolveResponse{State: res.State}
	if res.Entry != nil {
		if row, _ := svc.store.GetEntryByID(res.Entry.ID); row != nil {
			ev := toEntryView(row)
			out.Entry = &ev
			out.Quote = snippet(row.Text)
		}
	}
	// 若调用方给了待校验摘录，且与命中正文不符 → 视作漂移/未解析
	if out.State == model.AnchorResolved && req.Quote != "" && out.Entry != nil {
		if !containsQuote(out.Entry.Text, req.Quote) {
			out.State = model.AnchorDrifted
		}
	}
	return out, nil
}

// splitVisible 按 claims 可见性把条目分成可见集与不可见集。
func splitVisible(rows []store.EntryRow, cl Claims) (visible, hidden []store.EntryRow) {
	for i := range rows {
		if cl.CanSee(rows[i].Scope, rows[i].ProjectID) {
			visible = append(visible, rows[i])
		} else {
			hidden = append(hidden, rows[i])
		}
	}
	return visible, hidden
}

// resolveIn 在给定条目集内做锚点解析。
func resolveIn(rows []store.EntryRow, ref anchor.Ref, quote string) anchor.Result {
	entries := make([]anchor.Entry, 0, len(rows))
	for i := range rows {
		entries = append(entries, toAnchorEntry(&rows[i]))
	}
	return anchor.Resolve(entries, ref, quote)
}

func toEntryView(e *store.EntryRow) model.EntryView {
	return model.EntryView{
		ID: e.ID, Path: e.Path, Section: e.Section, BlockIdx: e.BlockIdx,
		Text: e.Text, Scope: e.Scope, ProjectID: e.ProjectID, Status: e.Status,
		SourceType: e.SourceType, Version: e.Version, SupersedesID: e.SupersedesID,
		SourceRef: anchor.MakeRef(e.Path, e.Section, e.BlockIdx),
	}
}

func snippet(text string) string {
	r := []rune(text)
	if len(r) <= 80 {
		return text
	}
	return string(r[:80]) + "…"
}

func containsQuote(text, quote string) bool {
	if quote == "" {
		return true
	}
	return strings.Contains(text, quote)
}
