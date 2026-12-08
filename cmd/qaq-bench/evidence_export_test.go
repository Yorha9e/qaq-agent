package main

import (
	"bufio"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Yorha9e/qaq-agent/internal/bench"
)

func writeEvidenceExportFixture(t *testing.T, dir string, refs []string) (resultsPath, questionsPath, dbPath string) {
	t.Helper()
	resultsPath = filepath.Join(dir, "results.jsonl")
	questionsPath = filepath.Join(dir, "questions.jsonl")
	dbPath = filepath.Join(dir, "bench.db")
	result := bench.Result{QID: "q1", Baseline: bench.BaselineEnhanced, EvidenceRefs: refs}
	data, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(resultsPath, append(data, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
	question := bench.Question{ID: "q1", Question: "问题", GoldAnswer: "标准答案", AnswerFacts: []string{"要点"}}
	data, err = json.Marshal(question)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(questionsPath, append(data, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE entries(id TEXT PRIMARY KEY, path TEXT, section TEXT, block_idx INTEGER, text TEXT, status TEXT, version INTEGER)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO entries VALUES('e1','docs/a.md','章节',0,'完整证据文本','active',1)`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	return resultsPath, questionsPath, dbPath
}

func TestCmdEvidenceExport(t *testing.T) {
	dir := t.TempDir()
	resultsPath, questionsPath, dbPath := writeEvidenceExportFixture(t, dir, []string{"docs/a.md#章节~0"})
	outBase := filepath.Join(dir, "out", "modeA")
	if err := cmdEvidenceExport([]string{"-results", resultsPath, "-questions", questionsPath, "-db", dbPath, "-out", outBase}); err != nil {
		t.Fatal(err)
	}
	rows, err := bench.LoadEvidenceSidecar(outBase + ".evidence.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	if len(rows["q1"]) != 1 || rows["q1"][0].Text != "完整证据文本" {
		t.Fatalf("sidecar rows=%+v", rows)
	}
	manifest, err := bench.LoadEvidenceManifest(outBase + ".evidence-manifest.json")
	if err != nil {
		t.Fatal(err)
	}
	if manifest.Rows != 1 || manifest.Docs != 1 || manifest.Missing != 0 {
		t.Fatalf("manifest counts=%+v", manifest)
	}
	if !filepath.IsAbs(manifest.ResultsPath) || !filepath.IsAbs(manifest.QuestionsPath) || !filepath.IsAbs(manifest.DBPath) {
		t.Fatalf("manifest paths must be absolute: %+v", manifest)
	}
	if err := bench.VerifyEvidenceManifest(manifest, resultsPath, questionsPath, dbPath); err != nil {
		t.Fatal(err)
	}
	if err := bench.VerifyEvidenceSidecarHash(manifest, outBase+".evidence.jsonl"); err != nil {
		t.Fatal(err)
	}
	if err := cmdEvidenceExport([]string{"-results", resultsPath, "-questions", questionsPath, "-db", dbPath, "-out", outBase}); err == nil || !strings.Contains(err.Error(), "refusing to overwrite") {
		t.Fatalf("second export should refuse overwrite, got %v", err)
	}
}

func TestCmdEvidenceExportMissingEntryFailsClosed(t *testing.T) {
	dir := t.TempDir()
	resultsPath, questionsPath, dbPath := writeEvidenceExportFixture(t, dir, []string{"docs/missing.md#章节~0"})
	outBase := filepath.Join(dir, "missing")
	err := cmdEvidenceExport([]string{"-results", resultsPath, "-questions", questionsPath, "-db", dbPath, "-out", outBase})
	if !errors.Is(err, bench.ErrEvidenceEntryMissing) {
		t.Fatalf("error=%v want ErrEvidenceEntryMissing", err)
	}
	if _, err := os.Stat(outBase + ".evidence.jsonl"); !os.IsNotExist(err) {
		t.Fatalf("failed export must not leave sidecar, stat err=%v", err)
	}
}

func TestCmdEvidenceExportRejectsUnknownQID(t *testing.T) {
	dir := t.TempDir()
	resultsPath, questionsPath, dbPath := writeEvidenceExportFixture(t, dir, []string{"docs/a.md#章节~0"})
	f, err := os.OpenFile(resultsPath, os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	w := bufio.NewWriter(f)
	if err := json.NewEncoder(w).Encode(bench.Result{QID: "unknown", EvidenceRefs: []string{"docs/a.md#章节~0"}}); err != nil {
		t.Fatal(err)
	}
	if err := w.Flush(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	outBase := filepath.Join(dir, "bad-qid")
	if err := cmdEvidenceExport([]string{"-results", resultsPath, "-questions", questionsPath, "-db", dbPath, "-out", outBase}); err == nil || !strings.Contains(err.Error(), "missing from questions") {
		t.Fatalf("expected qid validation error, got %v", err)
	}
}

func TestCmdEvidenceExportRejectsConflictingRefsForQID(t *testing.T) {
	dir := t.TempDir()
	resultsPath, questionsPath, dbPath := writeEvidenceExportFixture(t, dir, []string{"docs/a.md#章节~0"})
	f, err := os.OpenFile(resultsPath, os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	w := bufio.NewWriter(f)
	if err := json.NewEncoder(w).Encode(bench.Result{QID: "q1", Baseline: bench.BaselineBare}); err != nil {
		t.Fatal(err)
	}
	if err := w.Flush(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	outBase := filepath.Join(dir, "conflicting")
	err = cmdEvidenceExport([]string{"-results", resultsPath, "-questions", questionsPath, "-db", dbPath, "-out", outBase})
	if err == nil || !strings.Contains(err.Error(), "conflicting evidence_refs") {
		t.Fatalf("expected conflicting evidence_refs error, got %v", err)
	}
}

func TestCmdEvidenceExportManifestIsCWDIndependent(t *testing.T) {
	dir := t.TempDir()
	_, _, _ = writeEvidenceExportFixture(t, dir, []string{"docs/a.md#章节~0"})
	outBase := filepath.Join(dir, "out", "modeA")
	t.Chdir(dir)
	if err := cmdEvidenceExport([]string{"-results", "results.jsonl", "-questions", "questions.jsonl", "-db", "bench.db", "-out", outBase}); err != nil {
		t.Fatal(err)
	}
	manifest, err := bench.LoadEvidenceManifest(outBase + ".evidence-manifest.json")
	if err != nil {
		t.Fatal(err)
	}
	if !filepath.IsAbs(manifest.ResultsPath) || !filepath.IsAbs(manifest.QuestionsPath) || !filepath.IsAbs(manifest.DBPath) {
		t.Fatalf("relative inputs must be stored as absolute manifest paths: %+v", manifest)
	}
	t.Chdir(t.TempDir())
	if err := bench.VerifyEvidenceManifest(manifest, manifest.ResultsPath, manifest.QuestionsPath, manifest.DBPath); err != nil {
		t.Fatalf("manifest verification must not depend on export CWD: %v", err)
	}
	if err := bench.VerifyEvidenceSidecarHash(manifest, outBase+".evidence.jsonl"); err != nil {
		t.Fatalf("sidecar verification must not depend on export CWD: %v", err)
	}
}
