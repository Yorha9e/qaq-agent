package thread

import (
	"path/filepath"
	"testing"
)

func TestThreadHistoryAndProject(t *testing.T) {
	path := filepath.Join(t.TempDir(), "threads.db")
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	_ = st.AppendTurn("th1", "问题1", "答案1")
	_ = st.AppendTurn("th1", "问题2", "答案2")
	_ = st.SetProject("th1", "proj-alpha")

	hist, _ := st.History("th1")
	if len(hist) != 2 || hist[0].Q != "问题1" || hist[1].A != "答案2" {
		t.Fatalf("历史错: %+v", hist)
	}
	proj, _ := st.Project("th1")
	if proj != "proj-alpha" {
		t.Fatalf("项目错: %s", proj)
	}
	_ = st.Close()

	// 重开后保持
	st2, _ := Open(path)
	defer func() { _ = st2.Close() }()
	hist2, _ := st2.History("th1")
	if len(hist2) != 2 {
		t.Fatalf("重开后历史应保持，得 %d", len(hist2))
	}
	proj2, _ := st2.Project("th1")
	if proj2 != "proj-alpha" {
		t.Fatalf("重开后项目应保持，得 %s", proj2)
	}
}

func TestThreadEmpty(t *testing.T) {
	path := filepath.Join(t.TempDir(), "threads.db")
	st, _ := Open(path)
	defer func() { _ = st.Close() }()
	proj, _ := st.Project("nonexistent")
	if proj != "" {
		t.Fatalf("不存在线程项目应空，得 %s", proj)
	}
	hist, _ := st.History("nonexistent")
	if len(hist) != 0 {
		t.Fatalf("不存在线程历史应空，得 %d", len(hist))
	}
}
