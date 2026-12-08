package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	fb "github.com/Yorha9e/qaq-agent/internal/feedback"
)

func feedbackBenchFixturePath() string {
	return filepath.Join("..", "..", "bench-supplement", "feedback-scenarios", "scenarios.jsonl")
}

func feedbackBenchV2FixturePath() string {
	return filepath.Join("..", "..", "bench-supplement", "feedback-scenarios", "scenarios-v2.jsonl")
}

func feedbackBenchV3FixturePath() string {
	return filepath.Join("..", "..", "bench-supplement", "feedback-scenarios", "scenarios-v3.jsonl")
}

// TestFeedbackBenchCLIDefaultPaths 覆盖复审 R5：默认场景集必须升级到当前版本
// （v3），默认输出必须落在**新目录**，且绝不覆盖已发布的 v1/v2 结果。
func TestFeedbackBenchCLIDefaultPaths(t *testing.T) {
	// 1) 默认场景集升级到 scenarios-v3.jsonl。
	if !strings.HasSuffix(filepath.ToSlash(FeedbackBenchDefaultScenarios), "feedback-scenarios/scenarios-v3.jsonl") {
		t.Fatalf("the default scenario set must be scenarios-v3.jsonl, got %q", FeedbackBenchDefaultScenarios)
	}
	if strings.Contains(FeedbackBenchDefaultScenarios, "scenarios-v2.jsonl") {
		t.Fatalf("the default scenario set must not stay on the published v2 set: %q", FeedbackBenchDefaultScenarios)
	}

	// 2) 默认输出落在新目录，且不落在任何已发布目录里。
	if !strings.Contains(filepath.ToSlash(FeedbackBenchDefaultOutDir), "scenarios-v3") {
		t.Fatalf("the default output directory must be the new v3 directory, got %q", FeedbackBenchDefaultOutDir)
	}
	if dir := feedbackBenchPublishedDir(FeedbackBenchDefaultOut); dir != "" {
		t.Fatalf("the default output must not write into the published directory %q", dir)
	}
	if dir := feedbackBenchPublishedDir(FeedbackBenchDefaultOutDir); dir != "" {
		t.Fatalf("the default output directory must not be a published directory: %q", dir)
	}
	if !strings.HasPrefix(filepath.ToSlash(FeedbackBenchDefaultOut), filepath.ToSlash(FeedbackBenchDefaultOutDir)+"/") {
		t.Fatalf("the default report must live in the default directory: %q vs %q", FeedbackBenchDefaultOut, FeedbackBenchDefaultOutDir)
	}

	// 3) 默认场景集必须存在且逐条通过。
	scenarios, err := fb.LoadScenariosJSONL(feedbackBenchV3FixturePath())
	if err != nil {
		t.Fatalf("the default scenario set must load: %v", err)
	}
	report := fb.RunScenarios(scenarios)
	if report.Failed != 0 || report.Passed != report.ScenarioCount {
		t.Fatalf("the default scenario set must pass: %+v", report)
	}

	// 4) 不带 -scenarios 时 CLI 使用默认场景集（输出写到临时目录，不碰已发布结果）。
	t.Chdir(filepath.Join("..", ".."))
	out := filepath.Join(t.TempDir(), "feedback-bench.json")
	summary, err := captureGovStdout(t, func() error {
		return cmdFeedbackBench([]string{"-out", out, "-generated-at", "2026-12-02T00:00:00Z"})
	})
	if err != nil {
		t.Fatalf("cmdFeedbackBench with the default scenario set: %v", err)
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(strings.TrimSpace(summary)), &parsed); err != nil {
		t.Fatalf("summary JSON: %v (%q)", err, summary)
	}
	if parsed["scenarios"] != FeedbackBenchDefaultScenarios {
		t.Fatalf("the CLI must use the default scenario set, got %v", parsed["scenarios"])
	}
	if parsed["scenario_count"] != float64(report.ScenarioCount) {
		t.Fatalf("the CLI must run the default scenario set: %+v", parsed)
	}
	if _, err := os.Stat(out); err != nil {
		t.Fatalf("the default run must write its report: %v", err)
	}
}

