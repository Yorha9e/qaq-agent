package gov

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// 锁参数（§F11）：
//
//	获取 deadline = 60s：陈旧阈值必须**大于**它，否则长持锁会被别的进程抢走。
//	陈旧回收阈值 = 30s：持锁进程崩溃后，锁在 30s 内被回收（早于 deadline，等待方仍能拿到锁）。
//	心跳：持锁期间每 5s 刷新锁的时间戳 → 活着的持锁者永远不会被判定为陈旧。
//
// 三者配合：活锁不被抢（心跳）+ 死锁可回收（30s 陈旧阈值）。
const (
	lockDeadline    = 60 * time.Second
	lockStaleAfter  = 30 * time.Second
	lockHeartbeat   = 5 * time.Second
	lockOwnerSuffix = "owner"
	// Windows 并发创建/删除锁目录时，os.Mkdir 可能瞬时返回 Access denied。
	// 只对权限类错误短重试；持续权限不足仍返回原错误，不掩盖真实故障。
	lockPermissionRetryWindow = 2 * time.Second
)

// lockStaleAfterNanos 是陈旧阈值的可测试覆盖点（原子写，避免 -race 报数据竞争）。
var lockStaleAfterNanos atomic.Int64

func init() { lockStaleAfterNanos.Store(int64(lockStaleAfter)) }

func staleAfter() time.Duration {
	if v := lockStaleAfterNanos.Load(); v > 0 {
		return time.Duration(v)
	}
	return lockStaleAfter
}

// withJSONLLock 用文件系统原子 mkdir 实现跨进程互斥。
// Windows 上 os.Rename 不能替换仍被读取的文件句柄，因此读写都必须持锁；
// 锁目录带 PID/时间戳，进程崩溃后可按陈旧阈值回收，避免永久卡死。
func withJSONLLock(path string, fn func() error) error {
	return withJSONLLockOpts(path, lockOpts{deadline: lockDeadline, staleAfter: staleAfter(), heartbeat: lockHeartbeat}, fn)
}

type lockOpts struct {
	deadline              time.Duration
	staleAfter            time.Duration
	heartbeat             time.Duration
	permissionRetryWindow time.Duration
	mkdir                 func(string, os.FileMode) error
}

// withJSONLLockOpts 是可测试的锁实现（deadline/陈旧阈值/心跳/权限重试/mkdir 均可注入）。
func withJSONLLockOpts(path string, opts lockOpts, fn func() error) error {
	lockDir := path + ".lock"
	deadline := time.Now().Add(opts.deadline)
	retryWindow := opts.permissionRetryWindow
	if retryWindow <= 0 {
		retryWindow = lockPermissionRetryWindow
	}
	mkdir := opts.mkdir
	if mkdir == nil {
		mkdir = os.Mkdir
	}
	var permissionSince time.Time
	for {
		err := mkdir(lockDir, 0o755)
		if err == nil {
			meta := strconv.Itoa(os.Getpid()) + " " + strconv.FormatInt(time.Now().Unix(), 10)
			ownerPath := filepath.Join(lockDir, lockOwnerSuffix)
			if writeErr := os.WriteFile(ownerPath, []byte(meta), 0o644); writeErr != nil {
				_ = os.RemoveAll(lockDir)
				return writeErr
			}
			stop := startLockHeartbeat(lockDir, ownerPath, opts.heartbeat)
			defer func() {
				stop()
				_ = os.RemoveAll(lockDir)
			}()
			if err := fn(); err != nil {
				return err
			}
			syncDirBestEffort(filepath.Dir(path))
			return nil
		}
		if os.IsPermission(err) {
			// Windows 锁目录并发创建/删除的瞬时 Access denied：短重试。
			// 持续权限不足超过窗口仍返回原错误，避免吞掉真实故障。
			if permissionSince.IsZero() {
				permissionSince = time.Now()
			}
			if time.Since(permissionSince) > retryWindow {
				return err
			}
		} else if !os.IsExist(err) {
			return err
		}
		if lockIsStale(lockDir, opts.staleAfter) {
			_ = os.RemoveAll(lockDir)
			continue
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("gov: timeout acquiring JSONL lock %s (holder=%s)", lockDir, lockOwnerInfo(lockDir))
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// startLockHeartbeat 周期性刷新锁目录与 owner 文件的时间戳。
// 活着的持锁者因此永远不会被判为陈旧（长持锁不会被抢）。
func startLockHeartbeat(lockDir, ownerPath string, every time.Duration) func() {
	if every <= 0 {
		return func() {}
	}
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(every)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				now := time.Now()
				_ = os.Chtimes(lockDir, now, now)
				_ = os.Chtimes(ownerPath, now, now)
			}
		}
	}()
	return func() {
		close(stop)
		<-done
	}
}

// lockIsStale 判定锁是否陈旧（持锁进程崩溃后回收）。
// 取锁目录与 owner 文件 mtime 的较新者——心跳刷新任一即可续命。
func lockIsStale(lockDir string, staleAfter time.Duration) bool {
	newest := time.Time{}
	if fi, err := os.Stat(lockDir); err == nil {
		newest = fi.ModTime()
	}
	if fi, err := os.Stat(filepath.Join(lockDir, lockOwnerSuffix)); err == nil && fi.ModTime().After(newest) {
		newest = fi.ModTime()
	}
	if newest.IsZero() {
		return false
	}
	return time.Since(newest) > staleAfter
}

// lockOwnerInfo 读锁的持有者信息（PID + 获取时间），用于超时报错。
func lockOwnerInfo(lockDir string) string {
	data, err := os.ReadFile(filepath.Join(lockDir, lockOwnerSuffix))
	if err != nil {
		return "unknown"
	}
	return strings.TrimSpace(string(data))
}

func syncDirBestEffort(dir string) {
	f, err := os.Open(dir)
	if err != nil {
		return
	}
	_ = f.Sync()
	_ = f.Close()
}
