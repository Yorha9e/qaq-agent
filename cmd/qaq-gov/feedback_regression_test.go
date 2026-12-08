package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	fb "github.com/Yorha9e/qaq-agent/internal/feedback"
	"github.com/Yorha9e/qaq-agent/internal/store"
)

// ---- P2-09: CLI 必须检查 [beta] feedback_shadow（与 server 一致 fail-closed） ----

func TestFeedbackCLIGateFailsClosedWhenShadowDisabled(t *testing.T) {
	dbPath, scope := seedFeedbackCLIDB(t)
	dir := t.TempDir()
	baselinePath := filepath.Join(dir, "baseline.json")
	candidatePath := filepath.Join(dir, "candidate.json")
	writeFeedbackCLIMetrics(t, baselinePath, feedbackCLIMetrics())
	writeFeedbackCLIMetrics(t, candidatePath, feedbackCLIMetrics())
	disabledConfig := writeFeedbackCLIConfig(t, false)

	gateArgs := []string{"-db", dbPath, "-baseline", baselinePath, "-candidate", candidatePath,
		"-scope", scope, "-state-version", "2", "-actor", "alice", "-config", disabledConfig,
		"-out", filepath.Join(dir, "gate.json")}
	if _, err := captureGovStdout(t, func() error { return cmdFeedbackGate(gateArgs) }); err == nil {
		t.Fatal("feedback-gate must refuse when [beta].feedback_shadow=false")
	}
	// 不得写链。
	st, err := store.OpenReadOnly(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := st.LoadEvents()
	_ = st.Close()
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		if strings.Contains(row.Payload, `"op":"feedback_regression"`) {
			t.Fatalf("refused gate must not append an event: %s", row.Payload)
		}
	}

	rollbackArgs := []string{"-db", dbPath, "-scope", scope, "-to-version", "1", "-actor", "alice",
		"-config", disabledConfig, "-out", filepath.Join(dir, "rollback.json")}
	if _, err := captureGovStdout(t, func() error { return cmdFeedbackRollback(rollbackArgs) }); err == nil {
		t.Fatal("feedback-rollback must refuse when [beta].feedback_shadow=false")
	}
}

func TestFeedbackCLIGateOperatorOverrideWhenShadowDisabled(t *testing.T) {
	dbPath, scope := seedFeedbackCLIDB(t)
	dir := t.TempDir()
	baselinePath := filepath.Join(dir, "baseline.json")
	candidatePath := filepath.Join(dir, "candidate.json")
	writeFeedbackCLIMetrics(t, baselinePath, feedbackCLIMetrics())
	writeFeedbackCLIMetrics(t, candidatePath, feedbackCLIMetrics())
	disabledConfig := writeFeedbackCLIConfig(t, false)
	out := filepath.Join(dir, "gate.json")

	gateArgs := []string{"-db", dbPath, "-baseline", baselinePath, "-candidate", candidatePath,
		"-scope", scope, "-state-version", "2", "-actor", "alice", "-config", disabledConfig,
		"-allow-shadow-disabled", "-out", out}
	if _, err := captureGovStdout(t, func() error { return cmdFeedbackGate(gateArgs) }); err != nil {
		t.Fatalf("explicit operator override must be allowed: %v", err)
	}
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	var report feedbackGateReport
	if err := json.Unmarshal(data, &report); err != nil {
		t.Fatal(err)
	}
	if !report.ShadowOverride {
		t.Fatalf("operator override must be disclosed in the report: %+v", report)
	}
	if report.ShadowEnabled {
		t.Fatalf("shadow must not be reported as enabled: %+v", report)
	}
}

func TestFeedbackCLIGateFailsClosedWithoutConfig(t *testing.T) {
	dbPath, scope := seedFeedbackCLIDB(t)
	dir := t.TempDir()
	baselinePath := filepath.Join(dir, "baseline.json")
	candidatePath := filepath.Join(dir, "candidate.json")
	writeFeedbackCLIMetrics(t, baselinePath, feedbackCLIMetrics())
	writeFeedbackCLIMetrics(t, candidatePath, feedbackCLIMetrics())

	// -config 指向不存在的文件 → 无法确认 shadow 状态 → fail-closed。
	gateArgs := []string{"-db", dbPath, "-baseline", baselinePath, "-candidate", candidatePath,
		"-scope", scope, "-state-version", "2", "-actor", "alice",
		"-config", filepath.Join(dir, "missing-config.toml"), "-out", filepath.Join(dir, "gate.json")}
	if _, err := captureGovStdout(t, func() error { return cmdFeedbackGate(gateArgs) }); err == nil {
		t.Fatal("feedback-gate must fail closed when the shadow state cannot be verified")
	}
}

// ---- P2-11 / R-01: replay 必须披露 WAL 快照风险（谓词已修正） ----

