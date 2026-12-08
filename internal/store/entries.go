package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"math"

	"github.com/Yorha9e/qaq-agent/internal/model"
	"github.com/jmoiron/sqlx"
)

func (s *Store) dbctx() context.Context { return context.Background() }

// ---- 条目 ----

// InsertEntry 插入一条条目（内容哈希冲突则忽略，实现幂等）。
func (s *Store) InsertEntry(e EntryRow) (inserted bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	res, err := s.db.NamedExec(`INSERT OR IGNORE INTO entries(
		id,content_hash,path,section,block_idx,quote_prefix,quote_suffix,text,
		scope,project_id,status,source_type,source_file_hash,version,supersedes_id,created_seq,updated_seq)
		VALUES(:id,:content_hash,:path,:section,:block_idx,:quote_prefix,:quote_suffix,:text,
		:scope,:project_id,:status,:source_type,:source_file_hash,:version,:supersedes_id,:created_seq,:updated_seq)`, e)
	if err != nil {
		return false, fmt.Errorf("store: insert entry: %w", err)
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// GetEntryByID 取条目。
func (s *Store) GetEntryByID(id string) (*EntryRow, error) {
	var e EntryRow
	err := s.db.Get(&e, `SELECT * FROM entries WHERE id=?`, id)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &e, nil
}

// GetEntryByContentHash 取条目（幂等检测）。
func (s *Store) GetEntryByContentHash(h string) (*EntryRow, error) {
	var e EntryRow
	err := s.db.Get(&e, `SELECT * FROM entries WHERE content_hash=?`, h)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &e, nil
}

// EntriesBySourceFile 取某源文件当前所有条目（按 block 序）。
func (s *Store) EntriesBySourceFile(path, sourceFileHash string) ([]EntryRow, error) {
	var rows []EntryRow
	err := s.db.Select(&rows, `SELECT * FROM entries WHERE path=? AND source_file_hash=? ORDER BY block_idx`, path, sourceFileHash)
	return rows, err
}

// ActiveEntriesByPath 取某路径当前生效/待确认条目（用于 supersede 旧版）。
func (s *Store) ActiveEntriesByPath(path string) ([]EntryRow, error) {
	var rows []EntryRow
	err := s.db.Select(&rows, `SELECT * FROM entries WHERE path=? AND status IN (?,?) ORDER BY block_idx`,
		path, model.StatusActive, model.StatusPending)
	return rows, err
}

// AllEntriesByPath 取某路径全部版本（含历史/失效）。
func (s *Store) AllEntriesByPath(path string) ([]EntryRow, error) {
	var rows []EntryRow
	err := s.db.Select(&rows, `SELECT * FROM entries WHERE path=? ORDER BY version, block_idx`, path)
	return rows, err
}

// SetEntryStatus 批量改状态（supersede：旧版降级）。返回受影响行数。
func (s *Store) SetEntryStatus(ids []string, status string, updatedSeq int64) (int64, error) {
	if len(ids) == 0 {
		return 0, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	q, args, err := sqlx.In(`UPDATE entries SET status=?, updated_seq=? WHERE id IN (?)`, status, updatedSeq, ids)
	if err != nil {
		return 0, err
	}
	res, err := s.db.Exec(q, args...)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// SetEntryCreatedSeq 批量回填 created_seq（指向使其生效的事件 seq → 条目时间戳）。
func (s *Store) SetEntryCreatedSeq(ids []string, seq int64) error {
	if len(ids) == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	q, args, err := sqlx.In(`UPDATE entries SET created_seq=? WHERE id IN (?)`, seq, ids)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(q, args...)
	return err
}

// SetEntrySourceFile 批量更新 source_file_hash（未变更行在新版文件中的溯源，元数据级、非内容覆盖）。
func (s *Store) SetEntrySourceFile(ids []string, sfh string) error {
	if len(ids) == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	q, args, err := sqlx.In(`UPDATE entries SET source_file_hash=? WHERE id IN (?)`, sfh, ids)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(q, args...)
	return err
}

// AllActiveEntries 取全部非失效条目（含历史结论；供搜索/导出）。
func (s *Store) AllActiveEntries() ([]EntryRow, error) {
	var rows []EntryRow
	err := s.db.Select(&rows, `SELECT * FROM entries WHERE status!=? ORDER BY project_id, path, block_idx`, model.StatusDeprecated)
	return rows, err
}

// AllEntries 取全部条目（含历史/失效；recall 索引重建用，一次性全量读）。
func (s *Store) AllEntries() ([]EntryRow, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("store: all entries: nil store")
	}
	var rows []EntryRow
	err := s.db.Select(&rows, `SELECT * FROM entries`)
	return rows, err
}

// ActivePendingEntries 只取当前生效/待确认条目（供近似去重判正典；排除历史结论/失效）。
func (s *Store) ActivePendingEntries() ([]EntryRow, error) {
	var rows []EntryRow
	err := s.db.Select(&rows, `SELECT * FROM entries WHERE status IN (?,?) ORDER BY project_id, path, block_idx`,
		model.StatusActive, model.StatusPending)
	return rows, err
}

// ---- 关系 ----

// AddRelation 记一条关系（幂等）。
func (s *Store) AddRelation(from, relation, to string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`INSERT OR IGNORE INTO relations(from_id,relation,to_id) VALUES(?,?,?)`, from, relation, to)
	return err
}

// AllRelations 一次读取全部关系，供治理聚合等批处理使用，避免逐条目 N+1 查询。
func (s *Store) AllRelations() ([]RelationRow, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("store: all relations: nil store")
	}
	var rows []RelationRow
	err := s.db.Select(&rows, `SELECT from_id,relation,to_id FROM relations ORDER BY from_id,relation,to_id`)
	return rows, err
}

// RelationsFrom 取某条目出发的指定关系目标。
func (s *Store) RelationsFrom(fromID, relation string) ([]string, error) {
	var ids []string
	err := s.db.Select(&ids, `SELECT to_id FROM relations WHERE from_id=? AND relation=?`, fromID, relation)
	return ids, err
}

// ConflictedEntryIDs 返回参与未消解 conflict 关系的条目集合。
func (s *Store) ConflictedEntryIDs() (map[string]bool, error) {
	pairs, err := s.ConflictPairs()
	if err != nil {
		return nil, err
	}
	set := map[string]bool{}
	for id, partners := range pairs {
		if len(partners) > 0 {
			set[id] = true
		}
	}
	return set, nil
}

// ConflictPairs 返回 conflict 关系的双向邻接：entryID → 冲突伙伴 entryID 列表。
func (s *Store) ConflictPairs() (map[string][]string, error) {
	var rels []RelationRow
	if err := s.db.Select(&rels, `SELECT from_id,relation,to_id FROM relations WHERE relation=?`, model.RelConflict); err != nil {
		return nil, err
	}
	m := map[string][]string{}
	for _, r := range rels {
		m[r.FromID] = append(m[r.FromID], r.ToID)
		m[r.ToID] = append(m[r.ToID], r.FromID)
	}
	return m, nil
}

// CanonicalOf 若条目是 alias/duplicate，返回其正典 ID（否则空）。
func (s *Store) CanonicalOf(entryID string) (string, string, error) {
	for _, rel := range []string{model.RelAlias, model.RelDuplicate} {
		ids, err := s.RelationsFrom(entryID, rel)
		if err != nil {
			return "", "", err
		}
		if len(ids) > 0 {
			return ids[0], rel, nil
		}
	}
	return "", "", nil
}

// ---- 块 ----

// UpsertChunk 写块（entry_ids 序列化为 JSON）。
func (s *Store) UpsertChunk(c ChunkRow) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.NamedExec(`INSERT INTO chunks(chunk_id,text,entry_ids,project_id,scope,status)
		VALUES(:chunk_id,:text,:entry_ids,:project_id,:scope,:scope_status)
		ON CONFLICT(chunk_id) DO UPDATE SET text=:text, entry_ids=:entry_ids, project_id=:project_id, scope=:scope, status=:scope_status`,
		map[string]any{
			"chunk_id": c.ChunkID, "text": c.Text, "entry_ids": c.EntryIDs,
			"project_id": c.ProjectID, "scope": c.Scope, "scope_status": c.Status,
		})
	return err
}

