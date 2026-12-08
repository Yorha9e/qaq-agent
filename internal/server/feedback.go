package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/Yorha9e/qaq-agent/internal/anchor"
	"github.com/Yorha9e/qaq-agent/internal/events"
	fb "github.com/Yorha9e/qaq-agent/internal/feedback"
	"github.com/Yorha9e/qaq-agent/internal/model"
	"github.com/Yorha9e/qaq-agent/internal/store"
)

// feedbackReadHook 是**测试钩子**：读路径拿到投影之后、构造响应之前触发一次。
//
// 用途（P0-01 回归）：确定性地验证「读路径在 feedbackMu 内消费投影」——钩子在
// 锁内触发时 TryLock 必须失败；若能拿到锁，说明读路径把共享投影交到了锁外，
// 正是 P0-01 的并发崩溃根因。
//
// 用 atomic.Pointer 保存，读路径无锁读取 → 与并发测试不产生数据竞争。
var feedbackReadHook atomic.Pointer[func()]

// setFeedbackReadHook 安装/卸载读路径测试钩子（nil = 卸载）。
func setFeedbackReadHook(hook func()) {
	if hook == nil {
		feedbackReadHook.Store(nil)
		return
	}
	feedbackReadHook.Store(&hook)
}

// notifyFeedbackReadHook 触发读路径钩子（若有）。
func notifyFeedbackReadHook() {
	if hook := feedbackReadHook.Load(); hook != nil {
		(*hook)()
	}
}

// Feedback appends an audit event and, when [beta] feedback_shadow=true,
// deterministically projects scoped shadow state. The actor parameter accepts
// Claims (the HTTP path) and retains string compatibility for old internal
// callers. String callers are treated as trusted system identities.
func (svc *Service) Feedback(ctx context.Context, actorOrClaims any, req model.FeedbackRequest) (model.FeedbackResponse, error) {
	if err := ctx.Err(); err != nil {
		return model.FeedbackResponse{}, err
	}
	cl, err := feedbackClaims(actorOrClaims)
	if err != nil {
		return model.FeedbackResponse{}, err
	}
	if strings.TrimSpace(req.Type) == "" {
		return model.FeedbackResponse{}, feedbackBadRequest("feedback: type 必填")
	}

	// Default-off compatibility path: preserve the original append-only
	// behavior and payload shape exactly.
	if !svc.feedbackShadowEnabled() {
		if err := legacyFeedbackAuthorization(cl, req.Type); err != nil {
			return model.FeedbackResponse{}, err
		}
		payload := map[string]any{
			"op": "feedback", "trace_id": req.TraceID, "type": req.Type,
			"content": req.Content, "correlation_id": req.CorrelationID,
		}
		ev, err := svc.appendEvent(cl.Identity, payload)
		if err != nil {
			return model.FeedbackResponse{}, err
		}
		return model.FeedbackResponse{
			EventID: feedbackEventID(ev.Seq), Seq: ev.Seq, Idempotent: false,
			Applied: false, AppliedToRuntime: false, ReasonCodes: []string{},
		}, nil
	}

	if legacyFeedbackRequest(req) {
		return svc.appendLegacyFeedback(ctx, cl, req)
	}
	return svc.appendScopedFeedback(ctx, cl, req)
}

func (svc *Service) appendLegacyFeedback(ctx context.Context, cl Claims, req model.FeedbackRequest) (model.FeedbackResponse, error) {
	if err := legacyFeedbackAuthorization(cl, req.Type); err != nil {
		return model.FeedbackResponse{}, err
	}
	svc.feedbackMu.Lock()
	defer svc.feedbackMu.Unlock()

	// Extra fields are kept in the audit event: a legacy request stays legacy
	// no matter which new fields the caller filled in (P2-10).
	event := fb.Event{
		Op: fb.OpFeedback, SchemaVersion: fb.SchemaVersion, TraceID: req.TraceID,
		Type: req.Type, Content: req.Content, CorrelationID: req.CorrelationID,
		EntityID: strings.TrimSpace(req.EntityID), FactKey: strings.TrimSpace(req.FactKey),
		ExpectedAction:    strings.TrimSpace(req.ExpectedAction),
		CorrectionContent: req.CorrectionContent, CorrectionKind: req.CorrectionKind,
		Reason: req.Reason, Actor: cl.Identity, Timestamp: time.Now().UnixMilli(), Legacy: true,
		ScopeMarker: fb.LegacyNoScope, IdempotencyKey: req.IdempotencyKey,
		ReasonCodes: []string{fb.ReasonLegacyNoScope},
	}
	key, err := fb.IdempotencyKey(event)
	if err != nil {
		return model.FeedbackResponse{}, feedbackBadRequest(err.Error())
	}
	event.IdempotencyKey = key
	if existing, ok, err := svc.store.EventByIdempotencyKey(fb.LegacyNoScope, key); err != nil {
		return model.FeedbackResponse{}, err
	} else if ok {
		prior, err := decodeFeedbackEvent(existing.Payload)
		if err != nil {
			return model.FeedbackResponse{}, err
		}
		if err := sameIdempotentRequest(prior, event); err != nil {
			return model.FeedbackResponse{}, err
		}
		return feedbackResponseFromEvent(prior, existing.Seq, true), nil
	}

	payload, err := json.Marshal(event)
	if err != nil {
		return model.FeedbackResponse{}, err
	}
	ev, idempotent, err := svc.store.AppendEventIdempotent(fb.LegacyNoScope, key, cl.Identity, string(payload))
	if err != nil {
		return model.FeedbackResponse{}, mapFeedbackStoreErr(err)
	}
	if idempotent {
		prior, err := decodeFeedbackEvent(ev.Payload)
		if err != nil {
			return model.FeedbackResponse{}, err
		}
		if err := sameIdempotentRequest(prior, event); err != nil {
			return model.FeedbackResponse{}, err
		}
		return feedbackResponseFromEvent(prior, ev.Seq, true), nil
	}
	return feedbackResponseFromEvent(event, ev.Seq, false), nil
}

