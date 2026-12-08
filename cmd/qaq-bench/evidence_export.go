package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/Yorha9e/qaq-agent/internal/bench"
)

// cmdEvidenceExport 从归档结果的 evidence_refs 导出 judge-v3 使用的完整证据 sidecar。
// 输出只新建不覆盖；任一 SourceRef 在 SQLite 中缺失时整次导出失败。
func cmdEvidenceExport(args []string) error {
	fs := flag.NewFlagSet("evidence-export", flag.ContinueOnError)
	var (
		resultsPath   = fs.String("results", "", "归档结果 JSONL")
		questionsPath = fs.String("questions", "", "题集 JSONL")
		dbPath        = fs.String("db", "", "证据 SQLite（只读）")
		outBase       = fs.String("out", "", "输出基名；生成 <out>.evidence.jsonl 与 <out>.evidence-manifest.json")
	)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return fmt.Errorf("evidence-export: unexpected positional arguments: %s", strings.Join(fs.Args(), " "))
	}
	for name, value := range map[string]string{
		"results": *resultsPath, "questions": *questionsPath, "db": *dbPath, "out": *outBase,
	} {
		if strings.TrimSpace(value) == "" {
			return fmt.Errorf("evidence-export: -%s required", name)
		}
	}
	if strings.Contains(*resultsPath, ",") {
		return fmt.Errorf("evidence-export: -results 只接受单个结果文件")
	}
	var err error
	if *resultsPath, err = filepath.Abs(*resultsPath); err != nil {
		return err
	}
	if *questionsPath, err = filepath.Abs(*questionsPath); err != nil {
		return err
	}
	if *dbPath, err = filepath.Abs(*dbPath); err != nil {
		return err
	}
	sidecarPath := *outBase + ".evidence.jsonl"
	manifestPath := *outBase + ".evidence-manifest.json"
	inputs := []string{*resultsPath, *questionsPath, *dbPath}
	if err := ensureEvidenceOutputsDistinct(inputs, sidecarPath, manifestPath); err != nil {
		return err
	}
	if err := refuseExistingEvidenceOutputs(sidecarPath, manifestPath); err != nil {
		return err
	}

	results, err := loadResults(*resultsPath)
	if err != nil {
		return err
	}
	questions, err := bench.LoadQuestions(*questionsPath)
	if err != nil {
		return err
	}
	refsByQID, err := evidenceRefsByQID(results, questions)
	if err != nil {
		return err
	}
	resultsHash, err := bench.FileSHA256(*resultsPath)
	if err != nil {
		return err
	}
	questionsHash, err := bench.FileSHA256(*questionsPath)
	if err != nil {
		return err
	}
	dbHash, err := bench.EvidenceDBEntriesSHA256(*dbPath)
	if err != nil {
		return err
	}
	docsByQID, err := bench.LoadEvidenceFromDB(*dbPath, refsByQID)
	if err != nil {
		return err
	}

	qids := make([]string, 0, len(docsByQID))
	for qid := range docsByQID {
		qids = append(qids, qid)
	}
	sort.Strings(qids)
	rows := make([]bench.EvidenceRow, 0, len(qids))
	docCount := 0
	for _, qid := range qids {
		docs := docsByQID[qid]
		if docs == nil {
			docs = []bench.EvidenceDoc{}
		}
		rows = append(rows, bench.EvidenceRow{QID: qid, Docs: docs})
		docCount += len(docs)
	}
	var sidecar bytes.Buffer
	enc := json.NewEncoder(&sidecar)
	for i := range rows {
		if err := enc.Encode(&rows[i]); err != nil {
			return err
		}
	}
	evidenceHash := bench.SHA256Bytes(sidecar.Bytes())
	manifest := bench.EvidenceManifest{
		SchemaVersion: bench.EvidenceSchemaVersion,
		ResultsPath:   *resultsPath, ResultsSHA256: resultsHash,
		QuestionsPath: *questionsPath, QuestionsSHA256: questionsHash,
		DBPath: *dbPath, DBEntriesSHA256: dbHash,
		EvidenceSHA256: evidenceHash,
		Rows:           len(rows), Docs: docCount, Missing: 0,
		GeneratedAt: time.Now().UTC().Format(time.RFC3339Nano),
	}
	manifestData, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return err
	}
	manifestData = append(manifestData, '\n')
	if err := writeNewEvidenceFiles([]evidenceNewFile{
		{path: sidecarPath, data: sidecar.Bytes()},
		{path: manifestPath, data: manifestData},
	}); err != nil {
		return err
	}
	emit(map[string]any{
		"cmd": "evidence-export", "rows": len(rows), "docs": docCount, "missing": 0,
		"evidence": sidecarPath, "manifest": manifestPath,
		"results_sha256": resultsHash, "questions_sha256": questionsHash,
		"db_entries_sha256": dbHash, "evidence_sha256": evidenceHash,
	})
	return nil
}