// GetChunk 取块。
func (s *Store) GetChunk(chunkID string) (*ChunkRow, error) {
	var c ChunkRow
	err := s.db.Get(&c, `SELECT * FROM chunks WHERE chunk_id=?`, chunkID)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &c, nil
}

// AllChunks 取全部块（重建索引用）。
func (s *Store) AllChunks() ([]ChunkRow, error) {
	var rows []ChunkRow
	err := s.db.Select(&rows, `SELECT * FROM chunks`)
	return rows, err
}

// ---- 向量 ----

// UpsertVector 写向量（float32 LE BLOB）。
func (s *Store) UpsertVector(chunkID string, emb []float32) error {
	blob := EncodeFloat32(emb)
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`INSERT INTO vectors(chunk_id,embedding,dim) VALUES(?,?,?)
		ON CONFLICT(chunk_id) DO UPDATE SET embedding=?, dim=?`, chunkID, blob, len(emb), blob, len(emb))
	return err
}

// GetVector 取向量。
func (s *Store) GetVector(chunkID string) ([]float32, error) {
	var v VectorRow
	err := s.db.Get(&v, `SELECT * FROM vectors WHERE chunk_id=?`, chunkID)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return DecodeFloat32(v.Embedding, v.Dim), nil
}

// DeleteVector 删向量（索引可丢，事实不丢）。
func (s *Store) DeleteVector(chunkID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`DELETE FROM vectors WHERE chunk_id=?`, chunkID)
	return err
}

