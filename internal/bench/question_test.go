package bench

import (
	"testing"
)

func TestDomains(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want int
	}{
		{"string", `"confluence"`, 1},
		{"list", `["confluence","jira"]`, 2},
		{"null", `null`, 0},
		{"empty", ``, 0},
	}
	for _, c := range cases {
		q := Question{ProjectDomain: []byte(c.raw)}
		if got := len(q.Domains()); got != c.want {
			t.Errorf("%s: Domains len=%d want %d", c.name, got, c.want)
		}
	}
	q := Question{ProjectDomain: []byte(`["confluence","jira"]`)}
	if q.PrimaryDomain() != "confluence" {
		t.Errorf("PrimaryDomain=%q want confluence", q.PrimaryDomain())
	}
	qn := Question{ProjectDomain: []byte(`null`)}
	if qn.PrimaryDomain() != "" {
		t.Errorf("null PrimaryDomain 应为空")
	}
}

func TestOrderGrouped(t *testing.T) {
	qs := []Question{
		{ID: "a", ProjectDomain: []byte(`"github"`)},
		{ID: "b", ProjectDomain: []byte(`"confluence"`)},
		{ID: "c", ProjectDomain: []byte(`"github"`)},
		{ID: "d", ProjectDomain: []byte(`null`)},
	}
	out := OrderGrouped(qs)
	// 前两个应是同域聚拢（github 先出现），null 排最后
	if out[0].ID != "a" || out[1].ID != "c" {
		t.Errorf("grouped 前两位应聚拢 github: %s,%s", out[0].ID, out[1].ID)
	}
	if out[len(out)-1].ID != "d" {
		t.Errorf("null 域应排最后, got %s", out[len(out)-1].ID)
	}
}

func TestOrderInterleavedDeterministic(t *testing.T) {
	qs := make([]Question, 20)
	for i := range qs {
		qs[i] = Question{ID: string(rune('a' + i))}
	}
	a := OrderInterleaved(qs, 42)
	b := OrderInterleaved(qs, 42)
	for i := range a {
		if a[i].ID != b[i].ID {
			t.Fatalf("同 seed 打散应确定: %s vs %s", a[i].ID, b[i].ID)
		}
	}
	// 打散后不应与原序完全相同（极低概率）
	same := true
	for i := range a {
		if a[i].ID != qs[i].ID {
			same = false
			break
		}
	}
	if same {
		t.Errorf("打散后不应等于原序")
	}
}

func TestStratifiedSample(t *testing.T) {
	// 构造 A0×6, A1×2, A3×2 共 10 题
	var qs []Question
	for i := 0; i < 6; i++ {
		qs = append(qs, Question{ID: "a0_" + string(rune('0'+i)), ExpectAction: "A0"})
	}
	for i := 0; i < 2; i++ {
		qs = append(qs, Question{ID: "a1_" + string(rune('0'+i)), ExpectAction: "A1"})
	}
	for i := 0; i < 2; i++ {
		qs = append(qs, Question{ID: "a3_" + string(rune('0'+i)), ExpectAction: "A3"})
	}
	got := StratifiedSample(qs, 5, func(q Question) string { return q.ExpectAction }, 42)
	if len(got) != 5 {
		t.Fatalf("sample len=%d want 5", len(got))
	}
	// 每层至少 1
	seen := map[string]bool{}
	for _, q := range got {
		seen[q.ExpectAction] = true
	}
	for _, a := range []string{"A0", "A1", "A3"} {
		if !seen[a] {
			t.Errorf("分层抽样缺少 %s", a)
		}
	}
	// 确定性
	got2 := StratifiedSample(qs, 5, func(q Question) string { return q.ExpectAction }, 42)
	for i := range got {
		if got[i].ID != got2[i].ID {
			t.Errorf("抽样应确定")
		}
	}
	// n>=len 全取
	if len(StratifiedSample(qs, 100, func(q Question) string { return q.ExpectAction }, 42)) != 10 {
		t.Errorf("n>=len 应全取")
	}
}

// F13：n < 层数时返回条数不得超过 n（此前会返回 > n）。
func TestStratifiedSampleFewerThanLayers(t *testing.T) {
	// 5 层：A0×6, A1×2, A3×2, A4×2, A2×2（共 14 题）
	var qs []Question
	mk := func(tag string, n int) {
		for i := 0; i < n; i++ {
			qs = append(qs, Question{ID: tag + "_" + string(rune('0'+i)), ExpectAction: tag})
		}
	}
	mk("A0", 6)
	mk("A1", 2)
	mk("A3", 2)
	mk("A4", 2)
	mk("A2", 2)
	for _, n := range []int{1, 2, 3, 4, 5} {
		got := StratifiedSample(qs, n, func(q Question) string { return q.ExpectAction }, 42)
		if len(got) != n {
			t.Errorf("n=%d: 返回 %d 条（应恰好 n）", n, len(got))
		}
		got2 := StratifiedSample(qs, n, func(q Question) string { return q.ExpectAction }, 42)
		for i := range got {
			if got[i].ID != got2[i].ID {
				t.Errorf("n=%d: 抽样应确定", n)
			}
		}
	}
	// 层数 > n 时取层最大的前 n 层（各 1 条，保分层多样性）
	got := StratifiedSample(qs, 2, func(q Question) string { return q.ExpectAction }, 42)
	seen := map[string]bool{}
	for _, q := range got {
		seen[q.ExpectAction] = true
	}
	if len(seen) != 2 {
		t.Errorf("n=2 时应来自 2 个不同层，实际 %v", seen)
	}
	if !seen["A0"] {
		t.Errorf("n=2 时应包含最大层 A0，实际 %v", seen)
	}
}

func TestLoadQuestionsMissing(t *testing.T) {
	if _, err := LoadQuestions("/nonexistent/xyz.jsonl"); err == nil {
		t.Errorf("读不存在文件应报错")
	}
}
