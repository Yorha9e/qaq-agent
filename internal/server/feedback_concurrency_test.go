package server

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Yorha9e/qaq-agent/internal/anchor"
	fb "github.com/Yorha9e/qaq-agent/internal/feedback"
	"github.com/Yorha9e/qaq-agent/internal/model"
	"github.com/Yorha9e/qaq-agent/internal/store"
)

// ---- P0-01 强化回归：读路径必须自洽且不能 torn read ----

// seedFeedbackRefs 直接写库造 N 个不同 ref 的条目（不经 embedding，快）。
//
// 数百个 ref 让状态的拷贝足够大：读路径若在解锁后遍历共享 projection，
// 拷贝过程会被并发写撕开（torn read）或直接触发
// concurrent map iteration and map write。
func seedFeedbackRefs(t *testing.T, svc *Service, scope, project string, count int) []store.EntryRow {
	t.Helper()
	out := make([]store.EntryRow, 0, count)
	for i := 0; i < count; i++ {
		path := fmt.Sprintf("docs/seed-%04d.md", i)
		hash := store.ContentHash(scope, project, path, "S", 0, fmt.Sprintf("规则 %d: 超时 = %d 秒", i, 60+i))
		row := store.EntryRow{
			ID: store.EntryID(hash), ContentHash: hash, Path: path, Section: "S", BlockIdx: 0,
			Text: fmt.Sprintf("规则 %d: 超时 = %d 秒", i, 60+i), Scope: scope, ProjectID: project,
			Status: model.StatusActive, SourceType: model.SourceFormal, Version: 1,
		}
		if _, err := svc.store.InsertEntry(row); err != nil {
			t.Fatal(err)
		}
		out = append(out, row)
	}
	return out
}

// readFeedbackStateSafely 读一次 scoped 状态，并把并发 map 迭代崩溃转成错误
// （否则 panic 会带崩整个测试二进制，掩盖真正的断言失败）。
func readFeedbackStateSafely(svc *Service, claims Claims, scope string) (state fb.State, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic during state read（共享投影被并发写？）：%v", r)
		}
	}()
	payload, err := svc.FeedbackState(claims, scope, "", "")
	if err != nil {
		return fb.State{}, err
	}
	response, ok := payload.(feedbackStatesResponse)
	if !ok {
		return fb.State{}, fmt.Errorf("unexpected state payload %T", payload)
	}
	if len(response.States) != 1 {
		return fb.State{}, fmt.Errorf("unexpected states %d", len(response.States))
	}
	return response.States[0], nil
}

// TestFeedbackConcurrentReadsAndWritesNoRace 覆盖 P0-01（强化版）：
//
// 旧实现（读路径在解锁后遍历共享 projection）在这条测试下必须**失败**：
//   - 读到的状态可能 torn（内容与 state_hash 不自洽），或
//   - 直接 panic（concurrent map iteration and map write）。
//
// 判据用**状态自洽性**（state.StateHash == state.ViewHash，未过滤时视图就是全量
// scope 状态）而不是只依赖 -race：这样即使不开 race detector 也能守住 P0。
func TestFeedbackConcurrentReadsAndWritesNoRace(t *testing.T) {
	svc, _ := newFeedbackTestServiceWithPath(t)
	const scope = "project:proj-alpha"
	claims := Claims{Identity: "alice", Projects: []string{"proj-alpha"}}
	entries := seedFeedbackRefs(t, svc, scope, "proj-alpha", 200)
	if len(entries) != 200 {
		t.Fatalf("seed refs 失败：%d", len(entries))
	}

	var wg sync.WaitGroup
	errs := make(chan error, 4096)
	stop := make(chan struct{})

	// 写者：不断追加反馈，让状态持续增长（状态越大，撕裂窗口越宽）。
	for w := 0; w < 4; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
				}
				entry := entries[(w*7+i)%len(entries)]
				req := model.FeedbackRequest{
					TraceID: fmt.Sprintf("p01-w%d-%d", w, i), Type: fb.TypeUp,
					Content: "并发反馈", FeedbackScope: scope,
					TargetRefs: []model.FeedbackTargetRef{{
						Ref: anchor.MakeRef(entry.Path, entry.Section, entry.BlockIdx), EntryID: entry.ID,
						ContentHash: entry.ContentHash, EntryVersion: entry.Version,
						Scope: entry.Scope, ProjectID: entry.ProjectID,
					}},
					IdempotencyKey: fmt.Sprintf("p01-w%d-%d", w, i),
				}
				if _, err := svc.Feedback(context.Background(), claims, req); err != nil {
					errs <- fmt.Errorf("writer %d: %w", w, err)
					return
				}
			}
		}(w)
	}

	// 锁纪律探针（确定性）：读路径消费投影时必须**持有** feedbackMu。
	// 钩子在「拿到投影之后、构造响应之前」触发——此时若能 TryLock 成功，
	// 说明读路径把共享可变的投影交到了锁外消费（P0-01 根因）。
	var unlockedReads atomic.Int64
	setFeedbackReadHook(func() {
		if svc.feedbackMu.TryLock() {
			unlockedReads.Add(1)
			svc.feedbackMu.Unlock()
		}
	})
	defer setFeedbackReadHook(nil)

	// 读者：紧循环读状态并断言**自洽**（state_hash 必须等于视图内容重算的 hash）。
	for r := 0; r < 8; r++ {
		wg.Add(1)
		go func(r int) {
			defer wg.Done()
			for i := 0; i < 40; i++ {
				state, err := readFeedbackStateSafely(svc, claims, scope)
				if err != nil {
					errs <- fmt.Errorf("reader %d: %w", r, err)
					return
				}
				if state.StateHash != state.ViewHash {
					errs <- fmt.Errorf("reader %d: 状态撕裂——state_hash=%s view_hash=%s（内容与 hash 不自洽）",
						r, state.StateHash, state.ViewHash)
					return
				}
				if recomputed := fb.StateHash(state); recomputed != state.ViewHash {
					errs <- fmt.Errorf("reader %d: 状态撕裂——重算 hash=%s view_hash=%s", r, recomputed, state.ViewHash)
					return
				}
				if state.StateVersion < 0 {
					errs <- fmt.Errorf("reader %d: 非法 state_version=%d", r, state.StateVersion)
					return
				}
			}
		}(r)
	}

	// 读者跑完后停写者。
	go func() {
		time.Sleep(1500 * time.Millisecond)
		close(stop)
	}()
	wg.Wait()
	close(errs)

	failures := 0
	for err := range errs {
		failures++
		if failures <= 5 {
			t.Errorf("并发读写失败：%v", err)
		}
	}
	if failures > 0 {
		t.Fatalf("并发读写出现 %d 处失败", failures)
	}
	// 确定性判据：读路径**不得**在锁外消费共享投影（P0-01 崩溃根因）。
	if unlockedReads.Load() != 0 {
		t.Fatalf("读路径在锁外消费共享投影（unlocked reads=%d）——P0-01 未修复",
			unlockedReads.Load())
	}
}

