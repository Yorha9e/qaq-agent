package store

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Yorha9e/qaq-agent/internal/model"
)

// TestOpenReadOnlySidecarBehavior 覆盖 §P1-1：
// OpenReadOnly 的**真实副作用**必须被写清楚并固定下来：
//   - 不创建主库文件（缺失直接报错）；
//   - 不执行迁移；
//   - 但 WAL 模式下 SQLite 可能在**库目录**创建 `-shm`/`-wal` sidecar
//     → 库目录必须可写。
//
// 断言只写「可确定」的部分：主库不被创建/不被改动；sidecar 的出现与否
// 取决于 SQLite 版本与 checkpoint 状态（不断言必须出现），但要记录事实。
func TestOpenReadOnlySidecarBehavior(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "wal.db")
	st, err := Open(path) // Open 走 WAL 模式
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.InsertEntry(mkEntry("e1", "docs/a.md", "S", 0, "内容", "p")); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	mainBefore, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}

	ro, err := OpenReadOnly(path)
	if err != nil {
		t.Fatalf("只读打开 WAL 库必须成功（库目录可写时）：%v", err)
	}
	entries, err := ro.AllEntries()
	if err != nil || len(entries) != 1 {
		t.Fatalf("只读读取失败：len=%d err=%v", len(entries), err)
	}
	if err := ro.Close(); err != nil {
		t.Fatal(err)
	}

	// 主库不得被只读打开改动（不重建、不清空）。
	mainAfter, err := os.Stat(path)
	if err != nil {
		t.Fatalf("只读打开不得删除主库：%v", err)
	}
	if mainAfter.Size() != mainBefore.Size() {
		t.Fatalf("只读打开不得改动主库大小：%d → %d", mainBefore.Size(), mainAfter.Size())
	}
	// sidecar：记录事实（可能出现 -wal/-shm；它们是 sidecar，不是主库）。
	for _, suffix := range []string{"-wal", "-shm"} {
		p := path + suffix
		if _, err := os.Stat(p); err == nil {
			t.Logf("sidecar 存在（预期行为，库目录需可写）：%s", p)
		} else if !os.IsNotExist(err) {
			t.Fatalf("sidecar 状态异常：%v", err)
		}
	}
}

// TestOpenReadOnlyMissingDoesNotCreateMainDB 覆盖 §P1-1：
// 主库缺失时只读打开必须报错，且**不得**创建主库文件。
func TestOpenReadOnlyMissingDoesNotCreateMainDB(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "missing.db")
	st, err := OpenReadOnly(path)
	if err == nil {
		_ = st.Close()
		t.Fatal("只读打开缺失文件必须报错")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("只读打开不得创建主库文件，stat err=%v", err)
	}
}

// TestInspectSnapshotWarningPredicate 覆盖 R-01：告警谓词此前是**反的**
// （WAL 缺失/为空才告警，非空反而静默）。
//
// 正确口径：
//   - journal_mode=wal 且 `-wal` **非空** → 存在未 checkpoint 的已提交事务 →
//     只读方可能**少读** → 必须显式警告 / strict fail-closed；
//   - `-wal` 缺失或为空 → 已 checkpoint → 快照完整 → **不告警**；
//   - 非 WAL 库 → 没有 WAL → 不告警。
func TestInspectSnapshotWarningPredicate(t *testing.T) {
	missing := SnapshotInfo{Path: "x.db", JournalMode: "wal", WALPresent: false, WALBytes: 0}
	if w := missing.Warning(); w != "" {
		t.Fatalf("WAL 缺失 = 已 checkpoint = 快照完整，不得告警：%s", w)
	}
	if err := missing.StrictViolation(); err != nil {
		t.Fatalf("健康快照在 strict 模式下不得报错：%v", err)
	}
	empty := SnapshotInfo{Path: "x.db", JournalMode: "wal", WALPresent: true, WALBytes: 0}
	if w := empty.Warning(); w != "" {
		t.Fatalf("WAL 为空 = 已 checkpoint = 快照完整，不得告警：%s", w)
	}
	if err := empty.StrictViolation(); err != nil {
		t.Fatalf("健康快照在 strict 模式下不得报错：%v", err)
	}
	pending := SnapshotInfo{Path: "x.db", JournalMode: "wal", WALPresent: true, WALBytes: 4096}
	warning := pending.Warning()
	if warning == "" {
		t.Fatal("WAL 非空（存在未 checkpoint 的已提交事务）必须给出显式警告")
	}
	if !strings.Contains(warning, "少读") || !strings.Contains(warning, "-wal") {
		t.Fatalf("警告必须说明少读风险与 sidecar 路径：%s", warning)
	}
	if err := pending.StrictViolation(); err == nil {
		t.Fatal("strict 模式必须 fail-closed")
	}
	// 非 WAL 库不告警（没有 WAL 就没有少读风险）。
	deleteMode := SnapshotInfo{Path: "x.db", JournalMode: "delete"}
	if deleteMode.Warning() != "" {
		t.Fatalf("非 WAL 库不得误报：%s", deleteMode.Warning())
	}
}

// TestInspectSnapshotOnLiveDatabase 覆盖 R-01 的真实库口径：
//   - writer 还开着（WAL 非空，存在未 checkpoint 的已提交事务）→ 告警 + strict 失败；
//   - writer 关闭后（已 checkpoint）→ 不告警 + strict 通过。
func TestInspectSnapshotOnLiveDatabase(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "live.db")
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.InsertEntry(mkEntry("e1", "docs/a.md", "S", 0, "内容", "p")); err != nil {
		_ = st.Close()
		t.Fatal(err)
	}
	live, err := InspectSnapshot(st, path)
	if err != nil {
		_ = st.Close()
		t.Fatal(err)
	}
	if !strings.EqualFold(live.JournalMode, "wal") {
		_ = st.Close()
		t.Skipf("当前 SQLite 未启用 WAL（journal_mode=%s），跳过", live.JournalMode)
	}
	if live.WALBytes == 0 {
		_ = st.Close()
		t.Skip("WAL 为空（已 checkpoint），跳过")
	}
	if live.Warning() == "" {
		_ = st.Close()
		t.Fatal("writer 打开且 WAL 非空时必须告警（可能少读）")
	}
	if err := live.StrictViolation(); err == nil {
		_ = st.Close()
		t.Fatal("strict 模式在 WAL 非空时必须 fail-closed")
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	closed, err := InspectSnapshot(nil, path)
	if err != nil {
		t.Fatal(err)
	}
	if closed.WALBytes > 0 {
		t.Fatalf("关闭后 WAL 应已 checkpoint（字节数=0），实际 %d", closed.WALBytes)
	}
	if w := closed.Warning(); w != "" {
		t.Fatalf("健康关闭的库不得告警：%s", w)
	}
	if err := closed.StrictViolation(); err != nil {
		t.Fatalf("健康关闭的库在 strict 模式下必须通过：%v", err)
	}
}

// TestJournalModeQueryable 覆盖 §P1-2：只读连接能查到 journal_mode（不改模式）。
func TestJournalModeQueryable(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "jm.db")
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	ro, err := OpenReadOnly(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ro.Close() }()
	mode, err := ro.JournalMode()
	if err != nil {
		t.Fatalf("只读连接必须能查 journal_mode：%v", err)
	}
	if mode == "" {
		t.Fatal("journal_mode 不得为空")
	}
	_ = model.StatusActive
}
