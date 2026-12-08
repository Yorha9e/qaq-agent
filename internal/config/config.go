// Package config 加载 config.toml（唯一配置入口），敏感项支持环境变量覆盖。
// 约定：所有模型通道都是 OpenAI 兼容面，换通道只改配置文件，代码不动。
package config

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"github.com/BurntSushi/toml"
	"github.com/Yorha9e/qaq-agent/internal/prompt"
	"github.com/Yorha9e/qaq-agent/internal/signals"
)

// Config 是整份配置的根。
type Config struct {
	LLM       LLMConfig       `toml:"llm"`
	Embedding EmbedConfig     `toml:"embedding"`
	Prompt    PromptConfig    `toml:"prompt"`
	Retrieval RetrievalConfig `toml:"retrieval"`
	Recall    RecallConfig    `toml:"recall"`
	Credit    CreditConfig    `toml:"credit"`
	Beta      BetaConfig      `toml:"beta"`
	Shadow    ShadowConfig    `toml:"shadow"`
	Bench     BenchConfig     `toml:"bench"`
	Storage   StorageConfig   `toml:"storage"`
	Server    ServerConfig    `toml:"server"`
	Feishu    FeishuConfig    `toml:"feishu"`
}

// ShadowConfig controls observation only. Its zero value is disabled and must
// never change retrieval, ranking, prompting, credit, or the online action.
type ShadowConfig struct {
	Enable bool `toml:"enable"`
}

const (
	DefaultLLMMaxTokens       = 131072
	DefaultLLMContextWindow   = 1000000
	DefaultLLMReasoningEffort = "max"
)

// LLMConfig 是所有模型调用的唯一参数入口；Planner、Generator 与 Judge 均从同一份配置派生。
type LLMConfig struct {
	BaseURL         string  `toml:"base_url"`
	Model           string  `toml:"model"`
	APIKey          string  `toml:"api_key"`
	MaxTokens       int     `toml:"max_tokens"` // OpenAI 兼容 wire 字段/旧配置别名。
	MaxOutputTokens int     `toml:"max_output_tokens"`
	ReasoningEffort string  `toml:"reasoning_effort"`
	ContextWindow   int     `toml:"context_window"`
	Temperature     float64 `toml:"temperature"`
	// Stream 启用 OpenAI 兼容 SSE；默认 false，保持既有非流式行为。
	Stream bool `toml:"stream"`
}

func (c *LLMConfig) applyDefaults() {
	if c.MaxTokens <= 0 {
		c.MaxTokens = DefaultLLMMaxTokens
	}
	if c.MaxOutputTokens <= 0 {
		c.MaxOutputTokens = c.MaxTokens
	}
	if strings.TrimSpace(c.ReasoningEffort) == "" {
		c.ReasoningEffort = DefaultLLMReasoningEffort
	}
	if c.ContextWindow <= 0 {
		c.ContextWindow = DefaultLLMContextWindow
	}
}

// EffectiveMaxTokens 返回实际发送到 OpenAI 兼容 wire 的 max_tokens。
// max_output_tokens 是首选配置名；旧 max_tokens 仅作兼容别名。
func (c LLMConfig) EffectiveMaxTokens() int {
	if c.MaxOutputTokens > 0 {
		return c.MaxOutputTokens
	}
	if c.MaxTokens > 0 {
		return c.MaxTokens
	}
	return DefaultLLMMaxTokens
}

type EmbedConfig struct {
	BaseURL   string `toml:"base_url"`
	Model     string `toml:"model"`
	Dimension int    `toml:"dimension"`
	APIKey    string `toml:"api_key"`
}

// PromptConfig 选择 P2 生成 prompt 版本、证据顺序与 L4 呈现结构。
// 缺省 gen-v2 + fuse_desc + baseline；其余显式值仅用于实验候选。
type PromptConfig struct {
	GenVersion    string `toml:"gen_version"`
	EvidenceOrder string `toml:"evidence_order"`
	L4Format      string `toml:"l4_format"`
}

