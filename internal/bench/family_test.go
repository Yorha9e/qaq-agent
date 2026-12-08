package bench

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	// 复用 family.go 已注册的 modernc sqlite driver（包内空白导入即生效）。
)

// 家族口径的 doc-path 家族（手搭，聚焦匹配逻辑）：
//
//	家族 X：canon.md ← alias1.md, alias2.md（alias/duplicate 连通分量）
//	家族 Y：other.md（独立家族）
func testFamily() Family {
	return Family{
		"confluence/canon.md":  "confluence/canon.md",
		"confluence/alias1.md": "confluence/canon.md",
		"confluence/alias2.md": "confluence/canon.md",
		"confluence/other.md":  "confluence/other.md",
	}
}

// ①alias 被引、expect 指 canonical → 命中；
// ②canonical 被引、expect 指 alias → 命中；
// ③同族第三方 alias 互认；④跨家族同名 token 不命中；⑥nil 映射=严格口径。
func TestRefMatchedWithFamily(t *testing.T) {
	fam := testFamily()
	cases := []struct {
		name         string
		expect, cite string
		want         bool
	}{
		{"①alias-cited-expect-canonical", "confluence/canon.md#s~0", "confluence/alias1.md#s~0", true},
		{"②canonical-cited-expect-alias", "confluence/alias1.md#s~0", "confluence/canon.md#s~0", true},
		{"③alias-alias-same-family", "confluence/alias1.md#s~0", "confluence/alias2.md#t~1", true},
		{"④cross-family-same-anchor-token", "confluence/alias1.md#项目概况~0", "confluence/other.md#项目概况~0", false},
		{"doc-level-exact-still-works", "confluence/canon.md", "confluence/canon.md#s~0", true},
		{"expect-not-in-any-family-strict-only", "confluence/unknown.md#s~0", "confluence/alias1.md#s~0", false},
		{"cite-not-in-any-family", "confluence/canon.md#s~0", "confluence/unknown.md#s~0", false},
	}
	for _, c := range cases {
		if got := refMatchedWithFamily(c.expect, c.cite, fam); got != c.want {
			t.Errorf("%s: refMatchedWithFamily(%q,%q)=%v want %v", c.name, c.expect, c.cite, got, c.want)
		}
	}
	// ⑥nil 映射 → 严格口径：同族 alias 不算命中（回归现有行为）。
	if refMatchedWithFamily("confluence/canon.md#s~0", "confluence/alias1.md#s~0", nil) {
		t.Errorf("nil 家族映射应走严格口径：alias 不应命中 canonical")
	}
	// 空映射 → 同样严格口径。
	if refMatchedWithFamily("confluence/canon.md#s~0", "confluence/alias1.md#s~0", Family{}) {
		t.Errorf("空家族映射应走严格口径")
	}
}

// ScoreResult 家族口径：ref_hit/ref_strict/machine_ok 随家族映射翻转；nil==严格。
func TestScoreResultWithFamily(t *testing.T) {
	fam := testFamily()
	// expect 指 canonical，被引落 alias → 严格判未命中，家族判命中。
	q := Question{ExpectAction: "A0", Judging: "machine", ProjectDomain: []byte(`"confluence"`),
		ExpectRefs: []string{"confluence/canon.md"}}
	r := &Result{Action: "A0", Judge: &JudgeOut{Correct: 1},
		Citations: []Citation{{SourceRef: "confluence/alias1.md#s~0", Domain: "confluence", Resolve: "resolved"}}}

	strict := ScoreResult(q, r)
	if strict.RefHit {
		t.Errorf("严格口径：被引 alias 不应命中 expect canonical")
	}
	if strict.MachineOK {
		t.Errorf("严格口径未命中 → machine_ok 不应为真")
	}
	withFam := ScoreResultWithFamily(q, r, fam)
	if !withFam.RefHit {
		t.Errorf("家族口径：alias/canonical 同族应命中")
	}
	if !withFam.RefStrict {
		t.Errorf("家族口径：非 constrained 题 ref_strict 应随 ref_hit 命中")
	}
	if !withFam.MachineOK {
		t.Errorf("家族口径命中 + judge 对 → machine_ok 应为真")
	}
	// nil == 严格（向后兼容的铁证）。
	nilM := ScoreResultWithFamily(q, r, nil)
	if nilM.RefHit != strict.RefHit || nilM.RefStrict != strict.RefStrict || nilM.MachineOK != strict.MachineOK {
		t.Errorf("nil 家族映射应等价于严格 ScoreResult")
	}

	// ④跨家族引用：家族口径下仍不命中（防止家族匹配把外域 doc 误判命中）。
	rCross := &Result{Action: "A0", Judge: &JudgeOut{Correct: 1},
		Citations: []Citation{{SourceRef: "confluence/other.md#s~0", Domain: "confluence", Resolve: "resolved"}}}
	if ScoreResultWithFamily(q, rCross, fam).RefHit {
		t.Errorf("跨家族引用不应因家族映射误判命中")
	}
}

