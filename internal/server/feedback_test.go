package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/Yorha9e/qaq-agent/internal/anchor"
	"github.com/Yorha9e/qaq-agent/internal/config"
	fb "github.com/Yorha9e/qaq-agent/internal/feedback"
	"github.com/Yorha9e/qaq-agent/internal/model"
	"github.com/Yorha9e/qaq-agent/internal/store"
	"github.com/Yorha9e/qaq-agent/internal/vector"
)

func newFeedbackTestService(t *testing.T) *Service {
	t.Helper()
	svc := newTestService(t)
	svc.cfg.Beta.FeedbackShadow = true
	return svc
}

func ingestFeedbackEntry(t *testing.T, svc *Service, project, path, content string) store.EntryRow {
	t.Helper()
	claims := testClaims("ingest", project)
	scope := model.ScopeGlobal
	if project != "" {
		scope = "project:" + project
	}
	resp, err := svc.Ingest(context.Background(), claims, model.IngestRequest{
		Path: path, Format: "structured", Content: content,
		Scope: scope, ProjectID: project, SourceType: model.SourceFormal,
	})
	if err != nil {
		t.Fatalf("ingest %s: %v", path, err)
	}
	if len(resp.EntryIDs) != 1 {
		t.Fatalf("ingest %s expected one entry, got %v", path, resp.EntryIDs)
	}
	entry, err := svc.store.GetEntryByID(resp.EntryIDs[0])
	if err != nil || entry == nil {
		t.Fatalf("get entry %s: entry=%+v err=%v", path, entry, err)
	}
	return *entry
}

func feedbackTarget(entry store.EntryRow) model.FeedbackTargetRef {
	return model.FeedbackTargetRef{
		Ref: anchor.MakeRef(entry.Path, entry.Section, entry.BlockIdx), EntryID: entry.ID,
		ContentHash: entry.ContentHash, EntryVersion: entry.Version,
		Scope: entry.Scope, ProjectID: entry.ProjectID,
	}
}

func feedbackRequest(entry store.EntryRow, typ string) model.FeedbackRequest {
	return model.FeedbackRequest{
		TraceID: "trace-" + entry.ID, Type: typ, Content: "feedback content",
		FeedbackScope: entry.Scope, TargetRefs: []model.FeedbackTargetRef{feedbackTarget(entry)},
		EntityID: "entity-timeout", IdempotencyKey: "key-" + entry.ID + "-" + typ,
	}
}

func feedbackTestTokens() *TokenIndex {
	return NewTokenIndex([]config.TokenConfig{
		{Token: "alpha", Identity: "alice", Projects: []string{"proj-alpha"}},
		{Token: "beta", Identity: "bob", Projects: []string{"proj-beta"}},
		{Token: "global-admin", Identity: "root", Global: true},
		{Token: "global-reader", Identity: "reader", Projects: []string{"proj-alpha"}},
		{Token: "no-scope", Identity: "nobody"},
	})
}

// feedbackStateOf 取统一响应 {states:[...]} 里的第一个状态。
//
// 端点 schema 统一后（有 scope / 无 scope 都是 {states:[...]}），客户端不再需要
// 按 query 参数分支解析两种结构。
func feedbackStateOf(t *testing.T, payload any) fb.State {
	t.Helper()
	response, ok := payload.(feedbackStatesResponse)
	if !ok {
		t.Fatalf("feedback state response must be {states:[...]}, got %T", payload)
	}
	if len(response.States) != 1 {
		t.Fatalf("expected exactly one state, got %d", len(response.States))
	}
	return response.States[0]
}

