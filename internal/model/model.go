// Package model 定义客户端与服务端共享的 API 契约类型（请求/响应）。
// 这些类型是两端唯一的耦合点；改契约必须同步两端与 prompt-suite。
package model

import "encoding/json"

// 时效状态（双轨标注，对应设计 §3.3）。deprecated 为已失效，硬过滤不出现在 hits。
const (
	StatusActive     = "active"     // 当前生效
	StatusPending    = "pending"    // 待确认
	StatusHistorical = "historical" // 历史结论（旧版 supersede 降级）
	StatusDeprecated = "deprecated" // 已失效（硬过滤出局）
)

// 来源权威（对应 auth 信号）。
const (
	SourceFormal     = "formal"      // 正式规则文档
	SourceProjectDoc = "project_doc" // 项目文档
	SourceMeeting    = "meeting"     // 会议决策
	SourceChat       = "chat"        // 群聊
)

// scope 前缀。
const (
	ScopeGlobal  = "global"
	ScopeOrgPfx  = "org:"
	ScopeProjPfx = "project:"
)

// 关系类型（版本机制不同阈值，对应设计 §3.4）。
const (
	RelDuplicate = "duplicate"
	RelSupersede = "supersede"
	RelConflict  = "conflict"
	RelAlias     = "alias"
)

// 锚点状态（对应 anchor 信号）。
const (
	AnchorResolved   = "resolved"
	AnchorDrifted    = "drifted"
	AnchorUnresolved = "unresolved"
	// AnchorUnknown：无可比源（同 path 无生效版本可比对），锚点完整性无法判定。
	// 信用按漂移档（0.6）计——不判 0（不可引用），也不冒充干净命中。
	AnchorUnknown = "unknown"
)

// ---- 通用错误响应 ----

// ErrorBody 是统一错误信封 {"error":{"code","message"}}。
type ErrorBody struct {
	Error ErrorDetail `json:"error"`
}

type ErrorDetail struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// ---- /v1/ingest ----

type IngestRequest struct {
	Path       string `json:"path"`
	Format     string `json:"format"` // md | text | structured
	Content    string `json:"content"`
	Scope      string `json:"scope"`
	ProjectID  string `json:"project_id"`
	SourceType string `json:"source_type"`
}

type IngestResponse struct {
	EntryIDs   []string `json:"entry_ids"`
	ChunkCount int      `json:"chunk_count"`
	EventSeq   int64    `json:"event_seq"`
	// Idempotent 表示命中 source_file_hash 幂等（未产生新版本）。
	Idempotent bool `json:"idempotent"`
	// Superseded 列出被本ingest降级为历史结论的旧条目。
	Superseded []string `json:"superseded,omitempty"`
}

// ---- /v1/retrieve ----

type RetrieveRequest struct {
	Query  string          `json:"query"`
	Filter json.RawMessage `json:"filter"` // 保留原始 JSON 以便检测不支持的键→ErrUnsupported
	K      int             `json:"k"`
}

// BuildFilter 供客户端构造 filter 原始 JSON（仅 project_id / scope）。
func BuildFilter(projectID, scope string) json.RawMessage {
	m := map[string]string{}
	if projectID != "" {
		m["project_id"] = projectID
	}
	if scope != "" {
		m["scope"] = scope
	}
	b, _ := json.Marshal(m)
	return b
}

// RetrieveFilter 描述受支持的过滤键（文档/测试用；服务端实际按 RawMessage 白名单校验）。
type RetrieveFilter struct {
	ProjectID string `json:"project_id"`
	Scope     string `json:"scope"`
}

type HitMeta struct {
	Status       string   `json:"status"`
	SourceType   string   `json:"source_type"`
	Auth         float64  `json:"auth"`         // 服务端便利值（客户端按 source_type 重算）
	AnchorState  string   `json:"anchor_state"` // resolved|drifted|unresolved|unknown
	Scope        string   `json:"scope"`
	ProjectID    string   `json:"project_id"`
	Conflict     bool     `json:"conflict"`                // 参与未消解 conflict 关系
	ConflictWith []string `json:"conflict_with,omitempty"` // 冲突伙伴 entryID（供判"双方是否都在证据集"）
	Alias        bool     `json:"alias"`                   // 是否为某正典的 alias
	CanonicalID  string   `json:"canonical_id,omitempty"`
	Version      int      `json:"version"`
	SourceRef    string   `json:"source_ref"`     // 条目锚点 path#section~block
	Date         string   `json:"date,omitempty"` // 条目时间戳（生效事件日期 YYYY-MM-DD）
	// ---- 多路召回 v1（轴 1）新增 ----
	MatchedBy []string `json:"matched_by,omitempty"` // 认可本 hit 的通道：dense|bm25|entity|title|time
	RRF       float64  `json:"rrf,omitempty"`        // RRF 融合分
	Bm25      float64  `json:"bm25,omitempty"`       // BM25 分数（dense 算出的 sim 仍在 Hit.Sim）
	Qualified bool     `json:"qualified"`            // 过任一路资格门槛（assess 用它替代 min_sim）
}

