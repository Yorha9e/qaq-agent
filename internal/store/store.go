// Package store 是 SQLite 持久层（modernc.org/sqlite + sqlx）。
// 事实源：条目/块/向量/关系/事件/项目。向量索引是可重建派生物（丢可重建）。
// 事件流 append-only + 哈希链；写路径经内存互斥串行化 + SQLite 事务保证原子。
package store

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/Yorha9e/qaq-agent/internal/gov"
	"github.com/jmoiron/sqlx"
	_ "modernc.org/sqlite"
)

// Store 持有 DB 连接与写串行化互斥。
type Store struct {
	db *sqlx.DB
	mu sync.Mutex // 写串行化（单进程内）
}

// Open 打开（必要时建库并迁移）SQLite。
func Open(path string) (*Store, error) {
	dsn := "file:" + path + "?_pragma=busy_timeout(10000)&_pragma=journal_mode(WAL)"
	db, err := sqlx.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("store: open %s: %w", path, err)
	}
	db.SetMaxOpenConns(4)
	db.SetMaxIdleConns(4)
	db.SetConnMaxLifetime(0)
	if err := db.Ping(); err != nil {
		return nil, fmt.Errorf("store: ping: %w", err)
	}
	s := &Store{db: db}
	if err := s.migrate(); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

// OpenReadOnly 以 SQLite mode=ro 打开既有数据库。
//
// 事实说明（不要当成「什么都不会发生」）：
//   - **不创建主库文件**：路径不存在直接报错（避免误建空库）；
//   - **不执行迁移**：只读连接下没有 schema 变更；
//   - **但 SQLite 在 WAL 模式下会创建 sidecar**：`-shm`（共享内存索引）与 `-wal`
//     （预写日志）会出现在**库目录**里 —— 因此**库目录必须可写**。
//     只读目录下的 WAL 库会打开失败；非 WAL 库不受影响。
//   - 另一个副作用：WAL 库若存在未 checkpoint 的已提交事务，只读方会读到
//     checkpoint **之前**的状态（少读）。用 InspectSnapshot 检查并显式披露。
func OpenReadOnly(path string) (*Store, error) {
	if path == "" {
		return nil, fmt.Errorf("store: open read-only: path required")
	}
	if _, err := os.Stat(path); err != nil {
		return nil, fmt.Errorf("store: open read-only %s: %w", path, err)
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("store: resolve read-only path %s: %w", path, err)
	}
	dsn := "file:" + filepath.ToSlash(abs) + "?mode=ro&_pragma=busy_timeout(10000)&_pragma=query_only(ON)"
	db, err := sqlx.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("store: open read-only %s: %w", path, err)
	}
	db.SetMaxOpenConns(4)
	db.SetMaxIdleConns(4)
	db.SetConnMaxLifetime(0)
	if err := db.Ping(); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("store: ping read-only %s: %w", path, err)
	}
	return &Store{db: db}, nil
}

// JournalMode 返回当前连接的 journal_mode（只读查询，不改变模式）。
func (s *Store) JournalMode() (string, error) {
	if s == nil || s.db == nil {
		return "", fmt.Errorf("store: journal mode: nil store")
	}
	var mode string
	if err := s.db.Get(&mode, "PRAGMA journal_mode"); err != nil {
		return "", err
	}
	return strings.TrimSpace(mode), nil
}

// Close 关闭库。
func (s *Store) Close() error { return s.db.Close() }