func (svc *Service) appendScopedFeedback(ctx context.Context, cl Claims, req model.FeedbackRequest) (model.FeedbackResponse, error) {
	scope, err := fb.NormalizeScope(req.FeedbackScope)
	if err != nil {
		return model.FeedbackResponse{}, feedbackBadRequest(err.Error())
	}
	if err := validateScopedFeedbackType(req); err != nil {
		return model.FeedbackResponse{}, feedbackBadRequest(err.Error())
	}
	projectID := feedbackScopeProjectID(scope)
	if !cl.CanWriteScope(scope, projectID) {
		return model.FeedbackResponse{}, errForbidden()
	}

	targets, err := svc.resolveFeedbackTargets(cl, scope, req)
	if err != nil {
		return model.FeedbackResponse{}, err
	}
	event := fb.Event{
		Op: fb.OpFeedback, SchemaVersion: fb.SchemaVersion, TraceID: strings.TrimSpace(req.TraceID),
		Type: req.Type, TargetRefs: targets, EntityID: strings.TrimSpace(req.EntityID),
		FactKey: strings.TrimSpace(req.FactKey), FeedbackScope: scope,
		ExpectedAction:    strings.TrimSpace(req.ExpectedAction),
		CorrectionContent: req.CorrectionContent, CorrectionKind: req.CorrectionKind,
		Reason: req.Reason, Actor: cl.Identity, Timestamp: time.Now().UnixMilli(),
		IdempotencyKey: req.IdempotencyKey, CorrelationID: req.CorrelationID,
		Content: req.Content, ExpectedEntryVersion: req.ExpectedEntryVersion,
		ExpectedStateVersion:    req.ExpectedStateVersion,
		ExpectedEntryVersionSet: req.ExpectedEntryVersionSet || req.ExpectedEntryVersion > 0,
		ExpectedStateVersionSet: req.ExpectedStateVersionSet || req.ExpectedStateVersion > 0,
	}
	if err := fb.ValidateEvent(event); err != nil {
		return model.FeedbackResponse{}, feedbackBadRequest(err.Error())
	}
	key, err := fb.IdempotencyKey(event)
	if err != nil {
		return model.FeedbackResponse{}, feedbackBadRequest(err.Error())
	}
	event.IdempotencyKey = key

	svc.feedbackMu.Lock()
	defer svc.feedbackMu.Unlock()
	if err := ctx.Err(); err != nil {
		return model.FeedbackResponse{}, err
	}
	// Idempotency lookup precedes version preconditions: a completed retry
	// returns its original result even after later feedback advanced state.
	if existing, ok, err := svc.store.EventByIdempotencyKey(scope, key); err != nil {
		return model.FeedbackResponse{}, err
	} else if ok {
		prior, err := decodeFeedbackEvent(existing.Payload)
		if err != nil {
			return model.FeedbackResponse{}, err
		}
		if err := sameIdempotentRequest(prior, event); err != nil {
			return model.FeedbackResponse{}, err
		}
		return feedbackResponseFromEvent(prior, existing.Seq, true), nil
	}
	projection, err := svc.loadFeedbackProjectionCached()
	if err != nil {
		return model.FeedbackResponse{}, err
	}
	if err := ensureFeedbackProjectionIntegrity(projection); err != nil {
		return model.FeedbackResponse{}, err
	}
	if req.ExpectedStateVersionSet || req.ExpectedStateVersion > 0 {
		current := int64(0)
		if state, ok := projection.StateFor(scope); ok {
			current = state.StateVersion
		}
		if current != req.ExpectedStateVersion {
			return model.FeedbackResponse{}, feedbackConflict(fmt.Sprintf("expected_state_version=%d current=%d", req.ExpectedStateVersion, current))
		}
	}

	event, ev, idempotent, err := svc.appendProjectedFeedbackEvent(projection, event, scope, cl.Identity)
	if err != nil {
		return model.FeedbackResponse{}, err
	}
	if idempotent {
		prior, err := decodeFeedbackEvent(ev.Payload)
		if err != nil {
			return model.FeedbackResponse{}, err
		}
		if err := sameIdempotentRequest(prior, event); err != nil {
			return model.FeedbackResponse{}, err
		}
		return feedbackResponseFromEvent(prior, ev.Seq, true), nil
	}
	return feedbackResponseFromEvent(event, ev.Seq, false), nil
}

// appendProjectedFeedbackEvent computes request-time state metadata, then
// atomically appends it with an event-sequence precondition.
//
// The prospective event is applied to the **cached** projection (no second full
// fold of the whole chain). A failed append invalidates the cache: the cached
// projection already contains the prospective event, which never made it to the
// chain.
func (svc *Service) appendProjectedFeedbackEvent(projection *fb.Projection, event fb.Event, keyScope, actor string) (fb.Event, store.EventRow, bool, error) {
	cache := &svc.feedbackCache
	lastSeq := cache.lastSeq
	prospective := fb.Record{Seq: lastSeq + 1, Actor: actor, Event: event}
	if err := fb.ApplyRecord(projection, prospective, cache.bindings); err != nil {
		svc.invalidateFeedbackCache()
		return fb.Event{}, store.EventRow{}, false, err
	}
	if err := ensureFeedbackProjectionIntegrity(projection); err != nil {
		svc.invalidateFeedbackCache()
		return fb.Event{}, store.EventRow{}, false, err
	}
	state, ok := projection.StateFor(event.FeedbackScope)
	if !ok {
		svc.invalidateFeedbackCache()
		return fb.Event{}, store.EventRow{}, false, fmt.Errorf("feedback: projected scope missing")
	}
	event.StateVersion = state.StateVersion
	event.StateHash = state.StateHash
	event.DerivedFromSeq = state.DerivedFromSeq
	event.CacheEpoch = state.CacheEpoch
	event.InvalidationRequired = state.InvalidationRequired
	event.ShadowValidated = state.ShadowValidated
	event.Applied = true
	event.ReasonCodes = []string{}
	if history := projection.Scopes[event.FeedbackScope]; history != nil {
		for _, seq := range history.StaleSeqs {
			if seq == prospective.Seq {
				event.Applied = false
				event.ReasonCodes = []string{fb.ReasonStaleBinding}
			}
		}
	}
	payload, err := json.Marshal(event)
	if err != nil {
		svc.invalidateFeedbackCache()
		return fb.Event{}, store.EventRow{}, false, err
	}
	ev, idempotent, err := svc.store.AppendEventIdempotentIfSeq(keyScope, event.IdempotencyKey, actor, string(payload), lastSeq)
	if err != nil {
		svc.invalidateFeedbackCache()
		return fb.Event{}, store.EventRow{}, false, mapFeedbackStoreErr(err)
	}
	if idempotent {
		// 事件此前已存在：缓存里刚应用的 prospective 并没有入链 → 缓存失效。
		svc.invalidateFeedbackCache()
		prior, err := decodeFeedbackEvent(ev.Payload)
		if err != nil {
			return fb.Event{}, store.EventRow{}, false, err
		}
		if err := sameIdempotentRequest(prior, event); err != nil {
			return fb.Event{}, store.EventRow{}, false, err
		}
		return prior, ev, true, nil
	}
	// 成功入链：缓存已经包含该事件（补上最终 metadata，保证与重建口径一致）。
	prospective.Event = event
	prospective.WallTs = ev.WallTs
	cache.records = append(cache.records, prospective)
	cache.lastSeq = ev.Seq
	cache.lastHash = ev.Hash
	// 投影里的 transition 也要同步最终元数据（state_hash/state_version/墙钟），
	// 否则 warm cache 的 replay 与重建投影的 replay 对同一事件给出不同 JSON。
	projection.SyncTransitionEvent(event.FeedbackScope, prospective.Seq, event, ev.WallTs)
	return event, ev, false, nil
}

