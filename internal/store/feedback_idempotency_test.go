package store

import (
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
)

func TestFeedbackIdempotencyConcurrentSameKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "concurrent.db")
	first, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = first.Close() }()
	second, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = second.Close() }()

	const workers = 24
	var wg sync.WaitGroup
	results := make(chan EventRow, workers)
	idempotent := make(chan bool, workers)
	errs := make(chan error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			st := first
			if i%2 == 1 {
				st = second
			}
			row, same, err := st.AppendEventIdempotent("project:proj-alpha", "same-key", "alice", `{"op":"feedback","type":"up"}`)
			if err != nil {
				errs <- err
				return
			}
			results <- row
			idempotent <- same
		}(i)
	}
	wg.Wait()
	close(results)
	close(idempotent)
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent idempotent append: %v", err)
	}
	var seq int64
	inserted := 0
	for row := range results {
		if seq == 0 {
			seq = row.Seq
		}
		if row.Seq != seq {
			t.Fatalf("same key returned different seq: %d != %d", row.Seq, seq)
		}
	}
	for same := range idempotent {
		if !same {
			inserted++
		}
	}
	if inserted != 1 {
		t.Fatalf("exactly one request should insert, got %d", inserted)
	}
	rows, err := first.LoadEvents()
	if err != nil || len(rows) != 1 {
		t.Fatalf("same key must produce one event: rows=%d err=%v", len(rows), err)
	}
	if err := first.VerifyChain(); err != nil {
		t.Fatalf("chain broken after concurrent idempotency: %v", err)
	}
	var keys int
	if err := first.db.Get(&keys, `SELECT COUNT(*) FROM feedback_idempotency`); err != nil || keys != 1 {
		t.Fatalf("idempotency rows=%d err=%v", keys, err)
	}
}

func TestFeedbackIdempotencyScopeAndReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "reopen.db")
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	row, same, err := st.AppendEventIdempotent("project:proj-alpha", "key", "alice", `{"op":"feedback","type":"up"}`)
	if err != nil || same {
		t.Fatalf("first append: row=%+v same=%v err=%v", row, same, err)
	}
	other, same, err := st.AppendEventIdempotent("project:proj-beta", "key", "alice", `{"op":"feedback","type":"up"}`)
	if err != nil || same || other.Seq == row.Seq {
		t.Fatalf("same key in another scope must be independent: row=%+v same=%v err=%v", other, same, err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	reopened, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reopened.Close() }()
	prior, ok, err := reopened.EventByIdempotencyKey("project:proj-alpha", "key")
	if err != nil || !ok || prior.Seq != row.Seq {
		t.Fatalf("reopen lost idempotency mapping: row=%+v ok=%v err=%v", prior, ok, err)
	}
	replayed, same, err := reopened.AppendEventIdempotent("project:proj-alpha", "key", "bob", `{"op":"feedback","type":"up"}`)
	if err != nil || !same || replayed.Seq != row.Seq {
		t.Fatalf("reopen retry must return original seq: row=%+v same=%v err=%v", replayed, same, err)
	}
	rows, _ := reopened.LoadEvents()
	if len(rows) != 2 {
		t.Fatalf("retry must not append: events=%d", len(rows))
	}
	if err := reopened.VerifyChain(); err != nil {
		t.Fatalf("reopen chain invalid: %v", err)
	}
}

func TestFeedbackIdempotencyExpectedSeqConflictIsAtomic(t *testing.T) {
	st := newTestStore(t)
	first, _, err := st.AppendEventIdempotent("project:proj-alpha", "first", "alice", `{"op":"feedback","type":"up"}`)
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = st.AppendEventIdempotentIfSeq("project:proj-alpha", "stale", "alice", `{"op":"feedback","type":"down"}`, first.Seq-1)
	if !errors.Is(err, ErrEventConflict) {
		t.Fatalf("expected sequence conflict, got %v", err)
	}
	rows, _ := st.LoadEvents()
	if len(rows) != 1 {
		t.Fatalf("conflict must roll back event insert, got %d events", len(rows))
	}
	var keys int
	_ = st.db.Get(&keys, `SELECT COUNT(*) FROM feedback_idempotency`)
	if keys != 1 {
		t.Fatalf("conflict must roll back idempotency reservation, got %d keys", keys)
	}
	if err := st.VerifyChain(); err != nil {
		t.Fatal(err)
	}
}

func TestFeedbackIdempotencyChainWithMixedAppends(t *testing.T) {
	st := newTestStore(t)
	for i := 0; i < 10; i++ {
		payload := fmt.Sprintf(`{"op":"feedback","type":"up","n":%d}`, i)
		if _, _, err := st.AppendEventIdempotent("project:proj-alpha", fmt.Sprintf("key-%d", i), "alice", payload); err != nil {
			t.Fatal(err)
		}
		if i%3 == 0 {
			if _, err := st.AppendEvent("alice", `{"op":"ingest","n":1}`); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := st.VerifyChain(); err != nil {
		t.Fatalf("mixed append chain invalid: %v", err)
	}
}
