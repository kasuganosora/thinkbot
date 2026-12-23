# NOCA vs thinkbot 对照分析与优化方案

> 对照仓库：`NVIDIA/NOCA` tag `v0.0.2`（commit `0807956d52a0da2664259973ceb5d1e9122dd00f`，2026-12-23 发布）
> 参考资料：[论文 arXiv:2612.29645](https://arxiv.org/abs/2612.29645) · [官方文档](https://docs.nvidia.com/noca/)
> thinkbot 基线：`master` `2136d240024e067833af178aa4028c2fd0981743`
> 关联文档：`docs/gh-aw-workflow-comparison.md`、`docs/workflow-enhancement-plan.md`
> **复核状态**：已独立回源核对两仓源码，并对首次分析与二次深挖中的偏差做了修正。见文末「独立复核记录」。
> **授权与边界**：仅借鉴设计与工程思想并独立实现，不复制 NOCA 源码。

---

## 0. 核心结论

`thinkbot` 已经具备 NOCA 的大部分骨架，且在**循环/停滞检测、大输出落盘、配额熔断、确定性节点 grader、最小权限 profile** 上比 NOCA 更强或更实用。最值得从 NOCA 借鉴的不是它的三域运行时（OpenShell / 多 VM / 三个独立控制器），而是四条约束思想：

1. **提议与决定权分离**：模型只提议计划、参数与评估，状态机、预算、审批和完成判定由确定性代码掌握。
2. **崩溃后先对账，不盲目重放**：运行中被中断的任务先打标并提示核对现状，而不是静默清空重跑。
3. **显式处理坏参数与残缺计划**：解析失败和异常输出要显式报错或标注，不能悄悄吞错继续往下走。
4. **结构化紧凑账本 + 显式边界**：步骤间用紧凑摘要与数据围栏传递上下文，避免原文堆砌与指令污染。

按收益和风险排序，优先落地 8 个独立小 PR（多数无需数据库迁移）：收紧 `servers.json` 权限 → 显式处理 9 处工具参数 JSON 解析错误 → 中断节点打标与先对账提示 → 闭合 `<result>` 下残缺计划漏节点检测 → 上游上下文 untrusted 围栏 → 结构化账本 → 完成态 `Caveats` → 审批绑定（启用 HITL 前完成）。

---

## 1. NOCA v0.0.2 源码级核心机制

以下均已直接核对 `NVIDIA/NOCA` `0807956` 源码：

### 1.1 提议与决定权分离、预算事前记账、CAS 落盘
- `agent/docs/architecture.md` 明确编排器是任务状态的唯一权威，模型只提议和汇报。
- `store.py:513` `reserve_model_request` 在**发出模型请求前**就把 `used_requests + 1`、`revision + 1` 并写入 `model_request_started` 事件，保证进程被杀不会丢计数。
- 单步 substep 计数来自 `MAX(json_extract(payload,'$.substep'))`，重启可恢复。
- `orchestrator.py:245` `resume()` 中（`:265–268`）将 `request_limit`、`step_limit`、`substep_limit` 取 `min(saved, current)`（`request_limit` 在非 `None` 值间取 min），同时恢复 `unattended_recoveries`、`assessment_corrections`、`evidence_recovery_used`（`:273, 277, 278`），确保纠偏次数按计划累计而非每次 resume 刷新。
- `store.py:335` `save_progress` 校验 `expected_revision`（`:378`）；存在 `pending` 或 `answered` 的请求（`pending_requests`，`:468–475`）时拒绝标 `succeeded`；`status == "failed"` 或 `require_no_controls` 时若仍有待处理 pause/stop/replan 控制则拒绝落盘（`:431–435`）。
- **配置指纹**：`Orchestrator._configuration()`（`orchestrator.py:157–181`）对排除 `state_dir`、`limits`（并按条件剔除 `mcp` 与部分模型字段）后的设置 JSON 计算 sha256，写入 `checkpoint["configuration"]`（`_save`，`:549`）；`resume()` 发现不一致时拒绝恢复并返回 `configuration_changed`（`:254–255`）。

### 1.2 动作分类、资源冲突串行化、崩溃恢复
- **只读白名单**：`executor.py:121` `_READ_ONLY_TOOLS` 配合按工具定义的 `_READ_ONLY_COMMANDS`；`read_only_call`（`:134–136`）将未知工具/命令一律视为可能有副作用。`needs_approval`（`:139–142`）让所有浏览器调用均需审批。
- **in-flight 生命周期**：`before_tool_execute`（`:522`）仅在取消与审批检查通过后标记 in-flight；`ModelRetry` 在 `wrap_tool_execute`（`:537–539`）中清除标记；若服务端报告可能已产生副作用，`on_tool_execute_error`（`:556–558`）将该调用升级为非只读。
- **checkpoint 存储**：`_save`（`orchestrator.py:540`）计算 `checkpoint["in_flight"]`（`:553`），`read_task`（`store.py:653`）经 `json_extract` 读回（`:656–658`）。
- **并发资源锁**：`resources()`（`orchestrator.py:33–37`）映射 `computer_use → {desktop, terminal, workspace}`、`browser_use → {desktop}`、`terminal_use → {terminal, workspace}`；组 batch 循环（`:862–876`）跳过与已持有资源重叠的就绪步骤。
- **并行取消**：`_execute_batch` 在出现 `human_request`、`uncertain_call_id`（`:1038–1039`）或待处理控制（`:1048–1049`）时置位 `cancel`，兄弟步骤在下一次取消检查点（`executor.py:466`）协作停止。
- **替换计划与防原地重来**：`_validate_replacement`（`orchestrator.py:765–782`）拒绝 `unchanged_failed_plan`、`step_id_already_attempted` 与 `unchanged_plan`（但 `_review_replacement` `:731–735` 在 `reviewed_interruptions` 置位时允许 `unchanged_plan`）。`LOW_BUDGET_FRACTION = 0.15`（`:105`）。
- **恢复流程**：`orchestrator.py:245–417`；`_recover_unattended`（`:418`，上限 `MAX_UNATTENDED_RECOVERIES = 3`，`:44`）；`_prepare_recovery`（`:447`）设置 `approve_tools=False` 与 `require_reapproval=True`（`:470–471`）。
- **单实例锁与幂等**：`Store.runner`（`store.py:217`）在 `runner.lock` 上加非阻塞排他 `flock`；`controllers/computer_controller/core/idempotency.py`（约 `:340`）在重复 `idempotency_key` 的 principal、route、canonical request hash **或** service instance 任一不一致时返回 `conflict`。

### 1.3 证据门控、紧凑账本与分页读取
- **图校验**：`planner.py:64–78` `Plan.valid_graph` 使用 `TopologicalSorter` 拒绝重复 ID、未知依赖与环；`RequirementOutcome` 在 `:99`，`repair_plan_arguments` 在 `:126`。
- **完成判定**：`eligible_evidence`（`orchestrator.py:48`）、`completion_errors`（`:67`）、`MAX_ASSESSMENT_CORRECTIONS = 2`（`:42`）、`_restorable_steps`（`:747`）。`NON_EVIDENCE_TOOLS` 定义在 `executor.py:124`（含 `step_details`、`load_capability`、`search_tools`）。`r1..rn` 编号由 `completion_errors` 分配，而非保存在 `Plan.requirements`（字符串列表）中。**注意**：「旧证据被后续步骤覆盖失效」仅写在 assessor prompt 中（`planner.py:404–409`），代码未做强校验。
- **截断计划重试**：`planner.py:485–563` 对截断规划附简短提示并重试，不默默接受残缺计划。
- **紧凑账本**：`ledger.py` 定义 `BRIEF = 240`、`EVIDENCE = 2000`、`TAIL = 3`（`:17–19`），按 `full` / `dependency` / `summary` 三档渲染；`dependencies()`（`:73`）做传递遍历；`step_details`（`:105`）按 6000 字符分页。

### 1.4 模型兼容配置、保守参数修复与单次 Schema 退避
- `compatibility.py:17–27` 集中管理模型族开关：`coordinate_scale = 1000`（nemotron、`gemma-4-31b`、qwen3.6、`qwen3.5-35b`）、`flat_actions`（`_QWEN_FLAT`）、`omit_tool_patterns`（`kimi-k3.1-pro`、`deepseek-v4.1-flash-1214`、`glm-5.3-flash`）、`constrained_planner_schema`、`repair_json_arguments`、`retry_without_patterns`、`retry_flat_actions`、`parallel_tool_calls = False`（nemotron）、`force_tool_calls = False`（nemotron 在特定 endpoint 走 chat）、`verify_in_place`（qwen36）。
- `argument_repair.py` `decode_json_strings` 只做严格 JSON 解码（拒绝重复 key 与非有限数），递归深度 ≤ 24、schema 展开 ≤ 128；跳过允许字符串、未知类型、非本地 `$ref`、`prefixItems`、开放 `additionalProperties` 和 `patternProperties` 的字段；**MCP 工具在 `audit.py:200–203` 被显式跳过**（因审批绑定精确参数）。
- `model_compat.py:178` `rejected_schema` 要求 HTTP 400/422 且错误信息明确报 tool schema 不支持，`audit.py:265–274` 仅在 `schema_mode is None` 时切换一次（`omit_patterns` / `flat_actions`）；另有 `computer_action` 校验失败触发 `flat_actions` 的路径（`audit.py:212–219`）。

### 1.5 上下文压缩、边界提示与 Go Host 细节
- **压缩**：`compaction.py` 默认关闭（`config.py:210–211`、`executor.py:919–920` 均为 `None`），图像超过 `MAX_IMAGE_BYTES = 20_000_000`（`:23`）也会触发，连续摘要失败上限 `MAX_SUMMARY_FAILURES = 3`（`:227`）。
- **不可信数据边界**：`profiles.py:19`、`executor.py:929`、`executor.py:856` 和 ledger NOTE（主要是 prompt 级约束）。注：`planner.py:300` 约束的是不要把执行环境指令当额外用户目标；`docs/router-guardrails.md` 是 NeMo Guardrails 用户输入检查，二者不应混称工具输出 untrusted 围栏。
- **Go Host 可借鉴细节**：
  - `internal/relay/ledger.go`：`modernc.org/sqlite`（`:18`）、pragmas（`:47`，含 `busy_timeout(10000)`、`secure_delete(ON)`）、`SetMaxOpenConns(1)`（`:52`）、`O_EXCL` `0600` 创建（`:63`）、`nonces` 表（`:82`，由 `authentication.go:49–52` 处理）。
  - `internal/relay/approval.go`：参数变更报 `relay_approval_changed`（`:26, 47`），`Now()+4*3600` 过期（`:53`）。
  - `internal/relay/protocol.go:24`：`MaxFrame = 16 MiB`。
  - `internal/operationjournal/store.go:151`：`durableCreate`（临时文件 + hardlink 防覆盖 + 目录 fsync）。
  - `internal/mcphost/schema_cache.go`：sha256 缓存校验器，最多 128 项，超过 64 KiB 不缓存。
  - `internal/harnesscli/client.go:168`：`EventsAfter` 游标增量拉取事件。
- **审计注记**：通过 grep 检索，未在 NOCA 中发现重复工具调用检测器或将大工具输出落盘并把指针交回模型的机制（`task_command.py:17, 88–89` 对每流设 1 MiB 上限并报 `local_command_output_limit`；历史和截图文件属于存储，不是上下文指针）。

---

## 2. thinkbot 现状对照（`master` `2136d24`）

### 2.1 已具备且无需重复建设的能力
- **DAG 校验**：`workflow/dag.go:108` `ValidateDAG` 检查重复 ID、未知依赖与环；`analyzer.go` 将错误回传模型重试。
- **结果分类与确定性评估**：`workflow/outcome.go` `NodeOutcome` 与 `workflow/graders.go`。
- **完成断言检查**：`agent/pipeline/claim_check.go` 不一致时回环重跑；`agent/stages/completion_claim.go` 仅告警；`api/execution_record.go` 提供 `<execution_record>`。
- **延迟加载**：`mcp/client.go:297` 设置 `DeferredLoad`，配合 `llm/tool_defer.go`；技能按需发现。
- **游标回放**：`/api/chat/resume?sinceSeq=` 与内存环形缓冲 `MemoryEventBus`（默认 10000，`agent/outbound/eventbus.go:320`）。
- **模型兼容雏形**：`llm/openai/chat.go:623` `normalizeToolParameters`（为对象 schema 补空 `properties`）；`llm/tool_choice_policy.go` `NormalizeToolChoice`（目前仅改写 `deepseek-` 前缀模型的 `required`）。
- **沙箱与凭据隔离**：`thinkbot-channel` 一次性 `0600` token、常量时间校验（`sandbox/channel/server.go:391`）、路径 jail；`secret/vault.go` 占位符。
- **SQLite 与测试基线**：`db/db.go:18` 已启用 `WAL`、`_busy_timeout=5000`、`SetMaxOpenConns(1)`，`dao/migrate.go` 使用 `AutoMigrate` + 幂等 `ensureColumns`；`workflow/` 已有 41 个 `_test.go`（含 `resume_test.go:439` `TestResumeConcurrentDoesNotDuplicateScheduler` 与 `continuation_recovery_test.go:74` `TestRecoverContinuations_OnlyInterruptedAndOnlyOnce`）。

### 2.2 thinkbot 当前优于或更实用之处
这些能力**不要**向 NOCA 退化：
1. **三层循环/停滞/重复检测**：`llm/orchestrate_loop.go`、`llm/tool_guard.go`、`agent/pipeline/loop_detection.go`、`llm/repetition_guard.go`、`llm/compaction.go:543`（`doom_loop` 跳过）。
2. **大工具输出落盘留指针**：`llm/tool_truncate.go:257` + `llm/reduction.go`。
3. **配额熔断与定时恢复**：`workflow/manager.go:754+`（`resumeQuotaInterrupted`）、`:685` / `:630` quota watchdog 与 sweeper。
4. **review feedback 显式 untrusted 围栏**：`workflow/executor.go:577–588`（注：`:575–576` 的 `prevResult` 未加围栏）。
5. **节点最小权限 tool profile** 与 shell 可靠性信号（OOM/killed/truncated）。
6. **快照式聊天流恢复**：`api/handler_chat.go:118`（`streamPersistInterval = 2s`）+ 工具调用/结果事件即时保存 UI 快照（`chat_stream.go:105, 159, 442`）+ 启动时 `MarkStreamingStale`（`chat_history_service.go:399`，`module.go:141` 调用）。注：这些是 UI 快照而非执行检查点。

### 2.3 已核对的关键缺口
| 领域 | 位置 | 实际行为与风险 |
|---|---|---|
| 并发共享工作区 | `workflow/scheduler.go:104–109,564–600`、`write_conflict.go:89–150`、`sandbox/tools.go:727,856,921,993` | 默认 `MaxParallel = 3` 共享同一 bot 工作区；`detectAndReportWriteConflicts` 只日志/发事件/落盘，不阻断；仅 4 个文件工具记写入，`sandbox_exec`/`run_code` 不记写入。 |
| 无 revision 落盘 | `workflow/scheduler.go:1094`、`repository.go:48` | `persist()` 通过 mutex 调 GORM `Save`，无乐观锁版本检查。 |
| 崩溃恢复与 Resume 重置 | `workflow/manager.go:962–971`、`workflow/resume.go:147–165` | 崩溃恢复将 `running`/`reviewing`/`ready` 重置为 `pending`，清 `Error`/`RetryCount`/`StartedAt`（保留 `IterationCount`）；`resetUnfinishedNodes` 重置所有非 completed 节点（含 failed/skipped），并清 `StartedAt`/`CompletedAt`/`RetryCount`/`IterationCount`（保留 `WrittenOps`）。两者均不清 `GoalIteration`。 |
| 写入记录时机滞后 | `workflow/executor.go:214,332,406`、`:244–248` | `recordWrittenPaths` 只在 `DelegateStream` 返回后合并写入；`annotateHardKill` 仅在看门狗强杀时附加 `writtenArtifactSummary`。 |
| 重试无历史写入提示 | `workflow/scheduler.go:342,389–417` | `retry.Do` 回调只用 `BuildUpstreamContext` + `node.Task`（或 goal-mode `loopFb`）重建任务，不读取 `WrittenOps`/`RetryCount`/上次错误。 |
| 闭合 `<result>` 下残缺计划漏节点 | `workflow/analyzer.go:847,891,983` | `parseDAGSpec`（`:848`）依赖 `modelJSONPayload` 隔离 JSON。无 `</result>` 的真 token 截断会报 `errNoResultTag`（`:712–713`）并走重试提示（`:490–493`）；但**当模型输出了闭合 `<result>…</result>` 而内部 JSON 缺损/被截断时**，`recoverTruncatedDAGNodes`（`:983`）会保留已解析节点；若被丢弃的是叶子节点，`ValidateDAG` 仍通过。 |
| 上游输出无围栏 & 字节截断 | `workflow/dag.go:356,366,387–388` | 总上限 8000、单上游上限 4000（按字节计，切片可能切断多字节 UTF-8 字符）；仅直接依赖；无 untrusted 围栏。 |
| 完成态缺少保留意见 | `workflow/scheduler.go:1140–1172` | `computeFinalStatus` 仅看节点状态和 `Outcome`（terminated → `terminated`；任意 `failed` 且 `Outcome != OutcomeOK` → `failed`；全 completed/skipped → `completed`；否则 `failed`）。 |
| 9 处工具参数 JSON 解析吞错 | `openai/chat.go:259,707`、`openai/adapter.go:124,693`、`grok/adapter.go:166,415`、`anthropic/adapter.go:180,246,606` | 忽略 unmarshal 错误导致 `Input` 保持 `nil`。视具体工具实现，可能以空/nil 参数执行，或被对象校验拒绝（如 `sandbox_exec` 在 `sandbox/tools.go:292–294` 返回 `"invalid input: expected object"`，未告知模型 JSON 格式有误）。注：`anthropic/tool_use.go:441` 属另一套注册表，会返回错误。 |
| 审批机制休眠且未绑定参数 | `agent/stages/llmroute.go:2277,2307`、`llm/orchestrate.go:216,1342–1343`、`hitl.go:107–116`、`botservice.go:3940–3943` | `ResumeDeferredApproval` **无生产调用方**，无非测试代码设 `RequireApproval: true`，未接线 `ApprovalHandler`。且 `PreApprovalMap` 仅按工具名匹配、消费后不删除；resume 会通过 `ProcessSync` 重放 `MessageJSON`，`ToolCallID` **必然重新生成**；`MarkResolved` 更新条件无 `status='pending'`，存在 check-then-act 竞态。 |
| MCP 配置权限过宽 | `mcp/botstore.go:27,30,62,72` | `SaveBotServers` 以 `0755` 创建目录、`0644` 写入 `data/mcp/{botId}/servers.json`（含 `Env`/`Headers`）。且 `MkdirAll` / `WriteFile` 不会收紧已存在目录/文件的权限。 |
| 进程内提问不持久 | `internal/interaction` | `user_choice` 等提问保存在内存 map 中，重启丢失。 |

---

## 3. 涉及的现有 Go 类型与函数签名

供实现与评审对齐（均来自当前 `master` `2136d24`）：

- `DAGNode`（`workflow/types.go:55–126`）：含 `ID`、`Name`、`Task`、`SystemPrompt`、`Dependencies`、`Review`、`ReviewPrompt`、`MaxRetries`、`MaxIterations`、`ToolProfile`、`Feedback`、`Status`、`Result`、`Error`、`RetryCount`、`IterationCount`、`StartedAt`、`CompletedAt`、`ReviewFeedback`、`ReviewHistory`、`LoopFeedback`、`Outcome`、`OutcomeReason`、`WrittenOps map[string][]string`。
- `Workflow`（`workflow/types.go:136–235`）：含 `ID`、`Status`、`Requirement`、`Nodes []*DAGNode`、`CreatedAt`、`StartedAt`、`FinishedAt`、`Error`、`BotID`、`SessionID`、`AnalyzeMessage`、`UpdatedAt`、`GoalMode`、`GoalIteration`、`GoalMaxIterations`、`QuotaResumeAt`、`QuotaBreaks`、`WriteConflicts []WriteConflict`、`NeedsContinuation`、`ContinuationInjectedAt`、`ContinuationRecoveries`、`Origin`（未导出索引字段标 `json:"-"`）。
- `ToolCall`（`llm/tool.go:178`）与 `StreamToolCallPart`（`llm/stream.go:110`）：均携带 `ToolCallID string`、`ToolName string`、`Input any`（PR 2 同步扩展 `RawArguments string`、`ArgsParseError string`，并在 `StreamResult.ToResult()` 与 `OrchestrateStream` 中透传）。
- 审批相关：
  - `type PreApprovalMap map[string]ToolApprovalResult`（`llm/orchestrate.go:216`，PR 8 升级为绑定 `InputHash` + 原子单次消费）
  - `func (s *LLMStage) ResumeDeferredApproval(ctx context.Context, approvalID, decision, reason string) error`（`llmroute.go:2277`）
  - `func (s *gormDeferredApprovalStore) MarkResolved(ctx context.Context, approvalID, decision, reason string) error`（`hitl.go:107`）
  - `DeferredApproval` 存储 `ToolName`、`ToolCallID`、`InputJSON`、`MessageJSON`。
- 工作流函数：
  - `func BuildUpstreamContext(wf *Workflow, node *DAGNode) string`（`dag.go:366`）
  - `func recoverTruncatedDAGNodes(raw string) (*dagSpec, bool)`（`analyzer.go:983`）
  - `func parseDAGSpec(raw string) (*dagSpec, error)`（`analyzer.go:847`）
  - `func ValidateDAG(nodes []*DAGNode) error`（`dag.go:108`）
  - `func resetUnfinishedNodes(wf *Workflow) int`（`resume.go:147`）

---

## 4. Go 级改造方案与 PR 拆分路线

按独立可合并、低爆炸半径排序。提交信息使用英文、不加 `Co-authored-by`、不包含生产细节。

### PR 1：`servers.json` 权限收紧（P2，最小先行）
- **改动**：
  - `mcp/botstore.go:62, 72` 将 `MkdirAll` 改为 `0o700`，保存时改为同目录临时文件 `0o600` + `os.Rename` 原子落盘，并显式 `os.Chmod` 父目录为 `0o700`、目标文件为 `0o600`（防止已有宽权限文件/目录在覆写后残留旧 mode）。
  - 新增 `TightenBotStorePermissions()`（扫描 `data/mcp` 及其子目录与 `servers.json`，跳过符号链接，对齐 NOCA `private_unix.go` 思路，将目录收紧到 `0o700`、文件收紧到 `0o600`），并在进程启动入口 `cmd/main.go` 及 `agent/bot/user_mcp.go` 启动加载时调用。
- **验证**：单测验证新建、覆写及存量宽权限文件 mode 为 `0600`、目录 mode 为 `0700`，且不跟随符号链接。

### PR 2：显式处理 9 处工具参数 JSON 解析错误（P1-1）
- **改动**：
  - 给 `ToolCall`（`llm/tool.go:178`）和 `StreamToolCallPart`（`llm/stream.go:110`）同步增加 `RawArguments string`、`ArgsParseError string`，并在 `StreamResult.ToResult()`（`llm/stream.go:255`）与 `OrchestrateStream`（`llm/orchestrate.go:758`）中透传——否则 5 处流式解析点会丢字段。
  - 抽统一 helper `llm.ParseToolArguments(raw string) (any, error)` 覆盖全部 9 处调用点（`openai/chat.go:259,707`、`openai/adapter.go:124,693`、`grok/adapter.go:166,415`、`anthropic/adapter.go:180,246,606`）。
  - 使用严格 `json.NewDecoder` token 校验拒绝任意层级的重复 key（Go 标准 `json.Unmarshal` 默认静默覆盖重复 key）；仅在三种安全场景做保守修复：字符串外尾逗号、所有字符串已闭合时末尾缺失 `}`/`]` 且补全后可严格解析、顶层字符串本身包裹合法 JSON 对象；**绝不**修复重复 key 或截断的字符串值。
  - 编排层 `executeTools` 在审批检查与执行之前优先拦截 `ArgsParseError != ""`：不执行工具、不触发审批，返回明确错误（先经 `secret.Default().Redact` 脱敏后再按 UTF-8 rune 截断前 200 字符原始输入）；在 `toolGuard` 中记录每工具连续参数解析错误（`guardCallSignature` 纳入 `RawArguments` 避免不同坏参数撞签名），连续 2 次后由 `tool_guard` 在本轮禁用该工具，合法调用则清零计数。
  - 回放兼容：`buildStepMessages`（`llm/orchestrate.go:1203`）对 `ArgsParseError != "" && Input == nil` 的工具调用回放为 `map[string]any{}`，避免下一轮请求向 OpenAI/Grok 发送 `"null"` 或向 Anthropic 发送缺省 `input` 导致 HTTP 400。
  - 边界：空/纯空白参数对无参工具维持 `map[string]any{}`；合法但非对象的 JSON 保持现有行为。
- **验证**：覆盖 helper、4 套适配器（流式+非流式）与编排层表驱动单测（畸形、截断字符串、尾逗号、缺闭合括号、双重编码、空参数、重复 key、vault 脱敏、2 次熔断与回放安全），断言 `ArgsParseError` 置位且工具未被调用。

### PR 3：中断节点打标与先对账提示（修正版 P0-2）
- **改动**：
  - 在 `DAGNode` JSON 中新增 `InterruptedRuns int`、`InterruptedAt *time.Time`、`PriorWrites map[string][]string`（免 DB 迁移），并在 `NodeFlat` 透出 `InterruptedRuns` / `InterruptedAt`。
  - 新增 `markInterrupted(n)`，**必须在 `resetUnfinishedNodes` 或崩溃恢复清空 `StartedAt` 之前调用**（并快照 `WrittenOps` 到 `PriorWrites`）。触发条件：崩溃恢复中为 `running`/`reviewing`；`Resume` 中为 `running`/`reviewing` 或 `StartedAt != nil` 的 `skipped` 节点；从未启动的 `ready` / 未启动 `skipped` 节点不打标。
  - **并发安全修复**：`scheduler.go:401–411` 原先无锁原地覆盖 `node.Task = effectiveTask`，与并行节点/防抖落盘的 `cloneWorkflow` 构成 data race 且会把 8000 字符上游上下文误持久化进 `node.Task`。改为构造节点浅拷贝 `execNode` 传入 `Executor`，并在 `s.mu` 锁保护下合并 `WrittenOps`。
  - `scheduler.go:395` 注入对账提示时**不能**只在 `if taskContext != ""` 分支内拼接：当 `node.InterruptedRuns > 0 || len(node.PriorWrites) > 0 || len(node.WrittenOps) > 0`（覆盖崩溃中断、终止续跑、配额熔断后半途恢复、以及 `retry.Do` 重试时已有写入）时，无论有无上游上下文都附加不超过 1500 rune 的英文对账说明，复用 `writtenArtifactSummary` 并将路径以随机定界符 `<<<PRIOR_WRITES_<hex>>>>` 包裹为 untrusted 数据；首次正常执行节点保持 `node.Task` 原样不变。
  - 为 `writeRecorder` 增加基于增量游标的 `drainOps()` 与防抖回调（通过 ctx 注入 scheduler 的落盘钩子，每 ~1 秒最多触发一次持锁合并 + `persist()`，并在 `Execute`/`ExecuteWithFeedback`/`Review` 结束时关闭定时器并做最终 drain，确保每条写操作不重复计数；同时注明 `sandbox_exec`/`run_code` 仍不记写入）。
- **验证**：构造 `running` 且 `WrittenOps` 为空的节点跑 `recover` 断言被打标；`ready` 与未启动 `skipped` 节点不被打标；`Resume` 仅标记已启动的 `skipped` 节点；验证防抖写盘不重复计写且 `go test -race` 通过；用 fake executor 分别在有无上游上下文、重试带写入下断言对账提示出现且原 `node.Task` 未被污染；回归现有 `resume_test.go`。

### PR 4：闭合 `<result>` 下残缺计划漏节点检测（新 P0）
- **改动**：
  - 在 `dagSpec` 中新增 `Partial bool`（`json:"-"`，保持 `parseDAGSpec` 现有签名兼容全部测试与调用方），同时修复 `analyzer.go:873–875` 未闭合代码块去前缀作用于空串的既有 bug。
  - 区分“无 `</result>` 的真截断”（已走 `errNoResultTag` 重试）与“闭合 `<result>…</result>` 内 JSON 缺损经 `recoverTruncatedDAGNodes` 部分挽救”（置 `spec.Partial = true`）。
  - 新增 `Analyzer.AnalyzePlan` 返回 `*AnalyzeResult{Nodes, Partial}`（原 `Analyze` 保留为兼容包装）。在 `AnalyzePlan` 中：
    - 当 `spec.Partial == true` 且 `attempt < maxAttempts` 时，附精简重试提示并重试（`ToolBudgetError` 分支 `:447` 同样不得在非末次尝试提前吞下 `spec.Partial`）；
    - 仅在末次尝试且 `ValidateDAG` 通过时才接受部分计划，并置 `Workflow.PlanPartial = true`；若保留节点依赖了丢失节点，`ValidateDAG` 失败并报错。
  - 单次自愈 `RefineNode`（`workflow/heal.go:280`）无重试循环，遇 `spec.Partial == true` 直接拒绝，避免用残缺子图替换失败节点。
  - 在 `Workflow`、`StatusResult` 与 `workflowContinuationText` 中透出 `PlanPartial`。
- **验证**：用闭合 `<result>` 内截断叶子节点的夹具断言触发重试，末次接受时 `PlanPartial == true`；被保留节点依赖了丢失节点时断言 `ValidateDAG` 失败并重试；`RefineNode` 遇残缺 JSON 返回错误。

### PR 5：上游上下文与前序结果加 untrusted 围栏（新 P1）
- **改动**：
  - 将 `workflow/sanitize.go` 的 `uniqueDelimiter` 泛化为 `uniqueLabeledDelimiter(label string, inputs ...string)`：保留 `uniqueDelimiter` 输出 `<<<REVIEW_FEEDBACK_<32hex>>>>`（兼容既有 `sanitize_test.go` 恰好出现 2 次的隔离断言），`prevResult` 使用 `<<<PREVIOUS_OUTPUT_<32hex>>>>`，上游上下文使用 `<<<UPSTREAM_DATA_<32hex>>>>`，对账写入使用 `<<<PRIOR_WRITES_<32hex>>>>`。
  - `buildIterationTask`（`workflow/executor.go:563`）同时为 `prevResult` 清洗不可见/控制字符并加上随机定界符与 UNTRUSTED DATA 声明。
  - `BuildUpstreamContext`（`workflow/dag.go:366`）为每段上游输出加上随机定界符与“仅作数据”声明；所有截断严格按 UTF-8 rune 边界进行并计入围栏与头部长度，上游段总预算仍锁 8000 rune（`[Your Task]` 与 `node.Task` 永不截断）。
- **验证**：上游结果与 `prevResult` 包含字面分隔符、伪造指令及多字节中文边界时，均保持在围栏内、保留合法 UTF-8，且既有 `sanitize_test.go` 与 `dag_test.go` 全绿。

### PR 6：结构化紧凑账本（P1-2，依赖 PR 5）
- **改动**：
  - 参考 NOCA `ledger.py`（`BRIEF = 240`、`EVIDENCE = 2000`、`TAIL = 3`）重构 `BuildUpstreamContext`：保留 `[Upstream Task Results]` 与 `[Your Task]` 外壳及空依赖/无完成节点时返回 `""` 的既有契约；跳过 `pending`/`ready`/`running`/`reviewing` 节点。
  - 按 DAG 传递依赖（BFS）分级渲染：每个节点先输出一行紧凑头部（`id(name) [status=..., outcome=..., reason=..., writes=...]`），直接依赖优先、传递依赖次之各给最高 2000 rune 的围栏摘录，其余已结束非依赖节点仅给单行头部 + 最高 240 rune 简要围栏摘录，总预算严格锁 8000 rune。
  - 补充只读分页工具 `read_node_output`（参数 `nodeId`、`offset`、`limit`，单页上限 6000 rune，对齐 NOCA `step_details`），在节点 SubAgent 已启用工具时随工作流只读快照注入，方便按 offset 拉取被截断的上游完整产出。
- **验证**：菱形 DAG（直接+传递依赖）、失败/降级依赖、非依赖已完成兄弟节点、预算溢出与分页读取单测（含越界与未知 nodeId 错误）。

### PR 7：完成态保留意见 `Caveats`（P1-3）
- **改动**：
  - 在 `Workflow` JSON 与 `StatusResult` 新增 `Caveats []string`（免迁移），由 `computeFinalStatus`（`scheduler.go:1140–1172`）调用 `computeWorkflowCaveats` 统一计算并覆盖写入（`Resume` 与 `restartFromNode` 重跑前清空旧值），汇总：`PlanPartial`、`completed` 节点的 `partial`/`noop` 降级结果、存在 `InterruptedRuns > 0` 的节点、`WriteConflicts`（标明是否 destructive）。
  - 在 `StatusResult`、`EventWorkflowCompleted` 事件与 `workflowContinuationText`（`api/botservice.go:5286`）中透出 `Caveats`，提示续跑 agent 如实向用户交代保留意见。
- **验证**：表驱动终态测试覆盖各保留原因单独及组合场景，并断言 `StatusResult` 与 `workflowContinuationText` 均包含保留意见。

### PR 8：审批参数绑定与原子消费（P0-1，启用 HITL 前完成）
- **改动**：
  - 新增 `llm.CanonicalInputHash(input any) (string, error)` 与 `llm.CanonicalInputJSONHash(rawJSON string) (string, error)`：递归规范化 JSON（排序 key、去空白，`nil`/`""`/`"{}"` 归一为 `"{}"`）后取 SHA-256，非法 JSON 返回错误（fail-closed）。
  - 将 `PreApprovalMap` 升级为 `map[string]*PreApprovalEntry`（携带 `ToolApprovalResult`、`InputHash string` 与 `consumed atomic.Bool`），提供 `Consume(toolName string, input any) (ToolApprovalResult, bool)`：要求工具名一致、`InputHash` 非空且完全相等，并以 `CompareAndSwap(false, true)` 单次原子消费；任一不匹配或已消费均回退到常规 `ApprovalHandler`。
  - `gormDeferredApprovalStore.MarkResolved`（`hitl.go:107`）改为 `UPDATE ... WHERE approval_id = ? AND status = 'pending'`，当 `RowsAffected == 0` 时返回显式哨兵错误 `ErrApprovalNotPending`。
  - `LLMStage.ResumeDeferredApproval`（`llmroute.go:2277`）在调用 `MarkResolved` 前严格校验 `decision` 仅为 `"approved"` 或 `"rejected"`（修复未知值静默落入 `approved` 的隐患），并按 `rec.InputJSON` 绑定 `InputHash`。
- **验证**：同工具不同参数不被自动放行（回退审批）；第二次同参调用再次请求审批；空 `InputHash` 拒绝匹配；非法 `decision` 报错且不改库；并发两次 `MarkResolved` / `ResumeDeferredApproval` 仅一次成功。

### PR 9（可选 P2 打包项）
- **恢复保留预算**：讨论并明确人工 `Resume` 是否仍清零 `IterationCount`（当前崩溃恢复已保留 `IterationCount`，两者均未清 `GoalIteration`）。
- **集中式模型兼容表**：将 `NormalizeToolChoice`（仅 `deepseek-`）和 `normalizeToolParameters` 收拢成按模型族配置的 struct。
- **工作流事件持久化**：新增 `workflow_events` 表和 `?after=seq` 增量接口，弥补纯内存环形缓冲重启丢失问题。
- **持久化 `user_choice`**：为 `internal/interaction` 增加持久化存储，避免重启丢失等待中的提问。

---

## 5. 明确不建议照搬的部分

- **OpenShell、多 VM、SSH 传输**：NOCA 面向多台桌面目标机，`thinkbot` 是一 bot 一容器模型。
- **三个独立目标控制器服务**：`thinkbot` 浏览器走容器内 MCP、命令文件走 channel，无需新增网络层。
- **Python + Pydantic AI 重写**：Go 侧对应能力已完备。
- **强制拆成规划/执行/评估三个独立模型角色**：已有分析器、节点子代理与审查子代理，继续拆只会拉高延迟与成本。
- **Landlock 写保护、OS 级凭据库、截图坐标缩放**：当前容器边界与 `0600` 权限收紧性价比更高，且不做图形坐标缩放。

---

## 6. 独立复核记录（2026-12-23）

### 第一轮：只读回源核对
由独立只读复核轮次对照 NOCA `0807956` 与 `thinkbot` `2136d24` 逐项验证，修正了以下偏差：

1. **截断计划挽救可达性（修正）**：原描述易误导为所有 token 截断都会静默漏节点。经 Go overlay 探针验证：无 `</result>` 的真截断会报 `missing <result>...</result> tags` 并已触发重试；仅当**闭合 `<result>…</result>` 包裹残缺/非法 JSON** 时，`recoverTruncatedDAGNodes` 才会丢掉损坏叶子节点并让 `ValidateDAG` 通过。
2. **解析吞错数量（修正）**：忽略 JSON unmarshal 错误的调用点共 **9 处**（不是 8 处），且 `Input == nil` 并不总会导致以空参数执行（`sandbox_exec` 会报 `"invalid input: expected object"`）。
3. **审批恢复行为（修正）**：`ResumeDeferredApproval` 目前**无生产调用方**，无工具设 `RequireApproval: true`；`ToolCallID` 在 resume 时**必然重新生成**（而非“可能变化”）；`PreApprovalMap` 当前消费后不删除。
4. **`scheduler.go` 行号与注入条件（修正）**：`retry.Do` 始于 `:342`（非 `:341`）；`:395` 仅在 `taskContext != ""` 时拼接，因此对账提示必须覆盖无上游上下文的情况。
5. **崩溃前 `StartedAt` 时序（补齐）**：`resetUnfinishedNodes` 与崩溃恢复都会清空 `StartedAt`，打标必须发生在重置之前；崩溃恢复保留 `IterationCount`，`Resume` 会清零它，二者均不清除 `GoalIteration`。
6. **NOCA 表述修正**：
   - `save_progress` 在请求为 `pending` 或 `answered` 时拒绝 `succeeded`；控制检查适用于 `status == "failed"` 或 `require_no_controls`。
   - `_READ_ONLY_TOOLS` 始于 `executor.py:121`（非 `:122`）。
   - `idempotency.py:340` 的 `conflict` 触发条件包含 principal、route、canonical request hash 或 service instance 不一致。
   - 移除对 `planner.py:300` 与 `docs/router-guardrails.md` 作为工具输出 untrusted 边界的误引，替换为 `executor.py:856` 与 ledger NOTE。
   - 补齐 `_review_replacement`（`:731–735`）在 `reviewed_interruptions` 置位时允许 `unchanged_plan` 的例外。
   - 补齐配置指纹 exact 位置：`Orchestrator._configuration()`（`orchestrator.py:157–181`），`resume()` `:254–255`。
7. **`BuildUpstreamContext` 与 `prevResult`（补齐）**：`BuildUpstreamContext` 截断按字节计，可能切断多字节字符；`workflow/executor.go:575–576` 的 `prevResult` 同样未加围栏。

### 第二轮：执行前工程复核修正（基线 `e43d0f1`）
在逐文件核对实现细节时发现并修正了 7 处原方案遗漏/缺陷：

1. **行号勘误**：§2.3 中 `detectAndReportWriteConflicts` 位于 `workflow/scheduler.go:564–600`，而非 `write_conflict.go`（该文件共 151 行，`detectWriteConflicts` 在 `:89–150`）。
2. **PR 1 落盘原子性与启动接线**：补齐原子写盘（`0600` 临时文件 + rename + `chmod`）和启动入口（`cmd/main.go` + `agent/bot/user_mcp.go`），并对符号链接跳过处理。
3. **PR 2 流式透传、重复 key 与回放 `nil` 漏洞**：原方案遗漏 `StreamToolCallPart`（覆盖 5 处流式站点）及 `StreamResult.ToResult()` / `OrchestrateStream` 透传；遗漏 Go `json.Unmarshal` 不拒绝重复 key 需用 `json.Decoder` 手检；遗漏 `buildStepMessages` 回放 `Input == nil` 会在后续回合被严格 API 拒收（需回放为 `{}`）；明确解析失败拦截须早于审批，且先 vault 脱敏再按 rune 截断 200 字符。
4. **PR 3 数据竞争与重复记写隐患**：`scheduler.go:401–411` 无锁覆盖 `node.Task` 与 `executor.go:274` 无锁写 `node.WrittenOps` 会与防抖 `persist()` 构成 data race 并把上游上下文污染写库；改为传 `execNode` 浅拷贝 + 增量游标 `drainOps()` + 持锁合并。
5. **PR 4 漏网调用点与既有 bug**：补齐 `ToolBudgetError` 分支（`analyzer.go:447`）和单次自愈 `RefineNode`（`heal.go:280`）对 `spec.Partial` 的处理，保持 `parseDAGSpec`/`Analyze` 兼容签名，并顺带修复 `analyzer.go:873–875` 未闭合 fence 清理空串 bug。
6. **PR 5 定界符测试契约冲突**：`sanitize_test.go:167` 断言 `<<<REVIEW_FEEDBACK_...>>>` 在 `buildIterationTask` 中恰好出现 2 次，若 `prevResult` 复用同前缀会破坏测试；改为标签化定界符 `uniqueLabeledDelimiter` 分别隔离 `REVIEW_FEEDBACK` / `PREVIOUS_OUTPUT` / `UPSTREAM_DATA` / `PRIOR_WRITES`。
7. **PR 8 未校验决策与空入参哈希一致性**：`llmroute.go:2303` 原先将任何非 `"rejected"` 的 `decision` 静默视为 `approved`，补充严格校验；明确 `nil`/`""`/`"{}"` 的规范哈希归一规则与空 `InputHash` fail-closed 原则。