type RetrievalConfig struct {
	TopK          int     `toml:"top_k"`
	ContextBudget int     `toml:"context_budget"`
	MinSim        float64 `toml:"min_sim"` // 相关性门槛：低于则非「合格证据」（零合格→A4）
}

// BenchConfig 是 **benchmark runner 专用**配置（不影响生产管道与 qaqd 服务端）。
//
// 放在独立段而不是 [retrieval]，是为了避免「改了它就等于改了线上检索」的误解：
// 下列键各自只有一个消费者，缺省值也不同。
type BenchConfig struct {
	// QualificationMode 决定 **internal/bench 的 runner** 用哪种资格门（legacy|beta）。
	//
	//	legacy —— raw `sim >= min_sim`；旧归档（bench-results/full-*.jsonl）的冻结口径，
	//	          缺省值，保证旧结果逐字可复现（§8 兼容决策：冻结面优先）。
	//	beta   —— 服务端逐路资格（matched_by/qualified）；与生产管道同口径。
	//
	// 注意：**生产管道（internal/pipeline）固定用 beta 语义**（那是线上既有口径，
	// 改动会改变真实答案），本键对生产管道无效。
	QualificationMode string `toml:"qualification_mode"`
	// GovProbeQualificationMode 决定 **gov 探针**（λ 扫描 / 资格门对照）的候选池口径。
	//
	//	beta   —— 服务端逐路资格；与生产管道同口径，探针要模拟线上行为，缺省值。
	//	legacy —— 冻结口径，用于与归档做对照。
	//
	// 与 QualificationMode 分开是因为消费者与缺省值都不同（冻结 vs 模拟线上）。
	GovProbeQualificationMode string `toml:"gov_probe_qualification_mode"`
	// JudgeV3EvidenceCharLimit 仅限制 judge-v3 user prompt 中的证据文本字符数；
	// 0/缺省由 internal/bench 使用 48000。截断会在逐题结果与汇总中显式披露。
	JudgeV3EvidenceCharLimit int `toml:"judge_v3_evidence_char_limit"`
}

// RecallConfig 是多路召回 v1（轴 1：五路召回 + RRF）的可调参数（契约 §6）。
// 逐路开关 + 融合/门槛。开关用 *bool：nil（缺段/缺键）→ 兜底为 true（缺段全开），
// 显式 false 才关（消融）；数值字段在 applyDefaults 兜底。
type RecallConfig struct {
	Dense             *bool   `toml:"dense"`               // ⑤密集向量路（false 仅消融，默认开）
	Bm25              *bool   `toml:"bm25"`                // ④BM25 路
	Entity            *bool   `toml:"entity"`              // ①实体/标识符路
	Title             *bool   `toml:"title"`               // ②标题路
	Time              *bool   `toml:"time"`                // ③时间路
	PerChannelK       int     `toml:"per_channel_k"`       // 每路返回的有序 chunkID 上限
	Bm25K             int     `toml:"bm25_k"`              // BM25 路专用深度（0=用 per_channel_k；WP1 分通道深度）
	RRFK              int     `toml:"rrf_k"`               // RRF 归并常数
	PoolCap           int     `toml:"pool_cap"`            // 融合后候选池上限
	Bm25Theta         float64 `toml:"bm25_theta"`          // BM25 合格门槛：>0 只用分数门槛；<=0 只用排名门槛（二者互斥）
	Bm25QualifiedRank int     `toml:"bm25_qualified_rank"` // bm25 合格排名门槛（默认 5）
}

// boolOr 解引用 *bool：nil 取默认值 def。
func boolOr(p *bool, def bool) bool {
	if p == nil {
		return def
	}
	return *p
}

