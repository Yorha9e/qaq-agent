package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Yorha9e/qaq-agent/internal/events"
)

// ErrEventConflict reports an optimistic event-sequence precondition failure.
// The transaction is rolled back and no event/idempotency row is written.
var ErrEventConflict = errors.New("store: event sequence conflict")

// AppendEvent 追加一条事件入哈希链。prev_hash 从事物内读取最新一环，
// hash = SHA256(payload ‖ prev_hash)。写经互斥+事务串行，保证链完整。
func (s *Store) AppendEvent(actor, payload string) (EventRow, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.Beginx()
	if err != nil {
		return EventRow{}, err
	}
	defer func() { _ = tx.Rollback() }()

	var last EventRow
	prev := events.GenesisHash
	if err := tx.Get(&last, `SELECT * FROM events ORDER BY seq DESC LIMIT 1`); err == nil {
		prev = last.Hash
	}
	h := events.Hash(payload, prev)
	now := time.Now().UnixMilli()
	res, err := tx.Exec(`INSERT INTO events(wall_ts,actor,payload,prev_hash,hash) VALUES(?,?,?,?,?)`,
		now, actor, payload, prev, h)
	if err != nil {
		return EventRow{}, fmt.Errorf("store: append event: %w", err)
	}
	seq, _ := res.LastInsertId()
	if err := tx.Commit(); err != nil {
		return EventRow{}, err
	}
	return EventRow{Seq: seq, WallTs: now, Actor: actor, Payload: payload, PrevHash: prev, Hash: h}, nil
}

// AppendEventIdempotent atomically appends an event and reserves
// (scope,key)->seq. A retry returns the original event and idempotent=true.
func (s *Store) AppendEventIdempotent(scope, key, actor, payload string) (EventRow, bool, error) {
	return s.AppendEventIdempotentIfSeq(scope, key, actor, payload, -1)
}

