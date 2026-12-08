# QAQ Agent · 最小闭环公开版

> 面向知识密集型、多项目并行团队的文档治理问答 Agent Harness。  
> 当前仓库公开的是 **旧架构最小闭环版本**，用于验证“接入 → 检索 → 治理 → 回答 → 引用 → 反馈 → 回归”的完整链路。

## 项目状态

- 当前公开：Go 最小闭环、Docker/Compose、飞书 Demo、MCP Plugin 适配代码、示例语料与测试。
- 已完成但暂未公开：205 题最终回归、多 Profile Benchmark、新架构 `qaq-arch` 内部演示门与完整交付资产。
- 完整架构升级将在复赛结果后决定是否公开；本仓库当前作为可运行占位版与项目展示入口。

## 核心能力

- 五路召回：实体/标识符、标题、时间、BM25、dense vector + RRF。
- credit 治理重排：来源、范围、锚点、冲突、时效等信号参与终排。
- 项目域隔离：服务端 Filter 硬执行，避免跨项目串扰。
- SourceRef：`path#section~block_idx` 确定性引用与回查。
- 冲突/无证据处理：双面呈现、升级确认、fail-closed。
- 反馈闭环：feedback → 状态变更 → regression → rollback → replay。
- 飞书 Bot 与 MCP Plugin：真实入口与 Harness 工具适配。
- 可复现评测：205 题 canonical 题集、Go benchmark runner 与 trace。

## 架构

```text
文档/语料
  → adapter / seed
  → SQLite（entries / chunks / vectors / relations / events）
  → 五路召回 + RRF
  → credit / 治理信号 / 冲突槽位
  → 证据包 + SourceRef
  → Harness / LLM
  → 引用回验 / trace / 反馈
  → regression / rollback / replay
```

服务端负责知识存储、索引、召回、治理与权限；Harness 负责 LLM 调用、工具循环和答案生成。详细架构与后续演进见 [`ROADMAP.md`](ROADMAP.md)。

## 快速开始

前置条件：

- Go 1.26+
- Docker Engine / Docker Desktop + Docker Compose v2
- OpenAI 兼容 LLM 端点
- OpenAI 兼容 embedding 端点（默认示例为 Ollama `bge-m3`）

### 方式一：Docker / Compose

```bash
cd deploy/demo
cp .env.example .env
./scripts/verify.sh
```

### 方式二：本地 Go

```bash
cp config.example.toml config.toml
# 修改 config.toml 中的 LLM / embedding 端点

go build ./...
go test ./...

go run ./cmd/qaqd -config config.toml -seed demo-corpus -addr 127.0.0.1:8096
```

另开终端：

```bash
go run ./cmd/qaq ask \
  -config config.toml \
  -server http://127.0.0.1:8096 \
  -token replace-me \
  -project proj-alpha \
  -q "proj-alpha 的构建命令是什么"
```

## 目录

```text
.
├── cmd/                 # qaqd / qaq / qaq-bench / qaq-feishu 等入口
├── internal/            # store / recall / vector / credit / pipeline / anchor / events ...
├── deploy/demo/         # Dockerfile / Compose / verify 脚本
├── demo-corpus/         # 虚构演示语料
├── prompts/             # prompt 规范
├── config.example.toml  # 公开示例配置
├── smoke-questions.jsonl
├── go.mod
├── go.sum
├── README.md
└── ROADMAP.md
```

## 配置与安全

- `config.example.toml` 只包含占位符，不包含真实密钥、内部路径或客户数据。
- 敏感项通过环境变量注入，例如 `QAQ_LLM_API_KEY`、`QAQ_EMBED_API_KEY`。
- 默认 token 仅用于本地 Demo，请勿在生产环境复用。
- 当前向量索引为 SQLite + 内存 flat 余弦，适合最小闭环；生产规模需要替换为专用向量存储。

## 验证

```bash
go build ./...
go vet ./...
go test ./...
gofmt -l .
```

最小 smoke：

```bash
./scripts/verify.sh
```

## 边界

- 当前为最小闭环版本，不是生产就绪系统。
- 演示语料全部为虚构/synthetic，不代表真实企业效果。
- 完整 Benchmark 结果、新架构生产加固、真实容量与成本数据暂未公开。
- 相关负结果与未实现项会在公开文档中如实标注，不把设计写成已实现。

## 赛事

字节「新生意创造者 AI 挑战赛」05 号：为知识密集型、多项目并行团队构建知识问答 Agent Harness。
