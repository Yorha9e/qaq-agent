package server

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/Yorha9e/qaq-agent/internal/anchor"
	fb "github.com/Yorha9e/qaq-agent/internal/feedback"
	"github.com/Yorha9e/qaq-agent/internal/model"
)

// ---- P1-01: feedback → entryEdit/re-ingest → STALE_BINDING（端到端） ----

func TestFeedbackStaleBindingAfterEntryEditAndReingest(t *testing.T) {
	svc := newFeedbackTestService(t)
	entry := ingestFeedbackEntry(t, svc, "proj-alpha", "alpha.md", "规则: 超时 = 60 秒")
	handler := NewServer(svc, feedbackTestTokens(), svc.log)
	claims := Claims{Identity: "alice", Projects: []string{"proj-alpha"}}

	req := feedbackRequest(entry, fb.TypeUp)
	req.IdempotencyKey = "stale-case-up"
	rec := feedbackHTTPRequest(t, handler, http.MethodPost, "/v1/feedback", "alpha", req)
	if rec.Code != http.StatusOK {
		t.Fatalf("initial feedback failed: status=%d body=%s", rec.Code, rec.Body.String())
	}

	// entryEdit：同一个 ref 上换成了新条目（新 id / 新 content hash / 新版本），
	// 旧条目降级为历史结论但仍在表里。
	edited, err := svc.Entries(context.Background(), claims, model.EntriesRequest{
		Op: "edit", ID: entry.ID, Entry: &model.EntryView{Text: "规则: 超时 = 120 秒"},
	})
	if err != nil {
		t.Fatalf("entry edit: %v", err)
	}
	if edited.Entry == nil || edited.Entry.ID == entry.ID {
		t.Fatalf("entry edit must create a new entry id: %+v", edited.Entry)
	}

	stateAny, err := svc.FeedbackState(claims, entry.Scope, "", "")
	if err != nil {
		t.Fatal(err)
	}
	state := feedbackStateOf(t, stateAny)
	if len(state.Refs) != 0 {
		t.Fatalf("stale binding must not project into the scoped state: %+v", state.Refs)
	}
	// state 端点必须**显式**披露 STALE_BINDING（不只是「ref 不见了」）。
	scopedResponse, err := svc.FeedbackState(claims, entry.Scope, "", "")
	if err != nil {
		t.Fatal(err)
	}
	response, ok := scopedResponse.(feedbackStatesResponse)
	if !ok {
		t.Fatalf("unexpected state response type %T", scopedResponse)
	}
	if len(response.StaleBindings) != 1 || response.StaleBindings[0].Reason != fb.ReasonStaleBinding {
		t.Fatalf("state response must disclose STALE_BINDING: %+v", response.StaleBindings)
	}
	if response.StaleBindings[0].Scope != entry.Scope || len(response.StaleBindings[0].Seqs) == 0 {
		t.Fatalf("unexpected stale binding disclosure: %+v", response.StaleBindings[0])
	}

	replay, err := svc.FeedbackReplay(claims, fb.ReplayFilter{Scope: entry.Scope})
	if err != nil {
		t.Fatal(err)
	}
	if !replayHasReason(replay, fb.ReasonStaleBinding) {
		t.Fatalf("replay must expose STALE_BINDING: %+v", replay.Items)
	}
	// 过期反馈必须退出回归门输入（gate fail）。
	regression, err := svc.FeedbackRegression(context.Background(), claims, model.FeedbackRegressionRequest{
		Scope: entry.Scope, StateVersion: state.StateVersion,
		Baseline: feedbackMetrics(), Candidate: feedbackMetrics(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if regression.Verdict != fb.VerdictFail {
		t.Fatalf("stale binding must exit the gate input: %+v", regression)
	}
	found := false
	for _, reason := range regression.Reasons {
		if reason == fb.ReasonStaleBinding {
			found = true
		}
	}
	if !found {
		t.Fatalf("gate must report the stale binding reason: %+v", regression.Reasons)
	}
}

// TestFeedbackStaleBindingAfterReingest 覆盖 P1-01 的 re-ingest 变体：同样的
// ref 重新 ingest 后（内容变化 → 新条目），旧反馈必须被判定为过期绑定。
func TestFeedbackStaleBindingAfterReingest(t *testing.T) {
	svc := newFeedbackTestService(t)
	entry := ingestFeedbackEntry(t, svc, "proj-alpha", "alpha.md", "规则: 超时 = 60 秒")
	claims := Claims{Identity: "alice", Projects: []string{"proj-alpha"}}
	req := feedbackRequest(entry, fb.TypeUp)
	req.IdempotencyKey = "stale-reingest-up"
	if _, err := svc.Feedback(context.Background(), claims, req); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Ingest(context.Background(), claims, model.IngestRequest{
		Path: "alpha.md", Format: "structured", Content: "规则: 超时 = 90 秒",
		Scope: entry.Scope, ProjectID: entry.ProjectID, SourceType: model.SourceFormal,
	}); err != nil {
		t.Fatalf("re-ingest: %v", err)
	}
	stateAny, err := svc.FeedbackState(claims, entry.Scope, "", "")
	if err != nil {
		t.Fatal(err)
	}
	state := feedbackStateOf(t, stateAny)
	if len(state.Refs) != 0 {
		t.Fatalf("re-ingest must invalidate the old binding: %+v", state.Refs)
	}
	replay, err := svc.FeedbackReplay(claims, fb.ReplayFilter{Scope: entry.Scope})
	if err != nil {
		t.Fatal(err)
	}
	if !replayHasReason(replay, fb.ReasonStaleBinding) {
		t.Fatalf("replay must expose STALE_BINDING after re-ingest: %+v", replay.Items)
	}
}

func replayHasReason(report fb.ReplayReport, want string) bool {
	for _, item := range report.Items {
		for _, code := range item.ReasonCodes {
			if code == want {
				return true
			}
		}
	}
	return false
}

// ---- P1-02: 两个身份对同一张卡片投票都要入链 ----

func TestFeedbackDifferentIdentitiesSameCardBothEnterChain(t *testing.T) {
	svc := newFeedbackTestService(t)
	entry := ingestFeedbackEntry(t, svc, "proj-alpha", "alpha.md", "规则: 超时 = 60 秒")
	alice := Claims{Identity: "alice", Projects: []string{"proj-alpha"}}
	carol := Claims{Identity: "carol", Projects: []string{"proj-alpha"}}

	base := feedbackRequest(entry, fb.TypeUp)
	base.IdempotencyKey = ""
	base.TraceID = "trace-card-42"

	first, err := svc.Feedback(context.Background(), alice, base)
	if err != nil {
		t.Fatal(err)
	}
	second, err := svc.Feedback(context.Background(), carol, base)
	if err != nil {
		t.Fatal(err)
	}
	if first.Seq == second.Seq {
		t.Fatalf("two identities on the same card must both be appended: %+v %+v", first, second)
	}
	if second.Idempotent {
		t.Fatalf("the second identity must not be swallowed as a retry: %+v", second)
	}
	// 两次投票都必须落在链上。
	rows, err := svc.store.LoadEvents()
	if err != nil {
		t.Fatal(err)
	}
	feedbackEvents := 0
	for _, row := range rows {
		if strings.Contains(row.Payload, `"op":"feedback"`) {
			feedbackEvents++
		}
	}
	if feedbackEvents != 2 {
		t.Fatalf("both votes must be appended: %d", feedbackEvents)
	}
}

// TestFeedbackSameIdentitySameKeyStaysIdempotent 覆盖 P1-02 的另一半：同一身份
// 同一把钥匙重放仍然幂等（不重复入链）。
func TestFeedbackSameIdentitySameKeyStaysIdempotent(t *testing.T) {
	svc := newFeedbackTestService(t)
	entry := ingestFeedbackEntry(t, svc, "proj-alpha", "alpha.md", "规则: 超时 = 60 秒")
	claims := Claims{Identity: "alice", Projects: []string{"proj-alpha"}}
	req := feedbackRequest(entry, fb.TypeUp)
	first, err := svc.Feedback(context.Background(), claims, req)
	if err != nil {
		t.Fatal(err)
	}
	second, err := svc.Feedback(context.Background(), claims, req)
	if err != nil {
		t.Fatal(err)
	}
	if first.Seq != second.Seq || !second.Idempotent {
		t.Fatalf("same identity + same key must stay idempotent: first=%+v second=%+v", first, second)
	}
	rows, err := svc.store.LoadEvents()
	if err != nil {
		t.Fatal(err)
	}
	feedbackEvents := 0
	for _, row := range rows {
		if strings.Contains(row.Payload, `"op":"feedback"`) {
			feedbackEvents++
		}
	}
	if feedbackEvents != 1 {
		t.Fatalf("idempotent replay must not append a second event: %d", feedbackEvents)
	}
}

// ---- P2-04: legacy append 必须鉴权 ----

func TestFeedbackLegacyRequiresAuthorization(t *testing.T) {
	svc := newFeedbackTestService(t)
	handler := NewServer(svc, feedbackTestTokens(), svc.log)
	legacy := map[string]any{"trace_id": "legacy-trace", "type": "up", "content": "old shape"}

	rec := feedbackHTTPRequest(t, handler, http.MethodPost, "/v1/feedback", "no-scope", legacy)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("unauthorized legacy append must be rejected: status=%d body=%s", rec.Code, rec.Body.String())
	}
	rows, _ := svc.store.LoadEvents()
	for _, row := range rows {
		if strings.Contains(row.Payload, "legacy-trace") {
			t.Fatalf("rejected legacy feedback must not reach the chain: %s", row.Payload)
		}
	}

	rec = feedbackHTTPRequest(t, handler, http.MethodPost, "/v1/feedback", "alpha", legacy)
	if rec.Code != http.StatusOK {
		t.Fatalf("authorized legacy append must succeed: status=%d body=%s", rec.Code, rec.Body.String())
	}
}

// ---- P2-06 / P2-05: 端点 schema 一致 + view hash ----

func TestFeedbackStateEndpointSchemaIsConsistent(t *testing.T) {
	svc := newFeedbackTestService(t)
	entry := ingestFeedbackEntry(t, svc, "proj-alpha", "alpha.md", "规则: 超时 = 60 秒")
	handler := NewServer(svc, feedbackTestTokens(), svc.log)
	claims := Claims{Identity: "alice", Projects: []string{"proj-alpha"}}
	if _, err := svc.Feedback(context.Background(), claims, feedbackRequest(entry, fb.TypeUp)); err != nil {
		t.Fatal(err)
	}

	withScope := feedbackHTTPRequest(t, handler, http.MethodGet, "/v1/feedback/state?scope=project:proj-alpha", "alpha", nil)
	if withScope.Code != http.StatusOK {
		t.Fatalf("state request failed: status=%d body=%s", withScope.Code, withScope.Body.String())
	}
	var scoped struct {
		States []fb.State `json:"states"`
	}
	if err := json.Unmarshal(withScope.Body.Bytes(), &scoped); err != nil {
		t.Fatalf("scoped state must use the {states:[...]} schema: %v (%s)", err, withScope.Body.String())
	}
	if len(scoped.States) != 1 {
		t.Fatalf("expected one state, got %d", len(scoped.States))
	}

	withoutScope := feedbackHTTPRequest(t, handler, http.MethodGet, "/v1/feedback/state", "alpha", nil)
	if withoutScope.Code != http.StatusOK {
		t.Fatalf("state request failed: status=%d body=%s", withoutScope.Code, withoutScope.Body.String())
	}
	var all struct {
		States []fb.State `json:"states"`
	}
	if err := json.Unmarshal(withoutScope.Body.Bytes(), &all); err != nil {
		t.Fatalf("unscoped state must use the {states:[...]} schema: %v (%s)", err, withoutScope.Body.String())
	}
	if len(all.States) != 1 || all.States[0].Scope != entry.Scope {
		t.Fatalf("unexpected states: %+v", all.States)
	}
	if all.States[0].StateHash != scoped.States[0].StateHash {
		t.Fatal("scoped and unscoped endpoints must expose the same canonical state hash")
	}

	// 过滤视图：state_hash 仍是全 scope hash，view_hash 是视图 hash。
	filtered := feedbackHTTPRequest(t, handler, http.MethodGet,
		"/v1/feedback/state?scope=project:proj-alpha&ref="+anchor.MakeRef(entry.Path, entry.Section, entry.BlockIdx), "alpha", nil)
	if filtered.Code != http.StatusOK {
		t.Fatalf("filtered state request failed: status=%d body=%s", filtered.Code, filtered.Body.String())
	}
	var view struct {
		States []fb.State `json:"states"`
	}
	if err := json.Unmarshal(filtered.Body.Bytes(), &view); err != nil {
		t.Fatal(err)
	}
	if len(view.States) != 1 {
		t.Fatalf("expected one filtered state, got %d", len(view.States))
	}
	if view.States[0].StateHash != scoped.States[0].StateHash {
		t.Fatalf("filtered view must keep the full-scope hash: %s != %s", view.States[0].StateHash, scoped.States[0].StateHash)
	}
	if view.States[0].ViewHash == "" {
		t.Fatal("filtered view must expose a view_hash")
	}
}

// ---- P2-08: replay 带 expected_state_version 但没有 scope → 400 ----

func TestFeedbackReplayExpectedStateVersionWithoutScopeIsBadRequest(t *testing.T) {
	svc := newFeedbackTestService(t)
	entry := ingestFeedbackEntry(t, svc, "proj-alpha", "alpha.md", "规则: 超时 = 60 秒")
	handler := NewServer(svc, feedbackTestTokens(), svc.log)
	claims := Claims{Identity: "alice", Projects: []string{"proj-alpha"}}
	if _, err := svc.Feedback(context.Background(), claims, feedbackRequest(entry, fb.TypeUp)); err != nil {
		t.Fatal(err)
	}

	rec := feedbackHTTPRequest(t, handler, http.MethodGet, "/v1/feedback/replay?expected_state_version=1", "alpha", nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected_state_version without scope must be 400: status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = feedbackHTTPRequest(t, handler, http.MethodGet, "/v1/feedback/replay?expected_state_hash=deadbeef", "alpha", nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected_state_hash without scope must be 400: status=%d body=%s", rec.Code, rec.Body.String())
	}
}

// ---- P2-10: legacy 分类规则（正向）+ 额外字段随事件保存 ----

func TestFeedbackLegacyClassificationKeepsExtraFields(t *testing.T) {
	svc := newFeedbackTestService(t)
	claims := Claims{Identity: "alice", Projects: []string{"proj-alpha"}}
	legacy := model.FeedbackRequest{
		TraceID: "legacy-with-reason", Type: "up", Content: "old shape",
		Reason: "卡片投票", FactKey: "fact-1", IdempotencyKey: "legacy-extra-1",
	}
	if !legacyFeedbackRequest(legacy) {
		t.Fatal("a request without scope/refs/entity must stay legacy even with extra fields")
	}
	resp, err := svc.Feedback(context.Background(), claims, legacy)
	if err != nil {
		t.Fatal(err)
	}
	if resp.Applied || len(resp.ReasonCodes) != 1 || resp.ReasonCodes[0] != fb.LegacyNoScope {
		t.Fatalf("legacy response wrong: %+v", resp)
	}
	rows, _ := svc.store.LoadEvents()
	last := rows[len(rows)-1]
	for _, want := range []string{`"legacy":true`, `"scope_marker":"LEGACY_NO_SCOPE"`, `"reason":"卡片投票"`, `"fact_key":"fact-1"`} {
		if !strings.Contains(last.Payload, want) {
			t.Fatalf("legacy event must keep %s: %s", want, last.Payload)
		}
	}
	// 带 scope 但没有 ref/entity → 不再是 legacy（走 scoped 分支，缺 target_refs → 400）。
	scoped := model.FeedbackRequest{Type: fb.TypeUp, FeedbackScope: "project:proj-alpha"}
	if legacyFeedbackRequest(scoped) {
		t.Fatal("a request with a scope must not be classified as legacy")
	}
}
