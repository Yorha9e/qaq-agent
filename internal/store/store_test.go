package store

import (
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/Yorha9e/qaq-agent/internal/model"
)

func newTestStore(t *testing.T) *Store {
	t.Helper()
	st, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func mkEntry(id, path, section string, block int, text, project string) EntryRow {
	ch := ContentHash("project:"+project, project, path, section, block, text)
	return EntryRow{
		ID: id, ContentHash: ch, Path: path, Section: section, BlockIdx: block,
		Text: text, Scope: "project:" + project, ProjectID: project,
		Status: model.StatusActive, SourceType: model.SourceProjectDoc, Version: 1,
	}
}

func TestEntryInsertAndIdempotent(t *testing.T) {
	st := newTestStore(t)
	e := mkEntry("e1", "p/a.md", "S", 0, "内容一", "proj-alpha")
	ins, err := st.InsertEntry(e)
	if err != nil || !ins {
		t.Fatalf("首次应插入: ins=%v err=%v", ins, err)
	}
	// 同 content_hash 再插 → 忽略（幂等）
	ins2, _ := st.InsertEntry(e)
	if ins2 {
		t.Fatal("重复 content_hash 应被忽略")
	}
	got, _ := st.GetEntryByID("e1")
	if got == nil || got.Text != "内容一" {
		t.Fatalf("读取错: %+v", got)
	}
}

func TestSupersede(t *testing.T) {
	st := newTestStore(t)
	_, _ = st.InsertEntry(mkEntry("e1", "p/a.md", "S", 0, "旧版", "proj-alpha"))
	n, err := st.SetEntryStatus([]string{"e1"}, model.StatusHistorical, 5)
	if err != nil || n != 1 {
		t.Fatalf("降级错: n=%d err=%v", n, err)
	}
	got, _ := st.GetEntryByID("e1")
	if got.Status != model.StatusHistorical {
		t.Fatalf("应为历史结论，得 %s", got.Status)
	}
}

func TestRelationsAndConflictPairs(t *testing.T) {
	st := newTestStore(t)
	_ = st.AddRelation("e1", model.RelConflict, "e2")
	_ = st.AddRelation("e1", model.RelAlias, "e3")
	pairs, _ := st.ConflictPairs()
	if len(pairs["e1"]) != 1 || pairs["e1"][0] != "e2" {
		t.Fatalf("冲突邻接错: %+v", pairs)
	}
	if len(pairs["e2"]) != 1 || pairs["e2"][0] != "e1" {
		t.Fatalf("冲突应双向: %+v", pairs)
	}
	canon, rel, _ := st.CanonicalOf("e1")
	if canon != "e3" || rel != model.RelAlias {
		t.Fatalf("alias 正典错: %s %s", canon, rel)
	}
}

func TestEventChain(t *testing.T) {
	st := newTestStore(t)
	e1, err := st.AppendEvent("alice", `{"op":"ingest","n":1}`)
	if err != nil {
		t.Fatal(err)
	}
	e2, _ := st.AppendEvent("alice", `{"op":"ingest","n":2}`)
	if e2.PrevHash != e1.Hash {
		t.Fatal("e2.prev 应等于 e1.hash")
	}
	if err := st.VerifyChain(); err != nil {
		t.Fatalf("链应通过: %v", err)
	}
}

func TestEventChainDetectsTamper(t *testing.T) {
	st := newTestStore(t)
	_, _ = st.AppendEvent("a", "p1")
	_, _ = st.AppendEvent("a", "p2")
	_, _ = st.AppendEvent("a", "p3")
	// 直接改库中一环 payload（模拟回改）
	_ = st.db.MustExec(`UPDATE events SET payload='篡改' WHERE seq=2`)
	if err := st.VerifyChain(); err == nil {
		t.Fatal("篡改后链校验应失败")
	}
}

func TestVectorRoundtrip(t *testing.T) {
	st := newTestStore(t)
	vec := []float32{0.1, -0.2, 0.33, 1.5, -2.25}
	if err := st.UpsertVector("c1", vec); err != nil {
		t.Fatal(err)
	}
	got, err := st.GetVector("c1")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(vec) {
		t.Fatalf("维度错: %d vs %d", len(got), len(vec))
	}
	for i := range vec {
		if got[i] != vec[i] {
			t.Fatalf("值[%d] 错: %v vs %v", i, got[i], vec[i])
		}
	}
}

// TestReopen 验证关闭重开后条目与哈希链均保持。
func TestConcurrentAppendEvent(t *testing.T) {
	st := newTestStore(t)
	const n = 20
	var wg sync.WaitGroup
	errCh := make(chan error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if _, err := st.AppendEvent("worker", payloadOf(i)); err != nil {
				errCh <- err
			}
		}(i)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("并发 append 出错: %v", err)
	}
	// 串行化写 + 哈希链：无断链、无重复 seq
	rows, _ := st.LoadEvents()
	if int64(len(rows)) != n {
		t.Fatalf("应有 %d 条事件，得 %d", n, len(rows))
	}
	if err := st.VerifyChain(); err != nil {
		t.Fatalf("并发后链应仍完整: %v", err)
	}
}

func payloadOf(i int) string { return "p" + string(rune('0'+i%10)) + string(rune('a'+i/10)) }

func TestOpenReadOnlyMissingDoesNotCreate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing.db")
	st, err := OpenReadOnly(path)
	if err == nil {
		_ = st.Close()
		t.Fatal("只读打开缺失文件必须报错")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("只读打开不得创建文件，stat err=%v", err)
	}
}

func TestOpenReadOnlyReadsEntriesAndRelations(t *testing.T) {
	path := filepath.Join(t.TempDir(), "readonly.db")
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.InsertEntry(mkEntry("e1", "docs/a.md", "S", 0, "只读内容", "p")); err != nil {
		t.Fatal(err)
	}
	if err := st.AddRelation("e1", model.RelAlias, "canonical"); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	ro, err := OpenReadOnly(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ro.Close() }()
	entries, err := ro.AllEntries()
	if err != nil || len(entries) != 1 || entries[0].ID != "e1" {
		t.Fatalf("只读 entries 错: len=%d entries=%+v err=%v", len(entries), entries, err)
	}
	relations, err := ro.AllRelations()
	if err != nil || len(relations) != 1 || relations[0].Relation != model.RelAlias {
		t.Fatalf("只读 relations 错: relations=%+v err=%v", relations, err)
	}
	if _, err := ro.InsertEntry(mkEntry("e2", "docs/b.md", "S", 0, "不应写入", "p")); err == nil {
		t.Fatal("只读连接必须拒绝写入")
	}
}

func TestReopen(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "reopen.db")
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = st.InsertEntry(mkEntry("e1", "p/a.md", "S", 0, "持久内容", "proj-alpha"))
	_, _ = st.AppendEvent("alice", "p1")
	_ = st.Close()

	// 重开
	st2, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st2.Close() }()
	got, _ := st2.GetEntryByID("e1")
	if got == nil || got.Text != "持久内容" {
		t.Fatalf("重开后条目丢失: %+v", got)
	}
	if err := st2.VerifyChain(); err != nil {
		t.Fatalf("重开后链应仍有效: %v", err)
	}
}
