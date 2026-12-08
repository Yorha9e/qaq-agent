// Package gov 实现 Beta 文档治理聚合契约。
//
// 本包只保存治理事实与派生结果，不参与原 credit/benchmark 公式。
// 原始信号（auth/scope/anchor、Git 距离、冲突）与派生分数（trust/fuse）分组保存；
// 没有数据时显式使用 NOT_COVERED，不用 0 或墙钟时间冒充覆盖。
package gov

import (
	"fmt"
	"strings"
)

const (
	// SchemaVersion 是 gov manifest 的契约版本。
	//
	// gov-v2：Trust 组新增**必需的** registration（原始注册字段）——Trust 分只能由
	// 原始注册字段机械重算（见 Manifest.Normalize）。gov-v1 的 manifest 没有这组字段，
	// 加载时会被**显式**降级为 NOT_COVERED 并带 notice（不静默）。
	SchemaVersion = "gov-v2"
	// LegacySchemaVersion 是 gov-v1（无 trust.registration）；仍可加载，但显式降级。
	LegacySchemaVersion = "gov-v1"
	// FreshnessMetricVersion 固定 Git 距离口径，便于复现。
	//
	// git-distance-v1：release_distance = anchor..HEAD 的 tag 数。
	// git-distance-v2：release_distance = 到**最近可达 release tag** 的 commit 间隔
	//                  （只算 release tag；口径 = git rev-list --count older..newer）。
	FreshnessMetricVersion = "git-distance-v2"
	// TrustMappingVersion 固定 internal/signals 映射版本。
	TrustMappingVersion = "signals-v1"

	CoverageCovered    = "COVERED"
	CoverageNotCovered = "NOT_COVERED"

	// TrustBasisStaticAudit 标记「文档级静态审计值」：scope_fit 的对照项取**文档自己的项目**
	// （自我比较 → 恒 1.0），不是查询感知值。
	//
	// 非扫描消费者（直接读 manifest 的下游）**不得**把它当查询级 Trust 先验用——
	// 声明这个 basis 就是为了让它在数据里可见、可被审计。
	TrustBasisStaticAudit = "static-audit"
	// TrustBasisEvidenceRecomputed 标记「按条目事实 + 查询对照项重算」的 Trust。
	TrustBasisEvidenceRecomputed = "evidence-recomputed"
)

// InferManifestScope 从 manifest 的 source_system 推断实验 scope。
// 单一来源保留其标识；多来源显式 mixed；空集合为 unknown，不伪装 local_git。
func InferManifestScope(manifests []Manifest) string {
	if len(manifests) == 0 {
		return "unknown"
	}
	seen := map[string]struct{}{}
	for i := range manifests {
		sourceSystem := strings.ToLower(strings.TrimSpace(manifests[i].SourceSystem))
		if sourceSystem == "" {
			sourceSystem = "unknown"
		}
		seen[sourceSystem] = struct{}{}
	}
	if len(seen) == 1 {
		for sourceSystem := range seen {
			return sourceSystem
		}
	}
	return "mixed"
}

// NormalizeDocPath 归一化文档路径：反斜杠 → 正斜杠 + 去首尾空白。
//
// 这是 gov 与 bench 之间**唯一**的路径归一化入口（bench 的 docPrefix 也复用它）——
// Windows 的 `a\b.md` 与 POSIX 的 `a/b.md` 必须是同一个键，否则 manifest 关联不上。
func NormalizeDocPath(path string) string {
	return strings.TrimSpace(strings.ReplaceAll(path, "\\", "/"))
}

// Liveness 状态。NOT_COVERED=没有数据；UNKNOWN=有数据但证据不足。
const (
	StateNotCovered = "NOT_COVERED"
	StateUnknown    = "UNKNOWN"
	StateCurrent    = "CURRENT"
	StateStable     = "STABLE"
	StateSuspect    = "SUSPECT"
	StateStale      = "STALE"
	StateConflict   = "CONFLICT"
)

