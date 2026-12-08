# QAQ Agent · 最小闭环版

> **版本**：`0.1.0-minimal-loop`  
> **用途**：生成 benchmark 数据、验证召回/治理/生成改动、作为新功能测试平台。  
> **边界**：这是可复现的最小闭环，不是生产就绪版本；演示语料全虚构，结果不得外推为真实企业效果。

## 1. 这个版本包含什么

一条完整链路：

```text
文档接入
  → qaqd 五路召回 + RRF
  → credit 治理与证据排序
  → qaq-feishu / qaq 生成回答
  → SourceRef 引用与反馈
  → benchmark / regression / trace
```

镜像内构建四个二进制：

- `qaqd`：知识基础设施、SQLite、索引与检索 API；
- `qaq`：CLI 问答、接入、反馈、回归与快照；
- `qaq-feishu`：飞书 Bot / 卡片 / 真实管道 demo；
- `qaq-bench`：benchmark runner 与后处理入口。

## 2. 目录

```text
deploy/demo/
├── Dockerfile
├── docker-compose.yml
├── config.toml
├── .env.example
├── VERSION
├── bench-questions.jsonl
├── scripts/
│   ├── demo.sh
│   ├── bench.sh
│   └── verify.sh
└── README.md
```

Compose 的构建上下文是 `qaq-agent/` 根目录；语料只读挂载现有 `demo-corpus/`，运行数据写入 Docker named volume `qaq-data`。

## 3. 前置条件

- Docker Engine / Docker Desktop 与 Docker Compose v2；
- 一个 OpenAI 兼容 LLM 端点，默认地址 `http://host.docker.internal:51142/compat/v1`；
- 一个 OpenAI 兼容 embedding 端点，默认地址 `http://host.docker.internal:11434/v1`，模型 `bge-m3`，维度 `1024`；
- 如果端点地址或模型不同，修改 `config.toml` 的 `[llm]` / `[embedding]`；
- API key 通过环境变量注入，不写入配置仓库。
- 宿主端口默认 `8096`；冲突时可设置 `QAQD_HOST_PORT=18096`。
- 基础镜像默认来自 Docker Hub；网络受限时可设置 `QAQ_GO_IMAGE` / `QAQ_RUNTIME_IMAGE` 为可信镜像源，Compose 默认值仍保持 Docker Hub。

## 4. 快速开始

在本目录执行：

```bash
cp .env.example .env
# 按需填写 .env；本地无 key 的端点可留空

./scripts/demo.sh
```

`demo.sh` 会：

1. 校验 Compose；
2. 构建镜像并启动 `qaqd`；
3. 运行一轮 `qaq-feishu demo`；
4. 使用真实 LLM 与检索管道生成卡片 JSON，但不需要真实飞书会话。

输出位于 Docker volume：

```text
/data/run-evidence/feishu/demo-card.json
/data/run-evidence/feishu/traces/
/data/qaq.db
```

## 5. 运行最小 benchmark

```bash
./scripts/bench.sh
```

benchmark 使用 `bench-questions.jsonl` 的 8 道全虚构题，覆盖 A0/A2/A3/A4、跨项目串扰、项目覆盖、去重正典与知识更新回归目标。

输出位于：

```text
/data/bench-results/minimal-loop-<UTC时间>.jsonl
/data/bench-results/minimal-loop-<UTC时间>.jsonl.meta.json
/data/bench-results/traces/<run-id>/
```

每条结果保留动作、引用、credit、证据与 judge 字段，适合作为后续召回、治理和生成侧改动的对照基线。

如需把运行产物复制到宿主机：

```bash
cid="$(docker compose -f docker-compose.yml ps -q qaqd)"
docker cp "$cid:/data/run-evidence" ./run-evidence
docker cp "$cid:/data/bench-results" ./bench-results
```

## 6. 一键验收

```bash
./scripts/verify.sh
```

脚本会检查：

- Compose 配置可解析；
- 镜像可构建、`qaqd` 健康检查通过；
- demo 卡片 JSON 非空；
- benchmark 结果 JSONL 与 meta JSON 非空；
- 最后打印服务状态。

任一失败都会以非零退出。

## 7. 真实飞书 Bot

只有需要真实飞书长连接时才启动 `feishu` profile：

```bash
export QAQ_FEISHU_APP_ID='...'
export QAQ_FEISHU_APP_SECRET='...'
docker compose -f docker-compose.yml --profile feishu up -d --build qaqd feishu
```

注意：

- `qaq-feishu` 是完整 Bot / Client Pipeline，不是薄 Adapter；
- 真实运行必须提供有效飞书自建应用凭证；
- `demo` 服务使用占位凭证仅用于通过配置校验，不会连接真实飞书；
- 通知默认关闭；不要将真实 AppSecret 写入 `.env` 之外的受版本控制文件。

## 8. 作为新功能测试平台

替换语料：

1. 准备一个目录，包含 `corpus.toml` 与其中引用的文件；
2. 修改 Compose 中 `qaqd` 的语料挂载路径；
3. 重新启动 `qaqd`，seed 幂等接入；
4. 如果需要全新数据库，先备份并清理 `qaq-data` volume。

替换 benchmark：

1. 按 `bench-questions.jsonl` 的字段格式准备新题集；
2. 修改 Compose 中 `bench` 的题集挂载路径；
3. 运行 `./scripts/bench.sh`；
4. 保留结果 JSONL、meta、trace 与对应配置哈希，避免混用不同口径。

## 9. 服务与数据管理

```bash
# 查看服务
docker compose -f docker-compose.yml ps

# 查看 qaqd 日志
docker compose -f docker-compose.yml logs -f qaqd

# 停止服务但保留数据
docker compose -f docker-compose.yml stop

# 停止并删除容器，保留 named volume
docker compose -f docker-compose.yml down

# 仅在确认不需要演示数据时删除 volume（不可恢复）
docker compose -f docker-compose.yml down -v
```

## 10. 已知限制

- 2026-12-06 已完成 Docker 镜像构建、`qaqd` 健康检查、真实管道 demo 与 8 题 benchmark 验收；本机 Docker Hub auth 直连受限，验证时通过 `QAQ_GO_IMAGE` / `QAQ_RUNTIME_IMAGE` 使用了可信镜像源，默认配置仍保持 Docker Hub；
- 真实飞书 Bot 需要用户凭证与真实群绑定；
- 8 题只用于最小闭环冒烟与流程验证，不代表完整 benchmark 或真实企业效果；
- 生产证书、容量测试、SLO、备份恢复演练与安全复核不属于本版本完成范围。
