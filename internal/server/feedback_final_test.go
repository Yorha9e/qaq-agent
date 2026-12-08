package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Yorha9e/qaq-agent/internal/anchor"
	"github.com/Yorha9e/qaq-agent/internal/config"
	fb "github.com/Yorha9e/qaq-agent/internal/feedback"
	"github.com/Yorha9e/qaq-agent/internal/model"
	"github.com/Yorha9e/qaq-agent/internal/store"
	"github.com/Yorha9e/qaq-agent/internal/vector"
)

// ---- F-01 / F-02 终审测试 ----

// newFeedbackTestServiceWithPath 与 newFeedbackTestService 相同，但把库路径暴露
// 出来（篡改测试需要绕过 store 直接改事件行）。
func newFeedbackTestServiceWithPath(t *testing.T) (*Service, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "srv.db")
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	cfg := &config.Config{}
	cfg.Retrieval.TopK = 20
	cfg.Credit.ContextBudget = 6
	cfg.Embedding.Dimension = 16
	cfg.Beta.FeedbackShadow = true
	stub := &stubEmbedder{dim: 16, kw: map[string]int{"超时": 1}}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	return New(st, stub, vector.New(), cfg, log), path
}

// tamperFeedbackEvent 直接改库里的事件行（模拟回改/篡改）。
func tamperFeedbackEvent(t *testing.T, dbPath string, seq int64, column, value string) {
	t.Helper()
	switch column {
	case "payload", "prev_hash", "hash":
	default:
		t.Fatalf("unsupported tamper column %q", column)
	}
	db, err := sql.Open("sqlite", "file:"+dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if _, err := db.Exec("UPDATE events SET "+column+"=? WHERE seq=?", value, seq); err != nil {
		t.Fatal(err)
	}
}

// appendExternalFeedbackEvent 模拟外部进程（CLI / 另一个 server）追加一条反馈。
func appendExternalFeedbackEvent(t *testing.T, svc *Service, key string) int64 {
	t.Helper()
	entries, err := svc.store.AllEntries()
	if err != nil || len(entries) == 0 {
		t.Fatalf("需要至少一个条目作为绑定：entries=%d err=%v", len(entries), err)
	}
	entry := entries[0]
	event := fb.Event{
		Op: fb.OpFeedback, SchemaVersion: fb.SchemaVersion, Type: fb.TypeUp,
		TraceID: "trace-" + key, EntityID: "entity-" + key, FeedbackScope: entry.Scope,
		TargetRefs: []fb.TargetRef{{
			Ref: anchor.MakeRef(entry.Path, entry.Section, entry.BlockIdx), EntryID: entry.ID,
			ContentHash: entry.ContentHash, EntryVersion: entry.Version,
			Scope: entry.Scope, ProjectID: entry.ProjectID, Doc: entry.Path,
		}},
		Actor: "cli-operator",
	}
	payload, err := json.Marshal(event)
	if err != nil {
		t.Fatal(err)
	}
	row, _, err := svc.store.AppendEventIdempotent(entry.Scope, key, "cli-operator", string(payload))
	if err != nil {
		t.Fatal(err)
	}
	return row.Seq
}

// TestFeedbackIncrementalDetectsBrokenSecondLink 覆盖 F-01：
// 增量批次**第二条**的 prev_hash 断裂 → 必须 409 + 缓存失效
// （此前只看批次第一条，第二条断链会被漏掉）。
func TestFeedbackIncrementalDetectsBrokenSecondLink(t *testing.T) {
	svc, dbPath := newFeedbackTestServiceWithPath(t)
	entry := ingestFeedbackEntry(t, svc, "proj-alpha", "alpha.md", "规则: 超时 = 60 秒")
	claims := Claims{Identity: "alice", Projects: []string{"proj-alpha"}}

	first := feedbackRequest(entry, fb.TypeUp)
	first.IdempotencyKey = "f01-first"
	if _, err := svc.Feedback(context.Background(), claims, first); err != nil {
		t.Fatal(err)
	}
	seqA := appendExternalFeedbackEvent(t, svc, "f01-ext-a")
	seqB := appendExternalFeedbackEvent(t, svc, "f01-ext-b")
	if seqB != seqA+1 {
		t.Fatalf("两条外部事件必须连续：%d %d", seqA, seqB)
	}
	// 把第二条的 prev_hash 改坏（批次第二条断链）。
	tamperFeedbackEvent(t, dbPath, seqB, "prev_hash", "deadbeefdeadbeef")

	second := feedbackRequest(entry, fb.TypeUp)
	second.IdempotencyKey = "f01-second"
	_, err := svc.Feedback(context.Background(), claims, second)
	if err == nil {
		t.Fatal("批次第二条 prev_hash 断裂必须 fail-closed")
	}
	api, ok := err.(*apiError)
	if !ok || api.code != "conflict" {
		t.Fatalf("链断裂必须是 409 conflict：%v", err)
	}
	svc.feedbackMu.Lock()
	valid := svc.feedbackCache.valid
	svc.feedbackMu.Unlock()
	if valid {
		t.Fatal("链断裂后缓存必须失效")
	}
}

// TestFeedbackIncrementalDetectsTamperedNewEvent 覆盖 F-01：
// 新事件 payload 被改（hash 不再匹配）→ 必须 409 + 缓存失效。
func TestFeedbackIncrementalDetectsTamperedNewEvent(t *testing.T) {
	svc, dbPath := newFeedbackTestServiceWithPath(t)
	entry := ingestFeedbackEntry(t, svc, "proj-alpha", "alpha.md", "规则: 超时 = 60 秒")
	claims := Claims{Identity: "alice", Projects: []string{"proj-alpha"}}

	first := feedbackRequest(entry, fb.TypeUp)
	first.IdempotencyKey = "f01-tamper-first"
	if _, err := svc.Feedback(context.Background(), claims, first); err != nil {
		t.Fatal(err)
	}
	seq := appendExternalFeedbackEvent(t, svc, "f01-tamper-ext")
	// 改 payload 但不改 hash → hash 与 payload 不匹配（疑似回改）。
	tamperFeedbackEvent(t, dbPath, seq, "payload", `{"op":"feedback","type":"down"}`)

	second := feedbackRequest(entry, fb.TypeUp)
	second.IdempotencyKey = "f01-tamper-second"
	_, err := svc.Feedback(context.Background(), claims, second)
	if err == nil {
		t.Fatal("新事件 payload 被篡改必须 fail-closed")
	}
	api, ok := err.(*apiError)
	if !ok || api.code != "conflict" {
		t.Fatalf("payload 篡改必须是 409 conflict：%v", err)
	}
}

// TestFeedbackPrefixTamperDetectedByReadPath 覆盖 F-01 的信任边界：
// 已折叠的前缀被篡改时，写路径按文档**信任前缀**（不重复完整校验），但读路径
// （GET state / replay 的 VerifyChain）必须发现并 fail-closed。
func TestFeedbackPrefixTamperDetectedByReadPath(t *testing.T) {
	svc, dbPath := newFeedbackTestServiceWithPath(t)
	entry := ingestFeedbackEntry(t, svc, "proj-alpha", "alpha.md", "规则: 超时 = 60 秒")
	claims := Claims{Identity: "alice", Projects: []string{"proj-alpha"}}
	handler := NewServer(svc, feedbackTestTokens(), svc.log)

	first := feedbackRequest(entry, fb.TypeUp)
	first.IdempotencyKey = "f01-prefix-first"
	if _, err := svc.Feedback(context.Background(), claims, first); err != nil {
		t.Fatal(err)
	}
	rows, err := svc.store.LoadEvents()
	if err != nil || len(rows) == 0 {
		t.Fatalf("读取事件失败：rows=%d err=%v", len(rows), err)
	}
	// 篡改**已折叠**的那条事件（链前缀）。
	tamperFeedbackEvent(t, dbPath, rows[0].Seq, "payload", `{"op":"feedback","type":"down"}`)

	// 读路径 = 完整性 oracle → 必须 409。
	rec := feedbackHTTPRequest(t, handler, http.MethodGet, "/v1/feedback/state?scope=project:proj-alpha", "alpha", nil)
	if rec.Code != http.StatusConflict {
		t.Fatalf("链被篡改后 GET 必须 409：status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = feedbackHTTPRequest(t, handler, http.MethodGet, "/v1/feedback/replay?scope=project:proj-alpha", "alpha", nil)
	if rec.Code != http.StatusConflict {
		t.Fatalf("链被篡改后 replay 必须 409：status=%d body=%s", rec.Code, rec.Body.String())
	}
}

// TestFeedbackReadPathReusesIncrementalCache 覆盖 F-02：
// 读路径复用同一增量缓存 → warm cache 后 GET 不再完整 fold；外部追加后 GET
// 增量吸收（不重建）。
func TestFeedbackReadPathReusesIncrementalCache(t *testing.T) {
	svc, _ := newFeedbackTestServiceWithPath(t)
	entry := ingestFeedbackEntry(t, svc, "proj-alpha", "alpha.md", "规则: 超时 = 60 秒")
	claims := Claims{Identity: "alice", Projects: []string{"proj-alpha"}}
	handler := NewServer(svc, feedbackTestTokens(), svc.log)

	first := feedbackRequest(entry, fb.TypeUp)
	first.IdempotencyKey = "f02-first"
	if _, err := svc.Feedback(context.Background(), claims, first); err != nil {
		t.Fatal(err)
	}
	rebuildsAfterWrite, appliedAfterWrite := svc.feedbackCacheStats()

	// 多次 GET：不得触发完整 fold（rebuilds 不变）。
	for i := 0; i < 5; i++ {
		rec := feedbackHTTPRequest(t, handler, http.MethodGet, "/v1/feedback/state?scope=project:proj-alpha", "alpha", nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("state GET 失败：status=%d body=%s", rec.Code, rec.Body.String())
		}
		rec = feedbackHTTPRequest(t, handler, http.MethodGet, "/v1/feedback/replay?scope=project:proj-alpha", "alpha", nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("replay GET 失败：status=%d body=%s", rec.Code, rec.Body.String())
		}
	}
	rebuildsAfterReads, appliedAfterReads := svc.feedbackCacheStats()
	if rebuildsAfterReads != rebuildsAfterWrite {
		t.Fatalf("warm cache 的 GET 不得触发完整 fold：rebuilds %d → %d", rebuildsAfterWrite, rebuildsAfterReads)
	}
	if appliedAfterReads != appliedAfterWrite {
		t.Fatalf("GET 不得吸收新事件（没有新事件）：applied %d → %d", appliedAfterWrite, appliedAfterReads)
	}

	// 外部追加事件 → GET 必须**增量**吸收（rebuilds 不变，applied +1）。
	appendExternalFeedbackEvent(t, svc, "f02-external")
	rec := feedbackHTTPRequest(t, handler, http.MethodGet, "/v1/feedback/state?scope=project:proj-alpha", "alpha", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("state GET 失败：status=%d body=%s", rec.Code, rec.Body.String())
	}
	rebuildsAfterExternal, appliedAfterExternal := svc.feedbackCacheStats()
	if rebuildsAfterExternal != rebuildsAfterWrite {
		t.Fatalf("外部事件不得触发完整 fold：rebuilds %d → %d", rebuildsAfterWrite, rebuildsAfterExternal)
	}
	if appliedAfterExternal != appliedAfterWrite+1 {
		t.Fatalf("外部事件必须被增量吸收：applied %d → %d", appliedAfterWrite, appliedAfterExternal)
	}
	// 状态必须反映外部事件（同一 ref 两条反馈 → count=2）。
	var payload struct {
		States []fb.State `json:"states"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if len(payload.States) != 1 {
		t.Fatalf("unexpected states: %+v", payload.States)
	}
	ref := anchor.MakeRef(entry.Path, entry.Section, entry.BlockIdx)
	if payload.States[0].Refs[ref] == nil || payload.States[0].Refs[ref].FeedbackCount != 2 {
		t.Fatalf("外部事件必须进入状态：%+v", payload.States[0].Refs[ref])
	}
}

// TestFeedbackReadPathFailsClosedOnTamperedChain 覆盖 F-02：
// 读路径在链损坏时必须 fail-closed（409），即使缓存是 warm 的。
func TestFeedbackReadPathFailsClosedOnTamperedChain(t *testing.T) {
	svc, dbPath := newFeedbackTestServiceWithPath(t)
	entry := ingestFeedbackEntry(t, svc, "proj-alpha", "alpha.md", "规则: 超时 = 60 秒")
	claims := Claims{Identity: "alice", Projects: []string{"proj-alpha"}}
	handler := NewServer(svc, feedbackTestTokens(), svc.log)

	first := feedbackRequest(entry, fb.TypeUp)
	first.IdempotencyKey = "f02-tamper-first"
	if _, err := svc.Feedback(context.Background(), claims, first); err != nil {
		t.Fatal(err)
	}
	// warm cache：先读一次。
	rec := feedbackHTTPRequest(t, handler, http.MethodGet, "/v1/feedback/state?scope=project:proj-alpha", "alpha", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("state GET 失败：status=%d body=%s", rec.Code, rec.Body.String())
	}
	rows, err := svc.store.LoadEvents()
	if err != nil || len(rows) == 0 {
		t.Fatalf("读取事件失败：rows=%d err=%v", len(rows), err)
	}
	tamperFeedbackEvent(t, dbPath, rows[0].Seq, "payload", `{"op":"feedback","type":"down"}`)

	rec = feedbackHTTPRequest(t, handler, http.MethodGet, "/v1/feedback/state?scope=project:proj-alpha", "alpha", nil)
	if rec.Code != http.StatusConflict {
		t.Fatalf("链被篡改后 GET 必须 409：status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = feedbackHTTPRequest(t, handler, http.MethodGet, "/v1/feedback/replay?scope=project:proj-alpha", "alpha", nil)
	if rec.Code != http.StatusConflict {
		t.Fatalf("链被篡改后 replay 必须 409：status=%d body=%s", rec.Code, rec.Body.String())
	}
}

// TestFeedbackReadPathRejectsBrokenNewLink 覆盖 F-01 + F-02 的组合：
// 外部追加的事件链断裂 → 读路径增量吸收时必须发现并 409。
func TestFeedbackReadPathRejectsBrokenNewLink(t *testing.T) {
	svc, dbPath := newFeedbackTestServiceWithPath(t)
	entry := ingestFeedbackEntry(t, svc, "proj-alpha", "alpha.md", "规则: 超时 = 60 秒")
	claims := Claims{Identity: "alice", Projects: []string{"proj-alpha"}}
	handler := NewServer(svc, feedbackTestTokens(), svc.log)

	first := feedbackRequest(entry, fb.TypeUp)
	first.IdempotencyKey = "f02-broken-first"
	if _, err := svc.Feedback(context.Background(), claims, first); err != nil {
		t.Fatal(err)
	}
	seq := appendExternalFeedbackEvent(t, svc, "f02-broken-ext")
	tamperFeedbackEvent(t, dbPath, seq, "prev_hash", "deadbeefdeadbeef")

	rec := feedbackHTTPRequest(t, handler, http.MethodGet, "/v1/feedback/state?scope=project:proj-alpha", "alpha", nil)
	if rec.Code != http.StatusConflict {
		t.Fatalf("新事件断链后 GET 必须 409：status=%d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "chain") && !strings.Contains(rec.Body.String(), "链") {
		t.Fatalf("错误信息必须说明链损坏：%s", rec.Body.String())
	}
}

// TestFeedbackReadPathStateMatchesFullProjection 覆盖 F-02 的正确性：
// 读路径（缓存投影）与完整重投影的 state_hash 必须逐字一致。
func TestFeedbackReadPathStateMatchesFullProjection(t *testing.T) {
	svc, _ := newFeedbackTestServiceWithPath(t)
	entry := ingestFeedbackEntry(t, svc, "proj-alpha", "alpha.md", "规则: 超时 = 60 秒")
	claims := Claims{Identity: "alice", Projects: []string{"proj-alpha"}}
	handler := NewServer(svc, feedbackTestTokens(), svc.log)

	for i := 0; i < 3; i++ {
		req := feedbackRequest(entry, fb.TypeUp)
		req.IdempotencyKey = fmt.Sprintf("f02-consistent-%d", i)
		if _, err := svc.Feedback(context.Background(), claims, req); err != nil {
			t.Fatal(err)
		}
	}
	rec := feedbackHTTPRequest(t, handler, http.MethodGet, "/v1/feedback/state?scope=project:proj-alpha", "alpha", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("state GET 失败：status=%d body=%s", rec.Code, rec.Body.String())
	}
	var payload struct {
		States []fb.State `json:"states"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	_, _, full, err := svc.loadFeedbackProjection()
	if err != nil {
		t.Fatal(err)
	}
	fullState, _ := full.StateFor(entry.Scope)
	if len(payload.States) != 1 || payload.States[0].StateHash != fullState.StateHash {
		t.Fatalf("读路径状态与完整重投影不一致：read=%s full=%s",
			payload.States[0].StateHash, fullState.StateHash)
	}
	if payload.States[0].StateVersion != fullState.StateVersion {
		t.Fatalf("state version 不一致：read=%d full=%d", payload.States[0].StateVersion, fullState.StateVersion)
	}
	_ = model.StatusActive
}

// TestFeedbackReplayWarmCacheMatchesRebuiltProjection 覆盖 R-02：
// 写路径 prospective ApplyRecord 时事件还没有 state_hash/state_version，
// transition.Event 克隆的是「提交前」的版本；append 成功后必须把最终元数据
// 同步回投影，否则 warm cache 的 replay 内嵌 event 与「强制重建」的 replay
// 对同一事件给出不同 JSON。
func TestFeedbackReplayWarmCacheMatchesRebuiltProjection(t *testing.T) {
	svc, _ := newFeedbackTestServiceWithPath(t)
	entry := ingestFeedbackEntry(t, svc, "proj-alpha", "alpha.md", "规则: 超时 = 60 秒")
	claims := Claims{Identity: "alice", Projects: []string{"proj-alpha"}}

	for i, typ := range []string{fb.TypeUp, fb.TypeConfirm, fb.TypeDown} {
		req := feedbackRequest(entry, typ)
		req.IdempotencyKey = fmt.Sprintf("r02-warm-%d", i)
		if _, err := svc.Feedback(context.Background(), claims, req); err != nil {
			t.Fatal(err)
		}
	}

	warm, err := svc.FeedbackReplay(claims, fb.ReplayFilter{Scope: entry.Scope})
	if err != nil {
		t.Fatal(err)
	}
	if len(warm.Items) == 0 {
		t.Fatal("warm replay 没有任何条目")
	}

	// 强制重建：丢弃增量缓存 → 下一�� replay 从链完整重建投影。
	svc.feedbackMu.Lock()
	svc.invalidateFeedbackCache()
	svc.feedbackMu.Unlock()

	rebuilt, err := svc.FeedbackReplay(claims, fb.ReplayFilter{Scope: entry.Scope})
	if err != nil {
		t.Fatal(err)
	}
	if len(rebuilt.Items) != len(warm.Items) {
		t.Fatalf("条目数不一致：warm=%d rebuilt=%d", len(warm.Items), len(rebuilt.Items))
	}
	// 逐条比较内嵌 event 的 JSON（要求逐字一致）。
	for i := range warm.Items {
		warmEvent, err := json.Marshal(warm.Items[i].Event)
		if err != nil {
			t.Fatal(err)
		}
		rebuiltEvent, err := json.Marshal(rebuilt.Items[i].Event)
		if err != nil {
			t.Fatal(err)
		}
		if string(warmEvent) != string(rebuiltEvent) {
			t.Fatalf("item %d（seq=%d kind=%s）的 event JSON 不一致：\n warm=%s\nrebuilt=%s",
				i, warm.Items[i].Seq, warm.Items[i].Kind, warmEvent, rebuiltEvent)
		}
	}
	// 整份报告也必须一致。
	warmJSON, err := json.Marshal(warm)
	if err != nil {
		t.Fatal(err)
	}
	rebuiltJSON, err := json.Marshal(rebuilt)
	if err != nil {
		t.Fatal(err)
	}
	if string(warmJSON) != string(rebuiltJSON) {
		t.Fatalf("warm replay 与重建 replay 的报告 JSON 不一致")
	}
}
