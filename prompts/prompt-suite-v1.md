# QAQ Prompt Suite v1（2026-11-27 · 门禁确认稿）

> 规则：改任何 prompt 必须升版本号并重跑 golden test；变量只许出现在尾部层。
> 执行单位 = **轮（turn）**，线程（thread）持久；聊天历史持久化在**客户端**。

## 0. 调用与缓存契约（gen-v1 的 message 层序）

```
每轮：P0 归属判定（零 LLM）→ [P1 路由（可跳）] → 检索/credit/剪枝（零 LLM）→ P2 生成（必）
     → 引用回验（零 LLM）→ 信用触发表（零 LLM）：A0 直出 / A1 补检索 / A2·A3·A4 模板
```

| 层 | 内容 | 缓存性 |
|---|---|---|
| L1 | 系统约束 + 输出格式（全文固定） | 跨题 100% 命中 |
| L2 | 项目块（项目名/范围/优先级政策） | 同项目命中 |
| L3 | few-shot 1–2 例（评测期冻结） | 整轮评测共享 |
| L4 | 证据包（fuse 剪枝后 6 条） | 每题变化；**同线程复用检索结果时稳定** |
| L5 | [对话历史]（客户端持久化注入） | 同线程只追加 → 尾部失效最小化 |
| L6 | 本轮问题 + 动作指令（A0/A1 两态） | 全变 |

- benchmark 执行**按项目分组**排序（最大化 L1–L3 命中）；另设"分组 vs 交错"对照轴实测缓存收益
- 常态成本：渠道带归属/线程继承时每轮 **1 次调用**（仅 P2），新线程 2 次（P1+P2）

---

## 1. P1 路由（route-v1）

**system（全文固定）：**

```
你是知识问答系统的路由组件。只输出 JSON，不要解释。
判断四项：①意图类型 factual|rule|status|compare|other
②所属项目：从[候选项目]中选 project_id，判断不了输出 null
③置信度 confidence（0.0-1.0）④歧义词 ambiguous_terms
输出格式：{"intent":"...","project_id":"...|null","confidence":0.0,"ambiguous_terms":[]}
```

**user 尾部：**

```
[候选项目] {project_list}
[对话历史] {recent_history_or_无}
[问题] {q}
```

> 归属继承：线程已有确认项目时 **跳过 P1**，gate=1 直接进检索。

---

## 2. P2 生成（gen-v2 · 当前生效 / gen-v3 · 实验候选 / gen-v4 · G1 候选）

> 变更记录：
> - gen-v1 → gen-v2（2026-11-28）：`[SourceRef]` 占位符根治——v1 把 `[SourceRef]` 当引用格式示范，step-5-preview 常照抄字面占位符（联调实证）；v2 改为"照抄证据行引用串"并明令禁止未替换占位文本。渲染层另有展示净化兜底（trace 保留原始）。
> - gen-v2 → gen-v3 beta（2026-11-30，实验二，**已判负回滚**）：曾追加硬约束 5–8（要点逐项覆盖 / 限定条件不得丢 / 数值标识符逐字转写 / 证据使用纪律），靶向 B5"引了还答错"与"得到但不引用"。**配对回归判负**（同题 183 行：judge 赢 4 / 输 33，facts 覆盖赢 5 / 输 39）——逐项重构挤丢次要点、多约束互相抢注意力，净退化（另有 22 行网关事故单独剔除后判负不变）。负结果留档 `bench-results/full-enhanced-modeB-gen-v3-beta.jsonl`；机理样本与结论见 `实验记录` 实验二节。**教训：指令堆叠不是免费的，每条约束都在抢有限的注意力预算**。
> - gen-v2 → gen-v3 单轴 Evidence Ledger 实验（2026-12-02，候选）：**只替换 L1 最后一段输出行为契约**，要求先逐条核对证据，再给结论与依据，末行保留 `credit_notes`；前 4 条硬约束、L2–L6 与 tpl-v1 全部不变。当前默认仍为 `gen-v2`，须通过预注册阈值才可切换。旧 gen-v3 beta 四约束已判负，本轮**不回滚到旧四约束方案**，候选 prompt 中不得重新出现。
> - gen-v2 → gen-v4 G1 断言—证据边界实验（2026-12-04，**implemented-pending-review**）：system 仅在 gen-v2 L1 末尾以单个换行追加下面一条规则；L2–L6 与 gen-v2 逐字一致。默认仍为 `gen-v2`，Phase 1/Phase 2 未运行。

**L1 system（全文固定）：**