// TestFeedbackBenchCLIRefusesToOverwritePublishedResults 覆盖复审 R5：已发布的
// v1/v2 结果不可被覆盖。
func TestFeedbackBenchCLIRefusesToOverwritePublishedResults(t *testing.T) {
	// Hard-code the published paths: iterating the implementation constant would
	// let an empty/shrunk constant silently disable the guard while tests pass.
	publishedDirs := []string{
		"bench-results/feedback-shadow-regression/scenarios",
		"bench-results/feedback-shadow-regression/scenarios-v2",
	}
	for _, published := range publishedDirs {
		target := filepath.Join(published, "feedback-bench.json")
		existing := filepath.Join("..", "..", target)
		before, statErr := os.Stat(existing)
		if statErr != nil {
			t.Fatalf("the published artifact %s must exist: %v", existing, statErr)
		}
		err := cmdFeedbackBench([]string{
			"-scenarios", feedbackBenchV3FixturePath(), "-out", target,
			"-generated-at", "2026-12-02T00:00:00Z",
		})
		if err == nil || !strings.Contains(err.Error(), "refusing to overwrite the published results") {
			t.Fatalf("writing into %s must be refused, got %v", published, err)
		}
		after, statErr := os.Stat(existing)
		if statErr != nil {
			t.Fatalf("the published artifact must stay in place: %v", statErr)
		}
		if !after.ModTime().Equal(before.ModTime()) || after.Size() != before.Size() {
			t.Fatalf("the refused run must not touch the published artifact %s", existing)
		}
	}
	// Windows paths are case-insensitive: a case-variant must not bypass the guard.
	caseTarget := "bench-results/Feedback-Shadow-Regression/Scenarios/feedback-bench.json"
	if err := cmdFeedbackBench([]string{
		"-scenarios", feedbackBenchV3FixturePath(), "-out", caseTarget,
		"-generated-at", "2026-12-02T00:00:00Z",
	}); err == nil || !strings.Contains(err.Error(), "refusing to overwrite the published results") {
		t.Fatalf("case-variant published path must be refused, got %v", err)
	}
	// Absolute-path aliases must be normalized to the same published directory.
	absTarget, err := filepath.Abs(filepath.Join("..", "..", publishedDirs[0], "feedback-bench.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := cmdFeedbackBench([]string{
		"-scenarios", feedbackBenchV3FixturePath(), "-out", absTarget,
		"-generated-at", "2026-12-02T00:00:00Z",
	}); err == nil || !strings.Contains(err.Error(), "refusing to overwrite the published results") {
		t.Fatalf("absolute published path must be refused, got %v", err)
	}
	// The Markdown guard must be independently reachable when JSON is safe.
	safeOut := filepath.Join(t.TempDir(), "feedback-bench.json")
	publishedMD, err := filepath.Abs(filepath.Join("..", "..", publishedDirs[0], "feedback-bench.md"))
	if err != nil {
		t.Fatal(err)
	}
	if err := cmdFeedbackBench([]string{
		"-scenarios", feedbackBenchV3FixturePath(), "-out", safeOut, "-out-md", publishedMD,
		"-generated-at", "2026-12-02T00:00:00Z",
	}); err == nil || !strings.Contains(err.Error(), "refusing to overwrite the published results") {
		t.Fatalf("published Markdown path must be refused, got %v", err)
	}
	if _, err := os.Stat(safeOut); !os.IsNotExist(err) {
		t.Fatalf("refused Markdown guard must not leave a partial JSON artifact: %v", err)
	}
	// The JSON guard must also be independently reachable when Markdown is safe.
	safeMD := filepath.Join(t.TempDir(), "feedback-bench.md")
	if err := cmdFeedbackBench([]string{
		"-scenarios", feedbackBenchV3FixturePath(), "-out", absTarget, "-out-md", safeMD,
		"-generated-at", "2026-12-02T00:00:00Z",
	}); err == nil || !strings.Contains(err.Error(), "refusing to overwrite the published results") {
		t.Fatalf("published JSON path must be refused, got %v", err)
	}
	if _, err := os.Stat(safeMD); !os.IsNotExist(err) {
		t.Fatalf("refused JSON guard must not leave a partial Markdown artifact: %v", err)
	}
	// 已发布的 v1/v2 产物必须还在。
	for _, artifact := range []string{
		filepath.Join("..", "..", "bench-results", "feedback-shadow-regression", "scenarios", "feedback-bench.json"),
		filepath.Join("..", "..", "bench-results", "feedback-shadow-regression", "scenarios-v2", "feedback-bench.json"),
	} {
		if _, err := os.Stat(artifact); err != nil {
			t.Fatalf("the published artifact %s must stay in place: %v", artifact, err)
		}
	}
	// Launching from outside the repository must not bypass the guard.
	absScenarios, err := filepath.Abs(feedbackBenchV3FixturePath())
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(t.TempDir())
	if err := cmdFeedbackBench([]string{
		"-scenarios", absScenarios, "-out", absTarget,
		"-generated-at", "2026-12-02T00:00:00Z",
	}); err == nil || !strings.Contains(err.Error(), "refusing to overwrite the published results") {
		t.Fatalf("outside-repo CWD must not bypass the published guard, got %v", err)
	}
}