func feedbackHTTPRequest(t *testing.T, handler http.Handler, method, path, token string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var raw []byte
	if body != nil {
		var err error
		raw, err = json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(raw))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

func TestFeedbackHTTPStatusCodes(t *testing.T) {
	svc := newFeedbackTestService(t)
	entry := ingestFeedbackEntry(t, svc, "proj-alpha", "alpha.md", "规则: 超时 = 60 秒")
	handler := NewServer(svc, feedbackTestTokens(), svc.log)

	t.Run("401", func(t *testing.T) {
		rec := feedbackHTTPRequest(t, handler, http.MethodGet, "/v1/feedback/state?scope=project:proj-alpha", "", nil)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("missing auth: status=%d body=%s", rec.Code, rec.Body.String())
		}
	})
	t.Run("403", func(t *testing.T) {
		rec := feedbackHTTPRequest(t, handler, http.MethodPost, "/v1/feedback", "beta", feedbackRequest(entry, fb.TypeUp))
		if rec.Code != http.StatusForbidden {
			t.Fatalf("cross-project write: status=%d body=%s", rec.Code, rec.Body.String())
		}
	})
	t.Run("400", func(t *testing.T) {
		req := feedbackRequest(entry, "unknown")
		rec := feedbackHTTPRequest(t, handler, http.MethodPost, "/v1/feedback", "alpha", req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("bad type: status=%d body=%s", rec.Code, rec.Body.String())
		}
	})
	t.Run("409", func(t *testing.T) {
		req := feedbackRequest(entry, fb.TypeUp)
		req.ExpectedEntryVersion = entry.Version + 1
		rec := feedbackHTTPRequest(t, handler, http.MethodPost, "/v1/feedback", "alpha", req)
		if rec.Code != http.StatusConflict {
			t.Fatalf("version conflict: status=%d body=%s", rec.Code, rec.Body.String())
		}
	})
}