const schema = `
CREATE TABLE IF NOT EXISTS entries(
  id               TEXT PRIMARY KEY,
  content_hash     TEXT UNIQUE,
  path             TEXT,
  section          TEXT,
  block_idx        INTEGER,
  quote_prefix     TEXT,
  quote_suffix     TEXT,
  text             TEXT,
  scope            TEXT,
  project_id       TEXT,
  status           TEXT,
  source_type      TEXT,
  source_file_hash TEXT,
  version          INTEGER,
  supersedes_id    TEXT,
  created_seq      INTEGER,
  updated_seq      INTEGER
);
CREATE INDEX IF NOT EXISTS idx_entries_project_status ON entries(project_id, status);
CREATE INDEX IF NOT EXISTS idx_entries_path ON entries(path);
CREATE INDEX IF NOT EXISTS idx_entries_sfhash ON entries(source_file_hash);

CREATE TABLE IF NOT EXISTS relations(
  from_id  TEXT,
  relation TEXT,
  to_id    TEXT,
  PRIMARY KEY(from_id, relation, to_id)
);
CREATE INDEX IF NOT EXISTS idx_rel_from ON relations(from_id, relation);

CREATE TABLE IF NOT EXISTS chunks(
  chunk_id   TEXT PRIMARY KEY,
  text       TEXT,
  entry_ids  TEXT,
  project_id TEXT,
  scope      TEXT,
  status     TEXT
);

CREATE TABLE IF NOT EXISTS vectors(
  chunk_id  TEXT PRIMARY KEY,
  embedding BLOB,
  dim       INTEGER
);

CREATE TABLE IF NOT EXISTS events(
  seq       INTEGER PRIMARY KEY AUTOINCREMENT,
  wall_ts   INTEGER,
  actor     TEXT,
  payload   TEXT,
  prev_hash TEXT,
  hash      TEXT
);

-- Feedback shadow idempotency is written in the same IMMEDIATE transaction as
-- the event insert. The composite key is scoped; seq is the original event.
CREATE TABLE IF NOT EXISTS feedback_idempotency(
  scope TEXT NOT NULL,
  key   TEXT NOT NULL,
  seq   INTEGER NOT NULL,
  PRIMARY KEY(scope, key)
);
CREATE INDEX IF NOT EXISTS idx_feedback_idempotency_seq ON feedback_idempotency(seq);

CREATE TABLE IF NOT EXISTS projects(
  id    TEXT PRIMARY KEY,
  name  TEXT,
  scope TEXT
);

CREATE TABLE IF NOT EXISTS meta(
  k TEXT PRIMARY KEY,
  v TEXT
);

CREATE TABLE IF NOT EXISTS gov_manifest(
  manifest_key  TEXT PRIMARY KEY,
  project_id    TEXT,
  doc_id        TEXT,
  head_commit   TEXT,
  schema_version TEXT,
  body          TEXT,
  updated_at    INTEGER
);
CREATE INDEX IF NOT EXISTS idx_gov_manifest_project ON gov_manifest(project_id, doc_id);
CREATE INDEX IF NOT EXISTS idx_gov_manifest_head ON gov_manifest(head_commit);
`

func (s *Store) migrate() error {
	_, err := s.db.Exec(schema)
	if err != nil {
		return fmt.Errorf("store: migrate: %w", err)
	}
	return nil
}

// ---- 哈希助手（确定性，幂等靠它）----

// SourceFileHash 源文件内容哈希（ingest 幂等/变更检测）。
func SourceFileHash(content string) string {
	sum := sha256.Sum256([]byte(content))
	return hex.EncodeToString(sum[:])
}

// ContentHash 条目内容哈希（含定位维度，UNIQUE 去重键）。
func ContentHash(scope, project, path, section string, block int, text string) string {
	key := fmt.Sprintf("%s\x1f%s\x1f%s\x1f%s\x1f%d\x1f%s", scope, project, path, section, block, text)
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])
}

// EntryID 由 content_hash 派生稳定条目 ID（内容同则 ID 同→幂等）。
func EntryID(contentHash string) string {
	if len(contentHash) > 24 {
		return "e_" + contentHash[:24]
	}
	return "e_" + contentHash
}

// ChunkID 由条目 ID 派生（1 条目 = 1 chunk）。
func ChunkID(entryID string) string { return "c_" + entryID[2:] }

// ---- 行类型 ----

// EntryRow/RelationRow 保留既有公开名称；底层类型放在 gov 的只读视图中，
// 让 gov.CollectStore 能通过接口消费 *Store 而不形成循环依赖。
type EntryRow = gov.StoreEntry

type RelationRow = gov.StoreRelation

type ChunkRow struct {
	ChunkID   string `db:"chunk_id"`
	Text      string `db:"text"`
	EntryIDs  string `db:"entry_ids"` // JSON 数组
	ProjectID string `db:"project_id"`
	Scope     string `db:"scope"`
	Status    string `db:"status"`
}

type VectorRow struct {
	ChunkID   string `db:"chunk_id"`
	Embedding []byte `db:"embedding"`
	Dim       int    `db:"dim"`
}

type EventRow struct {
	Seq      int64  `db:"seq"`
	WallTs   int64  `db:"wall_ts"`
	Actor    string `db:"actor"`
	Payload  string `db:"payload"`
	PrevHash string `db:"prev_hash"`
	Hash     string `db:"hash"`
}

type ProjectRow struct {
	ID    string `db:"id"`
	Name  string `db:"name"`
	Scope string `db:"scope"`
}

// EntryIDsJSON 解析 chunk.entry_ids。
func (c ChunkRow) EntryIDList() []string {
	var ids []string
	_ = json.Unmarshal([]byte(c.EntryIDs), &ids)
	return ids
}
