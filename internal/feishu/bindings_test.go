package feishu

import "testing"

func TestBindingsResolveStatic(t *testing.T) {
	var unbound []string
	b := NewBindings(map[string]string{"oc_a": "proj-alpha", "oc_b": "proj-beta"}, func(id string) {
		unbound = append(unbound, id)
	})
	if got := b.Resolve("oc_a"); got != "proj-alpha" {
		t.Errorf("oc_a 应绑定 proj-alpha, got %q", got)
	}
	if got := b.Resolve("oc_unknown"); got != "" {
		t.Errorf("未绑定应返回空, got %q", got)
	}
	if len(unbound) != 1 || unbound[0] != "oc_unknown" {
		t.Errorf("首见未绑定应触发一次回调, got %v", unbound)
	}
	// 再次解析同一未绑定 chat_id：不应重复回调
	_ = b.Resolve("oc_unknown")
	if len(unbound) != 1 {
		t.Errorf("未绑定回调应只触发一次, got %v", unbound)
	}
}

func TestBindingsDynamicOverridesStatic(t *testing.T) {
	b := NewBindings(map[string]string{"oc_a": "proj-alpha"}, nil)
	b.Set("oc_a", "proj-gamma") // 交互确认后覆盖
	if got := b.Resolve("oc_a"); got != "proj-gamma" {
		t.Errorf("动态绑定应覆盖静态, got %q", got)
	}
	all := b.All()
	if all["oc_a"] != "proj-gamma" {
		t.Errorf("All() 应反映动态绑定, got %v", all)
	}
}

func TestBindingsEmptyIgnored(t *testing.T) {
	b := NewBindings(map[string]string{"": "x", "oc_a": ""}, nil)
	if got := b.Resolve("oc_a"); got != "" {
		t.Errorf("空值绑定应被忽略, got %q", got)
	}
	if got := b.Resolve(""); got != "" {
		t.Errorf("空 chat_id 应返回空")
	}
}

func TestBindingsPendingUnbound(t *testing.T) {
	b := NewBindings(nil, nil)
	_ = b.Resolve("oc_x")
	_ = b.Resolve("oc_y")
	pending := b.PendingUnbound()
	if len(pending) != 2 {
		t.Errorf("应有 2 个待绑定, got %v", pending)
	}
	b.Set("oc_x", "proj-alpha")
	pending = b.PendingUnbound()
	if len(pending) != 1 || pending[0] != "oc_y" {
		t.Errorf("绑定后应从待绑定移除, got %v", pending)
	}
}