// FeedbackState returns the scoped shadow state.
//
// The response shape is ALWAYS {states:[...]} — with or without a scope — so
// a client does not have to branch on two different schemas (P2-06).
// Ref/entity filtering returns a filtered view: state_hash stays the canonical
// full-scope hash and view_hash carries the hash of the returned view.
//
// StaleBindings discloses the scopes whose feedback was excluded from the
// projection because the bound entry no longer matches (STALE_BINDING): the
// state itself must stay untouched, but the operator has to see it (the same
// reason code is visible in the replay timeline and fails the regression gate).
func (svc *Service) FeedbackState(cl Claims, scope, ref, entityID string) (any, error) {
	scope = strings.TrimSpace(scope)
	if scope != "" {
		normalized, err := fb.NormalizeScope(scope)
		if err != nil {
			return nil, feedbackBadRequest(err.Error())
		}
		scope = normalized
		if !cl.CanSee(scope, feedbackScopeProjectID(scope)) {
			return nil, errForbidden()
		}
	}
	// **全程持 feedbackMu**：刷新缓存 + 过滤 + 构造响应都在同一个临界区里。
	//
	// 投影对象是**共享可变**的（写路径会在同一个 projection 上 ApplyRecord），
	// 因此绝不能在解锁后把它交给调用方继续遍历——那会与并发写形成
	// concurrent map iteration and map write（进程崩溃）。
	// 返回值只含**副本**（状态深拷贝、摘要值拷贝），解锁后调用方安全遍历。
	svc.feedbackMu.Lock()
	defer svc.feedbackMu.Unlock()
	projection, err := svc.loadFeedbackProjectionLocked()
	if err != nil {
		return nil, err
	}
	notifyFeedbackReadHook()
	if scope != "" {
		state, ok := projection.StateFor(scope)
		if !ok {
			state = fb.EmptyState(scope)
		}
		return feedbackStatesResponse{
			States:        []fb.State{fb.FilterState(state, strings.TrimSpace(ref), strings.TrimSpace(entityID))},
			StaleBindings: feedbackStaleBindings(projection, []string{scope}),
		}, nil
	}

	scopes := make([]string, 0, len(projection.Scopes))
	for candidate := range projection.Scopes {
		if cl.CanSee(candidate, feedbackScopeProjectID(candidate)) {
			scopes = append(scopes, candidate)
		}
	}
	sort.Strings(scopes)
	states := make([]fb.State, 0, len(scopes))
	for _, candidate := range scopes {
		state, _ := projection.StateFor(candidate)
		states = append(states, fb.FilterState(state, strings.TrimSpace(ref), strings.TrimSpace(entityID)))
	}
	return feedbackStatesResponse{
		States:        states,
		StaleBindings: feedbackStaleBindings(projection, scopes),
	}, nil
}

type feedbackStatesResponse struct {
	States []fb.State `json:"states"`
	// StaleBindings 披露被排除出投影的反馈（绑定已过期）。
	StaleBindings []feedbackStaleBinding `json:"stale_bindings,omitempty"`
}

// feedbackStaleBinding 描述一个 scope 的过期绑定。
type feedbackStaleBinding struct {
	Scope  string  `json:"scope"`
	Reason string  `json:"reason"`
	Seqs   []int64 `json:"seqs"`
}

