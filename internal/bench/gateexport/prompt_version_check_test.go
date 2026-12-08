package gateexport

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Yorha9e/qaq-agent/internal/bench"
)

// TestPromptVersionMismatchFailsExport 锁定 F3：
// 结果行的 prompt_version 与 run_meta.prompt_version 不一致 → 导出失败
// （fail-closed：run_meta 必须如实声明该臂的生成 prompt 版本）。
func TestPromptVersionMismatchFailsExport(t *testing.T) {
	questions := []bench.Question{testQuestion("q1", "A0", "basic")}
	cases := []struct {
		name       string
		rowVersion string
		meta       string
	}{
		{name: "行版本更新", rowVersion: "gen-v3", meta: "gen-v2"},
		{name: "行版本更旧", rowVersion: "gen-v2", meta: "gen-v3"},
		{name: "基线臂声明成 gen 版本", rowVersion: "none", meta: "gen-v2"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			results := []bench.Result{{QID: "q1", Action: "A0", PromptVersion: tc.rowVersion}}
			meta := testRunMeta()
			meta.PromptVersion = tc.meta
			_, err := Export(results, questions, Options{RunMeta: meta})
			if err == nil {
				t.Fatalf("行 prompt_version=%q 与 run_meta=%q 不一致时必须失败", tc.rowVersion, tc.meta)
			}
			if !strings.Contains(err.Error(), "prompt_version") {
				t.Fatalf("错误信息必须点名 prompt_version: %v", err)
			}
		})
	}
}

// TestPromptVersionMatchAccepted 一致时正常导出，并记账。
func TestPromptVersionMatchAccepted(t *testing.T) {
	questions := []bench.Question{testQuestion("q1", "A0", "basic")}
	results := []bench.Result{{QID: "q1", Action: "A0", PromptVersion: "gen-v2"}}
	report, err := Export(results, questions, Options{RunMeta: testRunMeta()})
	if err != nil {
		t.Fatal(err)
	}
	cr := report.ClassReport
	if cr.PromptVersionRowsChecked != 1 || cr.PromptVersionRowsVersioned != 1 || cr.PromptVersionRowsLegacy != 0 {
		t.Fatalf("prompt_version 记账=%+v", cr)
	}
	if cr.PromptVersionCheck != PromptVersionCheckDisclose {
		t.Fatalf("prompt_version_check=%q, want %q", cr.PromptVersionCheck, PromptVersionCheckDisclose)
	}
}

// TestLegacyArchivePromptVersionDisclosed 锁定 F3 的旧归档口径：
// 行里没有 prompt_version 的旧归档默认（disclose 模式）可导出，但必须**披露**
// （计数 + provenance note），不能静默跳过；strict 模式显式拒绝。
func TestLegacyArchivePromptVersionDisclosed(t *testing.T) {
	questions := []bench.Question{testQuestion("q1", "A0", "basic")}
	results := []bench.Result{{QID: "q1", Action: "A0"}} // 没有 prompt_version 字段

	report, err := Export(results, questions, Options{RunMeta: testRunMeta()})
	if err != nil {
		t.Fatalf("disclose 模式必须接受旧归档: %v", err)
	}
	cr := report.ClassReport
	if cr.PromptVersionRowsLegacy != 1 {
		t.Fatalf("旧归档行数必须被计数: %+v", cr)
	}
	if cr.PromptVersionRowsVersioned != 0 {
		t.Fatalf("旧归档行不得被算作已核对版本: %+v", cr)
	}
	notes := strings.Join(cr.ProvenanceNotes, "\n")
	if !strings.Contains(notes, "prompt_version") {
		t.Fatalf("旧归档必须在 provenance_notes 里披露: %q", notes)
	}

	meta := testRunMeta()
	meta.PromptVersionCheck = PromptVersionCheckStrict
	if _, err := Export(results, questions, Options{RunMeta: meta}); err == nil {
		t.Fatal("strict 模式必须拒绝没有 prompt_version 的旧归档")
	}
}

// TestPromptVersionCheckModeUnknown 非法模式 fail-closed。
func TestPromptVersionCheckModeUnknown(t *testing.T) {
	meta := testRunMeta()
	meta.PromptVersionCheck = "whatever"
	if err := ValidateRunMeta(meta); err == nil {
		t.Fatal("未知的 prompt_version_check 必须被拒绝")
	}
}