// TestFeedbackReadPathBlocksDuringWriteCriticalSection 覆盖 P0-01 的锁纪律：
// 写路径持 feedbackMu 期间，读路径必须阻塞——读不到「已应用但未提交」的
// prospective 状态（dirty read）。
func TestFeedbackReadPathBlocksDuringWriteCriticalSection(t *testing.T) {
	svc, _ := newFeedbackTestServiceWithPath(t)
	entry := ingestFeedbackEntry(t, svc, "proj-alpha", "alpha.md", "规则: 超时 = 60 秒")
	claims := Claims{Identity: "alice", Projects: []string{"proj-alpha"}}

	first := feedbackRequest(entry, fb.TypeUp)
	first.IdempotencyKey = "p01-lock-first"
	if _, err := svc.Feedback(context.Background(), claims, first); err != nil {
		t.Fatal(err)
	}

	// 模拟写路径的临界区：持锁 + 已应用 prospective 事件（尚未提交）。
	svc.feedbackMu.Lock()
	projection, err := svc.loadFeedbackProjectionCached()
	if err != nil {
		svc.feedbackMu.Unlock()
		t.Fatal(err)
	}
	prospective := fb.Record{Seq: svc.feedbackCache.lastSeq + 1, Actor: "alice", Event: fb.Event{
		Op: fb.OpFeedback, SchemaVersion: fb.SchemaVersion, Type: fb.TypeUp,
		FeedbackScope: entry.Scope, Actor: "alice",
		TargetRefs: []fb.TargetRef{{
			Ref: anchor.MakeRef(entry.Path, entry.Section, entry.BlockIdx), EntryID: entry.ID,
			ContentHash: entry.ContentHash, EntryVersion: entry.Version,
			Scope: entry.Scope, ProjectID: entry.ProjectID, Doc: entry.Path,
		}},
	}}
	if err := fb.ApplyRecord(projection, prospective, svc.feedbackCache.bindings); err != nil {
		svc.feedbackMu.Unlock()
		t.Fatal(err)
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = svc.FeedbackState(claims, entry.Scope, "", "")
	}()
	select {
	case <-done:
		svc.feedbackMu.Unlock()
		t.Fatal("读路径必须在写路径的临界区内阻塞（否则会读到未提交的 prospective 状态）")
	case <-time.After(200 * time.Millisecond):
	}
	svc.feedbackMu.Unlock()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("解锁后读路径必须完成")
	}
}