func TestFeedbackBenchCLIEndToEnd(t *testing.T) {
	dir := t.TempDir()
	out := filepath.Join(dir, "feedback-bench.json")
	stdout, err := captureGovStdout(t, func() error {
		return cmdFeedbackBench([]string{
			"-scenarios", feedbackBenchFixturePath(), "-out", out,
			"-generated-at", "2026-12-02T00:00:00Z",
		})
	})
	if err != nil {
		t.Fatalf("cmdFeedbackBench: %v", err)
	}
	if strings.Count(strings.TrimSpace(stdout), "\n") != 0 {
		t.Fatalf("stdout must be one JSON line: %q", stdout)
	}
	var summary map[string]any
	if err := json.Unmarshal([]byte(strings.TrimSpace(stdout)), &summary); err != nil {
		t.Fatalf("summary JSON: %v (%q)", err, stdout)
	}
	if summary["cmd"] != "feedback-bench" || summary["scenario_count"] != float64(16) || summary["passed"] != float64(16) || summary["failed"] != float64(0) {
		t.Fatalf("unexpected summary: %+v", summary)
	}
	if summary["applied_to_runtime"] != false || summary["synthetic"] != true {
		t.Fatalf("boundary missing from summary: %+v", summary)
	}
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	var report fb.BenchmarkReport
	if err := json.Unmarshal(data, &report); err != nil {
		t.Fatal(err)
	}
	if report.SchemaVersion != fb.ScenarioReportSchemaVersion || report.GeneratedAt != "2026-12-02T00:00:00Z" {
		t.Fatalf("report metadata: %+v", report)
	}
	if report.ScenarioCount != 16 || report.Passed != 16 || report.Failed != 0 || report.AppliedToRuntime {
		t.Fatalf("report summary: %+v", report)
	}
	mdPath := strings.TrimSuffix(out, ".json") + ".md"
	md, err := os.ReadFile(mdPath)
	if err != nil {
		t.Fatalf("Markdown report: %v", err)
	}
	if !strings.Contains(string(md), "# Feedback Shadow Scenario Benchmark") || !strings.Contains(string(md), "applied_to_runtime: `false`") {
		t.Fatalf("Markdown report missing contract evidence: %s", md)
	}
}

func TestFeedbackBenchCLIDeterministicExceptGeneratedAt(t *testing.T) {
	dir := t.TempDir()
	run := func(name, timestamp string) (fb.BenchmarkReport, string) {
		t.Helper()
		out := filepath.Join(dir, name+".json")
		if _, err := captureGovStdout(t, func() error {
			return cmdFeedbackBench([]string{"-scenarios", feedbackBenchFixturePath(), "-out", out, "-generated-at", timestamp})
		}); err != nil {
			t.Fatalf("run %s: %v", name, err)
		}
		data, err := os.ReadFile(out)
		if err != nil {
			t.Fatal(err)
		}
		var report fb.BenchmarkReport
		if err := json.Unmarshal(data, &report); err != nil {
			t.Fatal(err)
		}
		md, err := os.ReadFile(strings.TrimSuffix(out, ".json") + ".md")
		if err != nil {
			t.Fatal(err)
		}
		return report, string(md)
	}
	left, leftMD := run("run-1", "2026-12-02T00:00:00Z")
	right, rightMD := run("run-2", "2026-12-02T00:00:01Z")
	if left.GeneratedAt == right.GeneratedAt {
		t.Fatal("test timestamps must differ")
	}
	left.GeneratedAt, right.GeneratedAt = "", ""
	if !reflect.DeepEqual(left, right) {
		t.Fatal("JSON reports differ beyond generated_at")
	}
	stripGeneratedAt := func(value string) string {
		lines := strings.Split(value, "\n")
		out := make([]string, 0, len(lines))
		for _, line := range lines {
			if !strings.HasPrefix(line, "- generated_at:") {
				out = append(out, line)
			}
		}
		return strings.Join(out, "\n")
	}
	if stripGeneratedAt(leftMD) != stripGeneratedAt(rightMD) {
		t.Fatal("Markdown reports differ beyond generated_at")
	}
}

