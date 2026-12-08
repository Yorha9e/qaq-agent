package bench

import (
	"bufio"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestSourceRefRoundTrip(t *testing.T) {
	cases := []struct {
		raw  string
		want SourceRef
	}{
		{"docs/a.md#构建~2", SourceRef{Path: "docs/a.md", Section: "构建", BlockIdx: 2}},
		{"notes/meeting.txt#~0", SourceRef{Path: "notes/meeting.txt", Section: "", BlockIdx: 0}},
		{"a/b.md#section~12", SourceRef{Path: "a/b.md", Section: "section", BlockIdx: 12}},
		{"docs/a.md#section~with~tilde~2", SourceRef{Path: "docs/a.md", Section: "section~with~tilde", BlockIdx: 2}},
	}
	for _, tc := range cases {
		got, err := ParseSourceRef(tc.raw)
		if err != nil {
			t.Fatalf("ParseSourceRef(%q): %v", tc.raw, err)
		}
		if got != tc.want {
			t.Fatalf("ParseSourceRef(%q)=%+v want %+v", tc.raw, got, tc.want)
		}
		if formatted := FormatSourceRef(got); formatted != tc.raw {
			t.Fatalf("FormatSourceRef(%+v)=%q want %q", got, formatted, tc.raw)
		}
	}
	for _, raw := range []string{"", "docs/a.md", "docs/a.md#构建", "docs/a.md#构建~x", "docs/a.md#构建~-1", "docs/a.md#构建~01", "docs/a.md#构建~+1", "docs/a.md#构建~-0"} {
		if _, err := ParseSourceRef(raw); err == nil {
			t.Errorf("ParseSourceRef(%q) should fail", raw)
		}
	}
}

func TestEvidenceSidecarRoundTrip(t *testing.T) {
	rows := []EvidenceRow{
		{QID: "q1", Docs: []EvidenceDoc{{SourceRef: "docs/a.md#构建~2", Path: "docs/a.md", Section: "构建", BlockIdx: 2, Text: "完整证据\n第二行", Status: "active", Version: 3}}},
		{QID: "q2", Docs: []EvidenceDoc{}},
	}
	path := filepath.Join(t.TempDir(), "q.evidence.jsonl")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	w := bufio.NewWriter(f)
	enc := json.NewEncoder(w)
	for i := range rows {
		if err := enc.Encode(&rows[i]); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Flush(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	got, err := LoadEvidenceSidecar(path)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got["q1"], rows[0].Docs) {
		t.Fatalf("q1 docs mismatch: got %+v want %+v", got["q1"], rows[0].Docs)
	}
	if docs, ok := got["q2"]; !ok || docs == nil || len(docs) != 0 {
		t.Fatalf("q2 empty docs not preserved: %+v", got["q2"])
	}
}

func TestLoadEvidenceFromDBExactLookupAndMissing(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "bench.db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`CREATE TABLE entries(id TEXT PRIMARY KEY, path TEXT, section TEXT, block_idx INTEGER, text TEXT, status TEXT, version INTEGER)`)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`INSERT INTO entries VALUES('e1','docs/a.md','构建',2,'完整证据','active',3)`)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	got, err := LoadEvidenceFromDB(dbPath, map[string][]string{"q1": {"docs/a.md#构建~2"}})
	if err != nil {
		t.Fatal(err)
	}
	want := EvidenceDoc{SourceRef: "docs/a.md#构建~2", Path: "docs/a.md", Section: "构建", BlockIdx: 2, Text: "完整证据", Status: "active", Version: 3}
	if len(got["q1"]) != 1 || got["q1"][0] != want {
		t.Fatalf("lookup=%+v want %+v", got["q1"], want)
	}
	_, err = LoadEvidenceFromDB(dbPath, map[string][]string{"q1": {"docs/a.md#构建~3"}})
	if !errors.Is(err, ErrEvidenceEntryMissing) {
		t.Fatalf("missing block error=%v want ErrEvidenceEntryMissing", err)
	}
}

func TestEvidenceManifestHashAndCounts(t *testing.T) {
	dir := t.TempDir()
	resultsPath := filepath.Join(dir, "results.jsonl")
	questionsPath := filepath.Join(dir, "questions.jsonl")
	dbPath := filepath.Join(dir, "bench.db")
	sidecarPath := filepath.Join(dir, "q.evidence.jsonl")
	for path, data := range map[string]string{resultsPath: "results\n", questionsPath: "questions\n", sidecarPath: "sidecar\n"} {
		if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE entries(id TEXT PRIMARY KEY, path TEXT, section TEXT, block_idx INTEGER, text TEXT, status TEXT, version INTEGER)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO entries VALUES('e1','docs/a.md','章节',0,'evidence','active',1)`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	resultsHash, _ := FileSHA256(resultsPath)
	questionsHash, _ := FileSHA256(questionsPath)
	dbHash, err := EvidenceDBEntriesSHA256(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	manifest := EvidenceManifest{
		SchemaVersion: EvidenceSchemaVersion,
		ResultsPath:   resultsPath, ResultsSHA256: resultsHash,
		QuestionsPath: questionsPath, QuestionsSHA256: questionsHash,
		DBPath: dbPath, DBEntriesSHA256: dbHash,
		EvidenceSHA256: SHA256Bytes([]byte("sidecar\n")),
		Rows:           1, Docs: 2,
	}
	if err := VerifyEvidenceManifest(manifest, resultsPath, questionsPath, dbPath); err != nil {
		t.Fatal(err)
	}
	if err := VerifyEvidenceSidecarHash(manifest, sidecarPath); err != nil {
		t.Fatal(err)
	}
	if err := VerifyEvidenceSidecarCounts(manifest, map[string][]EvidenceDoc{"q": {{Text: "a"}, {Text: "b"}}}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(resultsPath, []byte("changed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := VerifyEvidenceManifest(manifest, resultsPath, questionsPath, dbPath); err == nil {
		t.Fatal("expected hash mismatch after results changed")
	}
	if err := os.WriteFile(sidecarPath, []byte("tampered\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := VerifyEvidenceSidecarHash(manifest, sidecarPath); err == nil {
		t.Fatal("expected sidecar hash mismatch after tamper")
	}
}

func TestEvidenceDBEntriesSHA256WALVisibleAndCheckpointStable(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "wal.db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if _, err := db.Exec(`PRAGMA journal_mode=WAL`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`PRAGMA wal_autocheckpoint=0`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE entries(id TEXT PRIMARY KEY, path TEXT, section TEXT, block_idx INTEGER, text TEXT, status TEXT, version INTEGER)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO entries VALUES('e1','docs/a.md','章节',0,'wal-visible','active',1)`); err != nil {
		t.Fatal(err)
	}
	beforeCheckpoint, err := EvidenceDBEntriesSHA256(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
		t.Fatal(err)
	}
	afterCheckpoint, err := EvidenceDBEntriesSHA256(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if beforeCheckpoint != afterCheckpoint {
		t.Fatalf("checkpoint changed logical hash: before=%s after=%s", beforeCheckpoint, afterCheckpoint)
	}
	if _, err := db.Exec(`INSERT INTO entries VALUES('e2','docs/b.md','章节',0,'new-row','active',1)`); err != nil {
		t.Fatal(err)
	}
	afterInsert, err := EvidenceDBEntriesSHA256(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if afterInsert == afterCheckpoint {
		t.Fatal("logical hash must change after a committed entries insert")
	}
}
