package recall

import (
	"strings"
	"sync"
)

// Config 是 [recall] 段的引擎参数（逐路开关 + 融合/门槛）。
type Config struct {
	Dense             bool    // ⑤密集向量路（false 仅消融，默认开）
	Bm25              bool    // ④BM25 路
	Entity            bool    // ①实体/标识符路
	Title             bool    // ②标题路
	Time              bool    // ③时间路
	PerChannelK       int     // 每路返回的有序 chunkID 上限
	Bm25K             int     // BM25 路专用深度（0=用 PerChannelK）
	RRFK              int     // RRF 归并常数 rrf_k
	PoolCap           int     // 融合后候选池上限
	Bm25Theta         float64 // BM25 合格门槛：>0 只用分数门槛；<=0 只用排名门槛（二者互斥）
	Bm25QualifiedRank int     // bm25 合格排名门槛（默认 5）
}

// Defaults 返回契约 §6 的默认值（缺段全开）。
func Defaults() Config {
	return Config{
		Dense: true, Bm25: true, Entity: true, Title: true, Time: true,
		PerChannelK: 20, RRFK: 60, PoolCap: 40,
		Bm25Theta: 0.0, Bm25QualifiedRank: 5,
	}
}

// withDefaults 对非正字段兜底（保底可用，缺段不全崩）。
func (c Config) withDefaults() Config {
	d := Defaults()
	if c.PerChannelK <= 0 {
		c.PerChannelK = d.PerChannelK
	}
	if c.RRFK <= 0 {
		c.RRFK = d.RRFK
	}
	if c.PoolCap <= 0 {
		c.PoolCap = d.PoolCap
	}
	if c.Bm25QualifiedRank <= 0 {
		c.Bm25QualifiedRank = d.Bm25QualifiedRank
	}
	return c
}

// Doc 是喂入 recall 索引的一个 chunk（server 侧从 entry + 文本构造）。
type Doc struct {
	ChunkID string
	Project string // project_id（可见性过滤用）
	Scope   string // scope（可见性过滤用）
	Status  string
	Version int
	Date    string // 生效日期 YYYY-MM-DD（可空）
	Title   string // 标题文本（path 文件名 + section）
	Text    string // 正文
}

// Visibility 是查询期对每个 doc 生效的隔离谓词（claims ∧ filter）。
type Visibility struct {
	CanSee func(scope, project string) bool
	Match  func(project, scope, status string) bool
}

// doc 是索引内的内部文档（含 BM25/实体/标题派生结构）。
type doc struct {
	id       string
	project  string
	scope    string
	status   string
	version  int
	date     string
	tf       map[string]int  // token 频次（BM25）
	length   int             // token 数（BM25 doc 长度）
	entities map[string]bool // 实体集合
	titleSet map[string]bool // 标题 token 集合
}

// Index 是五路中前四路（词法）的内存索引 + 倒排/统计结构。
// 与 vector.Index 同生命周期：凡 index.Add 之处同步 Add；启动重建一并 Build。
// 并发安全：Query 走 RLock（多读并发），Add/SetStatus/SetDate/Build 走 Lock
// （ingest 写与 retrieve 读互斥，避免 map 并发读写致命崩溃）。
type Index struct {
	mu        sync.RWMutex
	cfg       Config
	docs      map[string]*doc
	order     []string // chunkID 插入序（时间路确定性遍历用）
	entityInv map[string][]string
	titleInv  map[string][]string
	bm25Inv   map[string][]string
	df        map[string]int // token → 文档频率（BM25）
	totalLen  int            // 全部 doc token 数之和（BM25 avgdl）
	N         int            // 文档数
	intern    *internPool    // token 串驻留池（构建期省内存/GC）
}

// internPool 是 token 串驻留池：构建期把重复出现的 token 收敛到同一字符串实例。
//
// 分词/实体抽取给出的是「原文字符串切片」（零分配），但切片会持有整篇正文；
// 驻留时复制一份唯一副本（strings.Clone），索引里只留唯一 token 的数据：
// 13.8k chunk 共 5.8M token 出现、3.32M 个 tf 条目 → 只剩 171k 份唯一 token 数据。
type internPool struct{ m map[string]string }

func newInternPool() *internPool {
	return &internPool{m: make(map[string]string, 8192)}
}

// intern 返回驻留串：命中则复用既有实例；否则复制一份唯一副本（不持有原文）。
func (p *internPool) intern(s string) string {
	if v, ok := p.m[s]; ok {
		return v
	}
	c := strings.Clone(s)
	p.m[c] = c
	return c
}