// TestFeedbackCLIReplaySnapshotWarningOnLiveWriter 覆盖 R-01：
// writer 还开着（WAL 非空 = 存在未 checkpoint 的已提交事务）→ 只读方可能**少读**
// → 必须显式披露 snapshot_warning。
func TestFeedbackCLIReplaySnapshotWarningOnLiveWriter(t *testing.T) {
	dbPath, scope, st := seedFeedbackCLIDBOpen(t)
	defer func() { _ = st.Close() }()
	dir := t.TempDir()
	out := filepath.Join(dir, "replay.json")
	stdout, err := captureGovStdout(t, func() error {
		return cmdFeedbackReplay([]string{"-db", dbPath, "-scope", scope, "-out", out})
	})
	if err != nil {
		t.Fatal(err)
	}
	var summary map[string]any
	if err := json.Unmarshal([]byte(strings.TrimSpace(stdout)), &summary); err != nil {
		t.Fatalf("replay stdout must be one JSON line: %v (%q)", err, stdout)
	}
	if _, ok := summary["snapshot_warning"]; !ok {
		t.Fatalf("live writer（WAL 非空）时 replay 必须披露快照警告：%+v", summary)
	}
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	var report feedbackReplayReport
	if err := json.Unmarshal(data, &report); err != nil {
		t.Fatal(err)
	}
	if report.SnapshotWarning == "" {
		t.Fatal("replay report must carry the snapshot warning")
	}
	if !report.ChainVerified {
		t.Fatal("replay must verify the chain")
	}
}

// TestFeedbackCLIReplayHealthySnapshotHasNoWarning 覆盖 R-01 的健康口径：
// 健康关闭的库（WAL 已 checkpoint）→ **不告警**，strict 直接通过。
func TestFeedbackCLIReplayHealthySnapshotHasNoWarning(t *testing.T) {
	dbPath, scope := seedFeedbackCLIDB(t)
	dir := t.TempDir()
	out := filepath.Join(dir, "replay.json")
	stdout, err := captureGovStdout(t, func() error {
		return cmdFeedbackReplay([]string{"-db", dbPath, "-scope", scope, "-strict-snapshot", "-out", out})
	})
	if err != nil {
		t.Fatalf("健康关闭的库在 strict 模式下必须通过：%v", err)
	}
	var summary map[string]any
	if err := json.Unmarshal([]byte(strings.TrimSpace(stdout)), &summary); err != nil {
		t.Fatalf("replay stdout must be one JSON line: %v (%q)", err, stdout)
	}
	if _, ok := summary["snapshot_warning"]; ok {
		t.Fatalf("健康快照不得误报：%+v", summary)
	}
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	var report feedbackReplayReport
	if err := json.Unmarshal(data, &report); err != nil {
		t.Fatal(err)
	}
	if report.SnapshotWarning != "" {
		t.Fatalf("健康快照不得带警告：%s", report.SnapshotWarning)
	}
}

func TestFeedbackCLIReplayStrictSnapshotFailsClosed(t *testing.T) {
	dbPath, scope, st := seedFeedbackCLIDBOpen(t)
	defer func() { _ = st.Close() }()
	dir := t.TempDir()
	out := filepath.Join(dir, "replay.json")
	_, err := captureGovStdout(t, func() error {
		return cmdFeedbackReplay([]string{"-db", dbPath, "-scope", scope, "-strict-snapshot", "-out", out})
	})
	if err == nil {
		t.Fatal("-strict-snapshot must fail closed when the snapshot may be incomplete")
	}
	if !strings.Contains(err.Error(), "strict snapshot") {
		t.Fatalf("unexpected strict snapshot error: %v", err)
	}
	if _, statErr := os.Stat(out); statErr == nil {
		t.Fatal("strict snapshot must not produce a report")
	}
}

// ---- P2-12: replay 报告必须输出 fail_closed / mismatches ----

func TestFeedbackCLIReplayReportsMismatches(t *testing.T) {
	dbPath, scope := seedFeedbackCLIDB(t)
	// 篡改请求时记录的 state hash → 重投影无法复现 → fail-closed + mismatch 明细。
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := st.LoadEvents()
	if err != nil {
		t.Fatal(err)
	}
	tampered := strings.Replace(rows[0].Payload, `"type":"up"`, `"type":"up","state_hash":"`+strings.Repeat("a", 64)+`"`, 1)
	if tampered == rows[0].Payload {
		_ = st.Close()
		t.Fatal("failed to tamper the recorded event")
	}
	if _, err := st.AppendEvent("alice", tampered); err != nil {
		_ = st.Close()
		t.Fatal(err)
	}
	_ = st.Close()

	dir := t.TempDir()
	out := filepath.Join(dir, "replay.json")
	_, replayErr := captureGovStdout(t, func() error {
		return cmdFeedbackReplay([]string{"-db", dbPath, "-scope", scope, "-out", out})
	})
	if replayErr == nil {
		t.Fatal("a replay that cannot reproduce the request-time state must fail closed")
	}
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatalf("the report must still be produced: %v", err)
	}
	var report feedbackReplayReport
	if err := json.Unmarshal(data, &report); err != nil {
		t.Fatal(err)
	}
	if !report.FailClosed {
		t.Fatalf("report must be marked fail closed: %+v", report)
	}
	if len(report.Mismatches) == 0 {
		t.Fatalf("report must list the mismatches: %+v", report)
	}
	if report.Mismatches[0].Code != fb.ReasonStateHashMismatch {
		t.Fatalf("unexpected mismatch code: %+v", report.Mismatches[0])
	}
}
