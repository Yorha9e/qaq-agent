package gov

import "testing"

// TestIsCurrentIntentNegativeRules 覆盖 §F14 的误判修复：
// 「旧版本与新版本差异」这类**当前意图**不能因为含历史关键词就被判成历史意图。
func TestIsCurrentIntentNegativeRules(t *testing.T) {
	current := []string{
		"旧版本与新版本差异",
		"旧版和新版有什么区别",
		"历史版本和当前版本的差异",
		"现在这个配置项是什么",
		"最新版的行为",
		"现状是什么",
		"what is the difference between old version and current version",
		"current behavior",
	}
	for _, q := range current {
		if !IsCurrentIntent(q) {
			t.Fatalf("%q 应判为当前意图", q)
		}
	}
	historical := []string{
		"历史版本是怎么实现的",
		"旧版的发布流程",
		"以前的行为是什么",
		"the old version of the policy",
		"legacy behavior",
	}
	for _, q := range historical {
		if IsCurrentIntent(q) {
			t.Fatalf("%q 应判为历史意图", q)
		}
	}
}

// TestIsCurrentIntentTightenedVeto 覆盖 §R7：
// 否决词过宽会把「以旧版本为主语」的问题误判成当前意图，从而把该保留的历史证据
// 按 STALE 拦掉。只有真正「旧版 vs 新版/当前版本」的组合才判当前意图。
func TestIsCurrentIntentTightenedVeto(t *testing.T) {
	historical := []string{
		"对比旧版本的发布流程",
		"旧版本相比现在有什么不同",
		"更新后旧版本的数据还在吗",
		"旧版本现在的发布流程是什么",
	}
	for _, q := range historical {
		if IsCurrentIntent(q) {
			t.Fatalf("%q 应判为历史意图（主语是旧版本，不是新/当前版本）", q)
		}
	}
	current := []string{
		"旧版本与新版本差异",
		"旧版和新版的发布流程",
		"历史版本和当前版本有什么不同",
		"old version vs new version",
	}
	for _, q := range current {
		if !IsCurrentIntent(q) {
			t.Fatalf("%q 应判为当前意图（旧版 vs 新版/当前版本）", q)
		}
	}
}
