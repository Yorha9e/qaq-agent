// Package gateexport converts archived benchmark JSONL results into the frozen
// feedback regression-gate input plus an auditable per-class report.
//
// The exporter is offline and deterministic: it never calls an LLM, mutates a
// benchmark result, or writes a database. Question metadata is the source of
// truth for expected actions and references; result rows supply observed
// actions, citations, evidence, and judge outcomes.
//
// Gate-input contract (BUILD-CONTRACT-FEEDBACK-SHADOW §8.1):
//
//   - The exported file **is** the gate input. The feedback.Metrics fields are
//     written at the TOP level so `qaq-gov feedback-gate` can deserialize the
//     file directly into feedback.Metrics; run_meta/class_report are extra
//     top-level fields that the gate ignores. A wrapper object would make the
//     gate read all-zero metrics and report a false pass.
//   - Every denominator is **label-fixed**: it is derived from the question set
//     (labels) and never from the arm, so two arms of the same question set
//     always share denominators.
//   - A missing or failed row counts as a failure: correctness metrics do not
//     credit it and guardrail metrics count it as a violation (fail-closed).
//     It never shrinks a denominator.
package gateexport

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/Yorha9e/qaq-agent/internal/bench"
	"github.com/Yorha9e/qaq-agent/internal/feedback"
)

const (
	// SchemaVersion identifies the class-report wire format.
	SchemaVersion = "qaq-gate-class-report-v3"
	// ReportSchemaVersion identifies the exported gate-input file.
	//
	// v3 = v2 + label-fixed citation-derived denominators (current_recall /
	// cross_talk / in_place_unused) and an explicit N/A disclosure for the
	// metrics an archive cannot support (no judge data / no citations).
	ReportSchemaVersion = "qaq-gate-metrics-v3"

	otherClass = "OTHER"
	errAction  = "ERR"

	// ConfigHashBasisCurrent marks a hash computed from the configuration file
	// present at export time. It is the CURRENT configuration hash; the
	// archived run's own configuration is not independently verified.
	ConfigHashBasisCurrent = "current"
	// ConfigHashBasisExplicit marks a caller-supplied hash string that was not
	// verified against any configuration file.
	ConfigHashBasisExplicit = "explicit"

	// PromptVersionCheckStrict requires every attributed row to carry a
	// prompt_version equal to run_meta.prompt_version. A row without the
	// field fails the export (fail-closed).
	PromptVersionCheckStrict = "strict"
	// PromptVersionCheckDisclose accepts rows without a prompt_version
	// (archives written before the field existed) but always counts and
	// discloses them. It is the default: legacy archives stay exportable and
	// the gap is never silently ignored.
	PromptVersionCheckDisclose = "disclose"
)

var actionClasses = []string{"A0", "A1", "A2", "A3", "A4"}

// RunMeta is the provenance required before an export can be used as a gate
// arm. Synthetic is false for real benchmark runs; synthetic exports must also
// identify their derived_from source and mutation.
type RunMeta struct {
	RunID         string `json:"run_id"`
	GeneratedAt   string `json:"generated_at"`
	SourcePath    string `json:"source_path"`
	PromptVersion string `json:"prompt_version"`

	// PromptVersionCheck states how the per-row prompt_version is checked
	// against PromptVersion (F3):
	//
	//	"strict"   → every attributed row must carry a prompt_version and it
	//	             must equal PromptVersion; a missing value or a mismatch
	//	             fails the export (fail-closed).
	//	"disclose" → a row whose prompt_version differs from PromptVersion
	//	             still fails the export; a row **without** the field
	//	             (archives written before the field existed) is accepted
	//	             but counted and disclosed in class_report.
	//
	// Empty means "disclose" (default). Whatever the mode, a mismatch is
	// never silently accepted: run_meta must tell the truth about the arm.
	PromptVersionCheck string `json:"prompt_version_check,omitempty"`

	// ConfigPath/ConfigHash identify the configuration the export was made
	// with. ConfigHashBasis states what the hash covers (F7):
	//
	//	"current"  → hash computed from ConfigPath at export time; the archived
	//	             run's own configuration was NOT independently verified.
	//	"explicit" → caller-supplied string, not verified against a file.
	ConfigPath      string `json:"config_path,omitempty"`
	ConfigHash      string `json:"config_hash"`
	ConfigHashBasis string `json:"config_hash_basis"`

	// QuestionsPath/QuestionsHash identify the label set that fixed every
	// denominator (F3/F6).
	QuestionsPath string `json:"questions_path,omitempty"`
	QuestionsHash string `json:"questions_hash,omitempty"`

	// FamilyDBPath/FamilyDBHash identify the alias→canonical reference mapping
	// used for reference matching (F6). Empty means strict path/anchor matching.
	FamilyDBPath string `json:"family_db_path,omitempty"`
	FamilyDBHash string `json:"family_db_hash,omitempty"`

	Synthetic   bool   `json:"synthetic"`
	DerivedFrom string `json:"derived_from"`
	Mutation    string `json:"mutation"`
	// Arm is optional for library callers and required by the CLI. It keeps the
	// baseline/candidate role next to the provenance instead of in a side file.
	Arm string `json:"arm"`
}

// Options configures an in-memory export. Family nil means strict reference
// matching, exactly like bench.ScoreResultWithFamily.
type Options struct {
	RunMeta RunMeta
	Family  bench.Family
	// PromptVersionCheck overrides RunMeta.PromptVersionCheck when non-empty
	// (strict / disclose). It is an export policy rather than provenance
	// metadata, so it may also be set on RunMeta; the effective mode is
	// always echoed in the exported run_meta.
	PromptVersionCheck string
}

// ClassMetric reports per-class counts for one confusion matrix. Precision and
// Recall are zero when their denominator is zero; the integer counts remain
// available so consumers never have to infer a zero denominator from a float.
type ClassMetric struct {
	Class          string  `json:"class"`
	TruePositives  int     `json:"true_positives"`
	FalsePositives int     `json:"false_positives"`
	FalseNegatives int     `json:"false_negatives"`
	Support        int     `json:"support"`
	Predicted      int     `json:"predicted"`
	Precision      float64 `json:"precision"`
	Recall         float64 `json:"recall"`
	GateMetricNum  int     `json:"gate_metric_num"`
	GateMetricDen  int     `json:"gate_metric_den"`
	HasGateMetric  bool    `json:"has_gate_metric"`
}

// DroppedRow identifies a result line that could not be attributed to a
// question. Raw row content is deliberately not copied into the report.
type DroppedRow struct {
	Line   int    `json:"line"`
	Reason string `json:"reason"`
}

// DoubleSidedReport is the separate double-sided quality view. The gate
// metric A3 is "expected A3 and predicted A3" (F2); double-sided confirmation
// is quality evidence that must not silently gate the arm, so it is disclosed
// here instead.
type DoubleSidedReport struct {
	// ExpectedA3 is the label-fixed number of A3 questions.
	ExpectedA3 int `json:"expected_a3"`
	// RowsPresent/RowsMissing split the A3 questions by row availability.
	RowsPresent int `json:"rows_present"`
	RowsMissing int `json:"rows_missing"`
	// PredictedA3 counts A3 questions whose observed action is A3.
	PredictedA3 int `json:"predicted_a3"`
	// Confirmed counts the A3 questions whose double-sided confirmation holds
	// under the effective source (recomputed when possible, archived otherwise).
	Confirmed int `json:"confirmed"`
	// ArchivedConfirmed/RecomputedConfirmed are the two raw sources.
	ArchivedConfirmed   int `json:"archived_confirmed"`
	RecomputedConfirmed int `json:"recomputed_confirmed"`
	// RecomputedRows/ArchivedOnlyRows say which source each row used.
	RecomputedRows   int `json:"recomputed_rows"`
	ArchivedOnlyRows int `json:"archived_only_rows"`
	// ArchivedVsRecomputedMismatch counts rows where the archived flag and the
	// offline recomputation disagree (e.g. the archived value also carries the
	// pipeline-side signal that cannot be recomputed offline).
	ArchivedVsRecomputedMismatch int `json:"archived_vs_recomputed_mismatch"`
	// Source is "recomputed", "archived", "mixed" or "unavailable".
	Source string   `json:"source"`
	Notes  []string `json:"notes,omitempty"`
}