func feedbackStaleBindings(projection *fb.Projection, scopes []string) []feedbackStaleBinding {
	out := make([]feedbackStaleBinding, 0, len(scopes))
	for _, scope := range scopes {
		history := projection.Scopes[scope]
		if history == nil || len(history.StaleSeqs) == 0 {
			continue
		}
		seqs := make([]int64, len(history.StaleSeqs))
		copy(seqs, history.StaleSeqs)
		out = append(out, feedbackStaleBinding{Scope: scope, Reason: fb.ReasonStaleBinding, Seqs: seqs})
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// FeedbackReplay verifies the chain, filters by Claims, and re-projects the
// audit timeline. Any request-time hash mismatch fails closed.
func (svc *Service) FeedbackReplay(cl Claims, filter fb.ReplayFilter) (fb.ReplayReport, error) {
	filter.Scope = strings.TrimSpace(filter.Scope)
	if filter.Scope != "" {
		normalized, err := fb.NormalizeScope(filter.Scope)
		if err != nil {
			return fb.ReplayReport{}, feedbackBadRequest(err.Error())
		}
		filter.Scope = normalized
		if !cl.CanSee(filter.Scope, feedbackScopeProjectID(filter.Scope)) {
			return fb.ReplayReport{}, errForbidden()
		}
	} else if filter.HasExpectedStateVersion || filter.ExpectedStateHash != "" {
		// Expected state can only be checked against one scope: a missing
		// scope is a client error (400), not an internal failure.
		return fb.ReplayReport{}, feedbackBadRequest("feedback: expected_state_version/expected_state_hash require scope")
	}
	filter.AllowScope = func(scope string) bool {
		if filter.Scope != "" {
			return scope == filter.Scope
		}
		if scope == "" {
			// Unscoped legacy events have no safe Claims predicate. Only the
			// internal all-powerful identity may replay them.
			return cl.All
		}
		return cl.CanSee(scope, feedbackScopeProjectID(scope))
	}
	// **全程持 feedbackMu**：刷新缓存 + 构造时间线都在同一个临界区里。
	// 报告只含值拷贝与不可变事件指针，解锁后调用方可安全遍历。
	svc.feedbackMu.Lock()
	defer svc.feedbackMu.Unlock()
	projection, err := svc.loadFeedbackProjectionLocked()
	if err != nil {
		return fb.ReplayReport{}, err
	}
	notifyFeedbackReadHook()
	// 复用增量缓存的投影（不再全量重投影）；claims 可见性由 AllowScope 谓词施加。
	report, err := fb.ReplayFromProjection(projection, filter)
	if err != nil {
		switch {
		case errors.Is(err, fb.ErrReplayBadRequest):
			return fb.ReplayReport{}, feedbackBadRequest(err.Error())
		case errors.Is(err, fb.ErrReplayMismatch):
			return fb.ReplayReport{}, feedbackConflict(feedbackMismatchMessage(report, err))
		}
		return fb.ReplayReport{}, err
	}
	return report, nil
}

// feedbackMismatchMessage 把 replay 检测到的 mismatch 明细写进 409 的错误信息
// （fail-closed 也要说清楚**哪里**对不上）。
func feedbackMismatchMessage(report fb.ReplayReport, err error) string {
	if len(report.Mismatches) == 0 {
		return err.Error()
	}
	parts := make([]string, 0, len(report.Mismatches))
	for _, mismatch := range report.Mismatches {
		parts = append(parts, fmt.Sprintf("scope=%s seq=%d code=%s: %s",
			mismatch.Scope, mismatch.Seq, mismatch.Code, mismatch.Message))
	}
	return fmt.Sprintf("%s: %s", err.Error(), strings.Join(parts, "; "))
}

// FeedbackRegression recalculates the gate verdict server-side and appends an
// audit event. Fail never advances active state; pass only validates shadow.
//
// The two arms are validated **before** anything is projected or appended: a
// gate input must carry an explicit schema marker, a positive question count
// and sane counts. Without that check a stale/partial document would be read
// as an all-zero arm and two zero arms would compare equal → a false "pass".
func (svc *Service) FeedbackRegression(ctx context.Context, cl Claims, req model.FeedbackRegressionRequest) (model.FeedbackRegressionResponse, error) {
	if !svc.feedbackShadowEnabled() {
		return model.FeedbackRegressionResponse{}, feedbackConflict(fb.ReasonShadowDisabled)
	}
	scope, err := fb.NormalizeScope(req.Scope)
	if err != nil {
		return model.FeedbackRegressionResponse{}, feedbackBadRequest(err.Error())
	}
	if !cl.CanWriteScope(scope, feedbackScopeProjectID(scope)) {
		return model.FeedbackRegressionResponse{}, errForbidden()
	}
	baseline, candidate := toFeedbackMetrics(req.Baseline), toFeedbackMetrics(req.Candidate)
	baselineSchema, err := feedbackArmSchemaVersion("baseline", req.Baseline.SchemaVersion, req.SchemaVersion)
	if err != nil {
		return model.FeedbackRegressionResponse{}, feedbackBadRequest(err.Error())
	}
	candidateSchema, err := feedbackArmSchemaVersion("candidate", req.Candidate.SchemaVersion, req.SchemaVersion)
	if err != nil {
		return model.FeedbackRegressionResponse{}, feedbackBadRequest(err.Error())
	}
	if err := fb.ValidateGateMetrics(baselineSchema, baseline); err != nil {
		return model.FeedbackRegressionResponse{}, feedbackBadRequest(err.Error())
	}
	if err := fb.ValidateGateMetrics(candidateSchema, candidate); err != nil {
		return model.FeedbackRegressionResponse{}, feedbackBadRequest(err.Error())
	}
	svc.feedbackMu.Lock()
	defer svc.feedbackMu.Unlock()
	if err := ctx.Err(); err != nil {
		return model.FeedbackRegressionResponse{}, err
	}
	projection, err := svc.loadFeedbackProjectionCached()
	if err != nil {
		return model.FeedbackRegressionResponse{}, err
	}
	if err := ensureFeedbackProjectionIntegrity(projection); err != nil {
		return model.FeedbackRegressionResponse{}, err
	}
	current := int64(0)
	if state, ok := projection.StateFor(scope); ok {
		current = state.StateVersion
	}
	result := fb.EvaluateGate(fb.GateInput{
		Baseline: baseline, Candidate: candidate, CoreDiffCount: req.CoreDiffCount,
		StaleBinding: projection.HasStaleBinding(scope),
	})
	event := fb.Event{
		Op: fb.OpFeedbackRegression, SchemaVersion: fb.SchemaVersion, FeedbackScope: scope,
		ExpectedStateVersion: req.StateVersion, ExpectedStateVersionSet: true,
		Baseline: &baseline, Candidate: &candidate,
		BaselineSchemaVersion: baselineSchema, CandidateSchemaVersion: candidateSchema,
		CoreDiffCount: req.CoreDiffCount, Verdict: result.Verdict, Reason: req.Reason,
		StaleBinding: projection.HasStaleBinding(scope), Actor: cl.Identity,
		Timestamp: time.Now().UnixMilli(), IdempotencyKey: req.IdempotencyKey,
		ReasonCodes: append([]string(nil), result.Reasons...),
	}
	key, err := fb.IdempotencyKey(event)
	if err != nil {
		return model.FeedbackRegressionResponse{}, feedbackBadRequest(err.Error())
	}
	event.IdempotencyKey = key
	if existing, ok, err := svc.store.EventByIdempotencyKey(scope, key); err != nil {
		return model.FeedbackRegressionResponse{}, err
	} else if ok {
		prior, err := decodeFeedbackEvent(existing.Payload)
		if err != nil {
			return model.FeedbackRegressionResponse{}, err
		}
		if err := sameIdempotentRequest(prior, event); err != nil {
			return model.FeedbackRegressionResponse{}, err
		}
		return regressionResponseFromEvent(prior, existing.Seq, true), nil
	}
	if current != req.StateVersion {
		return model.FeedbackRegressionResponse{}, feedbackConflict(fmt.Sprintf("state_version=%d current=%d", req.StateVersion, current))
	}

	// prospective 事件只应用到**缓存投影**（不再二次完整 fold）。
	cache := &svc.feedbackCache
	lastSeq := cache.lastSeq
	prospective := fb.Record{Seq: lastSeq + 1, Actor: cl.Identity, Event: event}
	if err := fb.ApplyRecord(projection, prospective, cache.bindings); err != nil {
		svc.invalidateFeedbackCache()
		return model.FeedbackRegressionResponse{}, err
	}
	if err := ensureFeedbackProjectionIntegrity(projection); err != nil {
		svc.invalidateFeedbackCache()
		return model.FeedbackRegressionResponse{}, err
	}
	state, ok := projection.StateFor(scope)
	if !ok {
		svc.invalidateFeedbackCache()
		return model.FeedbackRegressionResponse{}, fmt.Errorf("feedback: regression scope missing")
	}
	event.StateVersion = state.StateVersion
	event.StateHash = state.StateHash
	event.DerivedFromSeq = state.DerivedFromSeq
	event.Applied = result.Verdict == fb.VerdictPass
	payload, err := json.Marshal(event)
	if err != nil {
		svc.invalidateFeedbackCache()
		return model.FeedbackRegressionResponse{}, err
	}
	ev, idempotent, err := svc.store.AppendEventIdempotentIfSeq(scope, key, cl.Identity, string(payload), lastSeq)
	if err != nil {
		svc.invalidateFeedbackCache()
		return model.FeedbackRegressionResponse{}, mapFeedbackStoreErr(err)
	}
	if idempotent {
		svc.invalidateFeedbackCache()
		prior, err := decodeFeedbackEvent(ev.Payload)
		if err != nil {
			return model.FeedbackRegressionResponse{}, err
		}
		if err := sameIdempotentRequest(prior, event); err != nil {
			return model.FeedbackRegressionResponse{}, err
		}
		return regressionResponseFromEvent(prior, ev.Seq, true), nil
	}
	prospective.Event = event
	prospective.WallTs = ev.WallTs
	cache.records = append(cache.records, prospective)
	cache.lastSeq = ev.Seq
	cache.lastHash = ev.Hash
	projection.SyncTransitionEvent(scope, prospective.Seq, event, ev.WallTs)
	return regressionResponseFromEvent(event, ev.Seq, false), nil
}

// FeedbackRollback appends an audit pointer move to an exact historical state.
func (svc *Service) FeedbackRollback(ctx context.Context, cl Claims, req model.FeedbackRollbackRequest) (model.FeedbackRollbackResponse, error) {
	if !svc.feedbackShadowEnabled() {
		return model.FeedbackRollbackResponse{}, feedbackConflict(fb.ReasonShadowDisabled)
	}
	scope, err := fb.NormalizeScope(req.Scope)
	if err != nil {
		return model.FeedbackRollbackResponse{}, feedbackBadRequest(err.Error())
	}
	if req.ToVersion < 0 {
		return model.FeedbackRollbackResponse{}, feedbackBadRequest("feedback: to_version must be non-negative")
	}
	if !cl.CanWriteScope(scope, feedbackScopeProjectID(scope)) {
		return model.FeedbackRollbackResponse{}, errForbidden()
	}
	svc.feedbackMu.Lock()
	defer svc.feedbackMu.Unlock()
	if err := ctx.Err(); err != nil {
		return model.FeedbackRollbackResponse{}, err
	}
	keyEvent := fb.Event{
		Op: fb.OpFeedbackRollback, SchemaVersion: fb.SchemaVersion, FeedbackScope: scope,
		RollbackTo: req.ToVersion, ExpectedStateVersion: req.ExpectedStateVersion,
		ExpectedStateVersionSet: req.ExpectedStateVersionSet || req.ExpectedStateVersion > 0,
		Reason:                  req.Reason, IdempotencyKey: req.IdempotencyKey,
	}
	key, err := fb.IdempotencyKey(keyEvent)
	if err != nil {
		return model.FeedbackRollbackResponse{}, feedbackBadRequest(err.Error())
	}
	if existing, ok, err := svc.store.EventByIdempotencyKey(scope, key); err != nil {
		return model.FeedbackRollbackResponse{}, err
	} else if ok {
		prior, err := decodeFeedbackEvent(existing.Payload)
		if err != nil {
			return model.FeedbackRollbackResponse{}, err
		}
		if err := sameIdempotentRequest(prior, keyEvent); err != nil {
			return model.FeedbackRollbackResponse{}, err
		}
		return rollbackResponseFromEvent(prior, existing.Seq, true), nil
	}
	projection, err := svc.loadFeedbackProjectionCached()
	if err != nil {
		return model.FeedbackRollbackResponse{}, err
	}
	if err := ensureFeedbackProjectionIntegrity(projection); err != nil {
		return model.FeedbackRollbackResponse{}, err
	}
	current := int64(0)
	if state, ok := projection.StateFor(scope); ok {
		current = state.StateVersion
	}
	if (req.ExpectedStateVersionSet || req.ExpectedStateVersion > 0) && current != req.ExpectedStateVersion {
		return model.FeedbackRollbackResponse{}, feedbackConflict(fmt.Sprintf("expected_state_version=%d current=%d", req.ExpectedStateVersion, current))
	}
	target, ok := projection.HistoryFor(scope, req.ToVersion)
	if !ok {
		if req.ToVersion != 0 {
			return model.FeedbackRollbackResponse{}, feedbackConflict(fmt.Sprintf("rollback target version %d not found", req.ToVersion))
		}
		target = fb.EmptyState(scope)
	}
	event := fb.Event{
		Op: fb.OpFeedbackRollback, SchemaVersion: fb.SchemaVersion, FeedbackScope: scope,
		RollbackTo: req.ToVersion, ExpectedStateVersion: req.ExpectedStateVersion,
		ExpectedStateVersionSet: req.ExpectedStateVersionSet || req.ExpectedStateVersion > 0,
		StateVersion:            target.StateVersion, StateHash: target.StateHash,
		DerivedFromSeq: target.DerivedFromSeq, Applied: true, Reason: req.Reason,
		Actor: cl.Identity, Timestamp: time.Now().UnixMilli(), IdempotencyKey: key,
		ReasonCodes: []string{},
	}

	// prospective 回滚只应用到**缓存投影**（不再二次完整 fold）。
	cache := &svc.feedbackCache
	lastSeq := cache.lastSeq
	prospective := fb.Record{Seq: lastSeq + 1, Actor: cl.Identity, Event: event}
	if err := fb.ApplyRecord(projection, prospective, cache.bindings); err != nil {
		svc.invalidateFeedbackCache()
		return model.FeedbackRollbackResponse{}, err
	}
	if err := ensureFeedbackProjectionIntegrity(projection); err != nil {
		svc.invalidateFeedbackCache()
		return model.FeedbackRollbackResponse{}, err
	}
	payload, err := json.Marshal(event)
	if err != nil {
		svc.invalidateFeedbackCache()
		return model.FeedbackRollbackResponse{}, err
	}
	ev, idempotent, err := svc.store.AppendEventIdempotentIfSeq(scope, key, cl.Identity, string(payload), lastSeq)
	if err != nil {
		svc.invalidateFeedbackCache()
		return model.FeedbackRollbackResponse{}, mapFeedbackStoreErr(err)
	}
	if idempotent {
		svc.invalidateFeedbackCache()
		prior, err := decodeFeedbackEvent(ev.Payload)
		if err != nil {
			return model.FeedbackRollbackResponse{}, err
		}
		if err := sameIdempotentRequest(prior, event); err != nil {
			return model.FeedbackRollbackResponse{}, err
		}
		return rollbackResponseFromEvent(prior, ev.Seq, true), nil
	}
	prospective.Event = event
	prospective.WallTs = ev.WallTs
	cache.records = append(cache.records, prospective)
	cache.lastSeq = ev.Seq
	cache.lastHash = ev.Hash
	projection.SyncTransitionEvent(scope, prospective.Seq, event, ev.WallTs)
	return rollbackResponseFromEvent(event, ev.Seq, false), nil
}

// ---- incremental projection cache (R-02) ----

// feedbackProjectionCache 缓存反馈链的增量投影。
//
// 写路径此前每次请求都**完整 fold 整条链两次**（一次读状态、一次投影 prospective
// 事件）；N 次反馈就是 O(N²) 次状态哈希计算。现在：
//
//   - 绑定（当前条目）没变 → 只折叠 lastSeq 之后的新事件（外部进程/CLI 追加的）；
//   - 绑定变了（entry edit / re-ingest）→ 整条历史必须重投影（老反馈可能已过期，
//     即 STALE_BINDING），此时重建缓存；
//   - append 失败 / seq 冲突 → 缓存失效，下次请求重建。
//
// 所有访问都在 Service.feedbackMu 下。
type feedbackProjectionCache struct {
	valid        bool
	projection   *fb.Projection
	records      []fb.Record
	bindings     map[string]fb.Binding
	bindingsHash string
	lastSeq      int64
	// lastHash 是已折叠链尾的哈希（增量路径用它做 O(1) 链连续性检查）。
	lastHash string
	// rebuilds / applied 是可观测计数：rebuilds=完整 fold 次数，
	// applied=增量吸收的外部事件条数（测试用来断言「不再重复完整 fold」）。
	rebuilds int
	applied  int
}

// feedbackCacheStats 暴露缓存计数（测试与运维观测用）。
//
// 调用方必须不在写路径内（会取 feedbackMu）。
func (svc *Service) feedbackCacheStats() (rebuilds, applied int) {
	svc.feedbackMu.Lock()
	defer svc.feedbackMu.Unlock()
	return svc.feedbackCache.rebuilds, svc.feedbackCache.applied
}

// invalidateFeedbackCache 丢弃缓存（append 失败 / 投影出错时）。
func (svc *Service) invalidateFeedbackCache() {
	svc.feedbackCache.valid = false
	svc.feedbackCache.projection = nil
	svc.feedbackCache.records = nil
	svc.feedbackCache.bindings = nil
	svc.feedbackCache.bindingsHash = ""
	svc.feedbackCache.lastSeq = 0
	svc.feedbackCache.lastHash = ""
}

// loadFeedbackProjectionCached 返回（并维护）增量投影缓存。
//
// 必须在 feedbackMu 下调用。
func (svc *Service) loadFeedbackProjectionCached() (*fb.Projection, error) {
	bindings, hash, err := svc.loadFeedbackBindingsHashed()
	if err != nil {
		svc.invalidateFeedbackCache()
		return nil, err
	}
	cache := &svc.feedbackCache
	if !cache.valid || cache.bindingsHash != hash {
		// 当前条目变了（entry edit / re-ingest）→ 老反馈可能已过期 → 整条历史重投影。
		return svc.rebuildFeedbackProjection(bindings, hash)
	}
	cache.bindings = bindings
	// 绑定没变 → 只折叠 lastSeq 之后的新事件（其他进程/CLI 追加的）。
	newRecords, err := svc.loadFeedbackRecordsSince(cache.lastSeq)
	if err != nil {
		svc.invalidateFeedbackCache()
		return nil, err
	}
	if len(newRecords) > 0 {
		// 逐条校验链（不是只看批次第一条）：每条新 record 的 prev_hash 必须接住前一条，
		// 且 hash 必须等于 SHA256(payload‖prev_hash)。任何不一致 → 链被篡改/断裂
		// → 立即失效缓存并 fail-closed（409）。
		if err := verifyFeedbackChainLinks(newRecords, cache.lastHash); err != nil {
			svc.invalidateFeedbackCache()
			return nil, feedbackConflict("feedback event chain verification failed: " + err.Error())
		}
		for _, record := range newRecords {
			if err := fb.ApplyRecord(cache.projection, record, bindings); err != nil {
				svc.invalidateFeedbackCache()
				return nil, err
			}
			cache.records = append(cache.records, record)
			cache.applied++
		}
		cache.lastSeq = lastRecordSeq(cache.records)
		cache.lastHash = cache.records[len(cache.records)-1].Hash
	}
	return cache.projection, nil
}

// loadFeedbackProjectionLocked 返回读路径（state / replay）使用的投影。
//
// **调用方必须已持有 feedbackMu**（本函数自己不再加锁，避免嵌套锁死）。
//
// 读路径是**完整性 oracle**：先 VerifyChain（链损坏 → fail-closed 409），再复用
// 增量缓存（吸收外部新事件 / 按需重建），**不再**每次全量 Project。
//
// 返回的投影是**共享可变**的：调用方必须在同一个临界区内把它用完，
// 不得在解锁后继续遍历（见 FeedbackState / FeedbackReplay 的锁纪律）。
//
// 缓存前缀信任边界：已折叠的前缀由缓存信任，其完整性由「缓存重建」与「读路径的
// VerifyChain」保证；增量批次里的新事件逐条严格校验（见 verifyFeedbackChainLinks）。
func (svc *Service) loadFeedbackProjectionLocked() (*fb.Projection, error) {
	if err := svc.store.VerifyChain(); err != nil {
		return nil, feedbackConflict("feedback event chain verification failed: " + err.Error())
	}
	projection, err := svc.loadFeedbackProjectionCached()
	if err != nil {
		return nil, err
	}
	if err := ensureFeedbackProjectionIntegrity(projection); err != nil {
		return nil, err
	}
	return projection, nil
}

// verifyFeedbackChainLinks 校验一批新 record 的链连续性与自身哈希。
//
// 逐条校验（而非只看批次第一条）：
//   - record.PrevHash 必须等于前一条的 Hash（批次首条接已折叠链尾 cache.lastHash）；
//   - record.Hash 必须等于 events.Hash(record.Payload, record.PrevHash)。
//
// 信任边界：**已折叠的前缀**由缓存信任（其完整性由缓存重建与读路径的 VerifyChain
// 保证）；**新批次**逐条严格校验——任何不一致都说明链被篡改或断裂。
func verifyFeedbackChainLinks(records []fb.Record, lastHash string) error {
	prev := lastHash
	for _, record := range records {
		if record.PrevHash != prev {
			return fmt.Errorf("seq=%d prev_hash 断链（实际 %s，期望 %s）", record.Seq, record.PrevHash, prev)
		}
		if record.Hash != events.Hash(record.Payload, record.PrevHash) {
			return fmt.Errorf("seq=%d 哈希不符（疑似回改）", record.Seq)
		}
		prev = record.Hash
	}
	return nil
}

// rebuildFeedbackProjection 完整重投影整条链并重建缓存。
func (svc *Service) rebuildFeedbackProjection(bindings map[string]fb.Binding, hash string) (*fb.Projection, error) {
	cache := &svc.feedbackCache
	records, err := svc.loadFeedbackRecords()
	if err != nil {
		svc.invalidateFeedbackCache()
		return nil, err
	}
	projection, err := fb.Project(records, bindings)
	if err != nil {
		svc.invalidateFeedbackCache()
		return nil, err
	}
	cache.projection = projection
	cache.records = records
	cache.bindings = bindings
	cache.bindingsHash = hash
	cache.lastSeq = lastRecordSeq(records)
	cache.lastHash = ""
	if len(records) > 0 {
		cache.lastHash = records[len(records)-1].Hash
	}
	cache.valid = true
	cache.rebuilds++
	return projection, nil
}

// loadFeedbackBindingsHashed 载入当前条目绑定 + 绑定指纹。
//
// 指纹覆盖「当前 ref → 当前条目」的完整快照（entry_id/content_hash/version/
// status/scope）：指纹变了 = 当前条目变了 = 缓存投影必须重建。
func (svc *Service) loadFeedbackBindingsHashed() (map[string]fb.Binding, string, error) {
	bindings, err := svc.loadFeedbackBindings()
	if err != nil {
		return nil, "", err
	}
	return bindings, feedbackBindingsHash(bindings), nil
}

// feedbackBindingsHash 计算绑定指纹（确定性排序后的 SHA256）。
func feedbackBindingsHash(bindings map[string]fb.Binding) string {
	keys := make([]string, 0, len(bindings))
	for key := range bindings {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	digest := sha256.New()
	for _, key := range keys {
		binding := bindings[key]
		fmt.Fprintf(digest, "%s\x00%s\x00%s\x00%d\x00%s\x00%s\x00%s\n",
			key, binding.EntryID, binding.ContentHash, binding.EntryVersion,
			binding.Status, binding.Scope, binding.ProjectID)
	}
	return hex.EncodeToString(digest.Sum(nil))
}

// ---- validation / projection helpers ----

func (svc *Service) feedbackShadowEnabled() bool {
	return svc != nil && svc.cfg != nil && svc.cfg.Beta.FeedbackShadow
}

func feedbackClaims(value any) (Claims, error) {
	switch value := value.(type) {
	case Claims:
		return value, nil
	case *Claims:
		if value != nil {
			return *value, nil
		}
	case string:
		claims := SystemClaims()
		claims.Identity = value
		return claims, nil
	}
	return Claims{}, feedbackBadRequest("feedback: actor must be Claims or string")
}

// legacyFeedbackRequest reports whether a request is a legacy (pre-shadow)
// request.
//
// The rule is deliberately positive: a request is legacy when it carries no
// scope, no target refs and no entity. A negative whitelist (every new field
// must be listed as "still legacy") would silently reclassify old clients as
// scoped requests the moment a field is added — and the other way round.
// Extra fields are simply kept in the audit event.
func legacyFeedbackRequest(req model.FeedbackRequest) bool {
	return strings.TrimSpace(req.FeedbackScope) == "" &&
		len(req.TargetRefs) == 0 &&
		strings.TrimSpace(req.EntityID) == ""
}

// legacyFeedbackAuthorization enforces the scope rules for scope-less
// (legacy) feedback: state changing types need write permission on at least
// one authorized scope, registration-only gaps need visibility on at least
// one authorized scope. An identity without any authorized scope must not be
// able to write to the event chain.
func legacyFeedbackAuthorization(cl Claims, typ string) error {
	switch strings.TrimSpace(typ) {
	case fb.TypeGap:
		if !cl.CanSeeAnyScope() {
			return errForbidden()
		}
	default:
		if !cl.CanWriteAnyScope() {
			return errForbidden()
		}
	}
	return nil
}

func validateScopedFeedbackType(req model.FeedbackRequest) error {
	switch req.Type {
	case fb.TypeUp, fb.TypeDown, fb.TypeCorrection, fb.TypeGap, fb.TypeConfirm:
	default:
		return fmt.Errorf("feedback: unsupported type %q", req.Type)
	}
	if req.ExpectedAction != "" {
		switch req.ExpectedAction {
		case "A0", "A1", "A2", "A3", "A4":
		default:
			return fmt.Errorf("feedback: invalid expected_action %q", req.ExpectedAction)
		}
	}
	if req.Type == fb.TypeCorrection {
		if strings.TrimSpace(req.CorrectionContent) == "" {
			return fmt.Errorf("feedback: correction_content required")
		}
		if req.CorrectionKind != fb.CorrectionSupersede && req.CorrectionKind != fb.CorrectionConflict {
			return fmt.Errorf("feedback: correction_kind must be supersede|conflict")
		}
	}
	if req.Type != fb.TypeGap && len(req.TargetRefs) == 0 {
		return fmt.Errorf("feedback: target_refs required for %s", req.Type)
	}
	return nil
}

// resolveFeedbackTargets resolves the requested target refs into the entry
// snapshots the feedback is bound to.
//
// The resolution rules live in fb.ResolveTarget and are shared with the
// benchmark runner (internal/feedback/scenario.go), so a scenario can never
// drift away from the production behaviour:
//
//   - entry_id wins over ref; an already superseded entry is admitted (it is
//     projected as STALE_BINDING later) instead of being rejected up front;
//   - a ref is resolved inside the feedback scope, most current entry wins;
//   - a hint that contradicts the resolved entry is a 409 conflict.
func (svc *Service) resolveFeedbackTargets(cl Claims, scope string, req model.FeedbackRequest) ([]fb.TargetRef, error) {
	entries, err := svc.store.AllEntries()
	if err != nil {
		return nil, err
	}
	candidates := make([]fb.EntryCandidate, 0, len(entries))
	for i := range entries {
		entry := &entries[i]
		candidates = append(candidates, fb.EntryCandidate{
			EntryID: entry.ID, ContentHash: entry.ContentHash, EntryVersion: entry.Version,
			Scope: entry.Scope, ProjectID: entry.ProjectID,
			Ref: anchor.MakeRef(entry.Path, entry.Section, entry.BlockIdx), Doc: entry.Path,
			Status: entry.Status,
		})
	}
	out := make([]fb.TargetRef, 0, len(req.TargetRefs))
	for _, hint := range req.TargetRefs {
		parsed, err := anchor.Parse(hint.Ref)
		if err != nil {
			return nil, feedbackBadRequest("feedback: " + err.Error())
		}
		target, err := fb.ResolveTarget(candidates, scope, fb.TargetRequest{
			Ref: parsed.String(), Doc: parsed.Path, EntryID: hint.EntryID,
			ContentHash: hint.ContentHash, EntryVersion: hint.EntryVersion,
			Scope: hint.Scope, ProjectID: hint.ProjectID, Type: req.Type,
			ExpectedEntryVersion:    req.ExpectedEntryVersion,
			ExpectedEntryVersionSet: req.ExpectedEntryVersionSet || req.ExpectedEntryVersion > 0,
			CanSee:                  cl.CanSee,
		})
		if err != nil {
			return nil, mapFeedbackResolveError(err)
		}
		out = append(out, target)
	}
	return out, nil
}

// mapFeedbackResolveError maps a shared resolver failure to the HTTP
// contract (400 / 403 / 409).
func mapFeedbackResolveError(err error) error {
	switch fb.TargetResolveKindOf(err) {
	case fb.TargetResolveForbidden:
		return errForbidden()
	case fb.TargetResolveConflict:
		return feedbackConflict("feedback: " + err.Error())
	case fb.TargetResolveNotFound, fb.TargetResolveInvalid:
		return feedbackBadRequest("feedback: " + err.Error())
	default:
		return feedbackBadRequest("feedback: " + err.Error())
	}
}

func feedbackScopeProjectID(scope string) string {
	if strings.HasPrefix(scope, model.ScopeProjPfx) {
		return strings.TrimPrefix(scope, model.ScopeProjPfx)
	}
	return ""
}

func (svc *Service) loadFeedbackReplayInputs() ([]fb.Record, map[string]fb.Binding, error) {
	records, err := svc.loadFeedbackRecords()
	if err != nil {
		return nil, nil, err
	}
	bindings, err := svc.loadFeedbackBindings()
	if err != nil {
		return nil, nil, err
	}
	return records, bindings, nil
}

// loadFeedbackProjection 完整重投影整条链（一次性全量口径）。
//
// 写路径与读路径都走增量缓存（loadFeedbackProjectionCached）；本函数保留为
// 「完整重投影」口径，用于对照/审计（测试里用来断言增量投影与完整投影逐字一致）。
func (svc *Service) loadFeedbackProjection() ([]fb.Record, map[string]fb.Binding, *fb.Projection, error) {
	records, bindings, err := svc.loadFeedbackReplayInputs()
	if err != nil {
		return nil, nil, nil, err
	}
	projection, err := fb.Project(records, bindings)
	if err != nil {
		return nil, nil, nil, err
	}
	if err := ensureFeedbackProjectionIntegrity(projection); err != nil {
		return nil, nil, nil, err
	}
	return records, bindings, projection, nil
}

func (svc *Service) loadFeedbackRecords() ([]fb.Record, error) {
	if err := svc.store.VerifyChain(); err != nil {
		return nil, feedbackConflict("feedback event chain verification failed: " + err.Error())
	}
	rows, err := svc.store.LoadEvents()
	if err != nil {
		return nil, err
	}
	return decodeFeedbackRecords(rows)
}

// loadFeedbackRecordsSince 只加载 seq > after 的事件（增量折叠用）。
func (svc *Service) loadFeedbackRecordsSince(after int64) ([]fb.Record, error) {
	rows, err := svc.store.LoadEventsSince(after)
	if err != nil {
		return nil, err
	}
	return decodeFeedbackRecords(rows)
}

// decodeFeedbackRecords 把事件行解码成反馈记录（非反馈事件只留 op 标记）。
func decodeFeedbackRecords(rows []store.EventRow) ([]fb.Record, error) {
	records := make([]fb.Record, 0, len(rows))
	for _, row := range rows {
		var head struct {
			Op string `json:"op"`
		}
		if err := json.Unmarshal([]byte(row.Payload), &head); err != nil {
			return nil, fmt.Errorf("feedback: decode event seq=%d: %w", row.Seq, err)
		}
		event := fb.Event{Op: head.Op}
		if head.Op == "" {
			event.Op = "other"
		}
		if head.Op == fb.OpFeedback || head.Op == fb.OpFeedbackRegression || head.Op == fb.OpFeedbackRollback {
			if err := json.Unmarshal([]byte(row.Payload), &event); err != nil {
				return nil, fmt.Errorf("feedback: decode event seq=%d: %w", row.Seq, err)
			}
			if event.SchemaVersion != "" && event.SchemaVersion != fb.SchemaVersion {
				return nil, feedbackConflict(fmt.Sprintf("unsupported feedback schema at seq=%d: %s", row.Seq, event.SchemaVersion))
			}
		}
		records = append(records, fb.Record{
			Seq: row.Seq, WallTs: row.WallTs, Actor: row.Actor, Payload: row.Payload,
			PrevHash: row.PrevHash, Hash: row.Hash, Event: event,
		})
	}
	return records, nil
}

// loadFeedbackBindings indexes the CURRENT entries by (scope, ref).
//
// The index deliberately does not keep the entry a feedback was originally
// bound to: a re-ingest/entry edit replaces the entry at the same ref with a
// new id/hash/version while the old row survives as a historical conclusion.
// Looking the ref up (instead of the recorded entry id) is what makes
// STALE_BINDING reachable.
func (svc *Service) loadFeedbackBindings() (map[string]fb.Binding, error) {
	entries, err := svc.store.AllEntries()
	if err != nil {
		return nil, err
	}
	snapshots := make([]fb.EntrySnapshot, 0, len(entries))
	for _, entry := range entries {
		snapshots = append(snapshots, fb.EntrySnapshot{
			EntryID: entry.ID, ContentHash: entry.ContentHash, EntryVersion: entry.Version,
			Scope: entry.Scope, ProjectID: entry.ProjectID,
			Ref: anchor.MakeRef(entry.Path, entry.Section, entry.BlockIdx), Doc: entry.Path,
			Status: entry.Status,
		})
	}
	return fb.BuildBindings(snapshots), nil
}

func ensureFeedbackProjectionIntegrity(projection *fb.Projection) error {
	for _, issue := range projection.Issues {
		if issue.Code == fb.ReasonStateHashMismatch {
			return feedbackConflict(fmt.Sprintf("feedback replay mismatch at seq=%d scope=%s", issue.Seq, issue.Scope))
		}
	}
	return nil
}

func decodeFeedbackEvent(payload string) (fb.Event, error) {
	var event fb.Event
	if err := json.Unmarshal([]byte(payload), &event); err != nil {
		return fb.Event{}, err
	}
	return event, nil
}

func sameIdempotentRequest(existing, requested fb.Event) error {
	if existing.Op != requested.Op {
		return feedbackConflict("idempotency key reused for a different operation")
	}
	left, err := fb.CanonicalIdempotencyKey(existing)
	if err != nil {
		return err
	}
	right, err := fb.CanonicalIdempotencyKey(requested)
	if err != nil {
		return err
	}
	if left != right {
		return feedbackConflict("idempotency key reused with a different request")
	}
	return nil
}

func lastRecordSeq(records []fb.Record) int64 {
	var last int64
	for _, record := range records {
		if record.Seq > last {
			last = record.Seq
		}
	}
	return last
}

func feedbackEventID(seq int64) string { return "e:" + strconv.FormatInt(seq, 10) }

func feedbackResponseFromEvent(event fb.Event, seq int64, idempotent bool) model.FeedbackResponse {
	reasons := append([]string(nil), event.ReasonCodes...)
	if reasons == nil {
		reasons = []string{}
	}
	return model.FeedbackResponse{
		EventID: feedbackEventID(seq), Seq: seq, StateVersion: event.StateVersion,
		StateHash: event.StateHash, DerivedFromSeq: event.DerivedFromSeq,
		Idempotent: idempotent, Applied: event.Applied, AppliedToRuntime: false,
		ReasonCodes: reasons, CacheEpoch: event.CacheEpoch,
		InvalidationRequired: event.InvalidationRequired, ShadowValidated: event.ShadowValidated,
	}
}

func regressionResponseFromEvent(event fb.Event, seq int64, idempotent bool) model.FeedbackRegressionResponse {
	reasons := append([]string(nil), event.ReasonCodes...)
	if reasons == nil {
		reasons = []string{}
	}
	return model.FeedbackRegressionResponse{
		EventID: feedbackEventID(seq), Seq: seq, Scope: event.FeedbackScope,
		Verdict: event.Verdict, Reasons: reasons, StateVersion: event.StateVersion,
		StateHash: event.StateHash, ShadowValidated: event.Verdict == fb.VerdictPass,
		AppliedToRuntime: false, Idempotent: idempotent,
	}
}

func rollbackResponseFromEvent(event fb.Event, seq int64, idempotent bool) model.FeedbackRollbackResponse {
	return model.FeedbackRollbackResponse{
		EventID: feedbackEventID(seq), Seq: seq, Scope: event.FeedbackScope,
		StateVersion: event.StateVersion, StateHash: event.StateHash,
		DerivedFromSeq: event.DerivedFromSeq, RollbackTo: event.RollbackTo,
		AppliedToRuntime: false, Idempotent: idempotent,
	}
}

func toFeedbackMetrics(metrics model.FeedbackMetrics) fb.Metrics {
	convert := func(metric model.FeedbackMetric) fb.Metric { return fb.Metric{Num: metric.Num, Den: metric.Den} }
	return fb.Metrics{
		Questions: metrics.Questions, GT: convert(metrics.GT), CurrentRecall: convert(metrics.CurrentRecall),
		MachineOK: convert(metrics.MachineOK), A0: convert(metrics.A0), A3: convert(metrics.A3),
		A4: convert(metrics.A4), CrossTalk: convert(metrics.CrossTalk), OutDomain: convert(metrics.OutDomain),
		Noise: convert(metrics.Noise), InPlaceUnused: convert(metrics.InPlaceUnused),
	}
}

// feedbackArmSchemaVersion resolves the contract marker of one gate arm.
//
// The arm's own marker wins; the request-level marker is the fallback for
// clients that keep the marker outside the arms. An arm without any marker is
// rejected (400): an unmarked arm cannot be told apart from a stale document.
func feedbackArmSchemaVersion(arm, armSchema, requestSchema string) (string, error) {
	version := strings.TrimSpace(armSchema)
	if version == "" {
		version = strings.TrimSpace(requestSchema)
	}
	if version == "" {
		return "", fmt.Errorf("feedback: %s: gate metrics schema_version is required (want one of %s)",
			arm, strings.Join(fb.GateMetricsSchemas, ", "))
	}
	return version, nil
}

func feedbackBadRequest(message string) error { return newAPIError("bad_request", message) }
func feedbackConflict(message string) error   { return newAPIError("conflict", message) }
func mapFeedbackStoreErr(err error) error {
	if errors.Is(err, store.ErrEventConflict) {
		return feedbackConflict(err.Error())
	}
	return err
}
