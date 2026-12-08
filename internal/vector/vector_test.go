package vector

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/Yorha9e/qaq-agent/internal/model"
)

func TestParseFilterUnsupported(t *testing.T) {
	// 不支持的键必须报 ErrUnsupported（哨兵），绝不静默忽略
	_, err := ParseFilter(json.RawMessage(`{"owner":"evil"}`))
	if !errors.Is(err, ErrUnsupported) {
		t.Fatalf("期望 ErrUnsupported，得 %v", err)
	}
	_, err = ParseFilter(json.RawMessage(`{"project_id":"p","secret":1}`))
	if !errors.Is(err, ErrUnsupported) {
		t.Fatalf("混合未知键应 ErrUnsupported，得 %v", err)
	}
}

func TestParseFilterValueTypeError(t *testing.T) {
	// 值类型错误必须报 ErrUnsupported（绝不静默吞掉→filter 整体失效→隔离失效）
	cases := []struct {
		name string
		raw  string
	}{
		{"数字值", `{"project_id":123}`},
		{"布尔值", `{"project_id":true}`},
		{"数组值", `{"project_id":["proj-alpha"]}`},
		{"null值", `{"project_id":null}`},
		{"嵌套对象", `{"project_id":{"a":"b"}}`},
		{"scope数字", `{"scope":7}`},
		{"scope数组", `{"scope":["global"]}`},
		{"scope null", `{"scope":null}`},
		{"scope对象", `{"scope":{"x":1}}`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f, err := ParseFilter(json.RawMessage(c.raw))
			if !errors.Is(err, ErrUnsupported) {
				t.Fatalf("期望 ErrUnsupported，得 %v", err)
			}
			if f.ProjectID != "" || f.Scope != "" {
				t.Fatalf("出错时不应产生有效 filter: %+v", f)
			}
		})
	}
}

func TestParseFilterSupported(t *testing.T) {
	f, err := ParseFilter(json.RawMessage(`{"project_id":"proj-alpha","scope":"project:proj-alpha"}`))
	if err != nil {
		t.Fatal(err)
	}
	if f.ProjectID != "proj-alpha" || f.Scope != "project:proj-alpha" {
		t.Fatalf("解析错: %+v", f)
	}
	// 空 filter 合法
	if _, err := ParseFilter(nil); err != nil {
		t.Fatalf("空 filter 应合法: %v", err)
	}
}

func TestFilterMatch(t *testing.T) {
	f := Filter{ProjectID: "proj-alpha"}
	if !f.Match(Item{Project: "proj-alpha", Scope: "project:proj-alpha", Status: model.StatusActive}) {
		t.Error("同项目应命中")
	}
	if !f.Match(Item{Project: "", Scope: model.ScopeGlobal, Status: model.StatusActive}) {
		t.Error("global 基座应命中")
	}
	if f.Match(Item{Project: "proj-beta", Scope: "project:proj-beta", Status: model.StatusActive}) {
		t.Error("跨项目不应命中（隔离）")
	}
	if f.Match(Item{Project: "proj-alpha", Scope: "project:proj-alpha", Status: model.StatusDeprecated}) {
		t.Error("已失效应硬过滤")
	}
}

func TestCosine(t *testing.T) {
	if c := Cosine([]float32{1, 0, 0}, []float32{1, 0, 0}); c < 0.999 {
		t.Fatalf("自相似应≈1，得 %.3f", c)
	}
	if c := Cosine([]float32{1, 0}, []float32{0, 1}); c > 1e-6 {
		t.Fatalf("正交应≈0，得 %.3f", c)
	}
	if c := Cosine([]float32{1, 2, 3}, []float32{1, 2, 3}); c < 0.999 {
		t.Fatalf("应≈1，得 %.3f", c)
	}
}

func TestSearchTopK(t *testing.T) {
	idx := New()
	idx.Add(Item{ID: "a", Vec: []float32{1, 0, 0}, Project: "p", Scope: "project:p", Status: model.StatusActive})
	idx.Add(Item{ID: "b", Vec: []float32{0.9, 0.1, 0}, Project: "p", Scope: "project:p", Status: model.StatusActive})
	idx.Add(Item{ID: "c", Vec: []float32{0, 1, 0}, Project: "q", Scope: "project:q", Status: model.StatusActive})
	res := idx.Search([]float32{1, 0, 0}, Filter{ProjectID: "p"}, 5)
	if len(res) != 2 || res[0].Item.ID != "a" || res[1].Item.ID != "b" {
		t.Fatalf("应返回 p 的 a,b 且 a 在前，得 %+v", res)
	}
	// c（q 项目）被隔离
	for _, r := range res {
		if r.Item.ID == "c" {
			t.Fatal("跨项目 c 不应出现")
		}
	}
}
