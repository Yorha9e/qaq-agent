package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Yorha9e/qaq-agent/internal/bench"
	"github.com/Yorha9e/qaq-agent/internal/bench/gateexport"
)

// TestCmdExportGateMetricsPromptVersionCheck 锁定 F3 的 CLI 口径：
// 结果行 prompt_version 与 -prompt-version 不一致 → 导出失败；
// 旧归档（行里没有 prompt_version）默认披露，-prompt-version-check strict 显式拒绝。
func TestCmdExportGateMetricsPromptVersionCheck(t *testing.T) {
	dir := t.TempDir()
	questionsPath := filepath.Join(dir, "questions.jsonl")
	q := bench.Question{
		ID: "q1", Type: "basic", Question: "question", ExpectAction: "A0",
		ExpectRefs: []string{"github/doc.md"}, Judging: "machine", ProjectDomain: json.RawMessage(`"github"`),
	}
	writeGateCLIJSONL(t, questionsPath, []any{q})

	// 1) 行版本与声明不一致 → 失败，且不产出文件。
	mismatchPath := filepath.Join(dir, "mismatch.jsonl")
	writeGateCLIJSONL(t, mismatchPath, []any{map[string]any{
		"qid": "q1", "action": "A0", "prompt_version": "gen-v3",
		"run_id": "run-cli", "run_at": "2026-12-03T10:00:00Z",
	}})
	outPath := filepath.Join(dir, "mismatch.metrics.json")
	err := cmdExportGateMetrics([]string{
		"-results", mismatchPath, "-questions", questionsPath,
		"-arm", "baseline-test", "-prompt-version", "gen-v2", "-config-hash", "cfg-hash",
		"-out", outPath,
	})
	if err == nil || !strings.Contains(err.Error(), "prompt_version") {
		t.Fatalf("行版本不一致必须失败: %v", err)
	}
	if _, statErr := os.Stat(outPath); !os.IsNotExist(statErr) {
		t.Fatalf("失败导出不得留下文件: %v", statErr)
	}

	// 2) 旧归档：默认披露（可导出），strict 模式显式拒绝。
	legacyPath := filepath.Join(dir, "legacy.jsonl")
	writeGateCLIJSONL(t, legacyPath, []any{map[string]any{
		"qid": "q1", "action": "A0",
		"run_id": "run-cli", "run_at": "2026-12-03T10:00:00Z",
	}})
	legacyOut := filepath.Join(dir, "legacy.metrics.json")
	if err := cmdExportGateMetrics([]string{
		"-results", legacyPath, "-questions", questionsPath,
		"-arm", "baseline-test", "-prompt-version", "gen-v2", "-config-hash", "cfg-hash",
		"-out", legacyOut,
	}); err != nil {
		t.Fatalf("默认模式必须接受旧归档并披露: %v", err)
	}
	data, err := os.ReadFile(legacyOut)
	if err != nil {
		t.Fatal(err)
	}
	var report gateexport.Report
	if err := json.Unmarshal(data, &report); err != nil {
		t.Fatal(err)
	}
	if report.ClassReport.PromptVersionRowsLegacy != 1 {
		t.Fatalf("旧归档行数必须披露: %+v", report.ClassReport)
	}
	if report.RunMeta.PromptVersionCheck != gateexport.PromptVersionCheckDisclose {
		t.Fatalf("run_meta 必须记录校验模式: %+v", report.RunMeta)
	}

	strictOut := filepath.Join(dir, "legacy-strict.metrics.json")
	err = cmdExportGateMetrics([]string{
		"-results", legacyPath, "-questions", questionsPath,
		"-arm", "baseline-test", "-prompt-version", "gen-v2", "-config-hash", "cfg-hash",
		"-prompt-version-check", gateexport.PromptVersionCheckStrict, "-out", strictOut,
	})
	if err == nil || !strings.Contains(err.Error(), "prompt_version") {
		t.Fatalf("strict 模式必须拒绝旧归档: %v", err)
	}
	if _, statErr := os.Stat(strictOut); !os.IsNotExist(statErr) {
		t.Fatalf("失败导出不得留下文件: %v", statErr)
	}
}