// SourceMachine/SourceHuman 区分机器推导与人工确认。
const (
	SourceMachine = "machine"
	SourceHuman   = "human"
)

// Provenance 记录原始事实和派生值的来源。键使用字段名，值使用 adapter/命令/版本。
type Provenance struct {
	Raw     map[string]string `json:"raw,omitempty"`
	Derived map[string]string `json:"derived,omitempty"`
}

// TrustRegistration 是 Trust 的**原始注册字段**（重算输入）。
//
// 上传方只能提供这些原始事实；auth/scope_fit/anchor/trust_score/trust_explanation
// 一律由 Normalize 依据本组机械重算（见 Trust.Computable 与 Manifest.Normalize）。
// 缺这组字段的外部 manifest 一律降级为显式 NOT_COVERED（fail-closed）。
type TrustRegistration struct {
	SourceType   string `json:"source_type"`   // formal|project_doc|meeting|chat（signals 映射输入）
	Alias        bool   `json:"alias"`         // 是否 alias 指针（非正典）
	EntryScope   string `json:"entry_scope"`   // 条目 scope（global|org:x|project:x）
	QueryProject string `json:"query_project"` // 问题所属项目（scope_fit 的对照项）
	AnchorState  string `json:"anchor_state"`  // resolved|drifted|unresolved|unknown
	// QueryProjects 是**多域题**的对照项目集合（gov-v2 可选字段，缺省=空）。
	//
	// 存在时 scope_fit 按「命中任一域即贴合」计算（signals.ScopeFitForProjects）；
	// 缺省时回落到 QueryProject 单项目口径（与 gov-v1/gov-v2 旧文件逐字一致）。
	// 这是「查询感知」的关键：拿文档自己的项目当对照项会让 scope_fit 恒为 1.0。
	QueryProjects []string `json:"query_projects,omitempty"`
}

// QueryProjectList 返回 scope_fit 的对照项目集合（多域优先，单域回落）。
func (r TrustRegistration) QueryProjectList() []string {
	if len(r.QueryProjects) > 0 {
		return r.QueryProjects
	}
	return []string{r.QueryProject}
}

// Complete 报告注册字段是否齐全到可机械重算 Trust。
// source_type 与 entry_scope 缺失时无法映射 auth/scope_fit → 必须 NOT_COVERED。
func (r TrustRegistration) Complete() bool {
	sourceType := strings.TrimSpace(r.SourceType)
	entryScope := strings.TrimSpace(r.EntryScope)
	return sourceType != "" && sourceType != CoverageNotCovered &&
		entryScope != "" && entryScope != CoverageNotCovered
}

// Trust 组：auth/scope_fit/anchor/alias/conflict 是原始映射信号，trust_score 是派生分。
type Trust struct {
	Auth             float64 `json:"auth"`
	ScopeFit         float64 `json:"scope_fit"`
	Anchor           float64 `json:"anchor"`
	Alias            bool    `json:"alias"`
	Conflict         bool    `json:"conflict"`
	Coverage         string  `json:"coverage"`
	TrustScore       float64 `json:"trust_score"`
	TrustExplanation string  `json:"trust_explanation"`
	Source           string  `json:"source"`
	MappingVersion   string  `json:"mapping_version"`
	// TrustBasis 声明这份 Trust 的**计算基准**（防误用）。
	//
	//	TrustBasisStaticAudit        —— 文档级静态审计值：scope_fit 的对照项取**文档自己的项目**
	//	                                （自我比较 → 恒 1.0），不是查询感知值。
	//	                                非扫描消费者（如直接读 manifest 的下游）不得把它当查询级先验。
	//	TrustBasisEvidenceRecomputed —— 按**条目事实 + 查询对照项**重算的值（扫描/管道口径）。
	TrustBasis string `json:"trust_basis"`
	// Registration 是重算所需的原始注册字段；缺失 → Normalize 置 NOT_COVERED。
	Registration TrustRegistration `json:"registration"`
}

