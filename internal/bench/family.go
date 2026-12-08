package bench

import (
	"database/sql"
	"fmt"
	"strings"

	// 项目既有 sqlite 驱动（internal/store 同款 modernc.org/sqlite）；
	// 零新增第三方依赖——仅借其 driver 注册，用 stdlib database/sql 读取。
	_ "modernc.org/sqlite"
)

// Family 是「归一化 doc-path → 家族根 path」的映射。
//
// 家族 = alias/duplicate 关系的**连通分量**（同一内容的双胞胎条目，路径不同）。
// conflict/supersede 关系**不**并入家族——那是冲突/版本语义，不是同内容家族
// （如 conflict: ember-plan.md ⚡ ember-meeting.txt，二者分属不同家族）。
//
// 家族根 = 该连通分量的确定性代表：并查集按 path 字典序取最小者。这与「alias→canonical
// 直接边、链式逐级跟、追踪到无出边正典」给出**相同的家族划分**（只是代表的取名不同），
// 且天然防环死循环（mutual alias A↔B、链式 A→B→C 均由并查集收敛）。代表 path 的具体
// 字符串不影响匹配结果——匹配只取决于「是否同族」。
//
// key 为 doc-path（# 前的 path 部分）；nil/空 Family → 调用方走严格 path 口径
// （仅 RefMatched），行为与无家族映射完全一致（向后兼容）。
type Family map[string]string

// LoadFamily 从 bench.db 构建家族映射（归一化 doc-path → 家族根 path）。
//
//	dbPath 为 SQLite 文件路径（bench.db）。以只读方式打开，读 alias/duplicate 关系，
//	按 doc-path 取连通分量；conflict/supersede 关系忽略。dbPath 为空 → 返回 nil
//	（调用方据此走严格口径）。
//
// 定位维度：一个 path = 一个源文件 = 多条 entry（block 维）；relations 是 entry 级边，
// 故先建 entry→path 索引，再按 path 做并查集。两端 entry 缺失（path 未知）的边跳过。
func LoadFamily(dbPath string) (Family, error) {
	if strings.TrimSpace(dbPath) == "" {
		return nil, nil
	}
	// 只读打开：rescore 是纯重算，不应改动 bench.db，也不依赖写权限。
	dsn := "file:" + dbPath + "?mode=ro&_pragma=busy_timeout(10000)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("bench: open family db %s: %w", dbPath, err)
	}
	defer func() { _ = db.Close() }()

	// entry id → 归一化 path（同 path 多 entry 归一到一个 key）。
	id2path := make(map[string]string)
	rows, err := db.Query(`SELECT id, path FROM entries`)
	if err != nil {
		return nil, fmt.Errorf("bench: query entries: %w", err)
	}
	for rows.Next() {
		var id, p string
		if err := rows.Scan(&id, &p); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("bench: scan entry: %w", err)
		}
		if np := docPrefix(p); np != "" {
			id2path[id] = np
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, fmt.Errorf("bench: iterate entries: %w", err)
	}
	_ = rows.Close()

	// alias/duplicate 边 → 按 path 并查集（conflict/supersede 不过滤进来）。
	u := newFamilyUF()
	involved := make(map[string]bool)
	erows, err := db.Query(`SELECT from_id, to_id FROM relations WHERE relation IN ('alias','duplicate')`)
	if err != nil {
		return nil, fmt.Errorf("bench: query relations: %w", err)
	}
	for erows.Next() {
		var from, to string
		if err := erows.Scan(&from, &to); err != nil {
			_ = erows.Close()
			return nil, fmt.Errorf("bench: scan relation: %w", err)
		}
		pf, okf := id2path[from]
		pt, okt := id2path[to]
		if !okf || !okt {
			continue // 端 entry 缺失 → 无法定位 path，跳过该边
		}
		u.union(pf, pt)
		involved[pf] = true
		involved[pt] = true
	}
	if err := erows.Err(); err != nil {
		_ = erows.Close()
		return nil, fmt.Errorf("bench: iterate relations: %w", err)
	}
	_ = erows.Close()

	// 每个参与边的 path → 其连通分量根（字典序最小 path）。
	fam := make(Family, len(involved))
	for p := range involved {
		fam[p] = u.find(p)
	}
	return fam, nil
}

// familyUF 是按 path 的并查集（根 = 字典序最小 path，作为确定性家族代表）。
type familyUF struct{ parent map[string]string }

func newFamilyUF() *familyUF { return &familyUF{parent: make(map[string]string)} }

// find 返回 x 所在集合的根（带路径压缩；首次见到的节点自成一集合）。
func (u *familyUF) find(x string) string {
	if _, ok := u.parent[x]; !ok {
		u.parent[x] = x
	}
	root := x
	for u.parent[root] != root {
		root = u.parent[root]
	}
	// 路径压缩
	for u.parent[x] != root {
		next := u.parent[x]
		u.parent[x] = root
		x = next
	}
	return root
}

// union 合并 a、b 所在集合；根取字典序较小者（确定性代表）。
func (u *familyUF) union(a, b string) {
	ra, rb := u.find(a), u.find(b)
	if ra == rb {
		return
	}
	if ra < rb {
		u.parent[rb] = ra
	} else {
		u.parent[ra] = rb
	}
}