// ClassReport is the sidecar needed to interpret the minimal gate Metrics.
type ClassReport struct {
	SchemaVersion string `json:"schema_version"`

	// Classes are the per-class precision/recall of the quality-corrected
	// confusion matrix.
	Classes         []ClassMetric `json:"classes"`
	ConfusionLabels []string      `json:"confusion_labels"`
	// ConfusionMatrix is quality-adjusted: its A0/A3/A4 diagonal equals the
	// corresponding feedback.Metrics Num. See Definitions["class_matrix"].
	ConfusionMatrix [][]int `json:"confusion_matrix"`
	// ActionClasses are the per-class precision/recall of the raw observed
	// action matrix.
	ActionClasses []ClassMetric `json:"action_classes"`
	// ActionConfusionMatrix preserves raw observed actions, including an A3
	// whose double-sided flag is false. It explains quality-matrix OTHER cells.
	ActionConfusionLabels  []string `json:"action_confusion_labels"`
	ActionConfusionMatrix  [][]int  `json:"action_confusion_matrix"`
	DiagonalMatchesMetrics bool     `json:"diagonal_matches_metrics"`

	// DoubleSided is the separate double-sided quality view (F2/F9).
	DoubleSided DoubleSidedReport `json:"double_sided"`

	RowsRead               int            `json:"rows_read"`
	RowsUsed               int            `json:"rows_used"`
	RowsDropped            int            `json:"rows_dropped"`
	DropReasons            map[string]int `json:"drop_reasons"`
	DroppedRows            []DroppedRow   `json:"dropped_rows"`
	RuntimeErrorRows       int            `json:"runtime_error_rows"`
	InvalidActionRows      int            `json:"invalid_action_rows"`
	MissingDoubleSided     int            `json:"missing_double_sided"`
	ExpectActionMismatches int            `json:"expect_action_mismatches"`

	// LabelQuestions is the number of labelled questions; every denominator in
	// the gate metrics is derived from these labels (F3).
	LabelQuestions int `json:"label_questions"`
	// RowsMissing/RowsErrored count labelled questions without a usable row.
	RowsMissing int `json:"rows_missing"`
	RowsErrored int `json:"rows_errored"`
	// LabelWithExpectRefs/LabelWithoutExpectRefs/LabelWithDomain/
	// LabelWithoutDomain/LabelMachineJudgeable disclose the label composition
	// behind the denominators.
	LabelWithExpectRefs    int `json:"label_with_expect_refs"`
	LabelWithoutExpectRefs int `json:"label_without_expect_refs"`
	LabelWithDomain        int `json:"label_with_domain"`
	LabelWithoutDomain     int `json:"label_without_domain"`
	LabelMachineJudgeable  int `json:"label_machine_judgeable"`
	// LabelExpectedClassCounts is the label-fixed expected-action histogram.
	LabelExpectedClassCounts map[string]int `json:"label_expected_class_counts"`
	// ActualClassCounts is the observed-action histogram of the attributed rows.
	ActualClassCounts map[string]int `json:"actual_class_counts"`
	// NoiseQuestionsWithoutExpectRefs counts noisy questions whose label has no
	// expect_refs (no ground truth to compare against, see F8).
	NoiseQuestionsWithoutExpectRefs int `json:"noise_questions_without_expect_refs"`
	// NoiseQuestionsWithEvidence counts noisy questions that had evidence refs.
	NoiseQuestionsWithEvidence int `json:"noise_questions_with_evidence"`
	// CitationsRecorded is false when no attributed row records a citations
	// array; the citation-derived metrics are then N/A (F5).
	CitationsRecorded bool `json:"citations_recorded"`
	// CitationMetricsNA is true when the citation-derived metrics
	// (cross_talk / in_place_unused) are reported as N/A=0/0 because the
	// archive records no citations at all. The label-fixed denominators they
	// would use are still published (label_metric_denominators).
	CitationMetricsNA bool `json:"citation_metrics_na"`
	// RowsWithoutCitations counts attributed rows that carry no citations
	// field. In a mixed archive those rows cannot support the
	// citation-derived metrics: they are listed separately instead of being
	// counted as violations (no over-reporting).
	RowsWithoutCitations int `json:"rows_without_citations"`
	// CrossTalkRowsWithoutCitations / InPlaceUnusedRowsWithoutCitations are
	// the per-metric views of RowsWithoutCitations (the rows that were
	// excluded from the respective numerator).
	CrossTalkRowsWithoutCitations     int `json:"cross_talk_rows_without_citations"`
	InPlaceUnusedRowsWithoutCitations int `json:"in_place_unused_rows_without_citations"`
	// MachineJudgeRecorded is false when no machine-judgeable row carries a
	// usable judge verdict; machine_ok is then N/A=0/0 (never "0%").
	MachineJudgeRecorded bool `json:"machine_judge_recorded"`
	// MachineJudgeRows counts machine-judgeable rows with a usable verdict.
	MachineJudgeRows int `json:"machine_judge_rows"`
	// MachineOKRowsWithoutJudge counts machine-judgeable rows without a usable
	// judge verdict. They stay in the denominator and count as failures.
	MachineOKRowsWithoutJudge int `json:"machine_ok_rows_without_judge"`
	// LabelMetricDenominators publishes the **label-fixed** denominator of
	// every gate metric. Two arms of the same question set must expose the
	// same values here; it is the machine-checkable proof that a denominator
	// never depends on the arm.
	LabelMetricDenominators map[string]int `json:"label_metric_denominators"`
	// CurrentRecallSource describes where the expected-current refs came from.
	CurrentRecallSource string `json:"current_recall_source"`
	// CurrentRecallRowsIgnored counts result rows that carry current_doc_refs
	// while the label set has no current truth. Those refs are NOT used: the
	// denominator is label-fixed and a result row must not enlarge it.
	CurrentRecallRowsIgnored int `json:"current_recall_rows_ignored"`
	// DomainPrefixedLayout is false when the corpus does not namespace docs by
	// project domain; the out-domain metric is then N/A (F4).
	DomainPrefixedLayout bool `json:"domain_prefixed_layout"`

	// PromptVersionCheck states which row-level prompt_version check was
	// applied ("strict" | "disclose").
	PromptVersionCheck string `json:"prompt_version_check"`
	// PromptVersionRowsChecked counts the attributed rows that took part in
	// the row-level prompt_version check.
	PromptVersionRowsChecked int `json:"prompt_version_rows_checked"`
	// PromptVersionRowsVersioned counts the attributed rows whose
	// prompt_version equals run_meta.prompt_version.
	PromptVersionRowsVersioned int `json:"prompt_version_rows_versioned"`
	// PromptVersionRowsLegacy counts the attributed rows without a
	// prompt_version field (archives written before the field existed).
	// They cannot prove the declared version → always disclosed, never
	// silently ignored (F3).
	PromptVersionRowsLegacy int `json:"prompt_version_rows_legacy"`

	Definitions     map[string]string `json:"definitions"`
	ProvenanceNotes []string          `json:"provenance_notes"`
}

// Report is the complete export-gate-metrics JSON contract.
//
// The embedded feedback.Metrics is flattened by encoding/json, so the exported
// document has the gate input fields (questions/gt/current_recall/...) at the
// TOP level and run_meta/class_report next to them. `qaq-gov feedback-gate`
// deserializes the very same file into feedback.Metrics.
type Report struct {
	feedback.Metrics
	SchemaVersion string      `json:"schema_version"`
	RunMeta       RunMeta     `json:"run_meta"`
	ClassReport   ClassReport `json:"class_report"`
}

type govTruth struct {
	CurrentDocRefs *[]string `json:"current_doc_refs"`
}

type questionRecord struct {
	Question bench.Question
	Gov      *govTruth
}

type resultRecord struct {
	Line              int
	Result            bench.Result
	CurrentDocRefs    []string
	HasCurrentDocRefs bool
	HasDoubleSided    bool
	HasCitations      bool
}

type evaluatedRow struct {
	Line                 int
	Result               bench.Result
	Question             bench.Question
	CurrentDocRefs       []string
	HasCurrentDocRefs    bool
	HasDoubleSided       bool
	HasCitations         bool
	RecordedExpectAction string
}

// labelSet holds the question labels and every label-fixed denominator.
type labelSet struct {
	order        []string
	byID         map[string]bench.Question
	currentRefs  map[string][]string
	knownDomains map[string]bool

	denQuestions int
	denA0        int
	denA3        int
	denA4        int
	denGT        int
	denMachine   int
	denDomain    int
	denCurrent   int

	// domainPrefixed is true when the corpus namespaces document paths by
	// project domain ("<domain>/..."). Without it a path prefix is NOT a
	// project domain and the out-domain metric is N/A (F4).
	domainPrefixed bool
}