// Computable 只有显式 COVERED 或旧版缺省 coverage 的非零分量才可计算。
// 缺省 coverage 兼容已有调用方；NewManifest 会显式写 NOT_COVERED。
func (t Trust) Computable() bool {
	if t.Coverage != "" {
		return t.Coverage == CoverageCovered
	}
	return t.Auth != 0 || t.ScopeFit != 0 || t.Anchor != 0 || t.TrustScore != 0 || t.TrustExplanation != ""
}

// Freshness 组：距离均为 Git 原始计算值；nil 表示未覆盖，coverage 必须显式说明。
type Freshness struct {
	AnchorCommit       string `json:"anchor_commit"`
	HeadCommit         string `json:"head_commit"`
	CommitDistance     *int   `json:"commit_distance"`
	ChangedLOCDistance *int   `json:"changed_loc_distance"`
	ReleaseDistance    *int   `json:"release_distance"`
	WallTimeDistance   *int64 `json:"wall_time_distance"` // 秒；仅作原始距离，不用于伪装覆盖
	FreshnessCoverage  string `json:"freshness_coverage"`
	MetricVersion      string `json:"metric_version"`
}

// Liveness 组：state 是当前有效状态，machine_state 保留机器推导，human_label 单独保存。
type Liveness struct {
	State             string   `json:"state"`
	MachineState      string   `json:"machine_state,omitempty"`
	Confidence        float64  `json:"confidence"`
	Source            string   `json:"source"`
	EvidenceRefs      []string `json:"evidence_refs"`
	HumanLabel        string   `json:"human_label,omitempty"`
	LabeledBy         string   `json:"labeled_by,omitempty"`
	LabeledAt         string   `json:"labeled_at,omitempty"`
	ValidatedAtCommit string   `json:"validated_at_commit,omitempty"`
	SupersededBy      string   `json:"superseded_by,omitempty"`
}

// Fuse 组（WP7）：V0 只启用 base_sim + lambda*trust_prior，其余修正项保持 0。
type Fuse struct {
	BaseSim        float64 `json:"base_sim"`
	TrustPrior     float64 `json:"trust_prior"`
	TrustWeight    float64 `json:"trust_weight"`
	FreshnessDelta float64 `json:"freshness_delta"`
	LivenessDelta  float64 `json:"liveness_delta"`
	RelationBoost  float64 `json:"relation_boost"`
	FinalScore     float64 `json:"final_score"`
	Eligible       bool    `json:"eligible"`
	DropReason     string  `json:"drop_reason,omitempty"`
}

// Manifest 是 gov-v1 的最小文档治理记录。Fuse 为可选，shadow 阶段不写。
type Manifest struct {
	SchemaVersion string `json:"schema_version"`
	ProjectID     string `json:"project_id"`
	SourceSystem  string `json:"source_system"`
	Repo          string `json:"repo"`
	DocID         string `json:"doc_id"`
	DocPath       string `json:"doc_path"`
	DocVersion    string `json:"doc_version"`
	AnchorCommit  string `json:"anchor_commit"`
	HeadCommit    string `json:"head_commit"`
	Owner         string `json:"owner"`
	SourceType    string `json:"source_type"`

	Trust      Trust      `json:"trust"`
	Freshness  Freshness  `json:"freshness"`
	Liveness   Liveness   `json:"liveness"`
	Fuse       *Fuse      `json:"fuse,omitempty"`
	Provenance Provenance `json:"provenance"`
	// Notices 记录加载/归一化时的显式提示（如旧 schema 降级）；不静默。
	Notices []string `json:"notices,omitempty"`
}