// NewIndex 建空索引（cfg 兜底默认）。
func NewIndex(cfg Config) *Index {
	return &Index{
		cfg:       cfg.withDefaults(),
		docs:      map[string]*doc{},
		order:     nil,
		entityInv: map[string][]string{},
		titleInv:  map[string][]string{},
		bm25Inv:   map[string][]string{},
		df:        map[string]int{},
		intern:    newInternPool(),
	}
}

// Len 返回索引文档数。
func (idx *Index) Len() int {
	idx.mu.RLock()
	defer idx.mu.RUnlock()
	return idx.N
}

// Build 全量替换索引内容（启动从 store 重建用）。
func (idx *Index) Build(docs []Doc) {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	idx.docs = make(map[string]*doc, len(docs))
	idx.order = make([]string, 0, len(docs))
	idx.entityInv = map[string][]string{}
	idx.titleInv = map[string][]string{}
	idx.bm25Inv = map[string][]string{}
	idx.df = map[string]int{}
	idx.totalLen = 0
	idx.N = 0
	idx.intern = newInternPool()
	for i := range docs {
		idx.addNew(docs[i])
	}
}

// Add 追加/更新一个文档（按 chunkID）。
// 同 chunkID ⟹ 同内容（chunkID 由 content_hash 派生），派生结构不变，
// 仅刷新可变元数据（status/version/date），无需重建倒排。
func (idx *Index) Add(d Doc) {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	if ex, ok := idx.docs[d.ChunkID]; ok {
		ex.status = d.Status
		ex.version = d.Version
		if d.Date != "" {
			ex.date = d.Date
		}
		return
	}
	idx.addNew(d)
}

// addNew 建新文档并登记全部倒排/统计。
func (idx *Index) addNew(d Doc) {
	toks := idx.tokenize(d.Text)
	tf := make(map[string]int, len(toks))
	for _, t := range toks {
		tf[t]++
	}
	ents := idx.extractEntities(d.Text)
	titleSet := map[string]bool{}
	for _, t := range Tokenize(d.Title) {
		titleSet[idx.intern.intern(t)] = true
	}
	nd := &doc{
		id: d.ChunkID, project: d.Project, scope: d.Scope, status: d.Status,
		version: d.Version, date: d.Date, tf: tf, length: len(toks),
		entities: ents, titleSet: titleSet,
	}
	idx.docs[d.ChunkID] = nd
	idx.order = append(idx.order, d.ChunkID)
	idx.N++
	idx.totalLen += nd.length
	for ent := range ents {
		idx.entityInv[ent] = append(idx.entityInv[ent], d.ChunkID)
	}
	for tok := range titleSet {
		idx.titleInv[tok] = append(idx.titleInv[tok], d.ChunkID)
	}
	for tok := range tf {
		idx.bm25Inv[tok] = append(idx.bm25Inv[tok], d.ChunkID)
		idx.df[tok]++
	}
}

// tokenize 分词并驻留（构建期专用：token 串只保留唯一副本，零重复分配）。
// 须在写锁内调用（intern 池无独立锁）。
func (idx *Index) tokenize(text string) []string {
	toks := Tokenize(text)
	for i := range toks {
		toks[i] = idx.intern.intern(toks[i])
	}
	return toks
}

// extractEntities 抽取实体并驻留（构建期专用）。
func (idx *Index) extractEntities(text string) map[string]bool {
	ents := make(map[string]bool, 16)
	fillEntities(text, func(e string) { ents[idx.intern.intern(e)] = true })
	return ents
}

// SetStatus 仅更新某文档状态（supersede 降级旧版；内容可检索性不变）。
func (idx *Index) SetStatus(chunkID, status string) {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	if d := idx.docs[chunkID]; d != nil {
		d.status = status
	}
}

// SetDate 回填某文档的生效日期（ingest 时 created_seq 未定，事后方可补）。
func (idx *Index) SetDate(chunkID, date string) {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	if d := idx.docs[chunkID]; d != nil {
		d.date = date
	}
}

// visible 单文档隔离判定：claims 可见 ∧ filter 匹配（每一路都过它）。
func (idx *Index) visible(cid string, vis Visibility) bool {
	d := idx.docs[cid]
	if d == nil {
		return false
	}
	if vis.CanSee != nil && !vis.CanSee(d.scope, d.project) {
		return false
	}
	if vis.Match != nil && !vis.Match(d.project, d.scope, d.status) {
		return false
	}
	return true
}
