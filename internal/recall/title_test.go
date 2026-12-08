package recall

import (
	"reflect"
	"testing"
)

func TestTitleChannelMatch(t *testing.T) {
	idx := NewIndex(Config{PerChannelK: 20})
	idx.Build([]Doc{
		{ChunkID: "c_rules", Project: "p", Scope: "project:p", Status: "active", Title: TitleText("rules.md", "构建"), Text: "x"},
		{ChunkID: "c_other", Project: "p", Scope: "project:p", Status: "active", Title: TitleText("other.md", "无关"), Text: "y"},
	})
	// query "构建" → CJK bigram "构建"（显著）。与 c_rules 标题交集 1。
	got := idx.titleChannel("构建", allVisible())
	want := []string{"c_rules"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("titleChannel=%v，期望 %v", got, want)
	}
}

func TestTitleChannelEmptyWhenNoSignificant(t *testing.T) {
	idx := NewIndex(Config{PerChannelK: 20})
	idx.Build([]Doc{
		{ChunkID: "c1", Title: TitleText("go.md", ""), Text: "x"},
	})
	// query "go"：2 字节、无数字 → 非显著 → 空路。
	if got := idx.titleChannel("go", allVisible()); got != nil {
		t.Fatalf("query 无显著 token 应空路，得 %v", got)
	}
}

func TestTitleChannelRanksByIntersection(t *testing.T) {
	idx := NewIndex(Config{PerChannelK: 20})
	idx.Build([]Doc{
		{ChunkID: "c_two", Title: TitleText("a.md", "构建 命令"), Text: "x"}, // 交集 2
		{ChunkID: "c_one", Title: TitleText("b.md", "构建"), Text: "y"},    // 交集 1
	})
	got := idx.titleChannel("构建 命令", allVisible())
	want := []string{"c_two", "c_one"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("应按交集数降序：%v，期望 %v", got, want)
	}
}

func TestTitleChannelIsolation(t *testing.T) {
	idx := NewIndex(Config{PerChannelK: 20})
	idx.Build([]Doc{
		{ChunkID: "c_mine", Project: "mine", Scope: "project:mine", Status: "active", Title: TitleText("r.md", "构建"), Text: "x"},
		{ChunkID: "c_other", Project: "other", Scope: "project:other", Status: "active", Title: TitleText("r.md", "构建"), Text: "y"},
	})
	vis := scopedVisible(func(scope, project string) bool { return project == "mine" })
	got := idx.titleChannel("构建", vis)
	if !reflect.DeepEqual(got, []string{"c_mine"}) {
		t.Fatalf("标题路应隔离：%v", got)
	}
}