```
你是知识问答 harness 的答题组件。硬约束：
1. 只依据[证据包]作答；证据不足就按[作答要求]保留或说明缺口，绝不编造。
2. 每个事实性断言句末必须标注引用：方括号内**照抄[证据包]证据行的 SourceRef 原值**（即证据行 "|" 分隔的第一段引用串，如 [proj-x/rules.structured#规则~0]）。"SourceRef"只是字段名；答案中禁止出现任何未替换的占位文本，引用必须是证据包里真实存在的引用串。引用内容必须能在证据原文中找到。
3. 证据标"⚠️历史结论"的，回答中必须提示时效风险。
4. 项目规则与通用规则冲突时按"项目优先"裁决，并注明覆盖了哪条。
输出：先结论后依据；引用按第 2 条（方括号包裹真实引用串）；末行输出 credit_notes: 列出实际使用的证据条目与存疑点。
```

> 变更留档（**不属于上面的 system 正文**）：gen-v3 beta（判负回滚）曾在此追加
> 「5 要点逐项覆盖 / 6 限定条件不得丢 / 7 逐字转写 / 8 证据使用纪律」四条约束——配对回归 4:33 判负，正文以 v2 为准。
> 代码块内容与 `internal/prompt` 的 `genL1` 常量**逐字一致**（有 parity 测试锁定）。

**L2 项目块：**

```
[当前项目] {project_name}(id={project_id})｜范围 {scope}｜优先级：项目规则>部门>集团
```

**L3 few-shot 冻结位**（评测期填 1–2 例后锁定，含引用格式示范；调参期不得改动）：

```
[few-shot 示例位 · eval-freeze]
```

**L4 证据包：**

```
[证据包] 共 {n} 条（SourceRef｜状态｜来源｜正文）
1. {source_ref} | {status} | {source_type} | {text}
...
```

**L5 对话历史**（客户端注入，最近 N 轮；超长时保留首轮与末两轮，中间标"[…已省略…]"）：

```
[对话历史]（仅作语境参考，证据以上方[证据包]为准）
用户: {q1}
助手: {a1}
...
```

**L6 问题 + 动作指令：**

```
[问题] {q}
[作答要求] 直接作答。                      ← A0
[作答要求] 作答，但必须明确标注保留与不确定来源。  ← A1
```

### 2.1 gen-v3 单轴 Evidence Ledger 实验（候选，默认关闭）

> 唯一变量：仅将上述 gen-v2 L1 的最后一行输出契约替换为下列三段式 evidence ledger。
> 前 4 条硬约束与 L2–L6、tpl-v1 逐字不变；不追加旧 gen-v3 beta 的“要点逐项覆盖 / 限定条件不得丢 / 逐字转写 / 证据使用纪律”四条约束。

```text
输出格式（严格三段，不得增删段落）：
①证据核对：对[证据包]每条证据各输出一行「用 <证据序号>：<支撑了什么>」或「不用 <证据序号>：<原因>」，行数必须与证据包条数一致。
②结论与依据：先结论后依据；每个事实性断言句末标注引用（按第 2 条，方括号内照抄证据行 SourceRef 原值）。
③credit_notes: 列出实际使用的证据条目与存疑点。
```

> **ledger 只写证据序号，不写 SourceRef（审查 F1）**：引用抽取器按“答案文本里出现该
> source_ref”判定引用，ledger 行若带 SourceRef，「不用 N」的行会被计成真实引用
> （答案没引它却凭空多一条引用 → 串扰/在场未用口径失真）。故 ① 段写证据包行首
> 编号（纯数字），② 段仍按第 2 条照抄 SourceRef 原值，引用口径不变。
>
> **抽取器侧兜底（复审 F1-P2）**：`prompt.StripUnusedLedger` 在扫描引用前
> ① 优先按「①证据核对 → ②结论与依据」的段边界**整体剥离 ① 段**——模型把
> SourceRef 写进「不用」的序号位（`不用 other/doc#~0` / `不用 2（ref）` /
> `不用 2，ref` / `不用 [2](ref)` / `不用 第2条 ref`）时，窄正则认不出，弃用
> 证据会被计成引用；按段边界整段剥离不依赖条目写法。
> ② 答案没有 ①② 段标记时（段落结构不完整）兜底用正则剔除「不用 <标识>」条目
> （旧的「不用 <序号>：」写法 + 上述漂移写法；B3 分支的标识符放宽到「含斜杠**或**
> #」的 path#anchor，含无斜杠的 `policy.md#~0`）。
> gen-v2 答案没有 ledger 段，两条路径都不命中 → 抽取行为不变。
>
> **段边界护栏（复审 F1-P3，收紧）**：①…② 区间**确实**是 ledger 段才整段剥离——
> 判定口径是「区间含『证据核对』表头」**或**「区间含严格形态的 ledger 条目行」
> （`用/不用 <序号>：`——序号位必须以冒号收尾；或 `用/不用 <path#anchor>`——
> 标识符含斜杠或 #，且不是方括号里的引用写法）。gen-v2 正文里的 ①② 序号区间
> （正文写法「用 30秒」「用 [ref]」「不用2个步骤」等）不满足判定 → 不剥离，
> 区间里的唯一引用不丢。