// NewManifest 创建带版本与显式未覆盖默认值的 manifest。
func NewManifest(projectID, sourceSystem, repo, docPath string) Manifest {
	return Manifest{
		SchemaVersion: SchemaVersion,
		ProjectID:     projectID,
		SourceSystem:  sourceSystem,
		Repo:          repo,
		DocID:         docPath,
		DocPath:       docPath,
		DocVersion:    CoverageNotCovered,
		AnchorCommit:  CoverageNotCovered,
		HeadCommit:    CoverageNotCovered,
		Owner:         CoverageNotCovered,
		SourceType:    CoverageNotCovered,
		Trust:         Trust{Coverage: CoverageNotCovered, Source: "signals", MappingVersion: TrustMappingVersion},
		Freshness: Freshness{
			AnchorCommit: CoverageNotCovered, HeadCommit: CoverageNotCovered,
			FreshnessCoverage: CoverageNotCovered,
			MetricVersion:     FreshnessMetricVersion,
		},
		Liveness: Liveness{State: StateNotCovered, MachineState: StateNotCovered, Source: SourceMachine, EvidenceRefs: []string{}},
		Provenance: Provenance{
			Raw:     map[string]string{},
			Derived: map[string]string{},
		},
	}
}

// addNotice 追加一条显式提示（去重）。
func (m *Manifest) addNotice(msg string) {
	for _, n := range m.Notices {
		if n == msg {
			return
		}
	}
	m.Notices = append(m.Notices, msg)
}