// TestPromptVersionCheckViaOptions 模式也可以在 Options 上给（导出策略而非
// provenance 元数据）；生效的模式必须回显在 run_meta 里。
func TestPromptVersionCheckViaOptions(t *testing.T) {
	questions := []bench.Question{testQuestion("q1", "A0", "basic")}
	results := []bench.Result{{QID: "q1", Action: "A0"}} // 旧归档：没有 prompt_version
	if _, err := Export(results, questions, Options{
		RunMeta: testRunMeta(), PromptVersionCheck: PromptVersionCheckStrict,
	}); err == nil {
		t.Fatal("strict 模式必须拒绝没有 prompt_version 的旧归档")
	}
	report, err := Export(results, questions, Options{
		RunMeta: testRunMeta(), PromptVersionCheck: PromptVersionCheckDisclose,
	})
	if err != nil {
		t.Fatal(err)
	}
	if report.RunMeta.PromptVersionCheck != PromptVersionCheckDisclose {
		t.Fatalf("生效模式必须回显: %+v", report.RunMeta)
	}
	if report.ClassReport.PromptVersionRowsLegacy != 1 {
		t.Fatalf("旧归档行数必须披露: %+v", report.ClassReport)
	}
}

// TestExportFilePromptVersionCheck 覆盖文件路径（真实归档）：行版本不一致 → 失败；
// 旧归档 → 披露。
func TestExportFilePromptVersionCheck(t *testing.T) {
	dir := t.TempDir()
	questionsPath := filepath.Join(dir, "questions.jsonl")
	resultsPath := filepath.Join(dir, "results.jsonl")
	writeTestJSONL(t, questionsPath, []any{testQuestion("q1", "A0", "basic")})
	writeTestJSONL(t, resultsPath, []any{map[string]any{
		"qid": "q1", "action": "A0", "prompt_version": "gen-v3",
		"run_id": "run-f3", "run_at": "2026-12-03T10:00:00Z",
	}})
	if _, err := ExportFile(resultsPath, questionsPath, "", RunMeta{
		PromptVersion: "gen-v2", ConfigHash: "cfg",
	}); err == nil {
		t.Fatal("行 prompt_version 与 run_meta 不一致时文件导出必须失败")
	}

	legacyPath := filepath.Join(dir, "legacy.jsonl")
	writeTestJSONL(t, legacyPath, []any{map[string]any{
		"qid": "q1", "action": "A0",
		"run_id": "run-f3", "run_at": "2026-12-03T10:00:00Z",
	}})
	report, err := ExportFile(legacyPath, questionsPath, "", RunMeta{
		PromptVersion: "gen-v2", ConfigHash: "cfg",
	})
	if err != nil {
		t.Fatalf("旧归档必须可导出: %v", err)
	}
	if report.ClassReport.PromptVersionRowsLegacy != 1 {
		t.Fatalf("旧归档行数必须被披露: %+v", report.ClassReport)
	}
	if report.RunMeta.PromptVersionCheck != PromptVersionCheckDisclose {
		t.Fatalf("run_meta 必须记录所用模式: %+v", report.RunMeta)
	}
}

// TestPromptVersionNoneArmExport 基线臂（bare-llm/naive-rag）导出口径：
// 行写 none 时 run_meta 也写 none → 通过。
func TestPromptVersionNoneArmExport(t *testing.T) {
	questions := []bench.Question{testQuestion("q1", "A0", "basic")}
	results := []bench.Result{{QID: "q1", Action: "A0", PromptVersion: "none"}}
	meta := testRunMeta()
	meta.PromptVersion = "none"
	report, err := Export(results, questions, Options{RunMeta: meta})
	if err != nil {
		t.Fatalf("基线臂（none/none）必须可导出: %v", err)
	}
	if report.ClassReport.PromptVersionRowsVersioned != 1 {
		t.Fatalf("prompt_version 记账=%+v", report.ClassReport)
	}
}

// TestPromptVersionDisclosureSurvivesJSONRoundTrip 披露必须真的落到导出文件里
// （不能只存在于内存对象）。
func TestPromptVersionDisclosureSurvivesJSONRoundTrip(t *testing.T) {
	dir := t.TempDir()
	questionsPath := filepath.Join(dir, "questions.jsonl")
	resultsPath := filepath.Join(dir, "results.jsonl")
	writeTestJSONL(t, questionsPath, []any{testQuestion("q1", "A0", "basic")})
	writeTestJSONL(t, resultsPath, []any{map[string]any{
		"qid": "q1", "action": "A0",
		"run_id": "run-f3", "run_at": "2026-12-03T10:00:00Z",
	}})
	out := filepath.Join(dir, "gate.json")
	report, err := ExportFile(resultsPath, questionsPath, "", RunMeta{
		PromptVersion: "gen-v2", ConfigHash: "cfg",
	})
	if err != nil {
		t.Fatal(err)
	}
	data := mustJSON(t, report)
	if err := os.WriteFile(out, data, 0o644); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"prompt_version_rows_legacy":1`) {
		t.Fatalf("导出文件必须披露旧归档行数: %s", raw)
	}
	if !strings.Contains(string(raw), `"prompt_version_check":"disclose"`) {
		t.Fatalf("导出文件必须记录校验模式: %s", raw)
	}
}