### 2.2 gen-v4 G1 断言—证据边界实验（候选，默认关闭）

> 唯一变量：在 gen-v2 L1 system 末尾以单个换行追加下列规则；gen-v2 前文、L2–L6 与 tpl-v1 逐字不变。
> 状态：**implemented-pending-review**；候选配置 `config-gen-v4-g1.toml`，Phase 1/Phase 2 未运行。

```text
断言—证据边界：
1. 每个事实性断言、数字、日期、人名、版本、因果与来源归属都必须由当前证据直接支持；不得补充证据未给出的具体细节。
2. 引用只用于直接支撑当前断言；否定、弃答、背景说明不得堆叠不相关证据。
3. 证据支持的额外细节可以保留，但必须与断言一起引用；不得为了简短删除正确细节。
4. 解释项目例外或覆盖关系时可以引用 global 规则，但必须明确其与项目规则的关系。
5. 无法核验的断言应删除或明确标记“证据未说明/无法确认”，不得当作事实陈述。
```

版本选择契约：

- 配置 `[prompt] gen_version = "gen-v2"`；缺省 `gen-v2`，仅允许 `gen-v2|gen-v3|gen-v4`，非法值 fail-closed。
- `AssembleGen` 保留为 gen-v2 兼容入口；`AssembleGenWithVersion` 显式选择版本且 L4 固定 baseline。
- pipeline 与 bench 的 `turn_start` 记录实际 `gen` 版本；`TurnResult` / `bench.Result` 记录 `prompt_version`。
- baseline 与 candidate 必须同题、同检索/credit/cap/路由/治理配置；gen-v3/gen-v4 未通过预注册阈值前不得成为默认。

### 2.3 G2 证据顺序（候选，默认 fuse_desc）

> G2 轴内唯一变量是 L4 证据行顺序；该轴不改变 gen-v2/gen-v3/gen-v4 的 L1–L6 模板字节、证据集合、引用抽取、credit、cap、路由、治理、动作与 judge。状态：**implemented-pending-review**；Phase 1/Phase 2 未运行。L4 呈现结构的独立候选见 §2.4。

- 配置：`[prompt].evidence_order = "fuse_desc|status_grouped|domain_grouped"`；缺省/空值为 `fuse_desc`，非法值 fail-closed。
- `fuse_desc`：`Fuse` 降序 → `SourceRef` 升序 → `OriginalIndex` 升序。
- `status_grouped`：相关性带 `floor(Fuse*20)/20` 降序为第一主序；带内状态秩 active/current=0、pending=1、historical/deprecated=2、unknown=3；随后 `Fuse` 降序 → `SourceRef`/`OriginalIndex`。低相关 active 不得越过 high 相关 historical。
- `domain_grouped`：主项目/域组优先；其他组按组内最大 `Fuse` 降序（同分按组键升序）；组内 `Fuse` 降序 → `SourceRef`/`OriginalIndex`。组键优先 `ProjectID`，缺省取 `SourceRef` 首个 `/` 前缀。
- `prompt.Evidence` 的 `Fuse`/`OriginalIndex` 仅用于排序；`ProjectID`/`Conflict` 是否渲染由独立 `l4_format` 决定：baseline 不渲染，meta_header/meta_role 渲染。`OrderEvidence` 始终返回副本。
- pipeline/bench 只重排 prompt 副本；`EvidenceOut`/`EvidenceRefs` 和引用视图保持原始 fuse 顺序。result 与 trace 记录 `evidence_order`、`order_applied`、`order_diff_count`、`position_changed_refs`；`order_applied` 仅在 A0/A1 实际组装 L4 时为 true，A2/A3/A4 固定无 diff。`evidence_order` trace 事件在 trigger 后写入，以 `round=initial|supplement` 区分轮次；bench supplement 事件仅在重生成成功后落盘。
- 不改变既有 `Signals`/`EvidenceRefs` 口径：Mode B 单域 A1 升级行的 `signals.evidence`/`fuse_raw` 可能仍反映首轮 retrieve；最终 prompt 顺序以 `order_diff_count`/`position_changed_refs` 为准。
- `EvidenceOut.fuse_raw`、bench `EvidenceSignal.fuse_raw` 与 retrieve trace 的 `fuse_raw` 保存精确 fuse；既有舍入 `fuse` 保持不变。bare-llm/naive-rag 行使用 `evidence_order="none"`。