// Resolved 把 RecallConfig 解析为确定值（nil→true 全开；数值兜底契约 §6 默认）。
func (r RecallConfig) Resolved() (dense, bm25, entity, title, time bool, perChannelK, rrfK, poolCap, bm25QualRank int, bm25Theta float64) {
	dense = boolOr(r.Dense, true)
	bm25 = boolOr(r.Bm25, true)
	entity = boolOr(r.Entity, true)
	title = boolOr(r.Title, true)
	time = boolOr(r.Time, true)
	perChannelK, rrfK, poolCap, bm25QualRank, bm25Theta = 20, 60, 40, 5, 0.0
	if r.PerChannelK > 0 {
		perChannelK = r.PerChannelK
	}
	if r.RRFK > 0 {
		rrfK = r.RRFK
	}
	if r.PoolCap > 0 {
		poolCap = r.PoolCap
	}
	if r.Bm25QualifiedRank > 0 {
		bm25QualRank = r.Bm25QualifiedRank
	}
	bm25Theta = r.Bm25Theta
	return
}

const (
	CreditSelectionFuseDesc        = "fuse_desc"
	CreditSelectionDocumentDiverse = "document_diverse"
)

// CreditConfig 聚合信用系统全部可调参数（公式系数逐字对应 BUILD-CONTRACT §5）。
type CreditConfig struct {
	SupplementRounds int                `toml:"supplement_rounds"`
	ContextBudget    int                `toml:"context_budget"`
	Selection        string             `toml:"selection"`
	Weights          WeightConfig       `toml:"weights"`
	Penalty          PenaltyConfig      `toml:"penalty"`
	Fusion           FusionConfig       `toml:"fusion"`
	Bands            BandConfig         `toml:"bands"`
	Attribution      AttributionConfig  `toml:"attribution"`
	Answer           AnswerWeightConfig `toml:"answer"`
}

type WeightConfig struct {
	Fresh  float64 `toml:"fresh"`
	Auth   float64 `toml:"auth"`
	Scope  float64 `toml:"scope"`
	Anchor float64 `toml:"anchor"`
}

type PenaltyConfig struct {
	Conflict       float64 `toml:"conflict"`
	AnswerConflict float64 `toml:"answer_conflict"`
}

type FusionConfig struct {
	AlphaSim   float64 `toml:"alpha_sim"`
	BetaCredit float64 `toml:"beta_credit"`
}

type BandConfig struct {
	Answer  float64 `toml:"answer"`
	Caveat  float64 `toml:"caveat"`
	Clarify float64 `toml:"clarify"`
}

type AttributionConfig struct {
	InferenceMin float64 `toml:"inference_min"`
}

type AnswerWeightConfig struct {
	WMax   float64 `toml:"w_max"`
	WMean  float64 `toml:"w_mean"`
	WCount float64 `toml:"w_count"`
}

// BetaConfig 是治理聚合实验开关。默认关闭，绝不影响原 benchmark/检索/答案行为。
type BetaConfig struct {
	Enable        bool   `toml:"enable"`
	Namespace     string `toml:"namespace"`
	FuseV0        bool   `toml:"fuse_v0"`
	RepoPath      string `toml:"repo_path"`
	SchemaVersion string `toml:"schema_version"`
	// FeedbackShadow defaults false. When enabled, feedback is projected into
	// an auditable shadow only; retrieval/runtime behavior remains frozen.
	FeedbackShadow bool `toml:"feedback_shadow"`
}

type StorageConfig struct {
	SQLitePath string `toml:"sqlite_path"`
	TraceDir   string `toml:"trace_dir"`
	// SnapshotTTLMinutes 本地快照有效期（分钟）：超期不再用于降级作答。
	SnapshotTTLMinutes int `toml:"snapshot_ttl_minutes"`
}

type ServerConfig struct {
	Addr   string        `toml:"addr"`
	Tokens []TokenConfig `toml:"tokens"`
}

// TokenConfig 单条 Bearer token → claims 映射。
type TokenConfig struct {
	Token    string   `toml:"token"`
	Identity string   `toml:"identity"`
	Projects []string `toml:"projects"`
	Orgs     []string `toml:"orgs"`
	// Global 显式允许写 global 层（默认否）：全局基座写入必须显式授权。
	Global bool `toml:"global"`
}