func TestFeedbackExplicitZeroVersionPreconditions(t *testing.T) {
	svc := newFeedbackTestService(t)
	entry := ingestFeedbackEntry(t, svc, "proj-alpha", "alpha.md", "规则: 超时 = 60 秒")
	handler := NewServer(svc, feedbackTestTokens(), svc.log)
	base := map[string]any{
		"trace_id": "zero-version", "type": fb.TypeUp, "feedback_scope": entry.Scope,
		"target_refs": []model.FeedbackTargetRef{feedbackTarget(entry)},
	}
	rec := feedbackHTTPRequest(t, handler, http.MethodPost, "/v1/feedback", "alpha", base)
	if rec.Code != http.StatusOK {
		t.Fatalf("initial feedback failed: status=%d body=%s", rec.Code, rec.Body.String())
	}
	withStateZero := map[string]any{}
	for key, value := range base {
		withStateZero[key] = value
	}
	withStateZero["expected_state_version"] = 0
	rec = feedbackHTTPRequest(t, handler, http.MethodPost, "/v1/feedback", "alpha", withStateZero)
	if rec.Code != http.StatusConflict {
		t.Fatalf("explicit expected_state_version=0 must conflict with version 1: status=%d body=%s", rec.Code, rec.Body.String())
	}
	withEntryZero := map[string]any{}
	for key, value := range base {
		withEntryZero[key] = value
	}
	withEntryZero["expected_entry_version"] = 0
	rec = feedbackHTTPRequest(t, handler, http.MethodPost, "/v1/feedback", "alpha", withEntryZero)
	if rec.Code != http.StatusConflict {
		t.Fatalf("explicit expected_entry_version=0 must conflict with entry version 1: status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestFeedbackCrossScopeAndGlobalAuthorization(t *testing.T) {
	svc := newFeedbackTestService(t)
	alpha := ingestFeedbackEntry(t, svc, "proj-alpha", "alpha.md", "规则: 超时 = 60 秒")
	beta := ingestFeedbackEntry(t, svc, "proj-beta", "beta.md", "规则: 超时 = 30 秒")
	handler := NewServer(svc, feedbackTestTokens(), svc.log)

	req := feedbackRequest(beta, fb.TypeUp)
	req.FeedbackScope = alpha.Scope
	rec := feedbackHTTPRequest(t, handler, http.MethodPost, "/v1/feedback", "alpha", req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("cross-scope target must be rejected: status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = feedbackHTTPRequest(t, handler, http.MethodGet, "/v1/feedback/state?scope=project:proj-beta", "alpha", nil)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("invisible state scope must be rejected: status=%d body=%s", rec.Code, rec.Body.String())
	}

	globalEntry := ingestFeedbackEntry(t, svc, "", "global.md", "规则: 全局超时 = 10 秒")
	globalReq := feedbackRequest(globalEntry, fb.TypeUp)
	rec = feedbackHTTPRequest(t, handler, http.MethodPost, "/v1/feedback", "global-reader", globalReq)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("global write requires explicit authorization: status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = feedbackHTTPRequest(t, handler, http.MethodPost, "/v1/feedback", "global-admin", globalReq)
	if rec.Code != http.StatusOK {
		t.Fatalf("authorized global write failed: status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestFeedbackLegacyCompatibility(t *testing.T) {
	svc := newFeedbackTestService(t)
	legacy := model.FeedbackRequest{TraceID: "legacy-trace", Type: "up", Content: "old shape", CorrelationID: "corr"}
	resp, err := svc.Feedback(context.Background(), Claims{Identity: "alice", Projects: []string{"proj-alpha"}}, legacy)
	if err != nil {
		t.Fatal(err)
	}
	if resp.Applied || len(resp.ReasonCodes) != 1 || resp.ReasonCodes[0] != fb.LegacyNoScope {
		t.Fatalf("legacy response wrong: %+v", resp)
	}
	rows, _ := svc.store.LoadEvents()
	last := rows[len(rows)-1]
	if !strings.Contains(last.Payload, `"scope_marker":"LEGACY_NO_SCOPE"`) || !strings.Contains(last.Payload, `"legacy":true`) {
		t.Fatalf("legacy marker missing: %s", last.Payload)
	}
	state, err := svc.FeedbackState(Claims{Identity: "alice", Projects: []string{"proj-alpha"}}, "project:proj-alpha", "", "")
	if err != nil {
		t.Fatal(err)
	}
	shadow := feedbackStateOf(t, state)
	if shadow.StateVersion != 0 || len(shadow.Refs) != 0 || len(shadow.Gaps) != 0 {
		t.Fatalf("legacy feedback entered scoped state: %+v", shadow)
	}

	// Default-off path retains the original actor-string method compatibility
	// and the original four-field payload.
	off := newTestService(t)
	if _, err := off.Feedback(context.Background(), "old-internal-caller", legacy); err != nil {
		t.Fatalf("old string caller must compile/run: %v", err)
	}
	rows, _ = off.store.LoadEvents()
	var payload map[string]any
	if err := json.Unmarshal([]byte(rows[0].Payload), &payload); err != nil {
		t.Fatal(err)
	}
	if len(payload) != 5 || payload["op"] != "feedback" || payload["trace_id"] != "legacy-trace" {
		t.Fatalf("default-off payload changed: %s", rows[0].Payload)
	}
}

func TestFeedbackDoesNotChangeRetrieveProjectionOrRealTables(t *testing.T) {
	svc := newFeedbackTestService(t)
	entry := ingestFeedbackEntry(t, svc, "proj-alpha", "alpha.md", "规则: 构建命令 make build，超时 = 60 秒")
	if err := svc.LoadIndex(); err != nil {
		t.Fatal(err)
	}
	claims := Claims{Identity: "alice", Projects: []string{"proj-alpha"}}
	retrieveReq := model.RetrieveRequest{Query: "构建命令 超时", Filter: model.BuildFilter("proj-alpha", ""), K: 5}
	before, err := svc.Retrieve(context.Background(), claims, retrieveReq)
	if err != nil {
		t.Fatal(err)
	}
	beforeTables := snapshotFeedbackRealTables(t, svc)

	for _, typ := range []string{fb.TypeUp, fb.TypeConfirm, fb.TypeDown, fb.TypeCorrection, fb.TypeGap} {
		req := feedbackRequest(entry, typ)
		req.IdempotencyKey = "projection-" + typ
		if typ == fb.TypeCorrection {
			req.CorrectionContent = "would-be replacement"
			req.CorrectionKind = fb.CorrectionConflict
		}
		resp, err := svc.Feedback(context.Background(), claims, req)
		if err != nil {
			t.Fatalf("%s feedback: %v", typ, err)
		}
		if (typ == fb.TypeDown || typ == fb.TypeCorrection) && (!resp.InvalidationRequired || resp.CacheEpoch == 0) {
			t.Fatalf("%s must report shadow cache invalidation: %+v", typ, resp)
		}
	}
	after, err := svc.Retrieve(context.Background(), claims, retrieveReq)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("retrieve projection changed after feedback:\nbefore=%+v\nafter=%+v", before, after)
	}
	afterTables := snapshotFeedbackRealTables(t, svc)
	if !reflect.DeepEqual(beforeTables, afterTables) {
		t.Fatalf("feedback mutated real tables:\nbefore=%+v\nafter=%+v", beforeTables, afterTables)
	}
}

type feedbackRealTables struct {
	Entries   []store.EntryRow
	Relations []store.RelationRow
	Chunks    []store.ChunkRow
	Vectors   map[string][]float32
}

func snapshotFeedbackRealTables(t *testing.T, svc *Service) feedbackRealTables {
	t.Helper()
	entries, err := svc.store.AllEntries()
	if err != nil {
		t.Fatal(err)
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].ID < entries[j].ID })
	relations, err := svc.store.AllRelations()
	if err != nil {
		t.Fatal(err)
	}
	chunks, err := svc.store.AllChunks()
	if err != nil {
		t.Fatal(err)
	}
	sort.Slice(chunks, func(i, j int) bool { return chunks[i].ChunkID < chunks[j].ChunkID })
	ids, err := svc.store.AllVectorChunkIDs()
	if err != nil {
		t.Fatal(err)
	}
	vectors := map[string][]float32{}
	for _, id := range ids {
		vector, err := svc.store.GetVector(id)
		if err != nil {
			t.Fatal(err)
		}
		vectors[id] = vector
	}
	return feedbackRealTables{Entries: entries, Relations: relations, Chunks: chunks, Vectors: vectors}
}

func TestFeedbackConcurrentIdempotencyAndStateVersionConflict(t *testing.T) {
	svc := newFeedbackTestService(t)
	entry := ingestFeedbackEntry(t, svc, "proj-alpha", "alpha.md", "规则: 超时 = 60 秒")
	claims := Claims{Identity: "alice", Projects: []string{"proj-alpha"}}
	req := feedbackRequest(entry, fb.TypeUp)

	const workers = 12
	responses := make(chan model.FeedbackResponse, workers)
	errs := make(chan error, workers)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, err := svc.Feedback(context.Background(), claims, req)
			if err != nil {
				errs <- err
				return
			}
			responses <- resp
		}()
	}
	wg.Wait()
	close(responses)
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent feedback: %v", err)
	}
	var seq int64
	inserted := 0
	for resp := range responses {
		if seq == 0 {
			seq = resp.Seq
		}
		if resp.Seq != seq {
			t.Fatalf("idempotent feedback returned seq %d, want %d", resp.Seq, seq)
		}
		if !resp.Idempotent {
			inserted++
		}
	}
	if inserted != 1 {
		t.Fatalf("exactly one concurrent feedback should insert, got %d", inserted)
	}

	first := feedbackRequest(entry, fb.TypeConfirm)
	first.IdempotencyKey = "expected-state-1"
	first.ExpectedStateVersion = 1
	second := feedbackRequest(entry, fb.TypeDown)
	second.IdempotencyKey = "expected-state-2"
	second.ExpectedStateVersion = 1
	type result struct {
		resp model.FeedbackResponse
		err  error
	}
	results := make(chan result, 2)
	for _, request := range []model.FeedbackRequest{first, second} {
		wg.Add(1)
		go func(request model.FeedbackRequest) {
			defer wg.Done()
			resp, err := svc.Feedback(context.Background(), claims, request)
			results <- result{resp: resp, err: err}
		}(request)
	}
	wg.Wait()
	close(results)
	successes, conflicts := 0, 0
	for result := range results {
		if result.err == nil {
			successes++
		} else if api, ok := result.err.(*apiError); ok && api.code == "conflict" {
			conflicts++
		} else {
			t.Fatalf("unexpected expected-state conflict error: %v", result.err)
		}
	}
	if successes != 1 || conflicts != 1 {
		t.Fatalf("expected one success and one 409, got success=%d conflict=%d", successes, conflicts)
	}
}