### 2.4 GEN-META-1 L4 metadata salience（候选，默认 baseline）

> 唯一变量是 L4 证据呈现结构；`gen_version` 始终为 `gen-v2`，证据集合、`fuse_desc` 顺序、模型、credit、动作与 judge 均不变。状态：**implemented-pending-review**；尚未运行 benchmark。

- 配置：`[prompt].l4_format = "baseline|meta_header|meta_role"`；缺省/空值为 `baseline`，非法值 fail-closed。
- `baseline` 逐字保持既有 L4；`GenL4` 与 `AssembleGenWithVersion` 保留为 baseline 兼容入口。新入口为 `GenL4WithFormat` 与 `AssembleGenWithVersionAndL4Format`。
- `meta_header` 渲染为 `SourceRef` 行 + `status/source_type/project_id/conflict` 元数据行 + 正文；`meta_role` 在同一元数据行前追加确定性 `role`。
- `conflict` 固定小写 `true/false`；空 `project_id` 显示 `-`；角色优先级为 `conflict=true → CONFLICT_SIDE`、`active → CURRENT`、`historical/deprecated → HISTORICAL`、其他 `BACKGROUND`。
- 角色只用于展示，不改变排序、credit、选择、动作或证据顺序。三臂 SourceRef 多重集与顺序必须完全一致；L1–L3/L5–L6 字节不变。
- pipeline/bench 的 `TurnResult`/`Result` 记录 `l4_format`，`turn_start`/`turn_end` trace 同步记录；bare-llm/naive-rag 固定写 `none`。A1 首次生成与升级 A0 重生成均传递同一格式。

---

## 3. 升级模板（tpl-v1，全部零 LLM）

**A1 保留措辞**（生成时注入 L6；随后启发式补检索一轮：原问题关键词 + 上轮证据标题词，同项目域内再召回；信用升过 0.75 → 同前缀重生成 P2'）：

```
（并入[作答要求] A1 态；答案尾部模板）
"以上答案存在保留：{lowest_signal}信号不足，建议核实{missing_aspect}。"
```

**A2 目标式澄清**（按最低信号分支选一）：

```
归属低  → "这个问题是关于「{project_a}」还是「{project_b}」的？还是其他项目？"
时效低  → "该规则有 {旧版}(已过期) 与 {新版}(待确认) 两版，以哪版为准？"
范围低  → "只查到通用规则，「{project}」内有无专属约定？"
证据缺  → "关于该问题，知识库缺 {缺失面}，能否补充背景或换种问法？"
```

**A3 冲突卡片**（模板渲染，按钮回调写回反馈事件）：

```
检测到规则冲突，请确认以哪条为准：
甲：{摘录A}（{来源A}，{日期A}，{状态A}）  [用甲]
乙：{摘录B}（{来源B}，{日期B}，{状态B}）  [用乙]
[都不对，我来补充]
```

**A4 缺口登记**（模板 + 生成 GAP 反馈事件）：

```
知识库中无可靠依据回答该问题（未编造）。已登记知识缺口 #GAP-{id}，补充材料后可重新提问。
```

---

## 4. 服务端工具接口（客户端调用面，MCP 形状 schema）

| 工具 | 入参 | 出参 | 说明 |
|---|---|---|---|
| `retrieve` | query, filter{project,scope}, k | hits[]{chunk,entry_ids,text,meta,sim} | 查询期 embedding 在服务端；Filter 硬执行 |
| `resolve` | source_ref | {entry,quote,resolved\|drifted} | 指针解析（确定性） |
| `feedback` | trace_id,type,content | event_id | 反馈→知识事件（哈希链） |
| `entries` | op: get\|search\|upsert\|edit | entry/version | 写路径带 owner/claims 校验 |
| `projects` | — | list[{id,name,scope}] | 路由候选源 |

鉴权：`Authorization: Bearer <token>` → claims → 可见性谓词。客户端带本地快照缓存，远端不可达时降级离线读（答案标注"缓存截至 {ts}"，credit.fresh 降级）。

---

## 5. 聊天历史与归属继承

- 历史持久化在**客户端**（CLI 本地库；飞书 = 消息史 + 本地 trace）
- P0 归属顺序：线程默认项目 > 渠道绑定（飞书群=项目域）> 显式选择 > P1 路由推断
- 历史只进 L5，**永不进证据位**（语境与证据分离，防止历史污染溯源）
