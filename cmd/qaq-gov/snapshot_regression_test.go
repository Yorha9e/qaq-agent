package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Yorha9e/qaq-agent/internal/model"
	"github.com/Yorha9e/qaq-agent/internal/store"
)

// ---- R-01: collect-store 的快照告警谓词 ----

// writeCollectStoreLiveDB 造一个「writer 仍开着」的库（WAL 非空 → 未 checkpoint
// 的已提交事务 → 只读方可能少读）。
func writeCollectStoreLiveDB(t *testing.T, path string) *store.Store {
	t.Helper()
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	entry := store.EntryRow{
		ID: "e1", ContentHash: store.ContentHash("project:p", "p", "docs/a.md", "S", 0, "content"),
		Path: "docs/a.md", Section: "S", Text: "content", Scope: "project:p", ProjectID: "p",
		Status: model.StatusActive, SourceType: model.SourceProjectDoc, Version: 1,
	}
	if _, err := st.InsertEntry(entry); err != nil {
		_ = st.Close()
		t.Fatal(err)
	}
	return st
}

// TestCollectStoreDisclosesSnapshotWarningForLiveWriter 覆盖 R-01：
// writer 开着（WAL 非空）→ collect-store 必须披露 snapshot_warning，
// 且 -strict-snapshot 直接阻断（不产出 manifest）。
func TestCollectStoreDisclosesSnapshotWarningForLiveWriter(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "store.db")
	st := writeCollectStoreLiveDB(t, dbPath)
	defer func() { _ = st.Close() }()

	out := filepath.Join(dir, "manifest.jsonl")
	stdout, err := captureGovStdout(t, func() error {
		return cmdCollectStore([]string{"-db", dbPath, "-out", out})
	})
	if err != nil {
		t.Fatal(err)
	}
	var summary map[string]any
	if err := json.Unmarshal([]byte(strings.TrimSpace(stdout)), &summary); err != nil {
		t.Fatalf("collect-store stdout 必须只有一行 JSON: %v (%q)", err, stdout)
	}
	if _, ok := summary["snapshot_warning"]; !ok {
		t.Fatalf("live writer（WAL 非空）时 collect-store 必须披露快照警告: %+v", summary)
	}

	strictOut := filepath.Join(dir, "manifest-strict.jsonl")
	if _, err := captureGovStdout(t, func() error {
		return cmdCollectStore([]string{"-db", dbPath, "-strict-snapshot", "-out", strictOut})
	}); err == nil {
		t.Fatal("-strict-snapshot 必须在 WAL 非空时 fail-closed")
	}
	if _, statErr := os.Stat(strictOut); statErr == nil {
		t.Fatal("strict 模式不得产出 manifest")
	}
}

// TestCollectStoreHealthySnapshotPassesStrict 覆盖 R-01 的健康口径：
// 健康关闭的库（已 checkpoint）→ 不告警，strict 直接通过。
func TestCollectStoreHealthySnapshotPassesStrict(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "store.db")
	writeCollectStoreDB(t, dbPath)

	out := filepath.Join(dir, "manifest.jsonl")
	stdout, err := captureGovStdout(t, func() error {
		return cmdCollectStore([]string{"-db", dbPath, "-strict-snapshot", "-out", out})
	})
	if err != nil {
		t.Fatalf("健康关闭的库在 strict 模式下必须通过: %v", err)
	}
	var summary map[string]any
	if err := json.Unmarshal([]byte(strings.TrimSpace(stdout)), &summary); err != nil {
		t.Fatalf("collect-store stdout 必须只有一行 JSON: %v (%q)", err, stdout)
	}
	if _, ok := summary["snapshot_warning"]; ok {
		t.Fatalf("健康快照不得误报: %+v", summary)
	}
	if !strings.Contains(string(mustReadFile(t, out)), "docs/a.md") {
		t.Fatal("manifest 必须正常产出")
	}
}

func mustReadFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}