func feedbackMetrics() model.FeedbackMetrics {
	good := model.FeedbackMetric{Num: 8, Den: 10}
	bad := model.FeedbackMetric{Num: 1, Den: 10}
	return model.FeedbackMetrics{
		// The contract marker is mandatory: an unmarked arm could be a stale
		// document and would be read as an all-zero arm (false pass).
		SchemaVersion: fb.GateMetricsSchemaV2,
		Questions:     10, GT: good, CurrentRecall: good, MachineOK: good, A0: good, A3: good, A4: good,
		CrossTalk: bad, OutDomain: bad, Noise: bad, InPlaceUnused: bad,
	}
}

func TestFeedbackRegressionGateAndRollbackHash(t *testing.T) {
	svc := newFeedbackTestService(t)
	entry := ingestFeedbackEntry(t, svc, "proj-alpha", "alpha.md", "规则: 超时 = 60 秒")
	claims := Claims{Identity: "alice", Projects: []string{"proj-alpha"}}
	up, err := svc.Feedback(context.Background(), claims, feedbackRequest(entry, fb.TypeUp))
	if err != nil {
		t.Fatal(err)
	}
	stateAny, _ := svc.FeedbackState(claims, entry.Scope, "", "")
	versionOne := feedbackStateOf(t, stateAny)

	confirmReq := feedbackRequest(entry, fb.TypeConfirm)
	confirmReq.IdempotencyKey = "confirm-for-gate"
	if _, err := svc.Feedback(context.Background(), claims, confirmReq); err != nil {
		t.Fatal(err)
	}
	stateAny, _ = svc.FeedbackState(claims, entry.Scope, "", "")
	current := feedbackStateOf(t, stateAny)

	baseline := feedbackMetrics()
	candidate := feedbackMetrics()
	candidate.GT.Num = 7
	fail, err := svc.FeedbackRegression(context.Background(), claims, model.FeedbackRegressionRequest{
		Scope: entry.Scope, StateVersion: current.StateVersion, Baseline: baseline, Candidate: candidate,
		CoreDiffCount: 0, Reason: "regression",
	})
	if err != nil {
		t.Fatal(err)
	}
	if fail.Verdict != fb.VerdictFail || fail.ShadowValidated || fail.StateVersion != current.StateVersion || fail.AppliedToRuntime {
		t.Fatalf("failed gate must not advance/validate: %+v", fail)
	}
	stateAny, _ = svc.FeedbackState(claims, entry.Scope, "", "")
	if got := feedbackStateOf(t, stateAny); got.StateVersion != current.StateVersion || got.StateHash != current.StateHash {
		t.Fatalf("failed gate changed active state: %+v", got)
	}

	candidate = feedbackMetrics()
	pass, err := svc.FeedbackRegression(context.Background(), claims, model.FeedbackRegressionRequest{
		Scope: entry.Scope, StateVersion: current.StateVersion, Baseline: baseline, Candidate: candidate,
		CoreDiffCount: 0, Reason: "validated",
	})
	if err != nil {
		t.Fatal(err)
	}
	if pass.Verdict != fb.VerdictPass || !pass.ShadowValidated || pass.StateVersion != current.StateVersion+1 || pass.AppliedToRuntime {
		t.Fatalf("pass must only validate shadow: %+v", pass)
	}
	stateAny, _ = svc.FeedbackState(claims, entry.Scope, "", "")
	validated := feedbackStateOf(t, stateAny)
	if !validated.ShadowValidated || validated.InvalidationRequired {
		t.Fatalf("pass state semantics wrong: %+v", validated)
	}

	rollback, err := svc.FeedbackRollback(context.Background(), claims, model.FeedbackRollbackRequest{
		Scope: entry.Scope, ToVersion: up.StateVersion, Reason: "rollback demo",
	})
	if err != nil {
		t.Fatal(err)
	}
	if rollback.StateHash != versionOne.StateHash || rollback.StateVersion != versionOne.StateVersion || rollback.AppliedToRuntime {
		t.Fatalf("rollback must restore exact historical hash: rollback=%+v target=%+v", rollback, versionOne)
	}
	stateAny, _ = svc.FeedbackState(claims, entry.Scope, "", "")
	if got := feedbackStateOf(t, stateAny); got.StateHash != versionOne.StateHash {
		t.Fatalf("state after rollback hash mismatch: got=%s want=%s", got.StateHash, versionOne.StateHash)
	}
}

