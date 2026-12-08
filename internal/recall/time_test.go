package recall

import (
	"reflect"
	"testing"
)

func TestExtractDateKey(t *testing.T) {
	cases := []struct {
		in     string
		want   string
		wantOK bool
	}{
		{"2024-03-15 生效", "2024-03-15", true},
		{"2024年3月 更新", "2024-03", true},
		{"无日期", "", false},
	}
	for _, c := range cases {
		got, ok := extractDateKey(c.in)
		if ok != c.wantOK || (ok && got != c.want) {
			t.Fatalf("extractDateKey(%q)=(%q,%v)，期望 (%q,%v)", c.in, got, ok, c.want, c.wantOK)
		}
	}
}

func TestExtractVersionKey(t *testing.T) {
	if v, ok := extractVersionKey("升级 v1.2.3 版"); !ok || v != "1.2.3" {
		t.Fatalf("extractVersionKey=(%q,%v)，期望 (1.2.3,true)", v, ok)
	}
	if _, ok := extractVersionKey("没有版本"); ok {
		t.Fatal("无版本应 ok=false")
	}
}

func TestHasTimeKeyword(t *testing.T) {
	for _, q := range []string{"最新版本", "current status", "deprecated API", "历史结论"} {
		if !hasTimeKeyword(q) {
			t.Fatalf("%q 应含时间关键词", q)
		}
	}
	if hasTimeKeyword("构建命令发布") {
		t.Fatal("构建命令不应触发时间路")
	}
}

func TestTimeChannelNoClueEmpty(t *testing.T) {
	idx := NewIndex(Config{PerChannelK: 20})
	idx.Build([]Doc{{ChunkID: "c1", Status: "active", Date: "2024-03-15", Text: "x"}})
	if got, qual := idx.timeChannel("构建命令", allVisible()); got != nil || qual != nil {
		t.Fatalf("无时间线索应空路，得 %v / %v", got, qual)
	}
}

func TestTimeChannelDateTiers(t *testing.T) {
	idx := NewIndex(Config{PerChannelK: 20})
	idx.Build([]Doc{
		{ChunkID: "c_exact", Status: "active", Date: "2024-03-15", Text: "x"},
		{ChunkID: "c_adj", Status: "active", Date: "2024-03-20", Text: "y"},
		{ChunkID: "c_far", Status: "active", Date: "2023-01-01", Text: "z"},
	})
	got, qual := idx.timeChannel("2024-03-15 的规则", allVisible())
	// 精确 > 邻近；远日期不命中。
	want := []string{"c_exact", "c_adj"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("时间路日期分档=%v，期望 %v", got, want)
	}
	// 日期精确/邻近档授予资格（time 路可判 qualified）。
	if !qual["c_exact"] || !qual["c_adj"] {
		t.Fatalf("日期精确/邻近档应授予资格：%v", qual)
	}
	if qual["c_far"] {
		t.Fatal("远日期不应授予资格")
	}
}

func TestTimeChannelVersionMatch(t *testing.T) {
	idx := NewIndex(Config{PerChannelK: 20})
	idx.Build([]Doc{
		{ChunkID: "c_v", Status: "active", Text: "该版本为 1.2.3 引入"}, // 含实体 1.2.3
		{ChunkID: "c_n", Status: "active", Text: "无关内容"},
	})
	got, qual := idx.timeChannel("v1.2.3 变更", allVisible())
	if !reflect.DeepEqual(got, []string{"c_v"}) {
		t.Fatalf("版本匹配=%v，期望 [c_v]", got)
	}
	if !qual["c_v"] {
		t.Fatalf("版本匹配档应授予资格：%v", qual)
	}
	if qual["c_n"] {
		t.Fatal("无关文档不应授予资格")
	}
}

func TestTimeChannelKeywordActiveOnly(t *testing.T) {
	idx := NewIndex(Config{PerChannelK: 20})
	idx.Build([]Doc{
		{ChunkID: "c_active", Status: "active", Date: "2020-01-01", Text: "x"},
		{ChunkID: "c_hist", Status: "historical", Date: "2024-01-01", Text: "y"},
	})
	// 关键词"最新"：仅 active 命中；active 优先 + Date 新→旧。
	got, qual := idx.timeChannel("最新的规则", allVisible())
	if !reflect.DeepEqual(got, []string{"c_active"}) {
		t.Fatalf("关键词路应只返回 active：%v", got)
	}
	// tier3（关键词+active）只召回、不授予资格——否则无关 active 文档会被洗成合格证据。
	if len(qual) != 0 {
		t.Fatalf("关键词+active 档不应授予资格，得 %v", qual)
	}
}

func TestTimeChannelTierPriority(t *testing.T) {
	idx := NewIndex(Config{PerChannelK: 20})
	idx.Build([]Doc{
		{ChunkID: "c_date", Status: "historical", Date: "2024-03-15", Text: "x"},   // 日期精确（tier0）
		{ChunkID: "c_ver", Status: "active", Date: "2020-01-01", Text: "1.2.3 变更"}, // 版本（tier2）
		{ChunkID: "c_act", Status: "active", Date: "2021-01-01", Text: "无关"},       // active（tier3）
	})
	// query 同时含日期 + 版本 + 关键词：日期精确 > 版本 > active。
	got, qual := idx.timeChannel("2024-03-15 v1.2.3 最新", allVisible())
	want := []string{"c_date", "c_ver", "c_act"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("时间路优先级=%v，期望 %v", got, want)
	}
	if !qual["c_date"] || !qual["c_ver"] {
		t.Fatalf("日期/版本档应授予资格：%v", qual)
	}
	if qual["c_act"] {
		t.Fatal("active 档（tier3）不应授予资格")
	}
}
