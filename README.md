# QAQ Agent

QAQ Agent 是一个面向知识密集型、多项目并行团队的文档治理问答 Harness。它在检索、生成和引用之外增加项目隔离、来源可信度、时效、冲突与反馈回归能力，使问答结果可解释、可回查、可审计。

本仓库包含 Go 最小闭环实现：文档接入、五路召回、credit 重排、SourceRef 引用、飞书 Demo、Benchmark Runner 与 trace。

## 架构

```text
Markdown / TXT / Structured
          │
          ▼
     adapter / seed
          │
          ▼
 SQLite：entries / chunks / vectors / relations / events
          │
          ▼
 实体 / 标题 / 时间 / BM25 / Dense Vector
          │
          ▼
       RRF 候选池
          │
          ▼
 credit / Trust / Freshness / Liveness / Conflict
          │
          ▼
   证据包 + SourceRef
          │
          ▼
 CLI / 飞书 Bot / Harness
          │
          ▼
 回答 / 引用回验 / trace / 反馈
          │
          ▼
 regression / rollback / replay
```

服务端 `qaqd` 负责知识存储、索引、召回、治理与权限；客户端负责 LLM 调用、工具循环和答案生成。查询期 embedding 与索引期使用同一模型，保证向量空间一致。

## 核心模块

| 模块 | 说明 |
|---|---|
| `internal/adapter` | Markdown、文本/会议纪要、结构化文档接入 |
| `internal/store` | SQLite 表、迁移、条目/chunk/向量/关系/事件存储 |
| `internal/recall` | 实体、标题、时间、BM25 四路词法召回与 RRF |
| `internal/vector` | flat 向量索引、余弦相似度、Filter 预过滤 |
| `internal/credit` | credit/fuse/触发表与终排策略 |
| `internal/anchor` | SourceRef 确定性解析、摘录回查与漂移检测 |
| `internal/events` | append-only 事件哈希链 |
| `internal/pipeline` | 路由、检索、治理、生成、回验与动作编排 |
| `internal/feedback` | 反馈状态、regression、rollback 与 replay |
| `internal/trace` | JSONL trace 与 correlation_id |
| `cmd/qaqd` | 知识服务 HTTP API |
| `cmd/qaq` | CLI 问答、接入、反馈、回归与快照 |
| `cmd/qaq-feishu` | 飞书 Bot、卡片与真实管道 Demo |
| `cmd/qaq-bench` | Benchmark Runner 与评分入口 |

## 检索与治理

- 五路召回：实体/标识符、标题、时间、BM25、dense vector。
- RRF 融合：任一路认可即可进入候选池，不使用 AND/min-score 硬门槛。
- 默认预算：PerChannelK=20、RRFK=60、PoolCap=40，终排通常取 top-6。
- credit 信号：来源权威、scope fit、anchor、freshness、conflict 等。
- 项目隔离：服务端根据 Bearer claims 与 `project_id`/`scope` 硬过滤。
- SourceRef：`path#section~block_idx`，与向量检索解耦，支持确定性回查。
- 冲突处理：保留双方证据，升级确认；无证据时 fail-closed。
- 反馈闭环：feedback → state transition → regression → rollback → replay。

## 快速开始

### 1. Docker / Compose

前置条件：

- Docker Engine / Docker Desktop
- Docker Compose v2
- OpenAI 兼容 LLM 端点
- OpenAI 兼容 embedding 端点

```bash
cd deploy/demo
cp .env.example .env
./scripts/verify.sh
```

`verify.sh` 会构建镜像、启动 `qaqd`、运行飞书管道 Demo 和 8 题最小 Benchmark，并检查输出文件非空。

默认端口：

- `qaqd`：`127.0.0.1:8096`
- 端口冲突：`QAQD_HOST_PORT=18096 ./scripts/verify.sh`

### 2. 本地 Go

前置条件：

- Go 1.26+
- 可用的 LLM 与 embedding 端点

