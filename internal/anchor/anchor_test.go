package anchor

import "testing"

func sample() []Entry {
	return []Entry{
		{ID: "e1", Path: "docs/a.md", Section: "构建", BlockIdx: 0, Text: "构建命令为 make build。", QuotePrefix: "构建命令为", QuoteSuffix: "make build。"},
		{ID: "e2", Path: "docs/a.md", Section: "发布", BlockIdx: 1, Text: "发布走 CI 流水线。", QuotePrefix: "发布走", QuoteSuffix: "CI 流水线。"},
	}
}

func TestResolveResolved(t *testing.T) {
	res := Resolve(sample(), Ref{Path: "docs/a.md", Section: "构建", BlockIdx: 0}, "")
	if res.State != StateResolved || res.Entry == nil || res.Entry.ID != "e1" {
		t.Fatalf("期望 resolved e1，得到 %+v", res)
	}
}

func TestResolveDriftedBlockMoved(t *testing.T) {
	// 块序号位移：section 对上但 block_idx 变了 → drifted 重定位
	res := Resolve(sample(), Ref{Path: "docs/a.md", Section: "构建", BlockIdx: 5}, "")
	if res.State != StateDrifted || res.Entry == nil || res.Entry.ID != "e1" {
		t.Fatalf("期望 drifted→e1，得到 %+v", res)
	}
}

func TestResolveDriftedContentChanged(t *testing.T) {
	entries := []Entry{
		{ID: "e1", Path: "docs/a.md", Section: "构建", BlockIdx: 0, Text: "构建命令已改为 bazel build。", QuotePrefix: "构建命令为", QuoteSuffix: "make build。"},
	}
	// block_idx 对上但期望摘录与正文不符 → drifted
	res := Resolve(entries, Ref{Path: "docs/a.md", Section: "构建", BlockIdx: 0}, "构建命令为 make build。")
	if res.State != StateDrifted {
		t.Fatalf("期望 drifted（内容已变），得到 %+v", res)
	}
	// 无期望摘录时，位置对上即 resolved
	res2 := Resolve(entries, Ref{Path: "docs/a.md", Section: "构建", BlockIdx: 0}, "")
	if res2.State != StateResolved {
		t.Fatalf("无摘录应 resolved，得到 %+v", res2)
	}
}

func TestResolveUnresolvedNoPath(t *testing.T) {
	res := Resolve(sample(), Ref{Path: "docs/missing.md", Section: "x", BlockIdx: 0}, "")
	if res.State != StateUnresolved {
		t.Fatalf("期望 unresolved，得到 %+v", res)
	}
}

func TestResolveUnresolvedWrongSection(t *testing.T) {
	// 无期望摘录时，section/块都不符 → unresolved（不再被自指纹误判 drifted）
	res := Resolve(sample(), Ref{Path: "docs/a.md", Section: "不存在的节", BlockIdx: 9}, "")
	if res.State != StateUnresolved {
		t.Fatalf("期望 unresolved，得到 %+v", res)
	}
}

func TestParseAndString(t *testing.T) {
	ref, err := Parse("docs/a.md#构建~2")
	if err != nil {
		t.Fatal(err)
	}
	if ref.Path != "docs/a.md" || ref.Section != "构建" || ref.BlockIdx != 2 {
		t.Fatalf("解析错: %+v", ref)
	}
	if got := ref.String(); got != "docs/a.md#构建~2" {
		t.Fatalf("String 还原错: %q", got)
	}
}

func TestResolveRef(t *testing.T) {
	res := ResolveRef(sample(), "docs/a.md#发布~1")
	if res.State != StateResolved || res.Entry.ID != "e2" {
		t.Fatalf("ResolveRef 错: %+v", res)
	}
}