type FeishuConfig struct {
	Mode string `toml:"mode"`
}

// Load 从路径读取 TOML 并应用环境变量覆盖。
func Load(path string) (*Config, error) {
	var c Config
	md, err := toml.DecodeFile(path, &c)
	if err != nil {
		return nil, fmt.Errorf("config: decode %s: %w", path, err)
	}
	if md.IsDefined("prompt", "gen_version") && c.Prompt.GenVersion == "" {
		return nil, fmt.Errorf("config: [prompt] gen_version 仅允许 %s|%s|%s，得空字符串", prompt.VersionGen, prompt.VersionGenV3, prompt.VersionGenV4)
	}
	c.applyEnv()
	c.applyDefaults()
	if err := c.validate(); err != nil {
		return nil, err
	}
	return &c, nil
}

func (c *Config) applyEnv() {
	// 敏感项环境变量覆盖（空则保留文件值）。
	if v := os.Getenv("QAQ_LLM_API_KEY"); v != "" {
		c.LLM.APIKey = v
	}
	if v := os.Getenv("QAQ_EMBED_API_KEY"); v != "" {
		c.Embedding.APIKey = v
	}
	// 服务端 token 亦可整体由环境变量 JSON 注入（演示默认走文件表）。
	if v := os.Getenv("QAQ_SERVER_TOKENS_JSON"); v != "" {
		if toks, err := parseTokensJSON(v); err == nil && len(toks) > 0 {
			c.Server.Tokens = toks
		}
	}
}

func (c *Config) applyDefaults() {
	c.LLM.applyDefaults()
	if c.Prompt.GenVersion == "" {
		c.Prompt.GenVersion = prompt.VersionGen
	}
	if c.Prompt.EvidenceOrder == "" {
		c.Prompt.EvidenceOrder = prompt.EvidenceOrderFuseDesc
	}
	if c.Prompt.L4Format == "" {
		c.Prompt.L4Format = prompt.L4FormatBaseline
	}
	if c.Beta.Namespace == "" {
		c.Beta.Namespace = "project:beta-gov"
	}
	if c.Beta.SchemaVersion == "" {
		c.Beta.SchemaVersion = "gov-v2"
	}
	if c.Retrieval.TopK <= 0 {
		c.Retrieval.TopK = 20
	}
	if c.Retrieval.ContextBudget <= 0 {
		c.Retrieval.ContextBudget = c.Credit.ContextBudget
	}
	if c.Retrieval.MinSim <= 0 {
		c.Retrieval.MinSim = 0.55 // 相关性门槛默认：bge-m3 下无关题 top sim≈0.5，相关题≈0.7+
	}
	// [bench] 两个资格门各有消费者与缺省值（冻结 vs 模拟线上），不要混用。
	if strings.TrimSpace(c.Bench.QualificationMode) == "" {
		c.Bench.QualificationMode = "legacy" // bench runner：冻结归档口径
	}
	if strings.TrimSpace(c.Bench.GovProbeQualificationMode) == "" {
		c.Bench.GovProbeQualificationMode = "beta" // gov 探针：与生产管道同口径
	}
	if c.Credit.ContextBudget <= 0 {
		c.Credit.ContextBudget = 6
	}
	if c.Credit.Selection == "" {
		c.Credit.Selection = CreditSelectionFuseDesc
	}
	if c.Server.Addr == "" {
		c.Server.Addr = "127.0.0.1:8080"
	}
	if c.Storage.SQLitePath == "" {
		c.Storage.SQLitePath = "qaq.db"
	}
	if c.Storage.TraceDir == "" {
		c.Storage.TraceDir = "traces"
	}
	if c.Storage.SnapshotTTLMinutes <= 0 {
		c.Storage.SnapshotTTLMinutes = 30
	}
}