// TestFeedbackAppendFailureLeavesNoPhantomStateForReaders 覆盖 P0-01：
// append 失败（链被外部推进 → seq 前置条件失败）时，缓存里的 prospective 状态
// 不得被读者看到——缓存失效后读者重建，只能看到**已提交**的事件。
func TestFeedbackAppendFailureLeavesNoPhantomStateForReaders(t *testing.T) {
	svc, _ := newFeedbackTestServiceWithPath(t)
	entry := ingestFeedbackEntry(t, svc, "proj-alpha", "alpha.md", "规则: 超时 = 60 秒")
	claims := Claims{Identity: "alice", Projects: []string{"proj-alpha"}}

	first := feedbackRequest(entry, fb.TypeUp)
	first.IdempotencyKey = "p01-phantom-first"
	if _, err := svc.Feedback(context.Background(), claims, first); err != nil {
		t.Fatal(err)
	}

	svc.feedbackMu.Lock()
	projection, err := svc.loadFeedbackProjectionCached()
	if err != nil {
		svc.feedbackMu.Unlock()
		t.Fatal(err)
	}
	// 外部进程推进了链（服务器缓存还没吸收）→ 服务器的 append 会撞 seq 前置条件。
	appendExternalFeedbackEvent(t, svc, "p01-phantom-external")

	event := fb.Event{
		Op: fb.OpFeedback, SchemaVersion: fb.SchemaVersion, Type: fb.TypeUp,
		FeedbackScope: entry.Scope, Actor: "alice", IdempotencyKey: "p01-phantom-second",
		TargetRefs: []fb.TargetRef{{
			Ref: anchor.MakeRef(entry.Path, entry.Section, entry.BlockIdx), EntryID: entry.ID,
			ContentHash: entry.ContentHash, EntryVersion: entry.Version,
			Scope: entry.Scope, ProjectID: entry.ProjectID, Doc: entry.Path,
		}},
	}
	_, _, _, err = svc.appendProjectedFeedbackEvent(projection, event, entry.Scope, "alice")
	if err == nil {
		svc.feedbackMu.Unlock()
		t.Fatal("链被外部推进后 append 必须失败")
	}
	valid := svc.feedbackCache.valid
	svc.feedbackMu.Unlock()
	if valid {
		t.Fatal("append 失败后缓存必须失效")
	}

	// 读者（重建缓存）只能看到已提交的两条反馈（本地 + 外部），看不到 phantom。
	stateAny, err := svc.FeedbackState(claims, entry.Scope, "", "")
	if err != nil {
		t.Fatal(err)
	}
	state := feedbackStateOf(t, stateAny)
	if state.StateVersion != 2 {
		t.Fatalf("读者不得看到未提交的 phantom 状态版本：got %d want 2", state.StateVersion)
	}
	ref := anchor.MakeRef(entry.Path, entry.Section, entry.BlockIdx)
	if state.Refs[ref] == nil || state.Refs[ref].FeedbackCount != 2 {
		t.Fatalf("状态必须只包含已提交的两条反馈：%+v", state.Refs[ref])
	}
}

// TestFeedbackStateResponseIsIndependentCopy 覆盖 P0-01 的「不得把缓存指针
// 解锁后交给调用方」：读路径返回的状态必须是**深拷贝**（与投影解耦）。
func TestFeedbackStateResponseIsIndependentCopy(t *testing.T) {
	svc, _ := newFeedbackTestServiceWithPath(t)
	entry := ingestFeedbackEntry(t, svc, "proj-alpha", "alpha.md", "规则: 超时 = 60 秒")
	claims := Claims{Identity: "alice", Projects: []string{"proj-alpha"}}

	first := feedbackRequest(entry, fb.TypeUp)
	first.IdempotencyKey = "p01-copy-first"
	if _, err := svc.Feedback(context.Background(), claims, first); err != nil {
		t.Fatal(err)
	}
	payload, err := svc.FeedbackState(claims, entry.Scope, "", "")
	if err != nil {
		t.Fatal(err)
	}
	response := payload.(feedbackStatesResponse)
	if len(response.States) != 1 {
		t.Fatalf("unexpected states: %+v", response.States)
	}
	state := response.States[0]
	ref := anchor.MakeRef(entry.Path, entry.Section, entry.BlockIdx)
	if state.Refs[ref] == nil {
		t.Fatalf("missing ref state: %+v", state.Refs)
	}
	// 在响应返回之后再写一条反馈：响应里的状态不得被改动（它是副本）。
	second := feedbackRequest(entry, fb.TypeUp)
	second.IdempotencyKey = "p01-copy-second"
	if _, err := svc.Feedback(context.Background(), claims, second); err != nil {
		t.Fatal(err)
	}
	if state.Refs[ref].FeedbackCount != 1 {
		t.Fatalf("响应必须是与投影解耦的深拷贝：%+v", state.Refs[ref])
	}
	// 序列化也不能炸（并发写时 JSON 编码只读自己的副本）。
	if _, err := json.Marshal(response); err != nil {
		t.Fatal(err)
	}
}