// AppendEventIdempotentIfSeq also enforces an optimistic chain precondition.
// expectedSeq < 0 disables the precondition. The idempotency lookup happens
// first, so a completed retry still succeeds after the chain has advanced.
//
// SQLite BEGIN IMMEDIATE is required (not a deferred transaction): it
// serializes the latest-hash read + event insert + key reservation across
// independent Store handles/processes as well as within one process.
func (s *Store) AppendEventIdempotentIfSeq(scope, key, actor, payload string, expectedSeq int64) (EventRow, bool, error) {
	scope = strings.TrimSpace(scope)
	key = strings.TrimSpace(key)
	if scope == "" || key == "" {
		return EventRow{}, false, fmt.Errorf("store: idempotent append requires scope and key")
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	ctx := context.Background()
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return EventRow{}, false, err
	}
	defer func() { _ = conn.Close() }()
	if _, err := conn.ExecContext(ctx, `BEGIN IMMEDIATE`); err != nil {
		return EventRow{}, false, fmt.Errorf("store: begin idempotent append: %w", err)
	}
	defer func() { _, _ = conn.ExecContext(ctx, `ROLLBACK`) }()

	var existing EventRow
	err = conn.QueryRowContext(ctx, `SELECT e.seq,e.wall_ts,e.actor,e.payload,e.prev_hash,e.hash
		FROM feedback_idempotency i JOIN events e ON e.seq=i.seq
		WHERE i.scope=? AND i.key=?`, scope, key).Scan(
		&existing.Seq, &existing.WallTs, &existing.Actor, &existing.Payload, &existing.PrevHash, &existing.Hash)
	if err == nil {
		return existing, true, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return EventRow{}, false, fmt.Errorf("store: lookup idempotency: %w", err)
	}

	if expectedSeq >= 0 {
		var lastSeq int64
		if err := conn.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq),0) FROM events`).Scan(&lastSeq); err != nil {
			return EventRow{}, false, err
		}
		if lastSeq != expectedSeq {
			return EventRow{}, false, ErrEventConflict
		}
	}

	var last EventRow
	prev := events.GenesisHash
	err = conn.QueryRowContext(ctx, `SELECT seq,wall_ts,actor,payload,prev_hash,hash FROM events ORDER BY seq DESC LIMIT 1`).Scan(
		&last.Seq, &last.WallTs, &last.Actor, &last.Payload, &last.PrevHash, &last.Hash)
	if err == nil {
		prev = last.Hash
	} else if !errors.Is(err, sql.ErrNoRows) {
		return EventRow{}, false, err
	}
	hash := events.Hash(payload, prev)
	now := time.Now().UnixMilli()
	res, err := conn.ExecContext(ctx, `INSERT INTO events(wall_ts,actor,payload,prev_hash,hash) VALUES(?,?,?,?,?)`,
		now, actor, payload, prev, hash)
	if err != nil {
		return EventRow{}, false, fmt.Errorf("store: append idempotent event: %w", err)
	}
	seq, err := res.LastInsertId()
	if err != nil {
		return EventRow{}, false, err
	}
	if _, err := conn.ExecContext(ctx, `INSERT INTO feedback_idempotency(scope,key,seq) VALUES(?,?,?)`, scope, key, seq); err != nil {
		return EventRow{}, false, fmt.Errorf("store: reserve feedback idempotency: %w", err)
	}
	if _, err := conn.ExecContext(ctx, `COMMIT`); err != nil {
		return EventRow{}, false, err
	}
	return EventRow{Seq: seq, WallTs: now, Actor: actor, Payload: payload, PrevHash: prev, Hash: hash}, false, nil
}

// EventByIdempotencyKey returns the original event for a completed request.
// It is a read-only convenience for server-side conflict detection; atomic
// uniqueness is still enforced by AppendEventIdempotentIfSeq.
func (s *Store) EventByIdempotencyKey(scope, key string) (EventRow, bool, error) {
	var row EventRow
	err := s.db.Get(&row, `SELECT e.seq,e.wall_ts,e.actor,e.payload,e.prev_hash,e.hash
		FROM feedback_idempotency i JOIN events e ON e.seq=i.seq
		WHERE i.scope=? AND i.key=?`, strings.TrimSpace(scope), strings.TrimSpace(key))
	if errors.Is(err, sql.ErrNoRows) {
		return EventRow{}, false, nil
	}
	if err != nil {
		return EventRow{}, false, err
	}
	return row, true, nil
}

// LoadEvents 按 seq 升序加载全部事件（校验用）。
func (s *Store) LoadEvents() ([]EventRow, error) {
	var rows []EventRow
	err := s.db.Select(&rows, `SELECT * FROM events ORDER BY seq`)
	return rows, err
}

// LoadEventsSince 按 seq 升序加载 seq > after 的事件。
//
// 增量投影用：只取「上次折叠之后」的新事件，避免每次都全量读取 + 全量重投影。
func (s *Store) LoadEventsSince(after int64) ([]EventRow, error) {
	var rows []EventRow
	err := s.db.Select(&rows, `SELECT * FROM events WHERE seq > ? ORDER BY seq`, after)
	return rows, err
}

// VerifyChain 校验整条事件哈希链；断裂即报错（fail-closed）。
func (s *Store) VerifyChain() error {
	rows, err := s.LoadEvents()
	if err != nil {
		return err
	}
	links := make([]events.Link, len(rows))
	for i, r := range rows {
		links[i] = events.Link{Seq: r.Seq, Payload: r.Payload, PrevHash: r.PrevHash, Hash: r.Hash}
	}
	return events.Verify(links)
}

// LastEventSeq 返回最新事件 seq（无则 0）。
func (s *Store) LastEventSeq() (int64, error) {
	var seq int64
	err := s.db.Get(&seq, `SELECT COALESCE(MAX(seq),0) FROM events`)
	return seq, err
}

// EventWallTs 取某事件 seq 的墙钟时间（毫秒）；seq 不存在返回 ok=false。
func (s *Store) EventWallTs(seq int64) (int64, bool, error) {
	if seq <= 0 {
		return 0, false, nil
	}
	var ts int64
	err := s.db.Get(&ts, `SELECT wall_ts FROM events WHERE seq=?`, seq)
	if err == sql.ErrNoRows {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	return ts, true, nil
}

// AllEventWallTs 一次性取全部事件的 seq→墙钟时间映射（recall 索引重建算 date 用，免逐条查）。
func (s *Store) AllEventWallTs() (map[int64]int64, error) {
	var rows []EventRow
	if err := s.db.Select(&rows, `SELECT seq, wall_ts FROM events`); err != nil {
		return nil, err
	}
	m := make(map[int64]int64, len(rows))
	for _, r := range rows {
		m[r.Seq] = r.WallTs
	}
	return m, nil
}