func TestFeedbackRegressionDenominatorMismatchAndCoreDiff(t *testing.T) {
	svc := newFeedbackTestService(t)
	entry := ingestFeedbackEntry(t, svc, "proj-alpha", "alpha.md", "规则: 超时 = 60 秒")
	claims := Claims{Identity: "alice", Projects: []string{"proj-alpha"}}
	if _, err := svc.Feedback(context.Background(), claims, feedbackRequest(entry, fb.TypeUp)); err != nil {
		t.Fatal(err)
	}
	stateAny, _ := svc.FeedbackState(claims, entry.Scope, "", "")
	state := feedbackStateOf(t, stateAny)
	baseline := feedbackMetrics()
	candidate := feedbackMetrics()
	candidate.Noise.Den = 11
	resp, err := svc.FeedbackRegression(context.Background(), claims, model.FeedbackRegressionRequest{
		Scope: entry.Scope, StateVersion: state.StateVersion, Baseline: baseline, Candidate: candidate,
	})
	if err != nil || resp.Verdict != fb.VerdictFail || resp.StateVersion != state.StateVersion {
		t.Fatalf("denominator mismatch must fail without advance: resp=%+v err=%v", resp, err)
	}
	candidate = feedbackMetrics()
	resp, err = svc.FeedbackRegression(context.Background(), claims, model.FeedbackRegressionRequest{
		Scope: entry.Scope, StateVersion: state.StateVersion, Baseline: baseline, Candidate: candidate, CoreDiffCount: 1,
	})
	if err != nil || resp.Verdict != fb.VerdictFail || resp.StateVersion != state.StateVersion {
		t.Fatalf("core diff must fail without advance: resp=%+v err=%v", resp, err)
	}
}

