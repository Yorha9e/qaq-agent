package store

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// SnapshotInfo 描述一次 SQLite 只读快照的**完整性信号**。
//
// 为什么需要它：WAL 模式下「已提交但未 checkpoint」的事务只存在于 `-wal` sidecar。
// 如果只读方看到的主库文件是 checkpoint 之前的状态，它会**静默少读**（行数对得上、
// 但内容是旧版本），而调用方完全看不出来。治理投影（collect-store）必须把这件事
// **显式**说出来，而不是默默少读。
type SnapshotInfo struct {
	// Path 是主库路径。
	Path string `json:"path"`
	// JournalMode 是主库的 journal_mode（wal|delete|truncate|...）。
	JournalMode string `json:"journal_mode"`
	// WALPath / SHMPath 是 sidecar 路径（WAL 模式才有意义）。
	WALPath string `json:"wal_path"`
	SHMPath string `json:"shm_path"`
	// WALPresent 表示 `-wal` sidecar 是否存在。
	WALPresent bool `json:"wal_present"`
	// WALBytes 是 `-wal` sidecar 的字节数。
	WALBytes int64 `json:"wal_bytes"`
	// SHMPresent / SHMBytes 是 `-shm` sidecar 的存在与大小。
	SHMPresent bool  `json:"shm_present"`
	SHMBytes   int64 `json:"shm_bytes"`
	// MainBytes 是主库文件字节数。
	MainBytes int64 `json:"main_bytes"`
}

// InspectSnapshot 采集快照完整性信号（只 stat 文件 + 读 PRAGMA，不写库）。
//
// 读 PRAGMA journal_mode 本身不改变模式（无参数查询）；sidecar 的存在与否
// 由 SQLite 自己决定——mode=ro 打开 WAL 库时它**可能**创建 `-shm`/`-wal`。
func InspectSnapshot(st *Store, path string) (SnapshotInfo, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		abs = path
	}
	info := SnapshotInfo{
		Path:    abs,
		WALPath: abs + "-wal",
		SHMPath: abs + "-shm",
	}
	if fi, err := os.Stat(abs); err == nil {
		info.MainBytes = fi.Size()
	}
	if fi, err := os.Stat(info.WALPath); err == nil {
		info.WALPresent = true
		info.WALBytes = fi.Size()
	}
	if fi, err := os.Stat(info.SHMPath); err == nil {
		info.SHMPresent = true
		info.SHMBytes = fi.Size()
	}
	if st != nil {
		mode, err := st.JournalMode()
		if err != nil {
			return info, fmt.Errorf("store: inspect snapshot %s: %w", path, err)
		}
		info.JournalMode = mode
	}
	return info, nil
}

// Warning 返回快照的**显式警告**（空串 = 无警告）。
//
// 判定：journal_mode=wal 且 `-wal` **非空** → 存在未 checkpoint 的已提交事务。
// 这种快照对只读方有**少读风险**：只拿到主库文件（或拿不到 sidecar）的读者会
// 读到 checkpoint 之前的状态，而行数可能对得上、内容却是旧版本——静默少读。
// 因此必须显式警告，或由调用方 fail-closed（-strict-snapshot）。
//
// 反过来：`-wal` **缺失或为空** → 已提交事务全部 checkpoint 进主库 → 主库就是
// 最新状态 → **没有**少读风险 → 不告警（健康关闭的库不该被误报）。
func (i SnapshotInfo) Warning() string {
	if !strings.EqualFold(strings.TrimSpace(i.JournalMode), "wal") {
		return ""
	}
	if i.WALBytes <= 0 {
		// WAL 缺失/为空 = 已 checkpoint = 快照完整。
		return ""
	}
	wal := strings.TrimSpace(i.WALPath)
	if wal == "" {
		wal = strings.TrimSpace(i.Path) + "-wal"
	}
	return fmt.Sprintf("快照警告：journal_mode=wal 且 `%s` 非空（%d 字节）—— "+
		"存在未 checkpoint 的已提交事务，本次读取可能**少读**（读到的是 checkpoint 之前的状态）。"+
		"请确认写入进程已 checkpoint，或用 -strict-snapshot 直接阻断。", wal, i.WALBytes)
}

// StrictViolation 返回 fail-closed 用的错误（警告存在时非空）。
func (i SnapshotInfo) StrictViolation() error {
	w := i.Warning()
	if w == "" {
		return nil
	}
	return fmt.Errorf("store: strict snapshot: %s", w)
}