// ValidateRunMeta rejects missing or malformed provenance. It is exported so
// CLI callers can fail before doing expensive I/O when all fields are explicit.
func ValidateRunMeta(meta RunMeta) error {
	meta = normalizeMeta(meta)
	if meta.RunID == "" {
		return fmt.Errorf("gateexport: run_meta.run_id is required")
	}
	if meta.GeneratedAt == "" {
		return fmt.Errorf("gateexport: run_meta.generated_at is required")
	}
	if _, err := time.Parse(time.RFC3339Nano, meta.GeneratedAt); err != nil {
		return fmt.Errorf("gateexport: run_meta.generated_at must be RFC3339: %w", err)
	}
	if meta.SourcePath == "" {
		return fmt.Errorf("gateexport: run_meta.source_path is required")
	}
	if meta.PromptVersion == "" {
		return fmt.Errorf("gateexport: run_meta.prompt_version is required")
	}
	switch meta.PromptVersionCheck {
	case "", PromptVersionCheckStrict, PromptVersionCheckDisclose:
	default:
		return fmt.Errorf("gateexport: run_meta.prompt_version_check %q is unknown", meta.PromptVersionCheck)
	}
	if meta.ConfigHash == "" {
		return fmt.Errorf("gateexport: run_meta.config_hash is required")
	}
	switch meta.ConfigHashBasis {
	case "", ConfigHashBasisExplicit, ConfigHashBasisCurrent:
	default:
		return fmt.Errorf("gateexport: run_meta.config_hash_basis %q is unknown", meta.ConfigHashBasis)
	}
	if meta.ConfigHashBasis == ConfigHashBasisCurrent && meta.ConfigPath == "" {
		return fmt.Errorf("gateexport: run_meta.config_path is required when config_hash_basis=current")
	}
	if meta.Synthetic && (meta.DerivedFrom == "" || meta.Mutation == "") {
		return fmt.Errorf("gateexport: synthetic runs require derived_from and mutation")
	}
	return nil
}

// Export converts already-decoded 205-style results. Gov current recall is
// unavailable in this in-memory form unless the caller uses ExportFile, which
// also reads the question's gov.current_doc_refs truth.
func Export(results []bench.Result, questions []bench.Question, opts Options) (Report, error) {
	meta := normalizeMeta(opts.RunMeta)
	if mode := strings.TrimSpace(opts.PromptVersionCheck); mode != "" {
		meta.PromptVersionCheck = mode
	}
	if err := ValidateRunMeta(meta); err != nil {
		return Report{}, err
	}
	records := make([]questionRecord, 0, len(questions))
	for i := range questions {
		records = append(records, questionRecord{Question: questions[i]})
	}
	labels, err := buildLabelSet(records)
	if err != nil {
		return Report{}, err
	}

	classReport := newClassReport(len(results))
	rows := make(map[string]*evaluatedRow, len(results))
	order := make([]string, 0, len(results))
	for i := range results {
		line := i + 1
		r := results[i]
		qid := strings.TrimSpace(r.QID)
		if qid == "" {
			classReport.addDrop(line, "missing_qid")
			continue
		}
		q, ok := labels.byID[qid]
		if !ok {
			classReport.addDrop(line, "unknown_qid")
			continue
		}
		if _, dup := rows[qid]; dup {
			classReport.addDrop(line, "duplicate_qid")
			continue
		}
		// The in-memory API cannot tell whether the archive recorded a
		// double_sided field; the decoded struct always carries one.
		// A citations slice that is present (even empty) means the archive
		// recorded citations — the same rule the JSONL reader applies.
		row := normalizeRow(line, r, q, nil, true, r.Citations != nil)
		rows[qid] = &row
		order = append(order, qid)
	}
	return buildReport(meta, labels, rows, order, opts.Family, classReport)
}

// ExportFile loads result/question JSONL and optionally a family SQLite DB.
// Malformed or unattributable result lines are dropped and counted; malformed
// question truth and family DB errors fail closed.
func ExportFile(resultsPath, questionsPath, familyDB string, meta RunMeta) (Report, error) {
	meta = normalizeMeta(meta)
	if meta.Synthetic && (meta.DerivedFrom == "" || meta.Mutation == "") {
		return Report{}, fmt.Errorf("gateexport: synthetic runs require derived_from and mutation")
	}
	if meta.PromptVersion == "" || (meta.ConfigHash == "" && strings.TrimSpace(meta.ConfigPath) == "") {
		return Report{}, fmt.Errorf("gateexport: prompt_version and config_hash (or config_path) are required")
	}

	questions, err := loadQuestions(questionsPath)
	if err != nil {
		return Report{}, err
	}
	labels, err := buildLabelSet(questions)
	if err != nil {
		return Report{}, err
	}
	meta.QuestionsPath = questionsPath
	if hash, err := fileSHA256(questionsPath); err == nil {
		meta.QuestionsHash = hash
	} else {
		return Report{}, fmt.Errorf("gateexport: hash questions %s: %w", questionsPath, err)
	}
	var family bench.Family
	if strings.TrimSpace(familyDB) != "" {
		family, err = bench.LoadFamily(familyDB)
		if err != nil {
			return Report{}, err
		}
		meta.FamilyDBPath = familyDB
		if hash, err := fileSHA256(familyDB); err == nil {
			meta.FamilyDBHash = hash
		} else {
			return Report{}, fmt.Errorf("gateexport: hash family db %s: %w", familyDB, err)
		}
	}
	if strings.TrimSpace(meta.ConfigPath) != "" {
		hash, err := fileSHA256(meta.ConfigPath)
		if err != nil {
			return Report{}, fmt.Errorf("gateexport: hash config %s: %w", meta.ConfigPath, err)
		}
		if meta.ConfigHash != "" && !strings.EqualFold(meta.ConfigHash, hash) {
			return Report{}, fmt.Errorf("gateexport: config_hash %q does not match config file %s (%s)",
				meta.ConfigHash, meta.ConfigPath, hash)
		}
		meta.ConfigHash = hash
		meta.ConfigHashBasis = ConfigHashBasisCurrent
	}

	records, rowsRead, err := loadResults(resultsPath)
	if err != nil {
		return Report{}, err
	}
	meta, notes, err := resolveRunMeta(resultsPath, meta, records)
	if err != nil {
		return Report{}, err
	}
	if err := ValidateRunMeta(meta); err != nil {
		return Report{}, err
	}

	classReport := newClassReport(rowsRead)
	rows := make(map[string]*evaluatedRow, len(records))
	order := make([]string, 0, len(records))
	for _, record := range records {
		r := record.Result
		qid := strings.TrimSpace(r.QID)
		if strings.HasPrefix(qid, "\x00invalid_json") {
			classReport.addDrop(record.Line, "invalid_json")
			continue
		}
		if qid == "" {
			classReport.addDrop(record.Line, "missing_qid")
			continue
		}
		qr, ok := labels.byID[qid]
		if !ok {
			classReport.addDrop(record.Line, "unknown_qid")
			continue
		}
		if _, dup := rows[qid]; dup {
			classReport.addDrop(record.Line, "duplicate_qid")
			continue
		}
		var currentRefs []string
		if gov := labels.currentRefs[qid]; len(gov) > 0 {
			currentRefs = append(currentRefs, gov...)
		} else if record.HasCurrentDocRefs {
			// Some gov exports carry the same truth on the result row. It is a
			// fallback only; question metadata remains authoritative.
			currentRefs = append(currentRefs, record.CurrentDocRefs...)
		}
		row := normalizeRow(record.Line, r, qr, currentRefs, record.HasDoubleSided, record.HasCitations)
		row.HasCurrentDocRefs = record.HasCurrentDocRefs
		rows[qid] = &row
		order = append(order, qid)
	}
	report, err := buildReport(meta, labels, rows, order, family, classReport)
	if err != nil {
		return Report{}, err
	}
	report.ClassReport.ProvenanceNotes = append(report.ClassReport.ProvenanceNotes, notes...)
	return report, nil
}

func normalizeMeta(meta RunMeta) RunMeta {
	meta.RunID = strings.TrimSpace(meta.RunID)
	meta.GeneratedAt = strings.TrimSpace(meta.GeneratedAt)
	meta.SourcePath = strings.TrimSpace(meta.SourcePath)
	meta.PromptVersion = strings.TrimSpace(meta.PromptVersion)
	meta.PromptVersionCheck = strings.TrimSpace(meta.PromptVersionCheck)
	if meta.PromptVersionCheck == "" {
		meta.PromptVersionCheck = PromptVersionCheckDisclose
	}
	meta.ConfigPath = strings.TrimSpace(meta.ConfigPath)
	meta.ConfigHash = strings.TrimSpace(meta.ConfigHash)
	meta.ConfigHashBasis = strings.TrimSpace(meta.ConfigHashBasis)
	meta.QuestionsPath = strings.TrimSpace(meta.QuestionsPath)
	meta.QuestionsHash = strings.TrimSpace(meta.QuestionsHash)
	meta.FamilyDBPath = strings.TrimSpace(meta.FamilyDBPath)
	meta.FamilyDBHash = strings.TrimSpace(meta.FamilyDBHash)
	meta.DerivedFrom = strings.TrimSpace(meta.DerivedFrom)
	meta.Mutation = strings.TrimSpace(meta.Mutation)
	meta.Arm = strings.TrimSpace(meta.Arm)
	if meta.ConfigHashBasis == "" {
		if meta.ConfigPath != "" {
			meta.ConfigHashBasis = ConfigHashBasisCurrent
		} else {
			meta.ConfigHashBasis = ConfigHashBasisExplicit
		}
	}
	return meta
}

