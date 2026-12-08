package bench

import (
	"bufio"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// EvidenceSchemaVersion 是 judge-v3 证据 sidecar / manifest 的独立 schema 标记。
const EvidenceSchemaVersion = "qaq-evidence-sidecar-v2"

// ErrEvidenceEntryMissing 表示 SourceRef 在 SQLite 中找不到精确锚点。
// 导出必须 fail-closed；不能用邻域重定位或静默省略替代精确证据。
var ErrEvidenceEntryMissing = errors.New("evidence entry missing")

// SourceRef 是 path#section~block_idx 的解析形态。
type SourceRef struct {
	Path     string
	Section  string
	BlockIdx int
}

// ParseSourceRef 解析严格的规范形式 path#section~block_idx；section 可为空。
// block_idx 只接受不带前导零/正号的十进制非负整数。section 使用最后一个 ~ 分隔，
// 因此 section 自身含 ~ 时可 round-trip；生产 anchor.Parse 仍按首个 ~ 分隔，二者在该边界上有意不同。
func ParseSourceRef(raw string) (SourceRef, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return SourceRef{}, fmt.Errorf("evidence: empty SourceRef")
	}
	hash := strings.IndexByte(s, '#')
	if hash <= 0 {
		return SourceRef{}, fmt.Errorf("evidence: invalid SourceRef %q (want path#section~block_idx)", raw)
	}
	rest := s[hash+1:]
	tilde := strings.LastIndexByte(rest, '~')
	if tilde < 0 {
		return SourceRef{}, fmt.Errorf("evidence: invalid SourceRef %q (missing ~block_idx)", raw)
	}
	blockText := rest[tilde+1:]
	n, err := strconv.Atoi(blockText)
	if err != nil || n < 0 || strconv.Itoa(n) != blockText {
		return SourceRef{}, fmt.Errorf("evidence: invalid SourceRef %q (non-canonical block_idx)", raw)
	}
	return SourceRef{Path: s[:hash], Section: rest[:tilde], BlockIdx: n}, nil
}

// String 还原规范 SourceRef；空 section 固定写作 path#~N。
func (r SourceRef) String() string {
	return fmt.Sprintf("%s#%s~%d", r.Path, r.Section, r.BlockIdx)
}

// FormatSourceRef 是 SourceRef.String 的函数形式。
func FormatSourceRef(r SourceRef) string { return r.String() }

// EvidenceDoc 是一条完整证据文本及其精确锚点。
type EvidenceDoc struct {
	SourceRef string `json:"source_ref"`
	Path      string `json:"path"`
	Section   string `json:"section"`
	BlockIdx  int    `json:"block_idx"`
	Text      string `json:"text"`
	Status    string `json:"status"`
	Version   int    `json:"version"`
}

// Validate 校验文档内锚点字段与 SourceRef 一致，防止 sidecar 漂移。
func (d EvidenceDoc) Validate() error {
	ref, err := ParseSourceRef(d.SourceRef)
	if err != nil {
		return err
	}
	if ref.String() != d.SourceRef {
		return fmt.Errorf("evidence: non-canonical SourceRef %q (want %q)", d.SourceRef, ref.String())
	}
	if d.Path != ref.Path || d.Section != ref.Section || d.BlockIdx != ref.BlockIdx {
		return fmt.Errorf("evidence: SourceRef fields disagree for %q", d.SourceRef)
	}
	return nil
}

// EvidenceRow 是一个 qid 的证据包；一行一个 qid。
type EvidenceRow struct {
	QID  string        `json:"qid"`
	Docs []EvidenceDoc `json:"docs"`
}

// EvidenceManifest 固定 results/questions 文件哈希、entries 逻辑快照哈希、sidecar 哈希与计数。
// 所有路径均为绝对路径，DB 哈希不是主文件字节哈希，因此 WAL checkpoint 不会造成假漂移。
// DB 哈希保守地覆盖整个 entries 表：无关条目写入也会按设计使 manifest 失效；evidence_sha256 固定 judge 的实际 sidecar 输入。
type EvidenceManifest struct {
	SchemaVersion   string `json:"schema_version"`
	ResultsPath     string `json:"results_path"`
	ResultsSHA256   string `json:"results_sha256"`
	QuestionsPath   string `json:"questions_path"`
	QuestionsSHA256 string `json:"questions_sha256"`
	DBPath          string `json:"db_path"`
	DBEntriesSHA256 string `json:"db_entries_sha256"`
	EvidenceSHA256  string `json:"evidence_sha256"`
	Rows            int    `json:"rows"`
	Docs            int    `json:"docs"`
	Missing         int    `json:"missing"`
	GeneratedAt     string `json:"generated_at"`
}