```bash
cp config.example.toml config.toml
# 修改 config.toml 的 [llm] / [embedding] 端点

go build ./...
go test ./...

go run ./cmd/qaqd \
  -config config.toml \
  -seed demo-corpus \
  -addr 127.0.0.1:8096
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

## 配置

配置示例：

- 根目录：`config.example.toml`
- Docker Demo：`deploy/demo/config.toml`
- 环境变量示例：`deploy/demo/.env.example`

常用环境变量：

| 变量 | 用途 |
|---|---|
| `QAQ_LLM_API_KEY` | LLM API key |
| `QAQ_EMBED_API_KEY` | Embedding API key |
| `QAQ_FEISHU_APP_ID` | 飞书自建应用 App ID |
| `QAQ_FEISHU_APP_SECRET` | 飞书自建应用 AppSecret |
| `QAQD_HOST_PORT` | 宿主端口 |
| `QAQ_GO_IMAGE` | 构建基础镜像覆盖 |
| `QAQ_RUNTIME_IMAGE` | 运行基础镜像覆盖 |

默认 LLM 端点为 `http://host.docker.internal:51142/compat/v1`，默认 embedding 为 `http://host.docker.internal:11434/v1`，模型 `bge-m3`，维度 1024。可按实际环境修改。

## HTTP API

| 方法 | 路径 | 用途 |
|---|---|---|
| `GET` | `/healthz` | 健康检查 |
| `POST` | `/v1/retrieve` | 检索与治理证据返回 |
| `POST` | `/v1/resolve` | SourceRef 解析与回查 |
| `POST` | `/v1/feedback` | 提交反馈 |
| `GET` | `/v1/feedback/replay` | 反馈/状态/回归/回滚回放 |
| `GET/POST` | `/v1/entries` | 条目查询与接入 |
| `GET` | `/v1/projects` | 项目列表 |

鉴权使用 `Authorization: Bearer <token>`。token 映射到 claims，权限 Filter 在服务端硬执行。

## 飞书 Demo

```bash
cd deploy/demo
./scripts/demo.sh
```

真实飞书长连接：

```bash
export QAQ_FEISHU_APP_ID='...'
export QAQ_FEISHU_APP_SECRET='...'
docker compose -f docker-compose.yml --profile feishu up -d --build qaqd feishu
```

`demo` 命令只生成卡片 JSON，不连接真实飞书；`run` 命令需要有效飞书自建应用凭证。

## Benchmark 与 trace

最小 Benchmark：

```bash
cd deploy/demo
./scripts/bench.sh
```

输出写入 Docker volume：

```text
/data/bench-results/minimal-loop-<UTC>.jsonl
/data/bench-results/minimal-loop-<UTC>.jsonl.meta.json
/data/bench-results/traces/<run-id>/
```

每条结果包含动作、引用、credit、证据与 judge 字段。仓库内置 8 题 smoke 题集，完整评测集由独立实验环境管理。

## 开发与测试

```bash
go build ./...
go vet ./...
go test ./...
gofmt -l .
```

测试覆盖：

- adapter / chunking / SourceRef；
- 五路召回、RRF、BM25、实体、标题、时间；
- credit、触发表、权限 Filter；
- 事件哈希链、反馈幂等、regression、rollback；
- pipeline、prompt golden、trace、vector；
- 飞书卡片、签名、去重与绑定。

## 运维

```bash
# 查看服务
docker compose -f deploy/demo/docker-compose.yml ps

# 查看日志
docker compose -f deploy/demo/docker-compose.yml logs -f qaqd

# 停止但保留数据
docker compose -f deploy/demo/docker-compose.yml stop

# 删除容器但保留 named volume
docker compose -f deploy/demo/docker-compose.yml down

# 仅在确认不需要数据时删除 volume
docker compose -f deploy/demo/docker-compose.yml down -v
```

运行数据默认写入 named volume `qaq-data`。向量索引可从 chunks 重建，事件链与条目事实不应随索引删除。

## 已知边界

- 当前是最小闭环实现，不是生产就绪系统。
- 向量索引为 SQLite + 内存 flat 余弦，适合演示与中小规模验证；生产规模需要专用向量存储。
- 演示语料全部为虚构数据。
- 生产证书、容量测试、SLO、多租户运维与完整灾备不属于本版本完成范围。
- 自动动作层与部分治理策略保留为实验能力，不应默认视为生产功能。

## 路线

技术演进方向见 [`ROADMAP.md`](ROADMAP.md)。