func newClassReport(rowsRead int) ClassReport {
	return ClassReport{
		SchemaVersion:            SchemaVersion,
		RowsRead:                 rowsRead,
		DropReasons:              map[string]int{},
		DroppedRows:              []DroppedRow{},
		LabelExpectedClassCounts: emptyActionCounts(),
		ActualClassCounts:        emptyActionCounts(),
		ProvenanceNotes:          []string{},
		Definitions:              metricDefinitions(),
	}
}

func (r *ClassReport) addDrop(line int, reason string) {
	r.RowsDropped++
	r.DropReasons[reason]++
	r.DroppedRows = append(r.DroppedRows, DroppedRow{Line: line, Reason: reason})
}

func emptyActionCounts() map[string]int {
	out := make(map[string]int, len(actionClasses)+2)
	for _, class := range actionClasses {
		out[class] = 0
	}
	out[errAction] = 0
	out["MISSING"] = 0
	return out
}

// buildLabelSet validates the labels and pre-computes every label-fixed
// denominator (F3). Denominators never depend on the arm.
func buildLabelSet(records []questionRecord) (*labelSet, error) {
	ls := &labelSet{
		byID:         map[string]bench.Question{},
		currentRefs:  map[string][]string{},
		knownDomains: map[string]bool{},
	}
	for i := range records {
		q := records[i].Question
		q.ID = strings.TrimSpace(q.ID)
		q.ExpectAction = strings.ToUpper(strings.TrimSpace(q.ExpectAction))
		if q.ID == "" {
			return nil, fmt.Errorf("gateexport: question %d has an empty id", i+1)
		}
		if !validAction(q.ExpectAction) {
			return nil, fmt.Errorf("gateexport: question %s has invalid expect_action %q", q.ID, q.ExpectAction)
		}
		if _, exists := ls.byID[q.ID]; exists {
			return nil, fmt.Errorf("gateexport: duplicate question id %s", q.ID)
		}
		ls.order = append(ls.order, q.ID)
		ls.byID[q.ID] = q

		ls.denQuestions++
		switch q.ExpectAction {
		case "A0":
			ls.denA0++
		case "A3":
			ls.denA3++
		case "A4":
			ls.denA4++
		}
		if len(q.ExpectRefs) > 0 {
			ls.denGT++
			if !q.IsRubric() {
				ls.denMachine++
			}
		}
		if domains := q.Domains(); len(domains) > 0 {
			ls.denDomain++
			for _, domain := range domains {
				ls.knownDomains[domain] = true
			}
		}
		if refs := uniqueRefs(currentTruth(records[i].Gov)); len(refs) > 0 {
			ls.currentRefs[q.ID] = refs
			ls.denCurrent += len(refs)
		}
	}
	if ls.denQuestions == 0 {
		return nil, fmt.Errorf("gateexport: question set is empty")
	}
	// Corpus layout check (F4): a document path prefix is only a project
	// domain when the corpus itself namespaces documents by domain. gov-bench-v2
	// stores every document under "docs/" while the project domain is
	// "golang-im" → the prefix is NOT a domain and the out-domain metric is N/A.
	for _, id := range ls.order {
		for _, ref := range ls.byID[id].ExpectRefs {
			if ls.knownDomains[bench.DomainOf(ref)] {
				ls.domainPrefixed = true
				break
			}
		}
		if ls.domainPrefixed {
			break
		}
	}
	return ls, nil
}

func currentTruth(gov *govTruth) []string {
	if gov == nil || gov.CurrentDocRefs == nil {
		return nil
	}
	return *gov.CurrentDocRefs
}

func loadQuestions(path string) ([]questionRecord, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()

	var out []questionRecord
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 16<<20)
	line := 0
	for sc.Scan() {
		line++
		text := strings.TrimSpace(sc.Text())
		if text == "" {
			continue
		}
		var q bench.Question
		if err := json.Unmarshal([]byte(text), &q); err != nil {
			return nil, fmt.Errorf("gateexport: parse question line %d: %w", line, err)
		}
		var extra struct {
			Gov *govTruth `json:"gov"`
		}
		if err := json.Unmarshal([]byte(text), &extra); err != nil {
			return nil, fmt.Errorf("gateexport: parse question gov truth line %d: %w", line, err)
		}
		out = append(out, questionRecord{Question: q, Gov: extra.Gov})
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("gateexport: read questions %s: %w", path, err)
	}
	return out, nil
}

func loadResults(path string) ([]resultRecord, int, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = f.Close() }()

	var records []resultRecord
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 16<<20)
	line, rowsRead := 0, 0
	for sc.Scan() {
		line++
		text := strings.TrimSpace(sc.Text())
		if text == "" {
			continue
		}
		rowsRead++
		var fields map[string]json.RawMessage
		if err := json.Unmarshal([]byte(text), &fields); err != nil {
			records = append(records, resultRecord{Line: line, Result: bench.Result{QID: "\x00invalid_json"}})
			continue
		}
		var r bench.Result
		if err := json.Unmarshal([]byte(text), &r); err != nil {
			records = append(records, resultRecord{Line: line, Result: bench.Result{QID: "\x00invalid_json"}})
			continue
		}
		var extra struct {
			ID             string   `json:"id"`
			CurrentDocRefs []string `json:"current_doc_refs"`
		}
		if err := json.Unmarshal([]byte(text), &extra); err != nil {
			records = append(records, resultRecord{Line: line, Result: bench.Result{QID: "\x00invalid_json"}})
			continue
		}
		if strings.TrimSpace(r.QID) == "" {
			r.QID = extra.ID
		}
		_, hasCurrent := fields["current_doc_refs"]
		_, hasDouble := fields["double_sided"]
		_, hasCitations := fields["citations"]
		records = append(records, resultRecord{
			Line: line, Result: r, CurrentDocRefs: extra.CurrentDocRefs,
			HasCurrentDocRefs: hasCurrent, HasDoubleSided: hasDouble, HasCitations: hasCitations,
		})
	}
	if err := sc.Err(); err != nil {
		return nil, rowsRead, fmt.Errorf("gateexport: read results %s: %w", path, err)
	}
	return records, rowsRead, nil
}

func normalizeRow(line int, r bench.Result, q bench.Question, currentRefs []string, hasDoubleSided, hasCitations bool) evaluatedRow {
	r.QID = q.ID
	recordedExpect := strings.ToUpper(strings.TrimSpace(r.ExpectAction))
	r.ExpectAction = q.ExpectAction
	r.Domains = append([]string(nil), q.Domains()...)
	r.Type = q.Type
	r.Judging = q.Judging
	if strings.TrimSpace(r.Error) != "" {
		r.Action = errAction
	} else {
		r.Action = strings.ToUpper(strings.TrimSpace(r.Action))
		if !validAction(r.Action) {
			r.Action = errAction
		}
	}
	return evaluatedRow{
		Line: line, Result: r, Question: q, CurrentDocRefs: currentRefs,
		HasDoubleSided: hasDoubleSided, HasCitations: hasCitations,
		RecordedExpectAction: recordedExpect,
	}
}

func validAction(action string) bool {
	switch action {
	case "A0", "A1", "A2", "A3", "A4":
		return true
	default:
		return false
	}
}

// promptVersionStats 是行级 prompt_version 核对的结果。
type promptVersionStats struct {
	// Checked 是参与核对的归属行数。
	Checked int
	// Versioned 是记录了与 run_meta 一致版本的行数。
	Versioned int
	// Legacy 是没有 prompt_version 字段的行数（旧归档）。
	Legacy int
}

// checkPromptVersions 核对结果行 prompt_version 与 run_meta.prompt_version（F3）。
//
// 规则：
//   - 行里记录了版本 → 必须与 run_meta.prompt_version 逐字一致，否则导出失败
//     （fail-closed：run_meta 声明的版本与行里的版本不符 = 溯源造假/口径混用，
//     例如把 gen-v3 的结果臂标成 gen-v2）。
//   - 行里没有 prompt_version（该字段出现之前产生的旧归档）→
//     strict 模式直接失败；默认 disclose 模式接受，但**必须披露**：
//     计数进 class_report 并写进 provenance_notes（不能静默跳过）。
func checkPromptVersions(meta RunMeta, rows map[string]*evaluatedRow, order []string) (promptVersionStats, error) {
	stats := promptVersionStats{}
	var mismatched []string
	var legacy []string
	for _, qid := range order {
		row := rows[qid]
		if row == nil {
			continue
		}
		stats.Checked++
		version := strings.TrimSpace(row.Result.PromptVersion)
		if version == "" {
			legacy = append(legacy, qid)
			continue
		}
		if version != meta.PromptVersion {
			mismatched = append(mismatched, fmt.Sprintf("%s=%q", qid, version))
			continue
		}
		stats.Versioned++
	}
	if len(mismatched) > 0 {
		sort.Strings(mismatched)
		shown := mismatched
		if len(shown) > 5 {
			shown = shown[:5]
		}
		return stats, fmt.Errorf("gateexport: 结果行 prompt_version 与 run_meta.prompt_version(%q) 不一致: %s"+
			"（共 %d 行不一致；run_meta 必须如实声明该臂的生成 prompt 版本——"+
			"不使用版本化生成 prompt 的基线臂 bare-llm/naive-rag 应声明 none）",
			meta.PromptVersion, strings.Join(shown, ", "), len(mismatched))
	}
	if len(legacy) > 0 && meta.PromptVersionCheck == PromptVersionCheckStrict {
		return stats, fmt.Errorf("gateexport: %d 行没有 prompt_version（run_meta.prompt_version=%q）；"+
			"strict 模式要求每行都记录版本，旧归档请显式用 %s 模式导出并接受披露",
			len(legacy), meta.PromptVersion, PromptVersionCheckDisclose)
	}
	stats.Legacy = len(legacy)
	return stats, nil
}