// Normalize 补齐版本/来源并重算 Trust 派生分；上传方自报的 trust_score 不被信任。
func (m *Manifest) Normalize() error {
	if m == nil {
		return fmt.Errorf("gov: nil manifest")
	}
	if m.SchemaVersion == "" {
		m.SchemaVersion = SchemaVersion
	}
	legacy := false
	switch m.SchemaVersion {
	case SchemaVersion:
	case LegacySchemaVersion:
		// 旧 schema 没有 trust.registration → 无法机械重算 Trust。
		// **显式**降级（不是静默）：写入 notice，并把 Trust 置为 NOT_COVERED。
		legacy = true
		m.addNotice("legacy " + LegacySchemaVersion + " manifest：缺 trust.registration，" +
			"Trust 无法机械重算 → 显式降级为 NOT_COVERED；请用当前代码重新 collect 升级到 " + SchemaVersion)
	default:
		return fmt.Errorf("gov: unsupported schema_version %q", m.SchemaVersion)
	}
	m.DocPath = NormalizeDocPath(m.DocPath)
	if m.DocPath == "" {
		return fmt.Errorf("gov: doc_path required")
	}
	if m.DocID == "" {
		m.DocID = m.DocPath
	}
	if m.ProjectID == "" {
		return fmt.Errorf("gov: project_id required")
	}
	if m.SourceSystem == "" {
		m.SourceSystem = "local_git"
	}
	if m.Owner == "" {
		m.Owner = CoverageNotCovered
	}
	if m.SourceType == "" {
		m.SourceType = CoverageNotCovered
	}
	if m.DocVersion == "" {
		m.DocVersion = CoverageNotCovered
	}
	if m.AnchorCommit == "" {
		m.AnchorCommit = CoverageNotCovered
	}
	if m.HeadCommit == "" {
		m.HeadCommit = CoverageNotCovered
	}
	if m.Trust.Source == "" {
		m.Trust.Source = "signals"
	}
	if m.Trust.MappingVersion == "" {
		m.Trust.MappingVersion = TrustMappingVersion
	}
	if m.Trust.Coverage != "" && m.Trust.Coverage != CoverageCovered && m.Trust.Coverage != CoverageNotCovered {
		return fmt.Errorf("gov: invalid trust coverage %q", m.Trust.Coverage)
	}
	// 上传方自报的 trust_score / trust_explanation 一律不被信任：
	// 只有登记了原始注册字段（source_type/entry_scope/...）才能机械重算，
	// 否则显式降级为 NOT_COVERED（fail-closed，不采信上传方的 auth/scope/anchor）。
	if m.Trust.Registration.Complete() {
		auth, scope, anchor, explain := RecomputeTrust(m.Trust.Registration, m.Trust.Conflict)
		m.Trust.Auth, m.Trust.ScopeFit, m.Trust.Anchor = auth, scope, anchor
		m.Trust.Alias = m.Trust.Registration.Alias
		m.Trust.Coverage = CoverageCovered
		m.Trust.TrustScore = TrustScore(auth, scope, anchor)
		m.Trust.TrustExplanation = explain
		// manifest 里的 Trust 永远是**文档级静态审计值**（scope_fit 对照文档自己的项目）。
		// 显式登记 basis，避免非扫描消费者把它当查询级先验用。
		m.Trust.TrustBasis = TrustBasisStaticAudit
	} else {
		m.Trust.Coverage = CoverageNotCovered
		m.Trust.Auth, m.Trust.ScopeFit, m.Trust.Anchor = 0, 0, 0
		m.Trust.TrustScore = 0
		m.Trust.TrustExplanation = CoverageNotCovered
		m.Trust.TrustBasis = TrustBasisStaticAudit
		if !legacy {
			m.addNotice("trust.registration 缺失：Trust 无法从原始注册字段机械重算 → 显式降级为 NOT_COVERED")
		}
	}
	for name, v := range map[string]float64{"auth": m.Trust.Auth, "scope_fit": m.Trust.ScopeFit, "anchor": m.Trust.Anchor} {
		if v < 0 || v > 1 || v != v {
			return fmt.Errorf("gov: trust %s out of range", name)
		}
	}
	// trust_score 必须在 [0,1]（越界会让 trust_prior=2*trust-1 突破先验上界）。
	if m.Trust.TrustScore < 0 || m.Trust.TrustScore > 1 || m.Trust.TrustScore != m.Trust.TrustScore {
		return fmt.Errorf("gov: trust_score out of range: %v", m.Trust.TrustScore)
	}
	if m.Freshness.AnchorCommit == "" {
		m.Freshness.AnchorCommit = CoverageNotCovered
	}
	if m.Freshness.HeadCommit == "" {
		m.Freshness.HeadCommit = CoverageNotCovered
	}
	if m.Freshness.MetricVersion == "" {
		m.Freshness.MetricVersion = FreshnessMetricVersion
	}
	if m.Freshness.FreshnessCoverage == "" {
		if m.Freshness.CommitDistance != nil {
			m.Freshness.FreshnessCoverage = CoverageCovered
		} else {
			m.Freshness.FreshnessCoverage = CoverageNotCovered
		}
	}
	if m.Freshness.FreshnessCoverage != CoverageCovered && m.Freshness.FreshnessCoverage != CoverageNotCovered {
		return fmt.Errorf("gov: invalid freshness_coverage %q", m.Freshness.FreshnessCoverage)
	}
	if m.Liveness.State == "" {
		if m.Freshness.FreshnessCoverage == CoverageCovered {
			m.Liveness.State = StateUnknown
		} else {
			m.Liveness.State = StateNotCovered
		}
	}
	if m.Liveness.MachineState == "" {
		m.Liveness.MachineState = m.Liveness.State
	}
	if m.Liveness.Source == "" {
		m.Liveness.Source = SourceMachine
	}
	if m.Liveness.EvidenceRefs == nil {
		m.Liveness.EvidenceRefs = []string{}
	}
	if err := ValidateLiveness(m.Liveness); err != nil {
		return err
	}
	if m.Provenance.Raw == nil {
		m.Provenance.Raw = map[string]string{}
	}
	if m.Provenance.Derived == nil {
		m.Provenance.Derived = map[string]string{}
	}
	if m.Provenance.Raw["schema_version"] == "" {
		m.Provenance.Raw["schema_version"] = m.SchemaVersion
	}
	if m.Provenance.Raw["source_system"] == "" {
		m.Provenance.Raw["source_system"] = m.SourceSystem
	}
	return nil
}