// AllVectorChunkIDs 取全部已索引 chunk_id。
func (s *Store) AllVectorChunkIDs() ([]string, error) {
	var ids []string
	err := s.db.Select(&ids, `SELECT chunk_id FROM vectors`)
	return ids, err
}

// ---- 项目 ----

// UpsertProject 写项目（路由候选源）。
func (s *Store) UpsertProject(p ProjectRow) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`INSERT INTO projects(id,name,scope) VALUES(?,?,?)
		ON CONFLICT(id) DO UPDATE SET name=?, scope=?`, p.ID, p.Name, p.Scope, p.Name, p.Scope)
	return err
}

// ListProjects 全部项目。
func (s *Store) ListProjects() ([]ProjectRow, error) {
	var rows []ProjectRow
	err := s.db.Select(&rows, `SELECT * FROM projects ORDER BY id`)
	return rows, err
}

// ---- float32 LE 编解码 ----

// EncodeFloat32 将 float32 切片编码为小端字节。
func EncodeFloat32(v []float32) []byte {
	b := make([]byte, 4*len(v))
	for i, x := range v {
		u := math.Float32bits(x)
		b[i*4] = byte(u)
		b[i*4+1] = byte(u >> 8)
		b[i*4+2] = byte(u >> 16)
		b[i*4+3] = byte(u >> 24)
	}
	return b
}

// DecodeFloat32 从小端字节解码（dim<=0 时按 len/4 推断）。
func DecodeFloat32(b []byte, dim int) []float32 {
	n := len(b) / 4
	if dim > 0 && dim < n {
		n = dim
	}
	out := make([]float32, n)
	for i := 0; i < n; i++ {
		u := uint32(b[i*4]) | uint32(b[i*4+1])<<8 | uint32(b[i*4+2])<<16 | uint32(b[i*4+3])<<24
		out[i] = math.Float32frombits(u)
	}
	return out
}

// ChunkEntryIDsJSON 便于调用方构造 entry_ids JSON。
func ChunkEntryIDsJSON(ids []string) string {
	b, _ := json.Marshal(ids)
	return string(b)
}