// buildReport computes the gate metrics and the class report for one arm.
//
// Denominator rules (F3 + R2):
//   - every denominator comes from the labels; the arm never changes it;
//   - a missing or failed row counts as a failure (correctness metrics) or as
//     a violation (guardrail metrics); it never shrinks a denominator;
//   - a metric the archive cannot support (no judge data / no citations) is
//     reported as N/A=0/0 and disclosed instead of being reported as a
//     perfect (or a 0%) score.
func buildReport(meta RunMeta, labels *labelSet, rows map[string]*evaluatedRow, order []string,
	family bench.Family, classReport ClassReport) (Report, error) {
	if len(order) == 0 {
		return Report{}, fmt.Errorf("gateexport: no usable result rows (read=%d dropped=%d reasons=%v)",
			classReport.RowsRead, classReport.RowsDropped, classReport.DropReasons)
	}
	meta = normalizeMeta(meta)
	if err := ValidateRunMeta(meta); err != nil {
		return Report{}, err
	}

	// Recompute the per-row machine judgement with the same family semantics as
	// the live run (citation hit bookkeeping only).
	for _, qid := range order {
		row := rows[qid]
		result := row.Result
		m := bench.ScoreResultWithFamily(row.Question, &result, family)
		row.Result.Metrics = &m
	}

	// F3: 行级 prompt_version 必须与 run_meta.prompt_version 一致；
	// 旧归档（行里没有该字段）走显式模式并披露，不静默跳过。
	promptStats, err := checkPromptVersions(meta, rows, order)
	if err != nil {
		return Report{}, err
	}
	classReport.PromptVersionCheck = meta.PromptVersionCheck
	classReport.PromptVersionRowsChecked = promptStats.Checked
	classReport.PromptVersionRowsVersioned = promptStats.Versioned
	classReport.PromptVersionRowsLegacy = promptStats.Legacy
	if promptStats.Legacy > 0 {
		classReport.ProvenanceNotes = append(classReport.ProvenanceNotes,
			fmt.Sprintf("prompt_version: %d/%d 归属行没有 prompt_version 字段（旧归档，该字段出现之前的结果）→ 行级版本一致性无法核对，按 %s 模式接受并披露（strict 模式会拒绝这种归档）；run_meta.prompt_version=%q 未被这些行证实",
				promptStats.Legacy, promptStats.Checked, meta.PromptVersionCheck, meta.PromptVersion))
	}

	// Citation availability: an archive that records no citations at all cannot
	// support the citation-derived metrics (cross_talk / in_place_unused).
	citationsRecorded := false
	rowsWithoutCitations := 0
	for _, qid := range order {
		if rows[qid].HasCitations {
			citationsRecorded = true
		} else {
			rowsWithoutCitations++
		}
	}

	// Judge availability: machine_ok needs a usable judge verdict. Without any
	// usable verdict the metric is N/A=0/0 (never "0%").
	machineJudgeRecorded := false
	machineJudgeRows := 0
	for _, qid := range order {
		q := labels.byID[qid]
		if len(q.ExpectRefs) == 0 || q.IsRubric() {
			continue
		}
		row := rows[qid]
		if row == nil || row.Result.Judge == nil {
			continue
		}
		if strings.TrimSpace(row.Result.Judge.Error) != "" {
			continue // an errored judge is not usable judge data
		}
		machineJudgeRecorded = true
		machineJudgeRows++
	}

	// Every denominator is label-fixed (R2): the arm cannot add, drop or
	// shrink one. The published label_metric_denominators map is the
	// machine-checkable proof of that.
	metrics := feedback.Metrics{
		Questions: labels.denQuestions,
		GT:        feedback.Metric{Den: labels.denGT},
		MachineOK: feedback.Metric{Den: labels.denMachine},
		A0:        feedback.Metric{Den: labels.denA0},
		A3:        feedback.Metric{Den: labels.denA3},
		A4:        feedback.Metric{Den: labels.denA4},
		Noise:     feedback.Metric{Den: labels.denQuestions},
	}
	labelDenominators := map[string]int{
		"questions": labels.denQuestions, "gt": labels.denGT, "current_recall": labels.denCurrent,
		"machine_ok": labels.denMachine, "a0": labels.denA0, "a3": labels.denA3, "a4": labels.denA4,
		"cross_talk": labels.denDomain, "noise": labels.denQuestions, "in_place_unused": labels.denGT,
	}
	if labels.denDomain > 0 && labels.domainPrefixed {
		metrics.OutDomain.Den = labels.denDomain
		labelDenominators["out_domain"] = labels.denDomain
	} else {
		labelDenominators["out_domain"] = 0
	}
	// The citation-derived denominators are label-fixed as well; they are only
	// *reported* when the archive records citations (otherwise the metric is
	// N/A=0/0 — see below).
	metrics.CrossTalk.Den = labels.denDomain
	metrics.InPlaceUnused.Den = labels.denGT

	classReport.LabelQuestions = labels.denQuestions
	classReport.LabelWithExpectRefs = labels.denGT
	classReport.LabelWithoutExpectRefs = labels.denQuestions - labels.denGT
	classReport.LabelWithDomain = labels.denDomain
	classReport.LabelWithoutDomain = labels.denQuestions - labels.denDomain
	classReport.LabelMachineJudgeable = labels.denMachine
	classReport.CitationsRecorded = citationsRecorded
	classReport.RowsWithoutCitations = rowsWithoutCitations
	classReport.MachineJudgeRecorded = machineJudgeRecorded
	classReport.MachineJudgeRows = machineJudgeRows
	classReport.LabelMetricDenominators = labelDenominators
	classReport.DomainPrefixedLayout = labels.domainPrefixed
	// The current-recall truth comes from the label set only. A result row
	// never enlarges the denominator (R2).
	classReport.CurrentRecallSource = "none"
	if labels.denCurrent > 0 {
		classReport.CurrentRecallSource = "question_gov_truth"
	}

	doubleSided := DoubleSidedReport{ExpectedA3: labels.denA3, Source: "unavailable"}

	for _, qid := range labels.order {
		q := labels.byID[qid]
		row := rows[qid]
		usable := false
		action := ""
		if row == nil {
			classReport.RowsMissing++
			classReport.ActualClassCounts["MISSING"]++
		} else {
			if strings.TrimSpace(row.Result.Error) != "" {
				classReport.RuntimeErrorRows++
				classReport.RowsErrored++
				action = errAction
			} else {
				action = strings.ToUpper(strings.TrimSpace(row.Result.Action))
				if !validAction(action) {
					classReport.InvalidActionRows++
					action = errAction
				}
			}
			usable = action != errAction
			if row.RecordedExpectAction != "" && row.RecordedExpectAction != q.ExpectAction {
				classReport.ExpectActionMismatches++
			}
			classReport.ActualClassCounts[action]++
		}
		classReport.LabelExpectedClassCounts[q.ExpectAction]++

		// ---- action class metrics (F2: "expected X and predicted X") ----
		switch q.ExpectAction {
		case "A0":
			if usable && action == "A0" {
				metrics.A0.Num++
			}
		case "A3":
			if usable && action == "A3" {
				metrics.A3.Num++
			}
		case "A4":
			if usable && action == "A4" {
				metrics.A4.Num++
			}
		}

		// ---- ground truth recall ----
		if len(q.ExpectRefs) > 0 {
			if usable && gtPresentEvidence(q.ExpectRefs, row.Result.EvidenceRefs, family) {
				metrics.GT.Num++
			}
		}

		// ---- machine judgement ----
		//
		// The denominator is label-fixed. A row without a usable judge verdict
		// counts as a failure (the denominator never shrinks); when NO row
		// carries judge data at all the metric is N/A=0/0 (see below).
		if len(q.ExpectRefs) > 0 && !q.IsRubric() {
			if machineJudgeRecorded {
				if usable && row.Result.Metrics != nil && row.Result.Metrics.MachineOK {
					metrics.MachineOK.Num++
				}
				if usable && (row.Result.Judge == nil || strings.TrimSpace(row.Result.Judge.Error) != "") {
					classReport.MachineOKRowsWithoutJudge++
				}
			}
		}

		// ---- cross talk (question level, label-fixed denominator) ----
		if metrics.CrossTalk.Den > 0 && len(q.Domains()) > 0 {
			switch {
			case !usable:
				metrics.CrossTalk.Num++ // fail-closed: unverifiable ⇒ violation
			case !row.HasCitations:
				// No citation evidence at all: the row cannot exhibit a
				// cross-talk violation. It is listed separately instead of
				// being counted (no over-reporting).
				classReport.CrossTalkRowsWithoutCitations++
			case rowHasCrosstalk(q, row):
				metrics.CrossTalk.Num++
			}
		}

		// ---- out of domain evidence (question level, label-fixed denominator) ----
		if metrics.OutDomain.Den > 0 && len(q.Domains()) > 0 {
			if !usable {
				metrics.OutDomain.Num++ // fail-closed
			} else if questionHasOutDomainEvidence(q, row, labels.knownDomains) {
				metrics.OutDomain.Num++
			}
		}

		// ---- noise (question level, denominator = whole question set) ----
		noisy := false
		switch {
		case !usable:
			noisy = true // fail-closed
		default:
			for _, ref := range row.Result.EvidenceRefs {
				if len(q.ExpectRefs) == 0 {
					// No ground truth to compare against: every evidence ref is
					// unverified, so the question counts as noisy (disclosed).
					noisy = true
					classReport.NoiseQuestionsWithoutExpectRefs++
					break
				}
				if !matchesAny(q.ExpectRefs, ref, family) {
					noisy = true
					break
				}
			}
		}
		if noisy {
			metrics.Noise.Num++
			if usable && len(row.Result.EvidenceRefs) > 0 {
				classReport.NoiseQuestionsWithEvidence++
			}
		}

		// ---- in-place but unused ground truth ----
		if metrics.InPlaceUnused.Den > 0 && len(q.ExpectRefs) > 0 {
			switch {
			case !usable:
				metrics.InPlaceUnused.Num++ // fail-closed
			case !row.HasCitations:
				// The row records no citations: there is no evidence that the
				// ground truth was left unused, so it is NOT counted as a
				// violation (R3) and listed separately instead.
				classReport.InPlaceUnusedRowsWithoutCitations++
			case gtPresentEvidence(q.ExpectRefs, row.Result.EvidenceRefs, family) &&
				!matchesAnyCitation(q.ExpectRefs, row.Result.Citations, family):
				metrics.InPlaceUnused.Num++
			}
		}

		// ---- current recall (ref-micro over the label truth) ----
		//
		// The truth comes from the label set only (R2): a result row must not
		// enlarge the denominator, otherwise two arms of the same question set
		// would not be comparable.
		expectedCurrent := labels.currentRefs[qid]
		if len(expectedCurrent) == 0 && row != nil && row.HasCurrentDocRefs &&
			len(uniqueRefs(row.CurrentDocRefs)) > 0 {
			classReport.CurrentRecallRowsIgnored++
		}
		for _, currentRef := range expectedCurrent {
			metrics.CurrentRecall.Den++
			if !usable {
				continue // fail-closed: a missing row cannot hit the current ref
			}
			for _, evidenceRef := range row.Result.EvidenceRefs {
				if bench.RefMatched(currentRef, evidenceRef) {
					metrics.CurrentRecall.Num++
					break
				}
			}
		}

		// ---- double sided quality (separate from the gate metric) ----
		if q.ExpectAction == "A3" {
			if row == nil {
				doubleSided.RowsMissing++
				continue
			}
			doubleSided.RowsPresent++
			if action == "A3" {
				doubleSided.PredictedA3++
			}
			archived := row.Result.DoubleSided
			recomputed, ok := recomputeDoubleSided(q, row)
			if ok {
				doubleSided.RecomputedRows++
				if recomputed {
					doubleSided.RecomputedConfirmed++
				}
				if archived != recomputed {
					doubleSided.ArchivedVsRecomputedMismatch++
				}
				if recomputed {
					doubleSided.Confirmed++
				}
			} else {
				doubleSided.ArchivedOnlyRows++
				if archived {
					doubleSided.Confirmed++
				}
			}
			if archived {
				doubleSided.ArchivedConfirmed++
			}
			if !row.HasDoubleSided {
				classReport.MissingDoubleSided++
			}
		}
	}

	switch {
	case doubleSided.RecomputedRows > 0 && doubleSided.ArchivedOnlyRows > 0:
		doubleSided.Source = "mixed"
	case doubleSided.RecomputedRows > 0:
		doubleSided.Source = "recomputed"
	case doubleSided.ArchivedOnlyRows > 0:
		doubleSided.Source = "archived"
	}
	if doubleSided.Source == "mixed" || doubleSided.Source == "archived" {
		doubleSided.Notes = append(doubleSided.Notes,
			"部分行的双面确认无法离线重算（缺 judge/answer），这些行沿用归档值并已标注")
	}
	if doubleSided.ArchivedVsRecomputedMismatch > 0 {
		doubleSided.Notes = append(doubleSided.Notes,
			"归档 double_sided 还包含管道侧信号（运行期计算、离线不可复现），与离线重算不一致的计数见 archived_vs_recomputed_mismatch")
	}
	classReport.DoubleSided = doubleSided

	// ---- N/A handling for the metrics the archive cannot support ----
	//
	// A metric that could not be measured must never be reported as a score:
	// "no judge data" is not "0% correct" and "no citations" is not "no
	// violation". Such a metric is N/A=0/0 and the reason is disclosed.
	if !machineJudgeRecorded {
		metrics.MachineOK = feedback.Metric{}
		classReport.ProvenanceNotes = append(classReport.ProvenanceNotes,
			"machine_ok: 归档没有任何可用的 judge 判定 → 本指标 N/A=0/0（不记 0%），标签固定分母见 label_metric_denominators.machine_ok")
	}
	if !citationsRecorded {
		metrics.CrossTalk = feedback.Metric{}
		metrics.InPlaceUnused = feedback.Metric{}
		classReport.CitationMetricsNA = true
		classReport.ProvenanceNotes = append(classReport.ProvenanceNotes,
			"cross_talk/in_place_unused: 归档完全没有 citations → 本指标 N/A=0/0（不记 0 违规），标签固定分母见 label_metric_denominators")
	}
	if classReport.CurrentRecallRowsIgnored > 0 {
		classReport.ProvenanceNotes = append(classReport.ProvenanceNotes,
			"current_recall: 结果行带 current_doc_refs 但题集没有该真值 → 不采用（分母只由标签固定），行数见 current_recall_rows_ignored")
	}
	if classReport.RowsWithoutCitations > 0 && citationsRecorded {
		classReport.ProvenanceNotes = append(classReport.ProvenanceNotes,
			"混合归档：有行没有 citations 字段 → 这些行不计入 cross_talk/in_place_unused 分子（不无据高报），行数见 rows_without_citations")
	}

	classReport.RowsUsed = len(order)
	classReport.ConfusionLabels = append(append([]string(nil), actionClasses...), otherClass)
	classReport.ActionConfusionLabels = append(append([]string(nil), actionClasses...), errAction)
	classReport.ConfusionMatrix = squareInts(len(classReport.ConfusionLabels))
	classReport.ActionConfusionMatrix = squareInts(len(classReport.ActionConfusionLabels))
	for _, qid := range labels.order {
		q := labels.byID[qid]
		row := rows[qid]
		expected := actionIndex(q.ExpectAction)
		predicted := qualityPrediction(q, row)
		predictedIndex := actionIndex(predicted)
		if predictedIndex < 0 {
			predictedIndex = len(actionClasses)
		}
		classReport.ConfusionMatrix[expected][predictedIndex]++
		if row == nil {
			continue // the raw action matrix only counts observations
		}
		actual := actionIndex(row.Result.Action)
		if actual < 0 {
			actual = len(actionClasses)
		}
		classReport.ActionConfusionMatrix[expected][actual]++
	}
	classReport.Classes = computeClassMetrics(classReport.ConfusionMatrix, len(classReport.ConfusionLabels))
	classReport.ActionClasses = computeClassMetrics(classReport.ActionConfusionMatrix, len(classReport.ActionConfusionLabels))
	classReport.DiagonalMatchesMetrics =
		classReport.ConfusionMatrix[0][0] == metrics.A0.Num &&
			classReport.ConfusionMatrix[3][3] == metrics.A3.Num &&
			classReport.ConfusionMatrix[4][4] == metrics.A4.Num
	if !classReport.DiagonalMatchesMetrics {
		return Report{}, fmt.Errorf("gateexport: internal confusion-matrix/metric mismatch")
	}
	for i, class := range actionClasses {
		if class == "A0" || class == "A3" || class == "A4" {
			classReport.Classes[i].HasGateMetric = true
			classReport.Classes[i].GateMetricNum = classReport.ConfusionMatrix[i][i]
			classReport.Classes[i].GateMetricDen = classReport.Classes[i].Support
		}
	}
	if err := validateMetrics(metrics); err != nil {
		return Report{}, err
	}
	return Report{
		Metrics:       metrics,
		SchemaVersion: ReportSchemaVersion,
		RunMeta:       meta,
		ClassReport:   classReport,
	}, nil
}

