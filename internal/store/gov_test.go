package store

import (
	"math"
	"path/filepath"
	"sync"
	"testing"

	"github.com/Yorha9e/qaq-agent/internal/gov"
	"github.com/Yorha9e/qaq-agent/internal/model"
)

func TestGovManifestIdempotentReopenAndCorruptionFailsClosed(t *testing.T) {
	path := filepath.Join(t.TempDir(), "gov.db")
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	m := gov.NewManifest("p", "local_git", "r", "docs/a.md")
	m.HeadCommit = "head"
	m.Trust = gov.ComputeTrust(gov.TrustInput{SourceType: model.SourceFormal, EntryScope: "project:p", QueryProject: "p", AnchorState: model.AnchorResolved})
	for i := 0; i < 2; i++ {
		if err := st.UpsertGovManifest(m); err != nil {
			t.Fatal(err)
		}
	}
	got, err := st.ListGovManifests("p")
	if err != nil || len(got) != 1 {
		t.Fatalf("idempotent list: %v %+v", err, got)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	st2, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st2.Close() }()
	got, err = st2.ListGovManifests("p")
	if err != nil || len(got) != 1 || math.Abs(got[0].Trust.TrustScore-1) > 1e-9 {
		t.Fatalf("reopen: %v %+v", err, got)
	}
	if _, err := st2.db.Exec(`UPDATE gov_manifest SET body='{bad' WHERE project_id='p'`); err != nil {
		t.Fatal(err)
	}
	if _, err := st2.ListGovManifests("p"); err == nil {
		t.Fatal("corrupt manifest must fail closed")
	}
}

func TestGovManifestConcurrentUpsert(t *testing.T) {
	st := newTestStore(t)
	const n = 16
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			m := gov.NewManifest("p", "local_git", "r", "docs/a.md")
			m.HeadCommit = "head"
			errs <- st.UpsertGovManifest(m)
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	got, err := st.ListGovManifests("p")
	if err != nil || len(got) != 1 {
		t.Fatalf("concurrent upsert: %v %+v", err, got)
	}
}
