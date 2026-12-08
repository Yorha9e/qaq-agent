// Package thread 是客户端线程持久化（本地 SQLite，路径可配）。
// 历史只进 P2 的 L5，永不进证据位（语境与证据分离）；线程默认项目支撑 P0 归属继承。
package thread

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"github.com/Yorha9e/qaq-agent/internal/prompt"
	"github.com/jmoiron/sqlx"
	_ "modernc.org/sqlite"
)

// Store 线程库。
type Store struct {
	db *sqlx.DB
	mu sync.Mutex
}

type threadRow struct {
	ID        string `db:"id"`
	ProjectID string `db:"project_id"`
}

type turnRow struct {
	ThreadID string `db:"thread_id"`
	Seq      int    `db:"seq"`
	Q        string `db:"q"`
	A        string `db:"a"`
}

const threadSchema = `
CREATE TABLE IF NOT EXISTS threads(id TEXT PRIMARY KEY, project_id TEXT);
CREATE TABLE IF NOT EXISTS turns(thread_id TEXT, seq INTEGER, q TEXT, a TEXT, PRIMARY KEY(thread_id, seq));
`

// Open 打开（必要时建）线程库。
func Open(path string) (*Store, error) {
	// 线程库可能落在尚不存在的目录（如用户数据目录）：先建父目录再开库。
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, fmt.Errorf("thread: mkdir %s: %w", dir, err)
		}
	}
	db, err := sqlx.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(2)
	if err := db.Ping(); err != nil {
		return nil, err
	}
	if _, err := db.Exec(threadSchema); err != nil {
		return nil, fmt.Errorf("thread: migrate: %w", err)
	}
	return &Store{db: db}, nil
}

// Close 关闭。
func (s *Store) Close() error { return s.db.Close() }

// Project 取线程默认项目（无则空）。
func (s *Store) Project(id string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	_ = s.ensure(id)
	var row threadRow
	if err := s.db.Get(&row, `SELECT * FROM threads WHERE id=?`, id); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", nil
		}
		return "", err
	}
	return row.ProjectID, nil
}

// SetProject 设线程默认项目（归属确认后沉淀）。
func (s *Store) SetProject(id, project string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_ = s.ensure(id)
	_, err := s.db.Exec(`UPDATE threads SET project_id=? WHERE id=?`, project, id)
	return err
}

// History 取线程历史（按 seq 升序）。
func (s *Store) History(id string) ([]prompt.Turn, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	_ = s.ensure(id)
	var rows []turnRow
	if err := s.db.Select(&rows, `SELECT * FROM turns WHERE thread_id=? ORDER BY seq`, id); err != nil {
		return nil, err
	}
	out := make([]prompt.Turn, 0, len(rows))
	for _, r := range rows {
		out = append(out, prompt.Turn{Q: r.Q, A: r.A})
	}
	return out, nil
}

// AppendTurn 追加一轮问答。
func (s *Store) AppendTurn(id, q, a string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_ = s.ensure(id)
	var maxSeq int
	_ = s.db.Get(&maxSeq, `SELECT COALESCE(MAX(seq),0) FROM turns WHERE thread_id=?`, id)
	_, err := s.db.Exec(`INSERT INTO turns(thread_id,seq,q,a) VALUES(?,?,?,?)`, id, maxSeq+1, q, a)
	return err
}

func (s *Store) ensure(id string) error {
	_, err := s.db.Exec(`INSERT OR IGNORE INTO threads(id,project_id) VALUES(?,?)`, id, "")
	return err
}