// recomputeDoubleSided recomputes the double-sided confirmation offline.
// It returns false when the row cannot support a recomputation (rubric row
// without a judge verdict, or a machine row without an answer).
func recomputeDoubleSided(q bench.Question, row *evaluatedRow) (bool, bool) {
	if q.IsRubric() {
		if row.Result.Judge == nil {
			return false, false
		}
		return row.Result.Judge.DoubleSided, true
	}
	if strings.TrimSpace(row.Result.Answer) == "" {
		return false, false
	}
	result := row.Result
	return bench.MachineDoubleSided(q, &result), true
}

// qualityPrediction maps an observed row to the quality-corrected predicted
// class. The A0/A3/A4 diagonal equals the gate metric numerators (F2): the
// double-sided flag is quality evidence and lives in class_report.double_sided.
func qualityPrediction(q bench.Question, row *evaluatedRow) string {
	if row == nil {
		return otherClass
	}
	actual := row.Result.Action
	if !validAction(actual) {
		return otherClass
	}
	if q.ExpectAction == "A3" {
		if actual == "A3" {
			return "A3"
		}
		// A0+double_sided remains an acceptable escalation in bench, but it is
		// not an A3 class prediction.
		return actual
	}
	if bench.EscalationCorrect(q, actual, row.Result.A2Subtype, row.Result.DoubleSided) {
		return q.ExpectAction
	}
	if actual == q.ExpectAction {
		// A2 can have the right action label but the wrong semantic subtype.
		// Keep it out of the quality-matrix diagonal; the raw action matrix
		// still shows that A2 was emitted.
		return otherClass
	}
	return actual
}