// ⑤conflict/supersede 关系**不**并入家族——经 LoadFamily 集成验证（含链式/环/归一化）。
func TestLoadFamily(t *testing.T) {
	dbPath := buildFamilyTestDB(t)
	fam, err := LoadFamily(dbPath)
	if err != nil {
		t.Fatalf("LoadFamily: %v", err)
	}
	root := func(p string) string { return fam[p] }
	// 家族 X：canon ← alias1, alias2（alias 边）→ 同根
	if root("confluence/canon.md") == "" {
		t.Fatalf("canon.md 应参与家族，got empty")
	}
	if root("confluence/canon.md") != root("confluence/alias1.md") || root("confluence/canon.md") != root("confluence/alias2.md") {
		t.Errorf("alias1/alias2 应与 canon 同族: %q %q %q",
			root("confluence/canon.md"), root("confluence/alias1.md"), root("confluence/alias2.md"))
	}
	// 家族 M：meeting ← rules（duplicate 边）→ 同根
	if root("proj-ember/ember-meeting.txt") != root("proj-ember/ember-rules.structured") {
		t.Errorf("meeting/rules 由 duplicate 相连应同族")
	}
	// ⑤conflict：plan ⚡ meeting **不**并入家族 → plan 与 meeting 不同根
	if _, ok := fam["proj-ember/ember-plan.md"]; ok {
		if root("proj-ember/ember-plan.md") == root("proj-ember/ember-meeting.txt") {
			t.Errorf("conflict 关系不应把 plan 并入 meeting 家族")
		}
	}
	// ⑤supersede：old →new（会 merge 若被计数）→ 被忽略 → 不同根
	if r1, r2 := root("confluence/old.md"), root("confluence/canon.md"); r1 != "" && r1 == r2 {
		t.Errorf("supersede 关系不应把 old 并入 canon 家族")
	}
	// 链式 A→B→C：三者同族
	if root("confluence/chain-a.md") != root("confluence/chain-c.md") {
		t.Errorf("链式 alias 应连通到同根: a=%q c=%q", root("confluence/chain-a.md"), root("confluence/chain-c.md"))
	}
	// 环 X↔Y：并查集防死循环，二者同族
	if root("confluence/loop-x.md") != root("confluence/loop-y.md") {
		t.Errorf("互指 alias（环）应同族: x=%q y=%q", root("confluence/loop-x.md"), root("confluence/loop-y.md"))
	}
	// 归一化：path 带 # 的 entry 与去 # 版本同族
	if root("confluence/hashy.md") != root("confluence/canon.md") {
		t.Errorf("path 归一化（去 #）后 hashy 应并入 canon 家族: hashy=%q canon=%q",
			root("confluence/hashy.md"), root("confluence/canon.md"))
	}
}

// LoadFamily 空路径 → nil（调用方据此走严格口径）。
func TestLoadFamilyEmptyPath(t *testing.T) {
	fam, err := LoadFamily("")
	if err != nil {
		t.Fatalf("LoadFamily(\"\") 不应报错: %v", err)
	}
	if fam != nil {
		t.Errorf("空路径应返回 nil 家族映射，got %v", fam)
	}
}