type Hit struct {
	ChunkID  string   `json:"chunk_id"`
	EntryIDs []string `json:"entry_ids"`
	Text     string   `json:"text"`
	Meta     HitMeta  `json:"meta"`
	Sim      float64  `json:"sim"`
}

type RetrieveResponse struct {
	Hits          []Hit  `json:"hits"`
	Folded        int    `json:"folded,omitempty"`    // 因折叠同源重复而丢弃的 alias 命中数
	PoolSize      int    `json:"pool_size,omitempty"` // 多路融合后、折叠前的候选池大小（轴 1）
	CorrelationID string `json:"correlation_id,omitempty"`
}

// ---- /v1/resolve ----

type ResolveRequest struct {
	SourceRef string `json:"source_ref"`
	Quote     string `json:"quote,omitempty"` // 可选：待校验摘录
}

type ResolveResponse struct {
	Entry *EntryView `json:"entry"`
	Quote string     `json:"quote"`
	State string     `json:"state"` // resolved|drifted|unresolved
}

// ---- /v1/feedback ----

// FeedbackTargetRef accepts a caller hint (ref/entry_id/hash/version) and is
// resolved by the server to an authoritative entry snapshot before append.
type FeedbackTargetRef struct {
	Ref          string `json:"ref"`
	EntryID      string `json:"entry_id,omitempty"`
	ContentHash  string `json:"content_hash,omitempty"`
	EntryVersion int    `json:"entry_version,omitempty"`
	Scope        string `json:"scope,omitempty"`
	ProjectID    string `json:"project_id,omitempty"`
}

// TargetRef is a concise alias for API callers.
type TargetRef = FeedbackTargetRef

// FeedbackRequest incrementally extends the original four-field request.
// Requests containing only TraceID/Type/Content/CorrelationID remain legacy
// audit events and never enter scoped shadow state.
type FeedbackRequest struct {
	TraceID       string `json:"trace_id"`
	Type          string `json:"type"` // up|down|correction|gap|confirm ...
	Content       string `json:"content"`
	CorrelationID string `json:"correlation_id,omitempty"`

	TargetRefs           []FeedbackTargetRef `json:"target_refs,omitempty"`
	EntityID             string              `json:"entity_id,omitempty"`
	FactKey              string              `json:"fact_key,omitempty"`
	FeedbackScope        string              `json:"feedback_scope,omitempty"`
	ExpectedAction       string              `json:"expected_action,omitempty"`
	CorrectionContent    string              `json:"correction_content,omitempty"`
	CorrectionKind       string              `json:"correction_kind,omitempty"`
	Reason               string              `json:"reason,omitempty"`
	IdempotencyKey       string              `json:"idempotency_key,omitempty"`
	ExpectedEntryVersion int                 `json:"expected_entry_version,omitempty"`
	ExpectedStateVersion int64               `json:"expected_state_version,omitempty"`

	// Presence bits let the server distinguish an omitted version precondition
	// from an explicit JSON zero without changing the public field types.
	ExpectedEntryVersionSet bool `json:"-"`
	ExpectedStateVersionSet bool `json:"-"`
}

// UnmarshalJSON records whether optional version preconditions were present.
func (r *FeedbackRequest) UnmarshalJSON(data []byte) error {
	type alias FeedbackRequest
	var decoded alias
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	*r = FeedbackRequest(decoded)
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	_, r.ExpectedEntryVersionSet = raw["expected_entry_version"]
	_, r.ExpectedStateVersionSet = raw["expected_state_version"]
	return nil
}

// FeedbackResponse reports the append result and the deterministic shadow
// projection. AppliedToRuntime is always false in this phase.
type FeedbackResponse struct {
	EventID              string   `json:"event_id"`
	Seq                  int64    `json:"seq"`
	StateVersion         int64    `json:"state_version"`
	StateHash            string   `json:"state_hash,omitempty"`
	DerivedFromSeq       int64    `json:"derived_from_seq,omitempty"`
	Idempotent           bool     `json:"idempotent"`
	Applied              bool     `json:"applied"`
	AppliedToRuntime     bool     `json:"applied_to_runtime"`
	ReasonCodes          []string `json:"reason_codes"`
	CacheEpoch           int64    `json:"cache_epoch,omitempty"`
	InvalidationRequired bool     `json:"invalidation_required,omitempty"`
	ShadowValidated      bool     `json:"shadow_validated,omitempty"`
}

// FeedbackMetric and FeedbackMetrics mirror the pure gate contract at the API
// boundary without making model depend on projection implementation details.
type FeedbackMetric struct {
	Num int `json:"num"`
	Den int `json:"den"`
}