func TestFeedbackReplayFilteringAndClaimsIsolation(t *testing.T) {
	svc := newFeedbackTestService(t)
	alpha := ingestFeedbackEntry(t, svc, "proj-alpha", "alpha.md", "规则: 超时 = 60 秒")
	beta := ingestFeedbackEntry(t, svc, "proj-beta", "beta.md", "规则: 超时 = 30 秒")
	alphaClaims := Claims{Identity: "alice", Projects: []string{"proj-alpha"}}
	betaClaims := Claims{Identity: "bob", Projects: []string{"proj-beta"}}
	alphaFeedback := feedbackRequest(alpha, fb.TypeUp)
	alphaFeedback.TraceID = "trace-alpha"
	betaFeedback := feedbackRequest(beta, fb.TypeDown)
	betaFeedback.TraceID = "trace-beta"
	if _, err := svc.Feedback(context.Background(), alphaClaims, alphaFeedback); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Feedback(context.Background(), betaClaims, betaFeedback); err != nil {
		t.Fatal(err)
	}

	states, err := svc.FeedbackState(alphaClaims, "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	visible := states.(feedbackStatesResponse).States
	if len(visible) != 1 || visible[0].Scope != alpha.Scope {
		t.Fatalf("state API leaked invisible scope: %+v", visible)
	}
	replay, err := svc.FeedbackReplay(alphaClaims, fb.ReplayFilter{})
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range replay.Items {
		if item.Scope == beta.Scope || item.TraceID == "trace-beta" {
			t.Fatalf("replay leaked invisible scope: %+v", item)
		}
	}
	filtered, err := svc.FeedbackReplay(alphaClaims, fb.ReplayFilter{TraceID: "trace-alpha", Doc: "alpha.md", EntityID: "entity-timeout", Scope: alpha.Scope})
	if err != nil {
		t.Fatal(err)
	}
	if len(filtered.Items) != 2 || filtered.Items[0].Kind != fb.OpFeedback || filtered.Items[1].Kind != "state_transition" {
		t.Fatalf("replay filters wrong: %+v", filtered.Items)
	}
	if _, err := svc.FeedbackReplay(alphaClaims, fb.ReplayFilter{Scope: alpha.Scope, ExpectedStateHash: strings.Repeat("0", 64)}); err == nil {
		t.Fatal("replay hash mismatch must fail closed")
	} else if api, ok := err.(*apiError); !ok || api.code != "conflict" {
		t.Fatalf("replay hash mismatch should map to conflict, got %v", err)
	}
}

func TestFeedbackReopenReprojectsIdenticalState(t *testing.T) {
	path := t.TempDir() + "/feedback-reopen.db"
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{}
	cfg.Retrieval.TopK = 20
	cfg.Credit.ContextBudget = 6
	cfg.Embedding.Dimension = 16
	cfg.Beta.FeedbackShadow = true
	svc := New(st, &stubEmbedder{dim: 16, kw: map[string]int{"超时": 1}}, newFeedbackVectorIndex(), cfg, svcLogForFeedbackTest())
	entry := ingestFeedbackEntry(t, svc, "proj-alpha", "alpha.md", "规则: 超时 = 60 秒")
	claims := Claims{Identity: "alice", Projects: []string{"proj-alpha"}}
	if _, err := svc.Feedback(context.Background(), claims, feedbackRequest(entry, fb.TypeUp)); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Feedback(context.Background(), claims, feedbackRequest(entry, fb.TypeConfirm)); err != nil {
		t.Fatal(err)
	}
	beforeAny, _ := svc.FeedbackState(claims, entry.Scope, "", "")
	before := feedbackStateOf(t, beforeAny)
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	st2, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st2.Close() }()
	svc2 := New(st2, &stubEmbedder{dim: 16, kw: map[string]int{"超时": 1}}, newFeedbackVectorIndex(), cfg, svcLogForFeedbackTest())
	afterAny, err := svc2.FeedbackState(claims, entry.Scope, "", "")
	if err != nil {
		t.Fatal(err)
	}
	after := feedbackStateOf(t, afterAny)
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("reopen reprojection differs:\nbefore=%+v\nafter=%+v", before, after)
	}
	if err := st2.VerifyChain(); err != nil {
		t.Fatal(err)
	}
}

// newFeedbackVectorIndex/svcLogForFeedbackTest keep the reopen test independent
// from server_test.go helper evolution while using the same public constructors.
func newFeedbackVectorIndex() *vector.Index { return vector.New() }

func svcLogForFeedbackTest() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}