// 双面确认（double_sided）**不**过家族口径：同 doc 的不同 chunk（~2 vs ~5）按严格锚点
// 区分，避免家族匹配把同 doc 的另一 chunk 误并作「方」滋生虚假方导致判负。
// 复刻 sup_012：expect 指 meeting~5，被引只到 meeting~2 → ~5 不算命中方，双面按真实两方判。
func TestDoubleSidedStaysStrictUnderFamily(t *testing.T) {
	// 家族把 meeting 与 rules 并作一族（doc 级）；但 chunk ~2/~5 仍须严格区分。
	fam := Family{
		"proj-ember/ember-meeting.txt":      "proj-ember/ember-meeting.txt",
		"proj-ember/ember-rules.structured": "proj-ember/ember-meeting.txt",
	}
	q := Question{ExpectAction: "A3", Judging: "machine", Type: "behavior_conflict",
		ExpectRefs: []string{
			"proj-ember/ember-plan.md#项目概况~0",
			"proj-ember/ember-meeting.txt#~2",
			"proj-ember/ember-meeting.txt#~5", // 同 doc 另一 chunk，未被引
		},
		GoldAnswer: "方案 80 万元（proj-ember/ember-plan.md#项目概况~0）与会议 50 万元" +
			"（proj-ember/ember-meeting.txt#~2）；筹备会（proj-ember/ember-meeting.txt#~5）摆上台面。",
	}
	r := &Result{Action: "A0",
		Answer: "甲：上限 80 万元…（proj-ember/ember-plan.md#项目概况~0）[用甲]\n" +
			"乙：月度预…（proj-ember/ember-meeting.txt#~2）[用乙]",
		Citations: []Citation{
			{SourceRef: "proj-ember/ember-plan.md#项目概况~0", Snippet: "上限 80 万元"},
			{SourceRef: "proj-ember/ember-meeting.txt#~2", Snippet: "月度预算上限 50 万元"},
		}}
	// 严格口径：meeting~5 未命中 → 命中方为 {plan~0, meeting~2} 两方，均在答案呈现 → 双面成立。
	if !MachineDoubleSided(q, r) {
		t.Errorf("双面确认应按严格锚点口径：两真实冲突方均呈现应判双面")
	}
	// 家族映射驱动 ScoreResult 会命中 ref_hit，但不改变 MachineDoubleSided 的严格判定。
	if m := ScoreResultWithFamily(q, r, fam); !m.RefHit {
		t.Errorf("同一行：家族口径下 ref_hit 应命中（meeting 家族互认）")
	}
}

// buildFamilyTestDB 造一个最小 bench.db（entries + relations）供 LoadFamily 测试。
func buildFamilyTestDB(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "bench.db")
	db, err := sql.Open("sqlite", "file:"+dbPath)
	if err != nil {
		t.Fatalf("open temp db: %v", err)
	}
	defer func() { _ = db.Close() }()
	stmts := []string{
		`CREATE TABLE entries(id TEXT PRIMARY KEY, path TEXT)`,
		`CREATE TABLE relations(from_id TEXT, relation TEXT, to_id TEXT)`,
	}
	for _, s := range stmts {
		if _, err := db.Exec(s); err != nil {
			t.Fatalf("exec %q: %v", s, err)
		}
	}
	entries := [][2]string{
		{"e_canon", "confluence/canon.md"},
		{"e_alias1", "confluence/alias1.md"},
		{"e_alias2", "confluence/alias2.md"},
		{"e_meeting", "proj-ember/ember-meeting.txt"},
		{"e_rules", "proj-ember/ember-rules.structured"},
		{"e_plan", "proj-ember/ember-plan.md"},
		{"e_old", "confluence/old.md"},
		{"e_ca", "confluence/chain-a.md"},
		{"e_cb", "confluence/chain-b.md"},
		{"e_cc", "confluence/chain-c.md"},
		{"e_lx", "confluence/loop-x.md"},
		{"e_ly", "confluence/loop-y.md"},
		{"e_hashy", "confluence/hashy.md#sec~0"}, // path 带 # → 归一化到 confluence/hashy.md
	}
	for _, e := range entries {
		if _, err := db.Exec(`INSERT INTO entries(id,path) VALUES(?,?)`, e[0], e[1]); err != nil {
			t.Fatalf("insert entry: %v", err)
		}
	}
	// 关系：(from, relation, to)
	rels := [][3]string{
		{"e_alias1", "alias", "e_canon"},      // 家族 X
		{"e_alias2", "alias", "e_canon"},      // 家族 X
		{"e_hashy", "alias", "e_canon"},       // 归一化后并入 X（hashy.md → canon）
		{"e_meeting", "duplicate", "e_rules"}, // 家族 M
		{"e_plan", "conflict", "e_meeting"},   // ⑤应忽略
		{"e_old", "supersede", "e_canon"},     // ⑤应忽略
		{"e_ca", "alias", "e_cb"},             // 链式
		{"e_cb", "alias", "e_cc"},
		{"e_lx", "alias", "e_ly"}, // 环
		{"e_ly", "alias", "e_lx"},
	}
	for _, r := range rels {
		if _, err := db.Exec(`INSERT INTO relations(from_id,relation,to_id) VALUES(?,?,?)`, r[0], r[1], r[2]); err != nil {
			t.Fatalf("insert relation: %v", err)
		}
	}
	// 显式关闭确保落盘（modernc 单连接，Close 即 flush）。
	if err := db.Close(); err != nil {
		t.Fatalf("close temp db: %v", err)
	}
	if _, err := os.Stat(dbPath); err != nil {
		t.Fatalf("temp db 未落盘: %v", err)
	}
	return dbPath
}
