# thinkbot × NOCA 第二阶段优化详细实施方案（已复核修正版 · Batch 1–3 / PR 9–17）

> **基线**：`feat/noca-optimizations` @ `de95a2f`（已完成第一阶段 PR 1–8 及 `Manager.Terminate` 竞态修复）
> **参考来源**：`NVIDIA/NOCA` `v0.0.2`（`0807956`）设计思想，全部在 Go 侧独立实现，不复制 NOCA 源码。
> **复核状态**：已对照 `thinkbot` 当前源码逐模块做执行前工程自审，修正了初版方案中的 **10 处架构/并发/接口契约隐患**（详见文末「§6 执行前自审修正记录」）。
> **核心原则**：
> - 延续第一阶段「小步独立 PR、低爆炸半径、先稳定性后重交互、全 `-race` 回归」原则；
> - 所有面向 LLM 的 workflow 静态提示词常量严格保持英文（满足 [`TestWorkflowPrompts_WrittenInEnglish`](../workflow/analyzer_test.go#L348) 护栏）；
> - 严守 [`llm/provider_error.go`](../llm/provider_error.go#L445-L457)「不将上游自由文本错误回显进 `LLMError.Message` 或日志」的隐私红线；
> - 仅在真正需要跨重启查询/回放时新增 SQLite 表，遵循 [`dao/migrate.go`](../dao/migrate.go#L11-L122) 的 `AutoMigrate` + 幂等 `ensureColumns`/`ensureIndexes` 约定。

---

## 0. 全局路线图与依赖关系

```mermaid
flowchart TD
    subgraph B1["Batch 1: 稳定性与多模型加固（零 DB 迁移）"]
        PR9["PR 9: 写资源串行化调度"]
        PR10["PR 10: 自愈权限继承与防打转护栏"]
        PR11["PR 11: 模型兼容表与 Schema 400 单次退避"]
        PR12["PR 12: Skill Verification 注入与末轮低预算收尾"]
    end

    subgraph B2["Batch 2: 运行时可控性与持久化可观测"]
        PR13["PR 13: 跨实例 Revision 乐观锁与终态防回写"]
        PR14["PR 14: 多 Bot 精确路由 + Pause + Steer/Replan"]
        PR15["PR 15: workflow_events 持久化与游标回放"]
    end

    subgraph B3["Batch 3: 人机交互闭环与需求级证据门控"]
        PR16["PR 16: 持久化 interaction + awaiting_input + HITL 闭环"]
        PR17["PR 17: GoalMode 需求级验收清单与证据门控"]
    end

    PR9 --> PR14
    PR10 --> PR14
    PR13 --> PR14
    PR13 --> PR15
    PR14 --> PR16
    PR12 --> PR17
    PR10 --> PR17
```

### 工作流状态机演进（覆盖 Batch 2–3 新增状态）

```mermaid
stateDiagram-v2
    [*] --> analyzing
    analyzing --> running: "DAG compiled"
    analyzing --> failed: "Analyze error"
    analyzing --> terminated: "User terminate"

    running --> paused: "User pause / steer drain (PR 14)"
    running --> awaiting_input: "Node ask_user_input trap (PR 16)"
    running --> interrupted: "Crash or quota break"
    running --> completed: "All terminal & criteria met"
    running --> failed: "Node failed"
    running --> terminated: "User terminate"

    paused --> running: "User resume / steer replan applied (PR 14)"
    paused --> terminated: "User terminate"

    awaiting_input --> running: "User answered (PR 16)"
    awaiting_input --> terminated: "User terminate"

    interrupted --> running: "Recover / Quota watchdog / Resume"
    interrupted --> terminated: "User terminate"

    failed --> running: "Resume / Node retry / Steer"
    terminated --> running: "Resume"
```

### 全量 PR 总览表

| 批次 | PR | 主题 | 目标收益 | DB 迁移 | 主要涉及包 |
|---|---|---|---|---|---|
| **Batch 1** | **PR 9** | 按 `ToolProfile`/`WriteScope` 写资源串行化调度（槽位+锁原子分配） | 根治并发写文件冲突，保留只读并行，无占锁等槽位死锁 | 无 | `workflow`, `config` |
| **Batch 1** | **PR 10** | 自愈权限继承 + 审查防原地打转 + 跨 Resume 累计尝试硬上限 | 堵住自愈提权漏洞、消除审查与恢复死循环 | 无 | `workflow` |
| **Batch 1** | **PR 11** | 集中式模型兼容表 + 隐私安全 Schema 400/422 单次流式/非流式退避 | 减少多模型/MCP 复杂 Schema 导致 HTTP 400 | 无 | `llm`, `llm/openai`, `llm/google`, `llm/anthropic`, `llm/grok` |
| **Batch 1** | **PR 12** | Skill 目录摘要与 `## Verification` 注入 + 工作流末轮低预算收尾 | 提升专项审查质量与末轮产出保底率，不破缓存 | 无 | `skill`, `workflow`, `api` |
| **Batch 2** | **PR 13** | 跨 `Repository` 事务级 `Revision` CAS、终态防回退与配置漂移检测 | 防止多引擎实例旧快照覆写终态、透明披露配置漂移 | 无（JSON + 事务校验） | `workflow` |
| **Batch 2** | **PR 14** | 多 Bot 引擎精确路由 + `Pause` 优雅暂停 + `Steer/Replan` 增量重规划 | 修复多 Bot 控制错位，长任务中途可暂停、可纠偏 | 无（JSON 字段） | `workflow`, `api`, `agent/outbound` |
| **Batch 2** | **PR 15** | `workflow_events` 持久化表 + `GET /events?after=seq` 增量回放 | 刷新页面/服务重启不丢工作流时间线，带自动裁剪 | 新增 `workflow_events` 表 | `dao`, `workflow`, `api` |
| **Batch 3** | **PR 16** | `interaction` 持久化 + `awaiting_input` 上下文陷阱挂起 + HITL 审批闭环 | 节点可向用户提问不丢状态，打通 PR 8 HITL 生产接口 | 新增 `interaction_questions` 表 | `dao`, `internal/interaction`, `agent/inbound`, `workflow`, `agent/stages`, `api` |
| **Batch 3** | **PR 17** | GoalMode 需求级验收清单（`r1..rn`）与证据门控（含 `reviewVerdictOnly`） | 消除多点需求「漏做一条却放行」假完成 | 无（JSON 字段） | `workflow` |

---

## 1. Batch 1：工作流稳定性与多模型加固（PR 9–12，零 DB 迁移）

### PR 9：按 `ToolProfile` 与 `WriteScope` 的工作区写资源串行化调度

#### 背景与现状
- 当前 [`Scheduler.Run`](../workflow/scheduler.go#L207-L220) 将所有 [`ReadyNodes`](../workflow/dag.go#L194) 一次性全部置为 `NodeReady` 并起 goroutine，到 [`runNode`](../workflow/scheduler.go#L297) 内部才抢 `s.sem` 并发信号量。多个 `edit`/`full` 节点会同时读写同一 bot 工作区。
- **自审关键约束**：绝不能在主循环先拿资源锁再让 goroutine 去阻塞等 `s.sem`——否则第 `maxParallel+1` 个节点会占着写锁等信号量，阻塞其它本可运行的节点。**并发槽位与资源锁必须在同一把 `s.mu` 锁内原子判定与分配**。

#### 详细改动
1. **数据模型与配置（向后兼容 JSON）**：
   - 在 [`DAGNode`](../workflow/types.go#L55-L137) 与 [`dagNodeSpec`](../workflow/analyzer.go#L317-L333) 新增可选字段 `WriteScope []string` (`json:"writeScope,omitempty"`)。
   - 在 [`config.WorkflowConfig`](../config/module.go#L981) 与 [`EngineConfig`](../workflow/wire.go#L118-L153) 增加 `DisableWriteSerialization bool`（零值为 `false`，即**默认开启写串行化**——这样既让生产默认开启，又让直接构造 `EngineConfig{}` 的单元测试无需额外初始化即走一致行为；也可通过 `workflow.serialize_writes=false` 显式关闭）。
2. **资源锁账本 `workflow/resource_lock.go`（新文件）**：
   - **路径规范化与防逃逸**：
     - 对 `WriteScope` 中每一项做 `strings.TrimSpace` + `filepath.ToSlash` + `path.Clean` 并去除前导 `/`；
     - 凡清洗后为 `""`、`"."`、`"_"`、`"* "`，或以 `".."` 开头（`p == ".." || strings.HasPrefix(p, "../")`）的条目，**一律折叠为全局排他锁 `"*"`**，彻底杜绝通过 `"."` 或 `"../"` 绕过前缀包含检测。
   - **读写锁冲突规则**：
     - `ProfileReadOnly` / `ProfileAnalysis`（且未显式声明 `WriteScope`）：申请**共享读锁**。可与任意数量的共享读锁并行，但与任何活跃写锁（全局 `"*"` 或目录前缀）互斥，确保测试/检查节点不会读到写节点改了一半的文件。
     - `ProfileEdit` / `ProfileFull` / 空值（或显式声明了 `WriteScope` 的节点）：申请**写锁**。无 `WriteScope` 时为全局写锁 `"*"`（与一切读/写互斥）；有规范化目录前缀列表时，若两个写节点的任一前缀相等或互为目录父子前缀（`a == b || strings.HasPrefix(a+"/", b+"/") || strings.HasPrefix(b+"/", a+"/")`）则互斥，互不相交的目录前缀（如 `"api"` 与 `"web"`）可并行。
   - **原子槽位 + 防饥饿公平派发**：
     - 在 `s.mu` 保护下维护活跃计数 `inFlight` 与 `resourceLedger`：按 `ReadyNodes(s.wf)` 拓扑顺序遍历，当 `inFlight >= s.maxParallel` 时立即停止本轮派发；
     - 若某个就绪**写节点**因当前在途读锁而暂时无法获取锁，设置本轮 `writerWaiting = true`，**禁止排在它后面的新读节点插队启动**，保证写节点绝不被源源不断的只读节点饿死；
     - 未被选中派发的节点**保持 `NodePending`**（不提前改成 `NodeReady`）；选中派发的节点在 `s.mu` 内一步完成 `Status = NodeReady`、`inFlight++`、`resources.acquire(node)`，并在 `runNode` 最顶层 `defer` 中持 `s.mu` 释放资源锁并 `inFlight--`。
3. **Analyzer 提示词微调**：
   - 在 [`analyzerSystemPrompt`](../workflow/analyzer.go) 增加简短英文说明：纯探查/验证节点优先声明 `toolProfile: "readonly"` 或 `"analysis"` 以并行执行；修改互不重叠子目录的写节点可声明 `writeScope`（如 `["frontend/"]`）。

#### 测试与验证
- 新增 `workflow/resource_lock_test.go`：
  - 3 个 `readonly` 节点并发执行，断言峰值并发 `>= 2`；
  - 3 个默认/写节点（无 `WriteScope`）串行执行，断言峰值并发 `== 1`；
  - 不相交 `WriteScope`（`["api/"]` vs `["web/"]`）可并行，父子重叠（`["api"]` vs `["api/v2"]`）及逃逸路径（`["."]`、`["../x"]`）均互斥；
  - 写节点等待期间后续新读节点不插队（防饥饿）；节点失败/终止/配额熔断时锁与 `inFlight` 100% 释放；
  - `DisableWriteSerialization=true` 回退无锁并行；回归现有 `scheduler_test.go` 全绿。
- 校验命令：`go test -race ./config/... ./workflow/...`

---

### PR 10：自愈权限继承、审查防原地打转护栏与跨 Resume 累计尝试硬上限

#### 背景与现状
- [`RefineNode`](../workflow/heal.go#L291-L318) 构造细化子节点时漏传 `ToolProfile`，导致原本 `readonly`/`edit` 的失败节点在自愈拆分后静默提权为 `ProfileFull`；同时未校验细化结果是否只是把失败节点原样重发。
- [`Grade`](../workflow/graders.go#L55-L78) 已用中文友好的 [`bigramOverlap`](../workflow/graders.go#L117) 计算相邻审查意见雷同度，但 [`reviewLoop`](../workflow/scheduler.go#L747-L945) 尚未在运行时止损。
- [`resetUnfinishedNodes`](../workflow/resume.go#L149-L174) 每次 `Resume` 清零 `RetryCount`/`IterationCount`，缺乏跨恢复的累计硬上限。

#### 详细改动
1. **自愈权限封顶与防原地重发（[`workflow/profile.go`](../workflow/profile.go) + [`workflow/heal.go`](../workflow/heal.go#L280-L319)）**：
   - 在 `workflow/profile.go` 新增权限偏序 `profileRank(p ToolProfile) int`（`readonly=1 < analysis=2 < edit=3 < full=4`，空值按有效默认档位计）与 `clampToolProfile(requested, maxAllowed ToolProfile) ToolProfile`。
   - 在 `RefineNode` 中：
     - 解析每个子节点的 `sn.ToolProfile`（空值继承原 `failedNode.ToolProfile`，非法非空值直接报错），并用 `clampToolProfile(childProfile, effectiveParentProfile)` 封顶，确保子节点绝不越级提权；同时继承原节点的 `WriteScope`（除非原 `WriteScope` 为空）；
     - 防无效替换：若 `len(nodes) == 1` 且新任务与 `failedNode.Task` 规范化后相等或 `bigramOverlap(nodes[0].Task, failedNode.Task) >= 0.90`（且 `ToolProfile` 未变），直接拒绝返回错误，避免花一轮自愈重跑完全相同的失败任务。
2. **审查原地打转检测与止损（[`workflow/scheduler.go`](../workflow/scheduler.go#L860-L935)）**：
   - 在 `reviewLoop` 中对最近两轮 `Passed == false` 的清洗后 `Feedback` 计算 `bigramOverlap(prevFb, curFb)`：
     - 首次连续雷同（`>= gradeLoopSimilarity` 0.85）：在传给 `ExecuteWithFeedback` 的任务说明前注入简洁英文破局提示（要求模型停止重复上一轮相同改法，先用读取/执行工具核实根因再动手）；
     - 连续 2 次雷同（即连续 3 轮给出实质同一阻塞问题）：判定原地打转无法收敛，提前退出当前节点迭代（若处于 GoalMode 且仍有全局回退额度则转交 `goalFeedbackReset`，否则返回明确的 `errReviewLoopStalled` 失败错误）。
3. **跨 Resume 累计尝试硬上限（[`workflow/types.go`](../workflow/types.go), [`workflow/scheduler.go`](../workflow/scheduler.go), [`workflow/manager.go`](../workflow/manager.go)）**：
   - `DAGNode` 新增 `TotalAttempts int` (`json:"totalAttempts,omitempty"`)，`Workflow` 新增 `ResumeCount int` (`json:"resumeCount,omitempty"`)。
   - 每次节点在 `runNode` 中真正发起 `Execute` 时递增 `TotalAttempts`；**崩溃 `Recover` 与整图 `Resume` 均不清零 `TotalAttempts`**。
   - 当 `node.TotalAttempts >= maxTotalNodeAttempts`（默认 `12`）时，`runNode` 在调用 LLM 前立即快速失败（返回非可重试的 `errNodeAttemptBudgetExhausted`），不连累同工作流中其它正常待跑节点；仅当用户针对该节点**显式发起单节点 `ActionRetry`**（[`RequestRetry`](../workflow/scheduler.go#L1066) / [`resetForRetry`](../workflow/manager.go#L1535)）时才将 `TotalAttempts` 归零授予新一轮额度。`TotalAttempts > 3` 的完成节点同步计入 [`computeWorkflowCaveats`](../workflow/caveats.go)。

#### 测试与验证
- 新增/扩展 `workflow/heal_test.go` 与 `workflow/review_stall_test.go`：
  - `readonly` / `edit` 失败节点细化出 `full` 或空 profile 子节点时自动封顶为父档位；
  - 单节点雷同 `RefineNode` 被拒绝；
  - `reviewLoop` 连续相似审查意见第 1 次注入破局提示、第 2 次提前止损；
  - 多次 `Resume` 累积到 `maxTotalNodeAttempts` 后快速失败不再调 LLM，单节点 `ActionRetry` 后可重新执行。
- 校验命令：`go test -race ./workflow/...`

---

### PR 11：集中式模型兼容表与隐私安全的工具 Schema HTTP 400/422 单次退避

#### 背景与现状（含三处自审关键发现）
1. **隐私红线**：[`llm/provider_error.go:447`](../llm/provider_error.go#L445-L457) 的 `ClassifyProviderHTTPFailure` 为防止上游响应回显泄露密钥，刻意只输出静态 `LLMError.Message`（如 `"provider request failed with HTTP 400"`），**不保留上游原始 `error.message` 自由文本**。因此 Schema 拒绝识别**必须在适配器错误分类阶段对内存 `body` 完成纯布尔判定**，绝不能把原始 `body` 拷进 `LLMError.Message`！
2. **流式异步错误投递**：全部 4 套适配器的 `DoStream` 均立即启动 goroutine 并返回 `(&StreamResult{Stream: ch}, nil)`，HTTP 400/422 是作为 `provSR.Stream` 里的首个 `*ErrorPart` 异步到达的；仅拦截 `prov.DoStream` 的同步返回值在流式路径下**永远不会触发**。
3. **`ToolDeferral` 每步重建工具视图**：当 `deferActive == true` 时，`td.View()` 每步都会从 `td.full` 重新生成 `params.Tools`（[`llm/orchestrate.go:354, 698`](../llm/orchestrate.go#L352-L356)），因此 Schema 净化必须作用于每步 `td.View()` 之后的发送副本。

#### 详细改动
1. **集中式模型兼容配置 `llm/model_compat.go`（新文件）**：
   - 定义 `ModelCompat` 结构体与 `CompatForModel(modelID string) ModelCompat`（剥离最后一个 `/` 前的供应商命名空间，小写匹配模型族：`deepseek-*`、`glm-*`、`kimi-*`、`qwen*`、`gemini-*`、`nemotron*`）：
     - `DowngradeRequiredToolChoice`（`deepseek-*` 等思考模型将 `"required"` 降级为 `"auto"`，[`NormalizeToolChoice`](../llm/tool_choice_policy.go#L20) 委托给它）；
     - `EnsureObjectProperties`（为缺失 `properties` 的 `type:"object"` 节点递归补 `{}`，统一覆盖全部适配器）；
     - `OmitSchemaPatterns` / `OmitSchemaLengthLimits`（已知严格网关预先剥离 `pattern` 或 `minLength`/`maxLength`/`minItems`/`maxItems`）；
     - `RetryOmitUnsupportedSchema`（默认对带工具请求开启 1-shot 退避）。
2. **隐私安全的 Schema 拒绝标记（[`llm/errors.go`](../llm/errors.go#L55) + [`llm/provider_error.go`](../llm/provider_error.go#L447) + `anthropic`/`google` 转换处）**：
   - 在 `LLMError` 新增纯布尔字段 `ToolSchemaRejected bool` (`json:"toolSchemaRejected,omitempty"`) —— **零自由文本、零原文泄漏**。
   - 新增 `DetectToolSchemaRejection(statusCode int, fields ProviderErrorFields, rawBody []byte) bool`：
     - 仅在 `statusCode == 400 || statusCode == 422` 时在内存里对前 4096 字节小写副本检查：既命中「工具/函数 Schema 定位词」（如 `fields.Param` 含 `tools`/`functions` 或正文含 `tool schema` / `function schema` / `function.parameters` / `input_schema` / `response_schema` / `parameters`），又命中「不支持/非法 Schema 关键字」（`pattern` / `regex` / `minlength` / `maxlength` / `minitems` / `maxitems` / `additionalproperties` / `$schema` / `oneof` / `anyof` / `unknown keyword` / `unrecognized keyword` / `invalid schema`）；
     - 在 `ClassifyProviderHTTPFailure`、`anthropicErrorToLLMError`、`googleErrorToLLMError` 中设置 `err.ToolSchemaRejected = true`，随后立即丢弃 `rawBody`，所有既有隐私单测 100% 保持通过。
3. **非破坏式 Schema 视图净化与编排层单次退避（`llm/schema_sanitize.go` + [`llm/orchestrate.go`](../llm/orchestrate.go)）**：
   - `sanitizeToolsForModel(tools []Tool, compat ModelCompat, stripAllValidationKeywords bool) []Tool`：深拷贝每个 `Tool.Parameters` JSON map（绝不改动 `toolMap` 与 `td.full`），当 `stripAllValidationKeywords == true` 时递归剥离 `pattern`、`format`、`minLength`、`maxLength`、`minItems`、`maxItems`、`uniqueItems`、`$schema` 并补齐 `object` 的空 `properties`。
   - **非流式 `OrchestrateGenerate`**（含 `MaxSteps == 0` 快路径与多步循环）：在 `td.View()` 之后生成 `params.Tools`；若 `prov.DoGenerate` 返回 `IsToolSchemaRejectedError(err)` 且 `!schemaStripped && len(params.Tools) > 0`，置 `schemaStripped = true`、重新净化 `params.Tools` 并**原地重试当前 step 一次**（后续 step 继续保持 `schemaStripped = true`）。
   - **流式 `OrchestrateStream`**：同样在 `td.View()` 之后净化 `params.Tools`；消费 `provSR.Stream` 时跟踪 `stepEmitted bool`（收到任何非空 `TextDeltaPart`、`ReasoningDeltaPart`、`StreamToolCallPart` 置 `true`）。若在 `!stepEmitted && !schemaStripped && len(params.Tools) > 0` 时收到 `*ErrorPart`（或同步 `DoStream` `err`）且 `IsToolSchemaRejectedError` 为真：排空当前 `provSR.Stream`、**不向外层 `out` 发送该 `ErrorPart`**，置 `schemaStripped = true` 并对当前 `step` 原地重新发起一次 `DoStream`。一旦已吐出任何片段，绝不中途重试。

#### 测试与验证
- 新增 `llm/model_compat_test.go`：
  - 表驱动验证各模型族匹配与 `NormalizeToolChoice` 兼容；
  - 验证 `ClassifyProviderHTTPFailure` 对 OpenAI/GLM/Vertex/Anthropic 真实 400 tool schema 错误体置 `ToolSchemaRejected=true`，且 `LLMError.Error()` **不含任何上游自由文本**；普通 400（context overflow / bad messages）与 401/429/500 均为 `false`；
  - 验证 `OrchestrateGenerate` 与 `OrchestrateStream`（含开启 `ToolDeferral` 场景）首次因 `pattern`/`minLength` 遭 400 拒绝时：静默单次剥离重试成功、外层流消费者零 `ErrorPart` 感知、第 2 步持续生效不二次踩坑；若剥离后仍 400 则正常报错不死循环。
- 校验命令：`go test -race ./llm/...`

---

### PR 12：Skill 目录感知、`## Verification` 注入 Review 与工作流末轮低预算收尾

#### 背景与现状
- [skill/skill.go](../skill/skill.go) 支持解析 `SKILL.md`，但工作流 `Analyzer` 看不到可用 Skill 列表，直接给 `DAGNode` 加 `Skills` 字段会导致空转或模型幻觉出不存在的技能名；且若把中文 `SKILL.md` 的内容拼进 `buildReviewSystemPrompt` 会破坏审查调用的 system prompt 缓存前缀。
- 当前仅有单节点最后一步工具调用的 [`nodeExecBudgetNudge`](../workflow/executor.go#L124)，缺少节点末轮修订 / GoalMode 末轮闭环的「收尾落盘」提醒。

#### 详细改动
1. **Skill 二级段落提取（[`skill/skill.go`](../skill/skill.go)）**：
   - 为 `*Skill` 增加纯函数 `Section(heading string) string`（CRLF 归一后按行扫描二级标题 `## <heading>` 至下一个 `## ` 标题前，保留内部 `###` 子标题）及 `VerificationChecks() string`、`PlanningNotes() string`。
2. **工作流轻量 Skill 目录与白名单绑定（[`workflow/types.go`](../workflow/types.go), [`workflow/wire.go`](../workflow/wire.go), [`workflow/analyzer.go`](../workflow/analyzer.go), [`workflow/executor.go`](../workflow/executor.go), [`api/botservice.go`](../api/botservice.go)）**：
   - 定义解耦结构体 `WorkflowSkillSummary{Name, Description, PlanningNotes string}`，在 `WireConfig` 新增两个可选无侵入回调：
     - `SkillCatalog func() []WorkflowSkillSummary`（由 `botservice.go` 装配本 bot 已启用的技能摘要，单条简述 ≤ 160 rune，最多 20 条）；
     - `SkillVerification func(names []string) map[string]string`（按技能名返回非空 `VerificationChecks()`）。
   - `DAGNode` 与 `dagNodeSpec` 新增 `Skills []string` (`json:"skills,omitempty"`，`RefineNode` 子节点默认继承父节点 `Skills`)：
     - 当 `SkillCatalog` 返回非空列表时，`Analyzer` 在**用户需求消息末尾**（不污染静态 `analyzerSystemPrompt`）附上可用技能名目录，允许每个节点绑定最多 3 个相关技能；
     - `Analyzer` 解析后用目录白名单过滤去重 `sn.Skills`：**未知/幻觉技能名直接静默剔除并记 debug 日志**，绝不因技能名拼写让整张 DAG 失败。
   - 在 `Executor.Review` 的 **`buildReviewTask`（user prompt）** 中：若节点 `Skills` 查到非空 `VerificationChecks()`，经 `sanitizeFeedback` 清洗不可见字符并用随机定界符 `uniqueLabeledDelimiter("SKILL_VERIFICATION", ...)` 包裹注入（每项 ≤ 600 rune，总计 ≤ 1800 rune），保持 `buildReviewSystemPrompt` 纯静态可缓存。
3. **工作流末轮低预算收尾提示（[`workflow/reconcile.go`](../workflow/reconcile.go) + [`workflow/scheduler.go`](../workflow/scheduler.go)）**：
   - 新增纯函数 `buildFinalAttemptNotice(wf *Workflow, node *DAGNode, maxIter, goalMaxIter int) string`（纯英文，≤ 360 rune）：
     - 在以下任一末轮场景触发（首轮正常执行永不触发）：
       1. `wf.GoalMode && goalMaxIter > 0 && wf.GoalIteration+1 >= goalMaxIter`（GoalMode 最后一轮全局闭环）；
       2. `node.Review && maxIter > 0 && node.IterationCount+1 >= maxIter`（本节点最后一次 Review 修订重跑）；
       3. `node.MaxRetries > 0 && node.RetryCount >= node.MaxRetries`（本节点最后一次错误重试）。
     - 提醒执行子代理：当前处于最后一次执行额度，优先把已完成的可交付成果保存到目标路径并收敛验证，切勿推翻已有可用文件开启大规模重构。

#### 测试与验证
- 新增 `skill/section_test.go` 与 `workflow/skill_budget_test.go`：
  - 验证 `Section("Verification")` / `Section("Planning")` 提取边界；
  - 验证 `Analyzer` 过滤幻觉技能名、保留合法技能名（≤ 3 个）；
  - 验证 `buildReviewTask` 注入围栏化的 `SKILL_VERIFICATION` 且 `TestWorkflowPrompts_WrittenInEnglish` 继续通过；
  - 验证 3 类末轮场景精准注入收尾提示、首轮正常节点任务原文零改动。
- 校验命令：`go test -race ./skill/... ./workflow/...`

---

## 2. Batch 2：运行时可控性与持久化可观测（PR 13–15）

### PR 13：跨 `Repository` 事务级 `Revision` 乐观锁、终态防回退与配置漂移检测

#### 背景与现状（含两处自审关键发现）
1. **多 `Repository` 实例并存**：如 [`workflow/repository.go:116-122`](../workflow/repository.go#L116-L122) 注释所述，同一进程内同时存在 `WorkflowService` 与每个 bot 的 `wfEngines[botID]` 等多个独立 `Repository` 实例（各自持有独立 `r.cache`）。仅在单实例内存锁内检查 `r.cache` 无法防止跨实例旧快照覆盖 DB！
2. **终态合法元数据更新不可误杀**：[`SetNeedsContinuation`](../workflow/manager.go#L331-L352)、[`ConfirmContinuation`](../workflow/manager.go#L358-L370) 与 `/clear` 调用的 [`DissociateSessionWorkflows`](../workflow/manager.go#L1752-L1774) 都会对**已处于终态**的工作流调用 `repo.Save` 更新元数据（保持原终态 `Status` 不变），防回写护栏必须精确放行此类更新。

#### 详细改动
1. **领域字段（存于 `WorkflowModel.Data` JSON，零表结构变更）**：
   - 在 [`Workflow`](../workflow/types.go#L147) 新增：
     - `Revision int64` (`json:"revision,omitempty"`)
     - `ConfigFingerprint string` (`json:"configFingerprint,omitempty"`，仅对 `{Model, DefaultToolProfile, SerializeWrites, GoalMode}` 规范 JSON 计算 SHA-256 前 16 位十六进制，不含任何 URL/密钥/环境变量)
     - `ConfigChangedOnResume bool` (`json:"configChangedOnResume,omitempty"`)
2. **跨实例事务级 `SaveWithOptions`（[`workflow/repository.go`](../workflow/repository.go#L48-L86)）**：
   - 定义哨兵错误 `ErrStaleRevision` 与 `ErrTerminalOverwrite`，以及 `SaveOptions{ExpectedRevision int64, AllowReopen bool}`（原 `Save(wf)` 等价于 `SaveWithOptions(wf, SaveOptions{})`）：
   - **状态转移不变量（`validateStatusTransition(cur, next WorkflowStatus, allowReopen bool) error`）**：
     - 若 `cur.IsTerminal()`：
       - 当 `!next.IsTerminal()`（试图从 `completed`/`failed`/`terminated` 退回 `analyzing`/`running`/`interrupted`/`paused`/`awaiting_input`）且 `!allowReopen` → **拒绝并返回 `ErrTerminalOverwrite`**（彻底阻止在途残余 goroutine 的滞后 `persist()` 复活已终止或已完成的工作流）；
       - 当 `next.IsTerminal() && next != cur`（例如 DB 已是 `terminated`，滞后的调度收尾试图覆写成 `completed` 或 `failed`）→ **拒绝并返回 `ErrTerminalOverwrite`**；
       - 当 `next == cur`（同一终态下的 `NeedsContinuation` / `SessionID` 元数据更新）→ **合法放行**！
   - **DB 事务级校验（`r.db != nil`）**：在 `r.mu.Lock()` + `r.db.Transaction`（配合 SQLite `SetMaxOpenConns(1)` 天然跨实例串行）内先读出 DB 当前行的 `Workflow`（若存在），校验 `validateStatusTransition` 与 `ExpectedRevision`（若 `> 0` 且 `cur.Revision != ExpectedRevision` 则报 `ErrStaleRevision`），通过后令 `wf.Revision = cur.Revision + 1`，序列化落库并更新 `r.cache[wf.ID]`；纯内存模式（`r.db == nil`）对 `r.cache[wf.ID]` 执行完全一致的校验与递增。
   - 在合法重开入口（[`Manager.Resume`](../workflow/resume.go#L87)、[`Manager.restartFromNode`](../workflow/manager.go#L1578)、PR 14 `Manager.Steer`）显式调用 `SaveWithOptions(wf, SaveOptions{AllowReopen: true})`；[`Scheduler.persist`](../workflow/scheduler.go#L1168) 遇到 `ErrTerminalOverwrite` 时静默记 debug 日志（不计入 `PersistErrors` 告警噪音）。
3. **恢复配置漂移检测与透出**：
   - `Manager.Submit` 写入初始 `ConfigFingerprint`；`Manager.Resume` / `Manager.Recover` / `resumeQuotaInterrupted` 比对当前引擎配置指纹，若发生变化则置 `wf.ConfigChangedOnResume = true` 并更新指纹，由 [`computeWorkflowCaveats`](../workflow/caveats.go) 稳定汇总 `config_changed_on_resume` 保留意见。

#### 测试与验证
- 新增 `workflow/revision_test.go`：
  - **跨双 `Repository` 实例（共享同一 SQLite DB）测试**：实例 B 调用 `Terminate` 落盘 `terminated` 后，实例 A 滞后的 `running` 或 `completed` 快照调用 `Save` 被 `ErrTerminalOverwrite` 拦截，DB 状态纹丝不动；
  - 终态工作流调用 `SetNeedsContinuation` / `ConfirmContinuation` / `DissociateSessionWorkflows` 正常成功并递增 `Revision`；
  - `Resume` / `restartFromNode`（`AllowReopen: true`）成功重开；`ExpectedRevision` 不匹配返回 `ErrStaleRevision`；
  - 换模型后 `Resume` 自动置 `ConfigChangedOnResume=true` 并出现在 `Caveats`。
- 校验命令：`go test -race ./workflow/...`

---

### PR 14：多 Bot 引擎精确路由 + 运行时 `Pause` 优雅暂停 + 中途 `Steer / Replan`

#### 背景与现状（含两处自审关键发现）
1. **多 Bot 引擎随机路由缺陷**：当前 [`api/handler_workflow.go`](../api/handler_workflow.go) 所有接口均调用 `s.workflowSvc.Manager()` → `ws.botSvc.WorkflowEngine("")`（[`api/botservice.go:1644`](../api/botservice.go#L1636-L1650) 随机遍历 `wfEngines` map 取任意一个 bot 的 `Manager`）。多 Bot 同时运行时，对 Bot B 工作流执行控制操作会打到 Bot A 的 `Manager`，既找不到内存里的活跃 `Scheduler`，又会在重跑时挂错工作区沙箱！
2. **非终态与阻塞 `task` 工具 / 续跑回调的联动漏洞**：
   - [`Manager.runScheduler`](../workflow/manager.go#L568) 当前在 `scheduler.Run` 返回后**无条件**调用 `m.tryDeliverToAgent(wf)`！一旦返回非终态（`WorkflowPaused`、配额熔断 `WorkflowInterrupted`、或 PR 16 `WorkflowAwaitingInput`），不仅会误发“工作流未成功”续跑消息，还会把 `m.consumed[wf.ID]` 提前锁死为 `true`，导致未来真正跑完时反而丢失完成通知！
   - [`waitForTerminal`](../workflow/status_wait.go#L137-L186) 只检查 `IsTerminal()`，工作流被 `Pause` 后会让当前对话回合白等 18 分钟；[`ActiveGoalModeForSession`](../workflow/manager.go#L1735) 也漏判了 `analyzing`/`paused` 状态。

#### 详细改动
1. **修复多 Bot 工作流路由（[`api/workflow_service.go`](../api/workflow_service.go) + [`api/handler_workflow.go`](../api/handler_workflow.go)）**：
   - 在 `WorkflowService` 新增 `ManagerForWorkflow(wfID string) (*workflow.Manager, error)` 与 `ManagerForBot(botID string) (*workflow.Manager, error)`：
     - 先查出目标工作流的 `BotID`（从任一可用 repo / DB 读取），再调用 `ws.botSvc.WorkflowEngine(wf.BotID)` 精确命中该工作流归属 Bot 的 `Manager`（找不到对应在线 Bot 时才退回通用 `Manager()`）；
     - 将 `handleGetWorkflowStatus`、`handleGetWorkflowNodes`、`handleRetryWorkflowNode`、`handleContinueWorkflow`、`handleTerminateWorkflow`、`handleResumeWorkflow` 以及新增的 `handlePauseWorkflow`、`handleSteerWorkflow` 全部切换到 `ManagerForWorkflow(wfID)`，`handleGetSessionWorkflow` 切换到 `ManagerForBot(botID)`；同时在 `WorkflowService.Recover` / `StartSweeper` / `StartQuotaWatch` 中按工作流 `BotID` 分派给对应 Bot 引擎恢复。
2. **修复非终态续跑交付与阻塞等待契约（[`workflow/manager.go`](../workflow/manager.go#L568), [`workflow/status_wait.go`](../workflow/status_wait.go), [`workflow/types.go`](../workflow/types.go)）**：
   - 新增 `WorkflowPaused WorkflowStatus = "paused"`（`IsTerminal() == false`，`IsRecoverable() == false`——用户主动暂停的工作流在进程重启 `Recover` 时保持 `paused` 不私自启动，看门狗 [`staleThreshold`](../workflow/manager.go#L96) 返回 `0` 不误判卡死）。
   - **`runScheduler` 修正**：仅当 `finalStatus.IsTerminal()` 时才调用 `m.tryDeliverToAgent(wf)`；新增 `m.resetDelivered(wfID)` 在 `Resume` / `restartFromNode` / `Steer` 重启工作流时清除 `m.consumed[wfID]`，确保新一轮到达终态时能正常交付。
   - **`waitForTerminal` 修正**：当轮询发现 `st.Status == WorkflowPaused`（以及 PR 16 的 `WorkflowAwaitingInput`）时，**不调用 `markDelivered`**，立即返回 `&waitStatusResult{StatusResult: st, Hint: "..."}` 释放当前对话回合，告知模型工作流已暂停、切勿重调 `task`，待恢复跑完后系统会自动续跑回本会话。
   - **`ActiveGoalModeForSession` 修正**：匹配 `WorkflowAnalyzing`、`WorkflowRunning`、`WorkflowPaused`（及 PR 16 `WorkflowAwaitingInput`），提示模型可用 `task_control`（`steer`/`resume`/`pause`/`terminate`）操作现有工作流而非重复提交。
3. **优雅暂停 `Manager.Pause(wfID)` 与 `Scheduler.Pause()`**：
   - `Scheduler` 新增 `pauseCh chan struct{}` 与 `paused bool`：
     - `Scheduler.Pause()` 置位 `s.paused = true` 并关闭 `s.pauseCh`（**不取消节点 `ctx`**、不强杀在途节点）；
     - 主调度循环检测到 `s.isPaused()` 时立即跳出派发循环执行 `s.wg.Wait()`，等待已启动的在途节点自然落盘；
     - `computeFinalStatus()`：若 `s.terminated` 仍优先返回 `WorkflowTerminated`；若所有节点恰好已全部到达终态则返回 `WorkflowCompleted`/`WorkflowFailed`；否则当 `s.paused` 为真且仍有 `pending` 节点时返回 `WorkflowPaused`，发布 `EventWorkflowPaused`（`workflow.paused`）。
   - `Manager.Resume` 支持从 `WorkflowPaused` 恢复继续调度。
4. **中途纠偏与增量重规划 `Manager.Steer(ctx, wfID, SteerRequest{Message, Force})`**：
   - 支持状态：`running`、`paused`、`interrupted`、`failed`（`analyzing`/`completed`/`terminated` 返回 409）。
   - 若工作流当前正在 `running`：
     - 默认 `Force == false`：向活跃 `Scheduler` 发送 `Pause()` 并等待在途节点落盘退出（受 `ctx` 超时保护，绝不强杀正在写文件的节点）；
     - `Force == true`：取消活跃 `Scheduler` 的 `bgCtx`（对被打断的在途节点复用 PR 3 `markInterrupted` 打标记录 `PriorWrites`）并等待退出。
   - 增量重规划 `Analyzer.ReplanRemaining(ctx, wf, guidance)`：
     - 冻结所有 `NodeCompleted` 节点为不可变锚点（保留 `ID`、`Result`、`Outcome`、`WrittenOps`），将已完成节点紧凑账本、历史 `SteerNotes` 与本次新 `guidance` 喂给 `Analyzer`；
     - 要求输出**仅包含剩余新工作节点**的 `<result>` JSON（新节点 ID 不得与已完成节点 ID 冲突，但 `dependencies` 可引用已完成节点 ID；严拒 `spec.Partial == true`）；
     - 将 `completedNodes + newNodes` 合并后执行 [`ValidateDAG`](../workflow/dag.go#L108) + `Compile()`（校验失败则原工作流保持 `paused`/`failed` 原状不损坏）；
     - 追加 `wf.SteerNotes`、落库（`SaveOptions{AllowReopen: true}`）、发布 `EventWorkflowReplanned`（`workflow.replanned`），立即拉起 `Scheduler` 续跑。
5. **工具与 HTTP API**：
   - [`task_control`](../workflow/tools.go#L403) 扩展 `action` 枚举为 `["retry", "pause", "resume", "steer", "terminate"]`，新增可选参数 `message`（`steer` 必填）与 `force`（布尔，默认 `false`）；
   - [`api/router.go`](../api/router.go#L370-L378) `wfRead` 组新增 `POST /api/workflows/:wfId/pause` 与 `POST /api/workflows/:wfId/steer`。

#### 测试与验证
- 新增 `workflow/pause_steer_test.go` 与 `api/handler_workflow_control_test.go`：
  - 验证多 Bot（`bot-a` / `bot-b`）下 `ManagerForWorkflow` 精确路由到归属 Bot 的 `Manager`；
  - 验证 `Pause` 等待在途节点完成、不派发后续节点、不误触发 `onWorkflowCompleted`、`waitForTerminal` 立即返回暂停提示、重启 `Recover` 不私自启动、`Resume` 后跑完正常触发完成交付；
  - 验证 `Steer` 保留已完成节点不重跑、挂接新子图跑通全流程，以及非法重规划（环/撞已完成 ID/残缺 JSON）安全回滚不破坏原状态。
- 校验命令：`go test -race ./workflow/... ./api/...`

---

### PR 15：`workflow_events` 持久化表与 `?after=seq` 游标增量回放

#### 背景与现状
- [`MemoryEventBus`](../agent/outbound/eventbus.go) 是容量 10000 的纯内存环形缓冲，重启或被高频聊天流冲刷后，工作流完整执行轨迹（重试、自愈、写冲突、降级、暂停、重规划）即不可考。

#### 详细改动
1. **数据库模型与迁移（[`dao/workflow_event.go`](../dao/) + [`dao/migrate.go`](../dao/migrate.go)）**：
   - 新增 `WorkflowEventModel`（表名 `workflow_events`）：`Seq int64`（`PRIMARY KEY AUTOINCREMENT`，**由 SQLite 统一分配全局递增序号**，天然支持多 Bot `Manager` 并发写入无序号冲突）、`WorkflowID string`、`EventType string`、`PayloadJSON string`、`CreatedAt time.Time`。
   - 在 `dao.Migrate` 注册 `&WorkflowEventModel{}`，在 `ensureIndexes` 创建 `CREATE INDEX IF NOT EXISTS idx_workflow_events_wf_seq ON workflow_events (workflow_id, seq)`。
2. **事件持久化存储 `workflow/event_store.go`（新文件）**：
   - `EventStore` 接口：`Append(wfID string, eventType outbound.EventType, data map[string]any) (int64, error)`、`ListAfter(wfID string, afterSeq int64, limit int) ([]PersistedWorkflowEvent, error)`、`PruneWorkflow(wfID string, maxKeep int)`、`PruneOlderThan(cutoff time.Time)`。
   - 写入前经 `secret.Default().Redact` 对序列化 JSON 脱敏，单条 `PayloadJSON` 按 UTF-8 rune 上限 16 KiB 截断。
   - 容量保护：单工作流超过 `maxEventsPerWorkflow = 2000` 条时自动裁剪该工作流最早的节点细粒度事件，且在 `SweepStale` 周期顺带清理超过 30 天的已终态工作流历史事件，防止 SQLite 无限膨胀。
   - 接入 `EventEmitter`（`workflow` 包内统一封装）：所有工作流级与节点级事件同时发 `outbound.EventBus` 和写 `EventStore`（写库失败仅记 warn 与 `PersistErrors`，绝不阻塞调度）。
3. **HTTP 游标查询接口**：
   - 在 [`api/router.go`](../api/router.go#L370) `wfRead` 组新增 `GET /api/workflows/:wfId/events?after=0&limit=100`（`limit` 上限 500），返回 `{workflowId, events, nextSeq, hasMore}`；工作流不存在时返回 404。

#### 测试与验证
- 新增 `workflow/event_store_test.go` 与 `api/handler_workflow_events_test.go`：
  - 多 `Manager` 共享 SQLite 并发写事件、`?after=seq` 分页无重无漏、跨实例重建后完整回放；
  - 验证 Vault 注册密钥在 `workflow_events.payload_json` 中被脱敏；
  - 验证超 2000 条自动裁剪生效。
- 校验命令：`go test -race ./dao/... ./workflow/... ./api/...`

---

## 3. Batch 3：人机交互持久化闭环与需求级证据门控（PR 16–17）

### PR 16：`interaction` 持久化 + 工作流 `awaiting_input` 上下文陷阱挂起 + HITL 审批闭环

#### 背景与现状（含三处自审关键发现）
1. **工具普通 `error` 无法冒泡出 `llm.executeTools`**：在 [`llm/orchestrate.go`](../llm/orchestrate.go) 中，工具 `Execute` 返回的 error 会被包装成 `ToolResultPart{IsError: true}` 回传给模型继续下一轮推理，**不会终止 `DelegateStream`**。因此工作流提问工具必须采用「上下文陷阱记录请求 + 专用子 `context.CancelFunc` 立即终止当前节点流」的确定性机制！
2. **`Ingress.InterruptBySession` 会误杀后台工作流提问**：[`agent/inbound/ingress.go:189, 284`](../agent/inbound/ingress.go#L189) 在用户发任意新聊天消息时都会取消该会话 pending 的 `user_choice`。后台异步工作流的提问必须用独立 `KindWorkflowInput` 豁免此中断！
3. **`BotService` 未保存 per-bot `*stages.LLMStage`**：[`api/botservice.go:2411`](../api/botservice.go#L2411) 的 `llmStage` 只是局部变量，HTTP 层若无注册表与归属校验将无法安全调用 [`ResumeDeferredApproval`](../agent/stages/llmroute.go#L2277)。

#### 详细改动
1. **`internal/interaction` 持久化与 `KindWorkflowInput` 豁免（[`dao/interaction.go`](../dao/), [`internal/interaction/`](../internal/interaction/interaction.go), [`agent/inbound/ingress.go`](../agent/inbound/ingress.go)）**：
   - 新增 `KindWorkflowInput Kind = "workflow_input"`；修改 `Registry.InterruptBySession`：**仅中断回合内同步等待的普通 `KindChoice`**，跳过 `KindWorkflowInput` 与 `KindSecret`/`SecretForm`！
   - 新增 `dao.InteractionQuestionModel`（表名 `interaction_questions`，含 `ID`、`BotID`、`ChatID`、`WorkflowID`、`NodeID`、`Kind`、`QuestionJSON`、`AnswerJSON`、`Status`、`ExpiresAt`、`CreatedAt`、`UpdatedAt`，加入 `dao.Migrate`）：
     - **安全铁律**：`KindSecret` 绝不持久化密钥答案（`AnswerJSON` 恒为空），密钥明文仍只走内存 Vault；
     - `interaction.Registry` 增加可选 `SetStore(Store)` 与 `OnResolved(fn func(Question, Answer))` 钩子：注册时落库，作答时通过 `WHERE id = ? AND status = 'pending'` 原子更新并触发钩子，服务启动时恢复未过期的 `pending` 问题到内存表（已过期的置 `timeout`）。
2. **工作流 `awaiting_input` 上下文陷阱与自动唤醒（[`workflow/`](../workflow/)）**：
   - 新增 `WorkflowAwaitingInput WorkflowStatus = "awaiting_input"`（非终态、不可被 `Recover` 私自当崩溃重跑、看门狗 `staleThreshold == 0`、`waitForTerminal` 遇此状态立即返回提示且不 `markDelivered`）。
   - `Workflow` 新增 `PendingInput *WorkflowInputRequest` (`json:"pendingInput,omitempty"`) 与 `UserAnswers []WorkflowUserAnswer` (`json:"userAnswers,omitempty"`，按 `NodeID` 归档）。
   - **上下文陷阱机制 `workflow/input_trap.go`（新文件）**：
     - `Scheduler.runNode` 为每次节点执行派生 `nodeExecCtx, suspendNode := context.WithCancel(execCtx)` 并注入 `trap := newNodeInputTrap(suspendNode)`；
     - 当节点启用工具回路时（同 `read_node_output` 条件），`Executor` 注入 `ask_user_input` 工具（参数：`question`、可选 1–8 个 `options`、可选 `inputHint`；调用频率受控：若该节点已有对应问题的用户答案在上下文中，提示直接消费答案）；
     - `ask_user_input` 执行时调用 `trap.Trigger(req)`（`sync.Once` 保证并发多工具调用只捕获首个提问）并立即触发 `suspendNode()` 使 `DelegateStream` 干净退出；
     - `Scheduler.runNode` 在 `Execute`/`ExecuteWithFeedback` 返回后**最优先检查 `trap.Request()`**：若非空，不计失败、不重试，将该节点已产生的增量写入刷入 `PriorWrites`、节点置回 `NodePending`、通知 `Scheduler` 暂停派发新节点、等待其它在途节点自然落盘后将工作流置为 `WorkflowAwaitingInput`，向 `interaction.Default()` 注册 `KindWorkflowInput` 问题（若来源为 Telegram/Misskey 且有选项，复用 `interaction.GetPollCreator` 发送原生按钮/投票！）并发布 `EventWorkflowAwaitingInput`。
   - **作答自动唤醒**：
     - 用户通过现有 `POST /api/user-choice/:questionId/answer`、Telegram/Misskey 按钮回调、或新增的 `POST /api/workflows/:wfId/answer`（支持纯自由文本回答）提交答案后，`OnResolved` 钩子（或 `Manager.AnswerInput`）将答案经 `uniqueLabeledDelimiter("USER_INPUT", ...)` 关联存入 `wf.UserAnswers`、清空 `wf.PendingInput`，并自动调用 `Manager.Resume(wfID)` 继续执行该节点！
     - 工作流被 `Terminate` 或 `Steer` 时，自动调用 `interaction.Default().Cancel(pendingInput.QuestionID)` 清理悬挂问题。
3. **打通 PR 8 HITL 审批生产接口（[`agent/stages/hitl.go`](../agent/stages/hitl.go), [`api/botservice.go`](../api/botservice.go), [`api/handler_hitl.go`](../api/)）**：
   - 将 `&stages.DeferredApproval{}` 加入 `dao.Migrate` 统一建表，并在 `DeferredApprovalStore` 新增 `ListPending(ctx context.Context, botID, userID string) ([]DeferredApproval, error)`。
   - 在 `BotService` 新增 `llmStages map[string]*stages.LLMStage`（`StartBot` 注册、`StopBot` 清理）及 `hitlStore stages.DeferredApprovalStore`，暴露：
     - `GET /api/approvals/pending?botId=...`：仅返回归属当前登录用户（校验 `rec.UserID` / Web `Channel`）的 `pending` 审批单（`InputJSON` 经 Vault 脱敏展示）；
     - `POST /api/approvals/:approvalId/resolve`（body `{"decision":"approved"|"rejected","reason":"..."}`）：校验当前用户归属权与目标 Bot 在线后，调用对应 Bot `llmStage.ResumeDeferredApproval`（直接复用 PR 8 的严格参数校验、规范 SHA-256 哈希绑定与 `ErrApprovalNotPending` → HTTP 409 映射）。
   - 默认策略：存量工具默认仍不开启 `RequireApproval: true`（不打断无人值守任务），按需配置启用后即可零改造走完完整审批闭环。

#### 测试与验证
- 新增 `internal/interaction/store_test.go`、`workflow/awaiting_input_test.go`、`api/handler_hitl_test.go`：
  - 验证 `InterruptBySession` 不误杀 `KindWorkflowInput`，`KindSecret` 不落盘明文，重启后未过期 `pending` 问题自动恢复；
  - 真实 `Executor` + mock LLM 调用 `ask_user_input` 工具 → `trap` 立即中止节点流 → 工作流落盘 `awaiting_input` → 提交答案后自动 `Resume` 并将用户答案带围栏注入该节点完成全流程；
  - 验证 HITL `GET /pending` 与 `POST /resolve`：归属校验（跨用户 403）、放行后消费绑定参数重跑、并发二次提交返回 409。
- 校验命令：`go test -race ./dao/... ./internal/interaction/... ./agent/inbound/... ./workflow/... ./agent/stages/... ./api/...`

---

### PR 17：GoalMode 需求级验收清单（`r1..rn`）与确定性证据门控

#### 背景与现状（含自审关键发现）
- GoalMode 终审节点目前只输出单个布尔 `passed`，多要求任务易漏检。
- **自审关键约束**：
  1. `NodeExecutor.Review(ctx, node, product)` 是全仓 40+ 个测试 mock 实现的核心接口，**绝不能修改其函数签名**——应与 PR 3/PR 6 一致通过 `context.Context` 传递验收条目；
  2. 当主审查未在末行吐出 JSON 时，`Executor.Review` 会回退调用无工具收尾 [`Executor.reviewVerdictOnly`](../workflow/executor.go#L455-L569)。**`reviewVerdictOnly` 必须同步感知上下文中的 `AcceptanceCriteria` 并输出 `"criteria"` 数组**，否则每次走收尾提取都会因缺字段白白触发补证重试！

#### 详细改动
1. **需求验收清单模型（[`workflow/types.go`](../workflow/types.go), [`workflow/analyzer.go`](../workflow/analyzer.go), `workflow/criteria.go` 新文件）**：
   - 定义 `AcceptanceCriterion{ID, Text string}` 与 `CriterionVerdict{ID, Status string, Evidence []string, Note string}`。
   - `Workflow` 新增 `AcceptanceCriteria []AcceptanceCriterion` 与 `CriteriaVerdicts []CriterionVerdict`；`dagSpec` 与 `AnalyzeResult` 新增可选 `AcceptanceCriteria []string`（最多 8 条，自动编号 `r1..rn`）。
   - 仅当 `goalMode == true` 时在 `goalModeAnalyzerHint` 中提示分析器生成 `acceptanceCriteria`（若模型未返回或非 GoalMode 则保持空，100% 向后兼容）。`Manager.Steer` 重规划时若用户追加了新要求，支持在保留原条目基础上追加新条目。
2. **双路径同步审查注入与确定性证据门控（[`workflow/executor.go`](../workflow/executor.go), [`workflow/scheduler.go`](../workflow/scheduler.go), `workflow/criteria.go`）**：
   - `ReviewResult` 新增 `Criteria []CriterionVerdict` (`json:"criteria,omitempty"`)。
   - 当 `wf.GoalMode && len(wf.AcceptanceCriteria) > 0` 且当前审查节点为**工作流汇聚终审节点**（无下游节点，即 `len(wf.reverseAdj[node.ID]) == 0`）时，`Scheduler` 通过 `withReviewCriteria(revCtx, wf.AcceptanceCriteria, eligibleNodeIDs)` 注入上下文：
     - **`buildReviewTask` 与 `reviewVerdictOnly` 同步适配**：当 `reviewCriteriaFromContext(ctx)` 非空时，两者均列出 `r1..rn` 与可引用已完成节点列表，要求返回 JSON 包含 `"criteria":[{"id":"r1","status":"satisfied"|"unmet","evidence":["n1"]}]`。
   - **确定性门控函数 `validateCriteriaVerdicts(wf *Workflow, currentNode *DAGNode, verdicts []CriterionVerdict)`**：
     1. **全覆盖检查**：所有 `r1..rn` 必须全部出现，缺失报 `missing_coverage`；
     2. **满足度检查**：任一条目 `status != "satisfied"` 报 `unmet_criterion`；
     3. **真实证据检查**：每条 `satisfied` 必须至少引用 1 个 `Evidence` 节点 ID，且该节点在 `wf` 中存在：（a）若是前序节点，须 `Status == NodeCompleted && Outcome != OutcomeNoop && !Outcome.IsBlocked()`；（b）若是当前自审节点自身，须当前节点产出非空且 `Outcome != OutcomeNoop && !Outcome.IsBlocked()`。捏造不存在的节点 ID 或引用 `noop`/未完成节点一律判 `invalid_evidence`！
   - **纠偏与闭环联动**：
     - 若模型输出 `passed: true` 但仅存在格式/引用缺口（`missing_coverage` / `invalid_evidence`，无 `unmet_criterion`），在 `reviewWithInfraRetry` 外层最多发起 **2 次轻量无工具补证修正**（对齐 NOCA `MAX_ASSESSMENT_CORRECTIONS = 2`，不重跑工作节点）；
     - 若存在 `unmet_criterion` 或 2 次补证后仍不合规，确定性强制覆写 `reviewResult.Passed = false` 并拼装缺失条目的明确修改反馈，交由现有 `reviewLoop` / `goalFeedbackReset` 自动回退对应工作节点重做！
3. **状态接口透出**：
   - 在 [`StatusResult`](../workflow/manager.go#L1145) 透出 `AcceptanceCriteria` 与 `CriteriaVerdicts`，供前端与 `task_detail` 直接展示逐项验收状态。

#### 测试与验证
- 新增 `workflow/criteria_test.go`：
  - 表驱动测试 `validateCriteriaVerdicts`（全覆盖合法通过、漏 `r2`、捏造 `n99`、引用 `noop`/`skipped` 节点、`unmet` 条目、引用当前节点自身）；
  - 验证主审查漏吐末行 JSON 落入 `reviewVerdictOnly` 时仍能正确提取 `criteria` 一次通过；
  - 验证 `passed: true` 但漏引证据时触发 ≤ 2 次轻量补证（工作节点 `execCalls` 不增加），而 `unmet` 条目强制翻转为 `passed: false` 触发 GoalMode 闭环回退；
  - 回归 [`TestWorkflowPrompts_WrittenInEnglish`](../workflow/analyzer_test.go#L348)。
- 校验命令：`go test -race ./workflow/...`

---

## 4. 关键设计决策（待确认项）

> [!IMPORTANT]
> 仅保留 3 个核心产品行为默认值供你拍板（其余工程细节已全部在本次自审中收敛）：
> 1. **PR 9 写节点串行化默认开关**：默认开启（`DisableWriteSerialization=false`），只读/分析节点全并行、写节点按 `WriteScope`（缺省全局 `"*"`）互斥串行，保留配置项可关闭。
> 2. **PR 14 `Steer` 对在途节点策略**：默认优雅等待当前在途节点落盘后再增量重规划（不腰斩写盘节点），显式传 `force: true` 时才立即取消在途节点并走 PR 3 中断对账打标。
> 3. **PR 16 交互与 HITL 默认边界**：默认启用工作流节点 `ask_user_input` 能力与 HITL REST 接口，但存量工具默认仍不强制置 `RequireApproval: true`（按配置按需开启）。

---

## 5. 执行与回归验证准则

1. **分支与提交策略**：每个 PR 独立一个英文 commit（无 `Co-authored-by`，不含生产细节），启动执行时先将本方案同步归档至仓库 `docs/noca-phase2-plan.md`。
2. **分批里程碑全量 `-race` 门禁**：
   - **Batch 1 完成门禁**：`go test -race -count=1 ./config/... ./skill/... ./llm/... ./workflow/...` && `go build -o /dev/null ./cmd`
   - **Batch 2 完成门禁**：`go test -race -count=1 ./dao/... ./workflow/... ./api/...` && `go build -o /dev/null ./cmd`
   - **Batch 3 完成门禁**：`go test -race -count=1 ./dao/... ./internal/interaction/... ./agent/inbound/... ./workflow/... ./agent/stages/... ./api/...` && `go build -o /dev/null ./cmd`

---

## 6. 执行前自审修正记录（2026-12-23）

对照 `thinkbot` @ `de95a2f` 源码逐文件核查后，修正了初版方案中的 10 处隐患：

1. **PR 9 — 消除「先占资源锁、后等 `s.sem` 信号量」死锁/伪阻塞隐患**：现有 [`Scheduler.runNode`](../workflow/scheduler.go#L297) 在 goroutine 内才获取 `s.sem`。已修正为在 `s.mu` 内对 `inFlight < s.maxParallel` 与 `resources.canAcquire(node)` 做原子联合判定，未选中节点保持 `NodePending`；同时为 `WriteScope` 增加 `"."`/`".."` 路径逃逸折叠为全局 `"*"` 写锁的保护。
2. **PR 10 — 明确跨 `Resume` 累计尝试硬上限的执行点**：避免在 `Manager.Resume` 整图入口一刀切拒绝导致正常兄弟节点陪葬，改为在 `runNode` 对 `TotalAttempts >= maxTotalNodeAttempts` 的单节点快速失败，仅单节点显式 `ActionRetry` 重置额度；并在 [`RefineNode`](../workflow/heal.go#L291) 补齐 `clampToolProfile` 防止自愈子节点越级提权。
3. **PR 11 — 适配 `provider_error.go` 隐私脱敏层、流式异步 `*ErrorPart` 与 `ToolDeferral.View()`**：
   - [`ClassifyProviderHTTPFailure`](../llm/provider_error.go#L447) 刻意不将上游自由文本写入 `LLMError.Message`，故改为在分类期对内存 `body` 做纯布尔判定写入 `LLMError.ToolSchemaRejected`，零原文留存；
   - 全部 4 套适配器的 `DoStream` 均异步通过 `Stream` 首包发送 `*ErrorPart`，故在 [`OrchestrateStream`](../llm/orchestrate.go#L708) 增加首包未吐出任何 delta 前的 `*ErrorPart` 拦截与原地静默重试；
   - Schema 净化置于每步 [`td.View()`](../llm/orchestrate.go#L354) 之后，避免被 `ToolDeferral` 从 `td.full` 覆盖回退。
4. **PR 12 — 补齐 `Analyzer` 可见 Skill 白名单并将 `## Verification` 移入 `buildReviewTask`**：防止无目录导致幻觉技能名，同时避免动态技能内容污染 [`buildReviewSystemPrompt`](../workflow/executor.go#L628) 的静态前缀缓存与纯英文提示词单测。
5. **PR 13 — 跨多 `Repository` 实例事务级 CAS 与终态合法元数据写放行**：针对同进程多 `Repository` 实例并存架构（[`repository.go:116-122`](../workflow/repository.go#L116-L122)），要求 `r.db != nil` 时在 DB 事务内读最新行校验；并精确放行保持同一终态不变的 `NeedsContinuation` / `DissociateSessionWorkflows` 元数据落盘。
6. **PR 14 & PR 16 — 修复非终态误触发 `tryDeliverToAgent`、`waitForTerminal` 傻等 18 分钟及 `ActiveGoalModeForSession` 漏判**：
   - [`Manager.runScheduler`](../workflow/manager.go#L568) 改为仅在 `finalStatus.IsTerminal()` 时调用 `tryDeliverToAgent`，并在重启入口重置 `consumed` 标记；
   - [`waitForTerminal`](../workflow/status_wait.go#L137) 遇 `paused` / `awaiting_input` 立即非错误返回且不 `markDelivered`；
   - [`ActiveGoalModeForSession`](../workflow/manager.go#L1735) 扩展覆盖 `analyzing`/`paused`/`awaiting_input`。
7. **PR 14 — 修复多 Bot 下 `WorkflowService.Manager()` 随机遍历 map 选错 Bot 引擎的既有缺陷**：新增 `WorkflowService.ManagerForWorkflow(wfID)` 按 `wf.BotID` 精确路由至 `botSvc.WorkflowEngine(wf.BotID)`。
8. **PR 15 — 明确 `workflow_events.seq` 由 SQLite `AUTOINCREMENT` 统一分配并增加单工作流 2000 条自动裁剪**：消除多 Bot `Manager` 并发写序号冲突与长循环磁盘膨胀风险。
9. **PR 16 — 修复 `ask_user_input` 工具错误被 `llm.executeTools` 吞掉、`Ingress.InterruptBySession` 误杀与 `BotService` 缺 `LLMStage` 索引三处问题**：改用 `withNodeInputTrap` + 节点子 `context` 取消立即退出 `DelegateStream`；新增 `KindWorkflowInput` 豁免聊天插话中断；在 `BotService` 维护 `llmStages[botID]` 并做严格用户归属校验。
10. **PR 17 — 保持 `NodeExecutor.Review` 接口零破坏并同步适配 `reviewVerdictOnly` 收尾调用**：通过 `context.Context` 注入验收清单，并在 [`reviewVerdictOnly`](../workflow/executor.go#L511) 同步提取 `criteria`，避免主审查漏末行 JSON 时白白消耗补证次数。