// evidenceRefsByQID 校验 results 与 questions 的 qid 集合完全一致，并按 qid 去重 evidence_refs。
// 同一 qid 的多条结果允许并存，但证据集必须一致；冲突时拒绝，避免把不同基线/运行臂混入一个 sidecar。
func evidenceRefsByQID(results []bench.Result, questions []bench.Question) (map[string][]string, error) {
	questionIDs := make(map[string]bool, len(questions))
	for _, q := range questions {
		if strings.TrimSpace(q.ID) == "" {
			return nil, fmt.Errorf("evidence-export: question has empty id")
		}
		if questionIDs[q.ID] {
			return nil, fmt.Errorf("evidence-export: duplicate question id %q", q.ID)
		}
		questionIDs[q.ID] = true
	}
	if len(questionIDs) == 0 {
		return nil, fmt.Errorf("evidence-export: questions is empty")
	}
	resultIDs := make(map[string]bool)
	refsByQID := make(map[string][]string)
	for _, result := range results {
		if strings.TrimSpace(result.QID) == "" {
			return nil, fmt.Errorf("evidence-export: result has empty qid")
		}
		if !questionIDs[result.QID] {
			return nil, fmt.Errorf("evidence-export: result qid %q missing from questions", result.QID)
		}
		resultIDs[result.QID] = true
		refs := make([]string, 0, len(result.EvidenceRefs))
		seen := make(map[string]bool, len(result.EvidenceRefs))
		for _, ref := range result.EvidenceRefs {
			if !seen[ref] {
				seen[ref] = true
				refs = append(refs, ref)
			}
		}
		if existing, ok := refsByQID[result.QID]; ok {
			if !sameEvidenceRefSet(existing, refs) {
				return nil, fmt.Errorf("evidence-export: conflicting evidence_refs for qid %q; export one result arm per sidecar", result.QID)
			}
			continue
		}
		refsByQID[result.QID] = refs
	}
	if len(resultIDs) != len(questionIDs) {
		missing := make([]string, 0)
		for qid := range questionIDs {
			if !resultIDs[qid] {
				missing = append(missing, qid)
			}
		}
		sort.Strings(missing)
		return nil, fmt.Errorf("evidence-export: results/questions qid mismatch; missing result qids: %s", strings.Join(missing, ", "))
	}
	for qid := range questionIDs {
		if _, ok := refsByQID[qid]; !ok {
			refsByQID[qid] = []string{}
		}
	}
	return refsByQID, nil
}

func sameEvidenceRefSet(a, b []string) bool {
	setA := make(map[string]bool, len(a))
	setB := make(map[string]bool, len(b))
	for _, ref := range a {
		setA[ref] = true
	}
	for _, ref := range b {
		setB[ref] = true
	}
	if len(setA) != len(setB) {
		return false
	}
	for ref := range setA {
		if !setB[ref] {
			return false
		}
	}
	return true
}

func ensureEvidenceOutputsDistinct(inputs []string, outputs ...string) error {
	outputAbs := make([]string, 0, len(outputs))
	for _, out := range outputs {
		abs, err := filepath.Abs(out)
		if err != nil {
			return err
		}
		outputAbs = append(outputAbs, filepath.Clean(abs))
	}
	for i := range outputAbs {
		for j := i + 1; j < len(outputAbs); j++ {
			if outputAbs[i] == outputAbs[j] {
				return fmt.Errorf("evidence-export: output paths must differ")
			}
		}
	}
	for _, path := range inputs {
		if strings.TrimSpace(path) == "" {
			continue
		}
		abs, err := filepath.Abs(path)
		if err != nil {
			return err
		}
		abs = filepath.Clean(abs)
		for _, out := range outputAbs {
			if abs == out {
				return fmt.Errorf("evidence-export: output must differ from input %s", path)
			}
		}
	}
	return nil
}

func refuseExistingEvidenceOutputs(paths ...string) error {
	for _, path := range paths {
		if _, err := os.Stat(path); err == nil {
			return fmt.Errorf("evidence-export: refusing to overwrite existing output %s", path)
		} else if !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}

type evidenceNewFile struct {
	path string
	data []byte
}

// writeNewEvidenceFiles 以 O_EXCL 写多个产物；任一步失败都会清理本次新建文件，避免半套输出。
func writeNewEvidenceFiles(files []evidenceNewFile) (err error) {
	created := make([]string, 0, len(files))
	defer func() {
		if err != nil {
			for _, path := range created {
				_ = os.Remove(path)
			}
		}
	}()
	for _, file := range files {
		if err := os.MkdirAll(filepath.Dir(file.path), 0o755); err != nil {
			return err
		}
		f, err := os.OpenFile(file.path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
		if err != nil {
			if os.IsExist(err) {
				return fmt.Errorf("evidence-export: refusing to overwrite existing output %s", file.path)
			}
			return err
		}
		created = append(created, file.path)
		if _, err := f.Write(file.data); err != nil {
			_ = f.Close()
			return err
		}
		if err := f.Sync(); err != nil {
			_ = f.Close()
			return err
		}
		if err := f.Close(); err != nil {
			return err
		}
	}
	return nil
}