// FeedbackMetrics is one gate-metrics arm.
//
// SchemaVersion is the **explicit contract marker** of the arm: it must be a
// known gate-metrics schema (see feedback.GateMetricsSchemas). Without it the
// arm cannot be told apart from a stale/zero document, and two zero arms
// would compare equal → a false "pass". The exported gate-metrics file carries
// the marker at its top level, so the file content can be posted as-is.
type FeedbackMetrics struct {
	SchemaVersion string         `json:"schema_version,omitempty"`
	Questions     int            `json:"questions"`
	GT            FeedbackMetric `json:"gt"`
	CurrentRecall FeedbackMetric `json:"current_recall"`
	MachineOK     FeedbackMetric `json:"machine_ok"`
	A0            FeedbackMetric `json:"a0"`
	A3            FeedbackMetric `json:"a3"`
	A4            FeedbackMetric `json:"a4"`
	CrossTalk     FeedbackMetric `json:"cross_talk"`
	OutDomain     FeedbackMetric `json:"out_domain"`
	Noise         FeedbackMetric `json:"noise"`
	InPlaceUnused FeedbackMetric `json:"in_place_unused"`
}

// Metric/Metrics are contract-friendly aliases for the API metric types.
type Metric = FeedbackMetric
type Metrics = FeedbackMetrics

type FeedbackRegressionRequest struct {
	Scope          string          `json:"scope"`
	StateVersion   int64           `json:"state_version"`
	Baseline       FeedbackMetrics `json:"baseline"`
	Candidate      FeedbackMetrics `json:"candidate"`
	CoreDiffCount  int             `json:"core_diff_count"`
	Reason         string          `json:"reason,omitempty"`
	IdempotencyKey string          `json:"idempotency_key,omitempty"`
	// SchemaVersion is an optional request-level contract marker applied to
	// both arms. Each arm may carry its own schema_version (that one wins);
	// the request-level marker only exists so a client that keeps the marker
	// outside the arms does not have to duplicate it.
	SchemaVersion string `json:"schema_version,omitempty"`
}

type FeedbackRegressionResponse struct {
	EventID          string   `json:"event_id"`
	Seq              int64    `json:"seq"`
	Scope            string   `json:"scope"`
	Verdict          string   `json:"verdict"`
	Reasons          []string `json:"reasons"`
	StateVersion     int64    `json:"state_version"`
	StateHash        string   `json:"state_hash"`
	ShadowValidated  bool     `json:"shadow_validated"`
	AppliedToRuntime bool     `json:"applied_to_runtime"`
	Idempotent       bool     `json:"idempotent"`
}

type FeedbackRollbackRequest struct {
	Scope                   string `json:"scope"`
	ToVersion               int64  `json:"to_version"`
	Reason                  string `json:"reason,omitempty"`
	IdempotencyKey          string `json:"idempotency_key,omitempty"`
	ExpectedStateVersion    int64  `json:"expected_state_version,omitempty"`
	ExpectedStateVersionSet bool   `json:"-"`
}

// UnmarshalJSON records an explicit zero state-version precondition.
func (r *FeedbackRollbackRequest) UnmarshalJSON(data []byte) error {
	type alias FeedbackRollbackRequest
	var decoded alias
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	*r = FeedbackRollbackRequest(decoded)
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	_, r.ExpectedStateVersionSet = raw["expected_state_version"]
	return nil
}

type FeedbackRollbackResponse struct {
	EventID          string `json:"event_id"`
	Seq              int64  `json:"seq"`
	Scope            string `json:"scope"`
	StateVersion     int64  `json:"state_version"`
	StateHash        string `json:"state_hash"`
	DerivedFromSeq   int64  `json:"derived_from_seq"`
	RollbackTo       int64  `json:"rollback_to"`
	AppliedToRuntime bool   `json:"applied_to_runtime"`
	Idempotent       bool   `json:"idempotent"`
}

// ---- /v1/entries ----

type EntriesRequest struct {
	Op        string     `json:"op"` // get | search | upsert | edit
	ID        string     `json:"id,omitempty"`
	Query     string     `json:"query,omitempty"`
	ProjectID string     `json:"project_id,omitempty"`
	Entry     *EntryView `json:"entry,omitempty"`
}

type EntryView struct {
	ID           string `json:"id"`
	Path         string `json:"path"`
	Section      string `json:"section"`
	BlockIdx     int    `json:"block_idx"`
	Text         string `json:"text"`
	Scope        string `json:"scope"`
	ProjectID    string `json:"project_id"`
	Status       string `json:"status"`
	SourceType   string `json:"source_type"`
	Version      int    `json:"version"`
	SupersedesID string `json:"supersedes_id,omitempty"`
	SourceRef    string `json:"source_ref"`
}

type EntriesResponse struct {
	Entry   *EntryView  `json:"entry,omitempty"`
	Entries []EntryView `json:"entries,omitempty"`
	Version int         `json:"version,omitempty"`
}

// ---- /v1/projects ----

type ProjectView struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Scope string `json:"scope"`
}