func (c *Config) validate() error {
	if c.Prompt.GenVersion != prompt.VersionGen && c.Prompt.GenVersion != prompt.VersionGenV3 && c.Prompt.GenVersion != prompt.VersionGenV4 {
		return fmt.Errorf("config: [prompt] gen_version 仅允许 %s|%s|%s，得 %q", prompt.VersionGen, prompt.VersionGenV3, prompt.VersionGenV4, c.Prompt.GenVersion)
	}
	if !prompt.ValidEvidenceOrder(c.Prompt.EvidenceOrder) {
		return fmt.Errorf("config: [prompt] evidence_order 仅允许 %s|%s|%s，得 %q", prompt.EvidenceOrderFuseDesc, prompt.EvidenceOrderStatusGrouped, prompt.EvidenceOrderDomainGrouped, c.Prompt.EvidenceOrder)
	}
	if !prompt.ValidL4Format(c.Prompt.L4Format) {
		return fmt.Errorf("config: [prompt] l4_format 仅允许 %s|%s|%s，得 %q", prompt.L4FormatBaseline, prompt.L4FormatMetaHeader, prompt.L4FormatMetaRole, c.Prompt.L4Format)
	}
	if c.Credit.Selection != CreditSelectionFuseDesc && c.Credit.Selection != CreditSelectionDocumentDiverse {
		return fmt.Errorf("config: [credit] selection 仅允许 %s|%s，得 %q", CreditSelectionFuseDesc, CreditSelectionDocumentDiverse, c.Credit.Selection)
	}
	if c.LLM.BaseURL == "" || c.LLM.Model == "" {
		return fmt.Errorf("config: [llm] base_url/model 必填")
	}
	if c.LLM.MaxTokens <= 0 {
		return fmt.Errorf("config: [llm] max_tokens 必须 > 0")
	}
	if c.LLM.MaxOutputTokens <= 0 {
		return fmt.Errorf("config: [llm] max_output_tokens 必须 > 0")
	}
	if c.LLM.ContextWindow <= 0 {
		return fmt.Errorf("config: [llm] context_window 必须 > 0")
	}
	if strings.TrimSpace(c.LLM.ReasoningEffort) == "" {
		return fmt.Errorf("config: [llm] reasoning_effort 非空")
	}
	if c.Embedding.BaseURL == "" || c.Embedding.Model == "" {
		return fmt.Errorf("config: [embedding] base_url/model 必填")
	}
	if c.Embedding.Dimension <= 0 {
		return fmt.Errorf("config: [embedding] dimension 必填")
	}
	if c.Beta.SchemaVersion != "gov-v2" {
		return fmt.Errorf("config: [beta] schema_version 须为 gov-v2（gov-v1 缺 trust.registration，会被显式降级为 NOT_COVERED）")
	}
	if _, err := signals.ParseQualMode(c.Bench.QualificationMode); err != nil {
		return fmt.Errorf("config: [bench] qualification_mode 非法: %w", err)
	}
	if _, err := signals.ParseQualMode(c.Bench.GovProbeQualificationMode); err != nil {
		return fmt.Errorf("config: [bench] gov_probe_qualification_mode 非法: %w", err)
	}
	if c.Beta.FuseV0 && !c.Beta.Enable {
		return fmt.Errorf("config: [beta] fuse_v0=true 要求 enable=true")
	}
	if (c.Beta.Enable || c.Beta.FuseV0) && !strings.HasPrefix(c.Beta.Namespace, "project:beta-") {
		return fmt.Errorf("config: [beta] namespace 须使用 project:beta-* 前缀")
	}
	return nil
}

// parseTokensJSON 解析 QAQ_SERVER_TOKENS_JSON（[]TokenConfig 的 JSON 形式）用于覆盖文件 token 表。
func parseTokensJSON(s string) ([]TokenConfig, error) {
	var toks []TokenConfig
	if err := json.Unmarshal([]byte(s), &toks); err != nil {
		return nil, err
	}
	return toks, nil
}