// FileSHA256 返回文件内容的 SHA-256（小写 hex）。
func FileSHA256(path string) (string, error) {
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

// SHA256Bytes 返回字节内容的 SHA-256（小写 hex）。
func SHA256Bytes(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// evidenceDBHashRow 保留 NULL 与空字符串的区别，并固定 JSON 字段顺序。
type evidenceDBHashRow struct {
	ID       sql.NullString `json:"id"`
	Path     sql.NullString `json:"path"`
	Section  sql.NullString `json:"section"`
	BlockIdx sql.NullInt64  `json:"block_idx"`
	Text     sql.NullString `json:"text"`
	Status   sql.NullString `json:"status"`
	Version  sql.NullInt64  `json:"version"`
}

// EvidenceDBEntriesSHA256 计算 entries 表的确定性逻辑快照哈希。
// 只读连接会看到 WAL 中已提交行；按完整行内容排序后逐行 JSON 编码，
// 因此 checkpoint 只移动主文件/WAL 字节，不改变该哈希。
// 该哈希保守覆盖整个 entries 表，无关条目写入也会按设计使 manifest 失效；judge 输入由 sidecar evidence_sha256 单独固定。
func EvidenceDBEntriesSHA256(dbPath string) (string, error) {
	db, err := openEvidenceDBReadOnly(dbPath)
	if err != nil {
		return "", err
	}
	defer func() { _ = db.Close() }()
	rows, err := db.Query(`SELECT id, path, section, block_idx, text, status, version
		FROM entries
		ORDER BY path, section, block_idx, version, status, id, text`)
	if err != nil {
		return "", fmt.Errorf("evidence: query entries snapshot: %w", err)
	}
	defer func() { _ = rows.Close() }()
	h := sha256.New()
	_, _ = io.WriteString(h, "qaq-evidence-entries-v2\n")
	enc := json.NewEncoder(h)
	for rows.Next() {
		var row evidenceDBHashRow
		if err := rows.Scan(&row.ID, &row.Path, &row.Section, &row.BlockIdx, &row.Text, &row.Status, &row.Version); err != nil {
			return "", fmt.Errorf("evidence: scan entries snapshot: %w", err)
		}
		if err := enc.Encode(row); err != nil {
			return "", fmt.Errorf("evidence: encode entries snapshot: %w", err)
		}
	}
	if err := rows.Err(); err != nil {
		return "", fmt.Errorf("evidence: iterate entries snapshot: %w", err)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func openEvidenceDBReadOnly(dbPath string) (*sql.DB, error) {
	if strings.TrimSpace(dbPath) == "" {
		return nil, fmt.Errorf("evidence: db path required")
	}
	abs, err := filepath.Abs(dbPath)
	if err != nil {
		return nil, fmt.Errorf("evidence: resolve db path %s: %w", dbPath, err)
	}
	dsn := "file:" + filepathToSlash(abs) + "?mode=ro&_pragma=busy_timeout(10000)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("evidence: open db %s: %w", abs, err)
	}
	return db, nil
}

// LoadEvidenceSidecar 读取 JSONL sidecar，并拒绝重复 qid 或锚点字段不一致。
func LoadEvidenceSidecar(path string) (map[string][]EvidenceDoc, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	out := make(map[string][]EvidenceDoc)
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 64<<20)
	line := 0
	for sc.Scan() {
		line++
		raw := strings.TrimSpace(sc.Text())
		if raw == "" {
			continue
		}
		var row EvidenceRow
		if err := json.Unmarshal([]byte(raw), &row); err != nil {
			return nil, fmt.Errorf("evidence: parse sidecar line %d: %w", line, err)
		}
		if strings.TrimSpace(row.QID) == "" {
			return nil, fmt.Errorf("evidence: sidecar line %d has empty qid", line)
		}
		if _, exists := out[row.QID]; exists {
			return nil, fmt.Errorf("evidence: duplicate qid %q in sidecar", row.QID)
		}
		if row.Docs == nil {
			row.Docs = []EvidenceDoc{}
		}
		for i := range row.Docs {
			if err := row.Docs[i].Validate(); err != nil {
				return nil, fmt.Errorf("evidence: sidecar line %d doc %d: %w", line, i+1, err)
			}
		}
		out[row.QID] = row.Docs
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// LoadEvidenceManifest 读取证据 manifest。
func LoadEvidenceManifest(path string) (EvidenceManifest, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return EvidenceManifest{}, err
	}
	var manifest EvidenceManifest
	if err := json.Unmarshal(data, &manifest); err != nil {
		return EvidenceManifest{}, fmt.Errorf("evidence: parse manifest: %w", err)
	}
	return manifest, nil
}

// VerifyEvidenceManifest 校验 schema、绝对路径、results/questions 文件哈希与 entries 逻辑快照哈希。
func VerifyEvidenceManifest(manifest EvidenceManifest, resultsPath, questionsPath, dbPath string) error {
	if manifest.SchemaVersion != EvidenceSchemaVersion {
		return fmt.Errorf("evidence: unsupported manifest schema %q", manifest.SchemaVersion)
	}
	pathChecks := []struct {
		name string
		path string
	}{
		{"results_path", manifest.ResultsPath}, {"questions_path", manifest.QuestionsPath}, {"db_path", manifest.DBPath},
	}
	for _, check := range pathChecks {
		if !filepath.IsAbs(check.path) {
			return fmt.Errorf("evidence: manifest %s must be absolute, got %q", check.name, check.path)
		}
	}
	fileChecks := []struct {
		name string
		path string
		want string
	}{
		{"results", resultsPath, manifest.ResultsSHA256},
		{"questions", questionsPath, manifest.QuestionsSHA256},
	}
	for _, check := range fileChecks {
		if check.want == "" {
			return fmt.Errorf("evidence: manifest missing %s SHA-256", check.name)
		}
		got, err := FileSHA256(check.path)
		if err != nil {
			return fmt.Errorf("evidence: hash %s %s: %w", check.name, check.path, err)
		}
		if got != check.want {
			return fmt.Errorf("evidence: %s SHA-256 mismatch: manifest=%s current=%s", check.name, check.want, got)
		}
	}
	if manifest.DBEntriesSHA256 == "" {
		return fmt.Errorf("evidence: manifest missing db_entries_sha256")
	}
	gotDB, err := EvidenceDBEntriesSHA256(dbPath)
	if err != nil {
		return fmt.Errorf("evidence: hash db entries %s: %w", dbPath, err)
	}
	if gotDB != manifest.DBEntriesSHA256 {
		return fmt.Errorf("evidence: db entries SHA-256 mismatch: manifest=%s current=%s", manifest.DBEntriesSHA256, gotDB)
	}
	if manifest.Missing != 0 {
		return fmt.Errorf("evidence: manifest reports %d missing entries", manifest.Missing)
	}
	return nil
}

// VerifyEvidenceSidecarHash 在任何 LLM 调用前校验 sidecar 文件字节未被篡改。
func VerifyEvidenceSidecarHash(manifest EvidenceManifest, sidecarPath string) error {
	if manifest.EvidenceSHA256 == "" {
		return fmt.Errorf("evidence: manifest missing evidence_sha256")
	}
	got, err := FileSHA256(sidecarPath)
	if err != nil {
		return fmt.Errorf("evidence: hash sidecar %s: %w", sidecarPath, err)
	}
	if got != manifest.EvidenceSHA256 {
		return fmt.Errorf("evidence: sidecar SHA-256 mismatch: manifest=%s current=%s", manifest.EvidenceSHA256, got)
	}
	return nil
}

// VerifyEvidenceSidecarCounts 校验 manifest 的 rows/docs 计数与 sidecar 实际内容一致。
func VerifyEvidenceSidecarCounts(manifest EvidenceManifest, rows map[string][]EvidenceDoc) error {
	docs := 0
	for _, row := range rows {
		docs += len(row)
	}
	if manifest.Rows != len(rows) || manifest.Docs != docs {
		return fmt.Errorf("evidence: sidecar count mismatch: manifest rows=%d docs=%d, actual rows=%d docs=%d",
			manifest.Rows, manifest.Docs, len(rows), docs)
	}
	return nil
}

// LoadEvidenceFromDB 按 qid 的 SourceRef 列表从 SQLite 只读导出完整证据文本。
// 每个 ref 精确匹配 (path, section, block_idx)；同锚点多版本时按 active/pending/historical、version 择优。
func LoadEvidenceFromDB(dbPath string, refsByQID map[string][]string) (map[string][]EvidenceDoc, error) {
	db, err := openEvidenceDBReadOnly(dbPath)
	if err != nil {
		return nil, err
	}
	defer func() { _ = db.Close() }()
	stmt, err := db.Prepare(`SELECT path, section, block_idx, COALESCE(text,''), COALESCE(status,''), COALESCE(version,0)
		FROM entries
		WHERE path=? AND section=? AND block_idx=?
		ORDER BY CASE status WHEN 'active' THEN 0 WHEN 'pending' THEN 1 ELSE 2 END, version DESC, id
		LIMIT 1`)
	if err != nil {
		return nil, fmt.Errorf("evidence: prepare entry lookup: %w", err)
	}
	defer func() { _ = stmt.Close() }()

	qids := make([]string, 0, len(refsByQID))
	for qid := range refsByQID {
		qids = append(qids, qid)
	}
	sort.Strings(qids)
	out := make(map[string][]EvidenceDoc, len(refsByQID))
	for _, qid := range qids {
		docs := make([]EvidenceDoc, 0, len(refsByQID[qid]))
		seen := make(map[string]bool)
		for _, raw := range refsByQID[qid] {
			ref, err := ParseSourceRef(raw)
			if err != nil {
				return nil, fmt.Errorf("evidence: qid %s: %w", qid, err)
			}
			canonical := ref.String()
			if seen[canonical] {
				continue
			}
			seen[canonical] = true
			var doc EvidenceDoc
			if err := stmt.QueryRow(ref.Path, ref.Section, ref.BlockIdx).Scan(
				&doc.Path, &doc.Section, &doc.BlockIdx, &doc.Text, &doc.Status, &doc.Version,
			); err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					return nil, fmt.Errorf("%w: %s (qid=%s)", ErrEvidenceEntryMissing, canonical, qid)
				}
				return nil, fmt.Errorf("evidence: lookup %s: %w", canonical, err)
			}
			doc.SourceRef = canonical
			docs = append(docs, doc)
		}
		out[qid] = docs
	}
	return out, nil
}

func filepathToSlash(path string) string {
	return strings.ReplaceAll(path, "\\", "/")
}