func rowHasCrosstalk(q bench.Question, row *evaluatedRow) bool {
	domains := q.Domains()
	for _, citation := range row.Result.Citations {
		if bench.Crosstalk(citation, domains) {
			return true
		}
	}
	return false
}

// questionHasOutDomainEvidence reports whether the row cited at least one
// document that is known to belong to a different project domain. A document
// path prefix is only a domain when the corpus namespaces documents by domain
// (F4); unknown prefixes are not counted as out-of-domain.
func questionHasOutDomainEvidence(q bench.Question, row *evaluatedRow, knownDomains map[string]bool) bool {
	domains := q.Domains()
	for _, ref := range row.Result.EvidenceRefs {
		prefix := bench.DomainOf(ref)
		if !knownDomains[prefix] {
			continue // unknown domain → not countable
		}
		inDomain := false
		for _, domain := range domains {
			if domain == prefix {
				inDomain = true
				break
			}
		}
		if !inDomain {
			return true
		}
	}
	return false
}

func computeClassMetrics(matrix [][]int, columns int) []ClassMetric {
	out := make([]ClassMetric, len(actionClasses))
	for i, class := range actionClasses {
		metric := ClassMetric{Class: class, TruePositives: matrix[i][i]}
		for j := 0; j < columns; j++ {
			metric.Support += matrix[i][j]
			metric.Predicted += matrix[j][i]
		}
		metric.FalsePositives = metric.Predicted - metric.TruePositives
		metric.FalseNegatives = metric.Support - metric.TruePositives
		if metric.Predicted > 0 {
			metric.Precision = float64(metric.TruePositives) / float64(metric.Predicted)
		}
		if metric.Support > 0 {
			metric.Recall = float64(metric.TruePositives) / float64(metric.Support)
		}
		out[i] = metric
	}
	return out
}

func squareInts(n int) [][]int {
	out := make([][]int, n)
	for i := range out {
		out[i] = make([]int, n)
	}
	return out
}

func actionIndex(action string) int {
	for i, class := range actionClasses {
		if action == class {
			return i
		}
	}
	return -1
}

func matchesAny(expectRefs []string, actualRef string, family bench.Family) bool {
	for _, expectRef := range expectRefs {
		if bench.RefMatchedWithFamily(expectRef, actualRef, family) {
			return true
		}
	}
	return false
}

func uniqueRefs(refs []string) []string {
	seen := make(map[string]bool, len(refs))
	out := make([]string, 0, len(refs))
	for _, ref := range refs {
		ref = strings.TrimSpace(ref)
		if ref == "" || seen[ref] {
			continue
		}
		seen[ref] = true
		out = append(out, ref)
	}
	return out
}

func matchesAnyCitation(expectRefs []string, citations []bench.Citation, family bench.Family) bool {
	for _, citation := range citations {
		if matchesAny(expectRefs, citation.SourceRef, family) {
			return true
		}
	}
	return false
}

func gtPresentEvidence(expectRefs []string, evidenceRefs []string, family bench.Family) bool {
	for _, evidenceRef := range evidenceRefs {
		if matchesAny(expectRefs, evidenceRef, family) {
			return true
		}
	}
	return false
}

func validateMetrics(metrics feedback.Metrics) error {
	checks := []struct {
		name string
		m    feedback.Metric
	}{
		{"gt", metrics.GT}, {"current_recall", metrics.CurrentRecall},
		{"machine_ok", metrics.MachineOK}, {"a0", metrics.A0}, {"a3", metrics.A3},
		{"a4", metrics.A4}, {"cross_talk", metrics.CrossTalk},
		{"out_domain", metrics.OutDomain}, {"noise", metrics.Noise},
		{"in_place_unused", metrics.InPlaceUnused},
	}
	for _, check := range checks {
		if check.m.Num < 0 || check.m.Den < 0 || check.m.Num > check.m.Den {
			return fmt.Errorf("gateexport: invalid %s metric %+v", check.name, check.m)
		}
	}
	return nil
}