// TestFeedbackBenchCLIV2Fixture 覆盖 v2 场景集（code-critic 修复后的 benchmark）：
// 36 条场景必须全绿，且两次运行除 generated_at 外逐字一致。
func TestFeedbackBenchCLIV2Fixture(t *testing.T) {
	dir := t.TempDir()
	run := func(name, timestamp string) (fb.BenchmarkReport, string) {
		t.Helper()
		out := filepath.Join(dir, name+".json")
		if _, err := captureGovStdout(t, func() error {
			return cmdFeedbackBench([]string{"-scenarios", feedbackBenchV2FixturePath(), "-out", out, "-generated-at", timestamp})
		}); err != nil {
			t.Fatalf("run %s: %v", name, err)
		}
		data, err := os.ReadFile(out)
		if err != nil {
			t.Fatal(err)
		}
		var report fb.BenchmarkReport
		if err := json.Unmarshal(data, &report); err != nil {
			t.Fatal(err)
		}
		md, err := os.ReadFile(strings.TrimSuffix(out, ".json") + ".md")
		if err != nil {
			t.Fatal(err)
		}
		return report, string(md)
	}
	left, leftMD := run("run-1", "2026-12-02T00:00:00Z")
	right, rightMD := run("run-2", "2026-12-02T00:00:01Z")
	if left.ScenarioCount != 36 || left.Passed != 36 || left.Failed != 0 {
		t.Fatalf("v2 fixture must pass every scenario: %+v", left)
	}
	if !left.Synthetic || left.AppliedToRuntime {
		t.Fatalf("v2 boundary declaration broken: %+v", left)
	}
	left.GeneratedAt, right.GeneratedAt = "", ""
	if !reflect.DeepEqual(left, right) {
		t.Fatal("JSON reports differ beyond generated_at")
	}
	stripGeneratedAt := func(value string) string {
		lines := strings.Split(value, "\n")
		out := make([]string, 0, len(lines))
		for _, line := range lines {
			if !strings.HasPrefix(line, "- generated_at:") {
				out = append(out, line)
			}
		}
		return strings.Join(out, "\n")
	}
	if stripGeneratedAt(leftMD) != stripGeneratedAt(rightMD) {
		t.Fatal("Markdown reports differ beyond generated_at")
	}
}

func TestFeedbackBenchCLIReportsScenarioFailure(t *testing.T) {
	scenarios, err := fb.LoadScenariosJSONL(feedbackBenchFixturePath())
	if err != nil {
		t.Fatal(err)
	}
	state := scenarios[0].ExpectFinal.States["project:proj-alpha"]
	ref := state.Refs["docs/up.md#S~0"]
	ref.Reputation = 6
	state.Refs["docs/up.md#S~0"] = ref
	scenarios[0].ExpectFinal.States["project:proj-alpha"] = state
	row, err := json.Marshal(scenarios[0])
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	scenarioPath := filepath.Join(dir, "scenarios.jsonl")
	if err := os.WriteFile(scenarioPath, append(row, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, "feedback-bench.json")
	_, runErr := captureGovStdout(t, func() error {
		return cmdFeedbackBench([]string{"-scenarios", scenarioPath, "-out", out, "-generated-at", "2026-12-02T00:00:00Z"})
	})
	if runErr == nil || !strings.Contains(runErr.Error(), "1 scenario(s) failed") {
		t.Fatalf("expected scenario failure exit, got %v", runErr)
	}
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatalf("failure report must still be written: %v", err)
	}
	var report fb.BenchmarkReport
	if err := json.Unmarshal(data, &report); err != nil {
		t.Fatal(err)
	}
	if report.Failed != 1 || report.Passed != 0 || report.Scenarios[0].Pass {
		t.Fatalf("failure report wrong: %+v", report)
	}
}

func TestFeedbackBenchCLIRejectsInvalidGeneratedAt(t *testing.T) {
	out := filepath.Join(t.TempDir(), "feedback-bench.json")
	err := cmdFeedbackBench([]string{"-scenarios", feedbackBenchFixturePath(), "-out", out, "-generated-at", "not-a-time"})
	if err == nil || !strings.Contains(err.Error(), "invalid -generated-at") {
		t.Fatalf("expected timestamp validation error, got %v", err)
	}
	if _, statErr := os.Stat(out); !os.IsNotExist(statErr) {
		t.Fatalf("invalid request must not write a report: %v", statErr)
	}
}
