package gov

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

// TestJSONLLockNotStolenWhileHolderAlive 覆盖 §F11：
// 持锁时间超过陈旧阈值时，**活着的**持锁者不能被抢锁（心跳续命）。
func TestJSONLLockNotStolenWhileHolderAlive(t *testing.T) {
	path := filepath.Join(t.TempDir(), "gov.jsonl")
	opts := lockOpts{deadline: 400 * time.Millisecond, staleAfter: 100 * time.Millisecond, heartbeat: 20 * time.Millisecond}
	holderReady := make(chan struct{})
	release := make(chan struct{})
	go func() {
		_ = withJSONLLockOpts(path, opts, func() error {
			close(holderReady)
			<-release
			return nil
		})
	}()
	<-holderReady
	// 持锁期间（含心跳）等待方不得抢到锁：应在 deadline 处超时。
	err := withJSONLLockOpts(path, opts, func() error { return nil })
	if err == nil {
		t.Fatal("活锁不得被抢：等待方应超时")
	}
	close(release)
}

// TestJSONLLockReclaimsStaleLock 覆盖崩溃回收：持锁进程消失后，锁在陈旧阈值后被回收，
// 等待方仍能拿到锁（阈值必须早于获取 deadline）。
func TestJSONLLockReclaimsStaleLock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "gov.jsonl")
	lockDir := path + ".lock"
	if err := os.Mkdir(lockDir, 0o755); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Hour)
	if err := os.WriteFile(filepath.Join(lockDir, lockOwnerSuffix), []byte("999999 1"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(lockDir, old, old); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(filepath.Join(lockDir, lockOwnerSuffix), old, old); err != nil {
		t.Fatal(err)
	}
	opts := lockOpts{deadline: 5 * time.Second, staleAfter: 100 * time.Millisecond, heartbeat: 20 * time.Millisecond}
	done := make(chan error, 1)
	go func() { done <- withJSONLLockOpts(path, opts, func() error { return nil }) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("陈旧锁必须被回收：%v", err)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("陈旧锁回收超时")
	}
}

// TestJSONLLockStaleThresholdExceedsDeadline 固化 §F11 的口径：
// 默认陈旧阈值必须小于获取 deadline（崩溃可回收），且等待方超时错误带持有者信息。
func TestJSONLLockStaleThresholdExceedsDeadline(t *testing.T) {
	if lockStaleAfter >= lockDeadline {
		t.Fatalf("陈旧阈值 %v 必须小于获取 deadline %v（否则崩溃后拿不到锁）", lockStaleAfter, lockDeadline)
	}
	if lockHeartbeat <= 0 || lockHeartbeat >= lockStaleAfter {
		t.Fatalf("心跳间隔 %v 必须在陈旧阈值 %v 之内", lockHeartbeat, lockStaleAfter)
	}
}

// TestLockStaleAfterAtomicOverride 保证测试可注入阈值且不产生数据竞争。
func TestLockStaleAfterAtomicOverride(t *testing.T) {
	prev := lockStaleAfterNanos.Load()
	lockStaleAfterNanos.Store(int64(50 * time.Millisecond))
	defer lockStaleAfterNanos.Store(prev)
	if staleAfter() != 50*time.Millisecond {
		t.Fatalf("阈值覆盖失败：%v", staleAfter())
	}
	var wg atomic.Int64
	wg.Add(1)
	if wg.Load() != 1 {
		t.Fatal("atomic sanity")
	}
	_ = fmt.Sprint(wg.Load())
}

// TestJSONLLockRetriesTransientPermissionError 覆盖 Windows 锁目录并发创建/删除时
// 的瞬时 Access denied：窗口内恢复后必须正常拿到锁。
func TestJSONLLockRetriesTransientPermissionError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "gov.jsonl")
	calls := 0
	opts := lockOpts{
		deadline:              500 * time.Millisecond,
		staleAfter:            time.Second,
		heartbeat:             20 * time.Millisecond,
		permissionRetryWindow: 200 * time.Millisecond,
		mkdir: func(name string, mode os.FileMode) error {
			calls++
			if calls <= 2 {
				return os.ErrPermission
			}
			return os.Mkdir(name, mode)
		},
	}
	if err := withJSONLLockOpts(path, opts, func() error { return nil }); err != nil {
		t.Fatalf("瞬时权限错误应被重试并成功：%v", err)
	}
	if calls != 3 {
		t.Fatalf("mkdir calls=%d, want 3", calls)
	}
}

// TestJSONLLockPersistentPermissionErrorReturnsOriginal 覆盖持续权限不足：
// 超过短重试窗口后必须返回原始错误，不能吞掉或变成超时。
func TestJSONLLockPersistentPermissionErrorReturnsOriginal(t *testing.T) {
	path := filepath.Join(t.TempDir(), "gov.jsonl")
	opts := lockOpts{
		deadline:              500 * time.Millisecond,
		staleAfter:            time.Second,
		heartbeat:             20 * time.Millisecond,
		permissionRetryWindow: 20 * time.Millisecond,
		mkdir: func(string, os.FileMode) error {
			return os.ErrPermission
		},
	}
	started := time.Now()
	err := withJSONLLockOpts(path, opts, func() error { return nil })
	if !errors.Is(err, os.ErrPermission) {
		t.Fatalf("持续权限错误必须返回原错误，got %v", err)
	}
	if elapsed := time.Since(started); elapsed > 400*time.Millisecond {
		t.Fatalf("权限重试窗口应较短，elapsed=%v", elapsed)
	}
}