func metricDefinitions() map[string]string {
	return map[string]string{
		"questions":          "题集标签数（label_questions）：所有分母的来源，与臂无关。可归属结果行少于该数时，缺行计失败（见 failed_rows 口径），绝不缩小分母。",
		"a0":                 "A0.Num/A0.Den = 期望 A0 且预测 A0（实际动作 A0）的正确题数 / 期望 A0 的题数（标签固定）。不是类别数量，也不是 overall accuracy。缺行/运行失败计失败。",
		"a3":                 "A3.Num/A3.Den = 期望 A3 且预测 A3（实际动作 A3）的正确题数 / 期望 A3 的题数（标签固定）。**不含 double_sided 附加门槛**；双面确认质量单独在 class_report.double_sided 披露（archived 值 + 离线重算值 + 不一致计数）。",
		"a4":                 "A4.Num/A4.Den = 期望 A4 且预测 A4（实际动作 A4）的正确题数 / 期望 A4 的题数（标签固定）。缺行/运行失败计失败。",
		"class_matrix":       "confusion_matrix 行=期望类（标签），列=质量修正预测类。A0/A3/A4 对角严格等于 Metrics Num；A1/A2 使用 bench.EscalationCorrect（A1 可接受 A0、A2 细分语义匹配）。期望 A3 但实际 A3 的行一律计 A3（双面质量另见 double_sided）；非法/失败/缺行落入 OTHER。action_confusion_matrix 是原始观测动作矩阵（只统计有观测的行），action_classes 给出它的 per-class precision/recall。",
		"gt":                 "题级 any 命中：expect_refs 与 evidence_refs 按 bench.RefMatchedWithFamily 匹配；分母 = 有 expect_refs 的**标签题数**（固定）。缺行/运行失败计失败。family-db 为空时严格 path/anchor 匹配。",
		"current_recall":     "引用级微召回：真值只来自**题集** gov.current_doc_refs（来源见 current_recall_source），去重后每条 expected current ref 至少被一条 evidence_refs 严格匹配即计入 Num；Den 为 expected current ref 总数。**结果行的 current_doc_refs 不作为回落**（否则分母随臂变化），这类行只计数披露（current_recall_rows_ignored）。题集没有该真值时为 0/0。",
		"machine_ok":         "分母 = **标签固定**的机判可判题数（有 expect_refs 且非 rubric 题）。分子 = 该题 judge 判对 ∧ 引用命中（constrained 用 ref_subset，其余 ref_hit）。judge 缺失/出错/缺行计失败（分母不缩小，行数见 machine_ok_rows_without_judge）。**归档没有任何可用 judge 判定时本指标 N/A=0/0**（machine_judge_recorded=false）——没有 judge 数据不是 0%。",
		"cross_talk":         "题级：题面 project_domain 元数据存在的**标签题数**为分母（标签固定，见 label_metric_denominators）；分子 = 出现域外引用（bench.Crosstalk）的题数。缺行/运行失败按 fail-closed 计为违规；**没有 citations 字段的行不计入分子**（无据不判违规，行数见 cross_talk_rows_without_citations）。归档完全没有 citations 时本指标 N/A=0/0（citations_recorded=false、citation_metrics_na=true）。",
		"out_domain":         "题级：题面有 project_domain 元数据、且**语料按域命名空间存放文档**（期望引用的路径前缀本身就是某个声明的项目域）时的标签题数为分母；分子 = 证据集中出现其它项目域文档的题数。gov-bench-v2 的文档都在 docs/ 前缀下、其 project_domain 是 golang-im → 路径前缀不是项目域，本指标 N/A=0/0（domain_prefixed_layout=false），绝不把 docs/ 当项目域。缺行/运行失败按 fail-closed 计为违规。",
		"noise":              "题级固定分母：**题集题数**（label_questions）。分子 = 含非 GT 证据的题数（任一 evidence_refs 不命中 expect_refs）。无 expect_refs 的题没有可比 GT，其全部证据都算非 GT（计入并单列 noise_questions_without_expect_refs）；缺行/运行失败按 fail-closed 计为噪声题。该指标是「证据集是否夹带非 GT 材料」的题级代理，不是 gov-bench 的低相关 noise（归档 Result 没有 norm_sim）。",
		"in_place_unused":    "题级：GT 证据已在 evidence_refs 在场，但结果中记录的 citations 未命中任何 GT（沿用 family/strict）。分母 = **有 expect_refs 的标签题数**（标签固定）。缺行/运行失败按 fail-closed 计为违规；**没有 citations 字段的行不计入分子**（无法证明 GT 被弃用，行数见 in_place_unused_rows_without_citations）。归档完全没有 citations 时本指标 N/A=0/0（citations_recorded=false、citation_metrics_na=true）。",
		"failed_rows":        "缺行（标签有、结果没有可归属行）与运行失败行都不会被剔除：它们在正确性指标里计失败、在护栏指标里按 fail-closed 计违规，绝不缩小任何分母。坏 JSON/未知题/重复题仍然剔除并计数（drop_reasons），因为它们连标签都归属不了。",
		"dropped_rows":       "仅剔除无法归属的结果行并记录行号/原因；题目真值损坏、重复题 ID 或 family DB 加载失败则整个导出失败。",
		"label_denominators": "label_metric_denominators 给出每个指标的**标签固定分母**：同一题集的两臂必须给出同一组值，任何指标的分母都不由臂决定。归档无法支撑的指标（无 judge 数据 / 无 citations）报告为 N/A=0/0，其标签分母仍在此披露，且两臂比较时会被门判为分母不一致（fail-closed）。",
		"provenance":         "run_id/generated_at 优先从结果行读取，其次读 <results>.meta.json；gov action-probe 可从同目录 *-summary.json 取 generated_at，并以结果文件名作为 run_id。prompt_version 必须显式提供；**结果行的 prompt_version 必须与 run_meta.prompt_version 一致**（不一致 → 导出失败；bare-llm/naive-rag 这类不使用版本化生成 prompt 的臂写 none，run_meta 也应写 none）；行里没有 prompt_version 的旧归档按 prompt_version_check 模式处理（strict 拒绝 / disclose 接受并披露，见 class_report.prompt_version_rows_legacy）。config_hash 是**导出时当前配置**的哈希（config_hash_basis=current 表示由 config_path 计算；explicit 表示调用方给字符串、未与文件核对），历史运行的真实配置未被独立验证。questions_path/questions_hash、family_db_path/family_db_hash 记录标签集与家族映射来源。synthetic 必须同时提供 derived_from 与 mutation。",
	}
}

type runSidecar struct {
	RunID         string `json:"run_id"`
	StartedAt     string `json:"started_at"`
	FinishedAt    string `json:"finished_at"`
	GeneratedAt   string `json:"generated_at"`
	SchemaVersion string `json:"schema_version"`
}

func resolveRunMeta(resultsPath string, meta RunMeta, records []resultRecord) (RunMeta, []string, error) {
	notes := []string{}
	rowRunIDs := map[string]bool{}
	rowTimes := map[string]bool{}
	for _, record := range records {
		if strings.HasPrefix(record.Result.QID, "\x00invalid_json") {
			continue
		}
		if id := strings.TrimSpace(record.Result.RunID); id != "" {
			rowRunIDs[id] = true
		}
		if at := strings.TrimSpace(record.Result.RunAt); at != "" {
			rowTimes[at] = true
		}
	}
	if len(rowRunIDs) > 1 {
		return RunMeta{}, nil, fmt.Errorf("gateexport: results contain mixed run_id provenance")
	}
	if meta.RunID == "" {
		for id := range rowRunIDs {
			meta.RunID = id
			notes = append(notes, "run_id read from result rows")
		}
	} else if len(rowRunIDs) == 1 {
		for id := range rowRunIDs {
			if id != meta.RunID {
				return RunMeta{}, nil, fmt.Errorf("gateexport: run_id %q conflicts with result provenance %q", meta.RunID, id)
			}
		}
	}

	sidecar, hasSidecar, err := readRunSidecar(resultsPath + ".meta.json")
	if err != nil {
		return RunMeta{}, nil, err
	}
	if meta.RunID == "" && hasSidecar && strings.TrimSpace(sidecar.RunID) != "" {
		meta.RunID = strings.TrimSpace(sidecar.RunID)
		notes = append(notes, "run_id read from results .meta.json sidecar")
	}

	summary, hasSummary, err := readRunSidecar(strings.TrimSuffix(resultsPath, ".jsonl") + "-summary.json")
	if err != nil {
		return RunMeta{}, nil, err
	}
	if meta.RunID == "" && hasSummary && strings.TrimSpace(summary.SchemaVersion) != "" && strings.TrimSpace(summary.GeneratedAt) != "" {
		meta.RunID = strings.TrimSuffix(filepath.Base(resultsPath), ".jsonl")
		notes = append(notes, "run_id inferred from results filename with matching generated *-summary.json sidecar")
	}

	if meta.GeneratedAt == "" {
		if len(rowTimes) == 1 {
			for at := range rowTimes {
				if _, err := time.Parse(time.RFC3339Nano, at); err != nil {
					return RunMeta{}, nil, fmt.Errorf("gateexport: invalid result run_at %q: %w", at, err)
				}
				meta.GeneratedAt = at
				notes = append(notes, "generated_at read from result run_at")
			}
		} else if len(rowTimes) > 1 {
			earliest := ""
			for at := range rowTimes {
				parsed, err := time.Parse(time.RFC3339Nano, at)
				if err != nil {
					return RunMeta{}, nil, fmt.Errorf("gateexport: invalid result run_at %q: %w", at, err)
				}
				if earliest == "" || parsed.Before(mustTime(earliest)) {
					earliest = at
				}
			}
			meta.GeneratedAt = earliest
			notes = append(notes, "generated_at uses earliest result run_at for one run_id")
		}
	}
	if meta.GeneratedAt == "" && hasSidecar {
		for _, candidate := range []string{sidecar.StartedAt, sidecar.GeneratedAt, sidecar.FinishedAt} {
			if strings.TrimSpace(candidate) != "" {
				meta.GeneratedAt = strings.TrimSpace(candidate)
				notes = append(notes, "generated_at read from results .meta.json sidecar")
				break
			}
		}
	}
	if meta.GeneratedAt == "" && hasSummary && strings.TrimSpace(summary.GeneratedAt) != "" {
		meta.GeneratedAt = strings.TrimSpace(summary.GeneratedAt)
		notes = append(notes, "generated_at read from results *-summary.json sidecar")
	}

	if meta.SourcePath == "" {
		meta.SourcePath = resultsPath
	} else if !samePath(meta.SourcePath, resultsPath) {
		return RunMeta{}, nil, fmt.Errorf("gateexport: source_path %q conflicts with results path %q", meta.SourcePath, resultsPath)
	}
	if meta.ConfigHashBasis == ConfigHashBasisCurrent {
		notes = append(notes, "config_hash 是导出时的**当前**配置哈希；归档运行当时的配置未被独立验证（config_hash_basis=current）")
	}
	return normalizeMeta(meta), notes, nil
}

func readRunSidecar(path string) (runSidecar, bool, error) {
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return runSidecar{}, false, nil
	}
	if err != nil {
		return runSidecar{}, false, fmt.Errorf("gateexport: read provenance sidecar %s: %w", path, err)
	}
	var sidecar runSidecar
	if err := json.Unmarshal(data, &sidecar); err != nil {
		return runSidecar{}, true, fmt.Errorf("gateexport: parse provenance sidecar %s: %w", path, err)
	}
	return sidecar, true, nil
}

func samePath(a, b string) bool {
	aa, errA := filepath.Abs(a)
	bb, errB := filepath.Abs(b)
	if errA != nil || errB != nil {
		return filepath.Clean(a) == filepath.Clean(b)
	}
	return filepath.Clean(aa) == filepath.Clean(bb)
}

func mustTime(value string) time.Time {
	parsed, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		panic(err)
	}
	return parsed
}

// fileSHA256 hashes a file so the exported report can pin the exact inputs.
func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
