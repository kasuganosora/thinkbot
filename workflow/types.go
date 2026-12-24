// Package workflow 实现供主 Agent 使用的复杂任务 DAG 工作流引擎。
//
// 核心流程：
//  1. 主 Agent 提交需求文本 → Analyzer 用 LLM 分解为 DAG 节点图
//  2. Scheduler 按 DAG 拓扑序调度，同层无依赖节点并行执行
//  3. 每个节点由独立 SubAgent 执行，支持失败重试 + Review 自循环迭代
//  4. 全程异步：提交后立即返回 workflow_id，LLM 通过工具轮询进度
package workflow

import (
	"github.com/kasuganosora/thinkbot/agent/tools"
	"time"
)

// ============================================================================
// 枚举
// ============================================================================

// NodeStatus 节点运行状态。
type NodeStatus string

const (
	NodePending   NodeStatus = "pending"   // 等待依赖完成
	NodeReady     NodeStatus = "ready"     // 依赖已满足，等待执行
	NodeRunning   NodeStatus = "running"   // 正在执行
	NodeReviewing NodeStatus = "reviewing" // 正在 Review
	NodeCompleted NodeStatus = "completed" // 成功完成
	NodeFailed    NodeStatus = "failed"    // 执行失败（重试耗尽）
	NodeSkipped   NodeStatus = "skipped"   // 因上游失败而跳过
)

// WorkflowStatus 工作流整体状态。
type WorkflowStatus string

const (
	WorkflowAnalyzing     WorkflowStatus = "analyzing"      // 正在分析需求、构建 DAG
	WorkflowRunning       WorkflowStatus = "running"        // DAG 正在执行
	WorkflowPaused        WorkflowStatus = "paused"         // 被用户优雅暂停（等待恢复或重规划）
	WorkflowAwaitingInput WorkflowStatus = "awaiting_input" // 节点主动提问，挂起等待用户补充输入
	WorkflowInterrupted   WorkflowStatus = "interrupted"    // 进程崩溃中断（等待恢复）
	WorkflowCompleted     WorkflowStatus = "completed"      // 全部节点成功
	WorkflowFailed        WorkflowStatus = "failed"         // 存在失败节点
	WorkflowTerminated    WorkflowStatus = "terminated"     // 被手动终止
)

// ============================================================================
// 领域模型
// ============================================================================

// DAGNode 是 DAG 图中的一个执行节点。
//
// 配置字段（由 Analyzer 生成）：
//   - Dependencies: 依赖节点 ID 列表（AND 依赖，全部完成后才能执行）
//   - Review: 为 true 时执行后启动 Review SubAgent 检查产物
//   - MaxRetries: 执行报错时的最大重试次数
//   - MaxIterations: Review 不通过时的最大迭代次数
type DAGNode struct {
	ID            string   `json:"id"`
	Name          string   `json:"name"`
	Task          string   `json:"task"`                   // SubAgent 执行的任务描述
	SystemPrompt  string   `json:"systemPrompt,omitempty"` // SubAgent 角色 prompt
	Dependencies  []string `json:"dependencies,omitempty"` // 依赖节点 ID（AND 依赖）
	Review        bool     `json:"review"`                 // 是否需要结果审查
	ReviewPrompt  string   `json:"reviewPrompt,omitempty"` // 审查 SubAgent 的自定义 prompt
	MaxRetries    int      `json:"maxRetries"`             // 执行错误最大重试次数（默认 2）
	MaxIterations int      `json:"maxIterations"`          // Review 迭代上限（默认 3）

	// ToolProfile 节点工具档位，决定该节点的 SubAgent 能拿到哪些工作空间工具。
	//
	// 这是**工具级最小权限**：节点 SubAgent 默认具备完整工作空间工具能力
	// （含 sandbox_exec / delete_file，见 wire.go:162-169 与 sandbox/tools.go:86-89），
	// 而默认 3 个节点并行、共享同一 bot 工作区、无任何文件锁。
	// 按任务性质收敛工具面可以把 blast radius 限制在任务实际需要的范围。
	// 详见 profile.go 的档位定义。
	//
	// 空值 = full（不过滤），保持存量数据与未声明场景的行为不变。
	// 非法值在分析期即报错、不静默降级——见 ParseToolProfile。
	ToolProfile ToolProfile `json:"toolProfile,omitempty"`

	// WriteScope 声明该写节点仅会修改的工作区相对目录/文件路径前缀列表（如 ["api/", "cmd/"]）。
	// 写串行化开启时，互不重叠的 WriteScope 可并行执行；为空或包含逃逸路径（"." / ".." / "*"）
	// 时自动退化为全局排他写锁。
	WriteScope []string `json:"writeScope,omitempty"`

	// Skills 声明该节点绑定的技能名列表（经 Analyzer 白名单过滤，最多 3 个）。
	// 审查阶段会提取对应技能的 ## Verification 段落围栏注入 review user prompt。
	Skills []string `json:"skills,omitempty"`

	// Feedback 声明该节点 review 不通过时回退到的「上游节点」列表（目标模式闭环）。
	// 仅当所属工作流开启 GoalMode 且本节点 Review=true 时生效。
	// 反馈边是「受控闭环」：它不计入 DAG 的 Dependencies，因此不影响拓扑排序与环检测
	// （detectCycle 只看 Dependencies），逻辑图始终保持无环。
	// 当 review 节点在节点级迭代（MaxIterations）后仍不通过，且目标模式迭代额度未耗尽，
	// Scheduler 会把这些 Feedback 目标节点（及本节点）重置为 pending 重新执行，
	// 并把 review 意见作为反馈注入目标节点——即「工作→审查→修复→审查」的全局循环。
	Feedback []string `json:"feedback,omitempty"`

	// 运行时状态（非 Analyzer 生成，由 Scheduler 更新）
	Status         NodeStatus     `json:"status"`
	Result         string         `json:"result,omitempty"`
	Error          string         `json:"error,omitempty"`
	RetryCount     int            `json:"retryCount"`
	IterationCount int            `json:"iterationCount"`
	StartedAt      *time.Time     `json:"startedAt,omitempty"`
	CompletedAt    *time.Time     `json:"completedAt,omitempty"`
	ReviewFeedback string         `json:"reviewFeedback,omitempty"`
	ReviewHistory  []ReviewRecord `json:"reviewHistory,omitempty"`

	// LoopFeedback 目标模式闭环时由 Scheduler 写入的「审查意见」，
	// 供节点在下一轮执行（ExecuteWithFeedback）时作为修复依据。执行后立即清空。
	// 运行时字段（不持久化语义依赖，但序列化无害）。
	LoopFeedback string `json:"loopFeedback,omitempty"`

	// Outcome 节点自报的结果类别（ok / noop / partial / missing_tool / missing_data）。
	//
	// 由 Review SubAgent 自报，与 Status **正交**：Status 是调度状态（是否跑完），
	// Outcome 是结果性质（做没做成、为什么）。一个 completed 的节点也可能
	// outcome=missing_tool——它确实"跑完了"，但什么都没做成。
	//
	// 空值等价 ok（向后兼容存量数据）。
	// Workflow 整体 JSON 序列化进单列，故加此字段无需迁移。
	Outcome NodeOutcome `json:"outcome,omitempty"`

	// OutcomeReason 自报原因（一句话），供日志 / 事件 / 前端展示。
	OutcomeReason string `json:"outcomeReason,omitempty"`

	// WrittenOps 本节点执行期间对工作区的写操作：相对路径 → 操作类型列表
	// （write / replace / delete / move）。
	//
	// 由 sandbox 的写类工具通过 ctx 上报（见 write_conflict.go）。
	// 用于并发写冲突检测：默认并行 3 个节点共享同一工作区且无文件锁，
	// 不记录就无从发现两个节点在覆盖同一文件。
	//
	// 存操作类型而非仅路径，是为了区分冲突的严重性——两个节点都「写」同一文件
	// 与一个「删」另一个「读」，后者的损失不可逆，需要单独标出来。
	WrittenOps map[string][]string `json:"writtenOps,omitempty"`

	// InterruptedRuns 记录本节点在运行/审查期间被进程崩溃或终止打断的次数。
	// 恢复或重跑时据此注入「先对账、再操作」提示，避免盲目重放有副作用的操作。
	InterruptedRuns int `json:"interruptedRuns,omitempty"`

	// InterruptedAt 最近一次检测到节点被中断并重置为 pending 的时刻。
	InterruptedAt *time.Time `json:"interruptedAt,omitempty"`

	// PriorWrites 节点被打断前已记录的工作区写操作快照（路径 → 操作类型列表），
	// 用于恢复后的对账提示，独立于本轮继续累积的 WrittenOps。
	PriorWrites map[string][]string `json:"priorWrites,omitempty"`

	// TotalAttempts 跨崩溃恢复与整图 Resume 的累计执行尝试次数。
	// 仅在用户显式发起单节点 ActionRetry 时清零，防止反复 Resume 陷入无限重跑死循环。
	TotalAttempts int `json:"totalAttempts,omitempty"`
}

// ReviewRecord 记录一次 Review 的结果。
type ReviewRecord struct {
	Iteration int    `json:"iteration"`
	Passed    bool   `json:"passed"`
	Feedback  string `json:"feedback,omitempty"`
}

// Workflow 是一个完整的工作流实例。
type Workflow struct {
	ID          string         `json:"id"`
	Status      WorkflowStatus `json:"status"`
	Requirement string         `json:"requirement"`
	Nodes       []*DAGNode     `json:"nodes"`
	CreatedAt   time.Time      `json:"createdAt"`
	StartedAt   *time.Time     `json:"startedAt,omitempty"`
	FinishedAt  *time.Time     `json:"finishedAt,omitempty"`
	Error       string         `json:"error,omitempty"`

	// BotID / SessionID 记录工作流的**来源**：由哪个 bot、在哪个会话里提交的。
	//
	// 为什么必须落库：
	//  1. 前端刷新页面后，`activeWorkflowId` 只能从实时 SSE 事件里拿到，刷新即丢，
	//     工作流卡片随之消失（工作流本身还在后台跑）。落库后可按会话查回来。
	//  2. 排查时无法判断某条工作流跑在哪个 bot 的工作空间上。
	//  3. `BotService.WorkflowEngine()` 目前只能「任取一个已装配引擎」，
	//     有了 BotID 才能精确匹配来源 bot 的引擎。
	//
	// 两者都可能为空：历史数据没有这两个字段，非 web渠道也可能没有 SessionID。
	// 因此所有消费方都必须容忍空值，不能因为空就拒绝调度。
	BotID     string `json:"botId,omitempty"`
	SessionID string `json:"sessionId,omitempty"`

	// AnalyzeMessage 分析阶段的实时进度文案（如「模型返回异常，第 2/5 次重试」）。
	// 用于前端在分析阶段展示进展，避免「分析中…」长期无变化被误判为卡死。
	// 由 Manager 在 Analyze 的 onProgress 回调中更新并持久化。
	//
	// 注意：它**只在分析阶段有意义**。一旦离开分析阶段（分析成功进入调度，或工作流进入
	// failed/terminated 等终态），必须调用 ClearAnalyzeMessage() 清空，否则残留文案会让
	// 前端把已结束的工作流一直渲染成「正在调用模型分析需求（第 1/5 次尝试）」——
	// 即后端早已 failed、UI 仍在转圈的假卡死。
	AnalyzeMessage string `json:"analyzeMessage,omitempty"`
	// UpdatedAt 最后落库时间（由 Repository.Save 维护，与 DB 的 updated_at 列一致）。
	// 供卡死看门狗（Sweeper）判断工作流是否长时间无进展。
	UpdatedAt time.Time `json:"updatedAt,omitempty"`

	// 目标模式（Goal Mode）：开启后，review 节点在节点级迭代（MaxIterations）仍不通过时，
	// 不立即失败，而是回退到其 Feedback 目标节点重新执行（并注入审查意见），
	// 形成「工作→审查→修复→审查」的全局闭环，直到 review 通过或达到最大迭代轮数。
	// 由提交时（SubmitRequest.GoalMode）或分析器（GoalMode 开启时自动接线）设置。
	GoalMode bool `json:"goalMode,omitempty"`
	// GoalIteration 目标模式已执行的闭环轮数（运行时计数，持久化以在前端展示）。
	GoalIteration int `json:"goalIteration,omitempty"`
	// GoalMaxIterations 目标模式最大闭环轮数（0 表示使用引擎默认配置）。
	GoalMaxIterations int `json:"goalMaxIterations,omitempty"`

	// --- 上游配额熔断（quota circuit breaker）---
	//
	// 背景（真实事故 wf-71f5988de878028d6a3dcb6a，2026-08-07）：GLM 5 小时滚动配额
	// 打满后返回 429/1308，28 个节点各自撞满「HTTP 层 5 次 × 节点层 3 次 = 15 次」
	// 注定失败的请求，8 个节点集体 failed 并级联跳过下游，19 个已完成节点的产物
	// 也就此停在半途。
	//
	// 现在的策略：**首个节点判定为配额耗尽即熔断整条工作流**——把该节点退回 pending
	// （它压根没真正执行过，不该记为 failed）、不级联跳过、工作流置 interrupted，
	// 并记录恢复时刻。看门狗到点后自动续跑，已完成节点的产物完整保留。
	//
	// QuotaResumeAt 为 nil 表示当前没有配额暂停。**看门狗必须先看这个字段**：
	// 暂停期内不能按「无进展」把工作流判死（配额窗口可能长达数小时）。
	QuotaResumeAt *time.Time `json:"quotaResumeAt,omitempty"`
	// QuotaBreaks 累计熔断次数。用于防止「恢复 → 立刻又被限流 → 再熔断」无限循环，
	// 超过上限后按失败收尾（见 maxQuotaBreaks）。
	QuotaBreaks int `json:"quotaBreaks,omitempty"`

	// WriteConflicts 检测到的并发写冲突。
	//
	// 默认并行 3 个节点共享同一 bot 工作区且无文件锁，多个节点覆盖同一路径
	// 时不会报错也不会留痕。这里把冲突显式记录下来，供日志、事件与详情接口
	// 消费——**只检测不阻断**，见 write_conflict.go 的说明。
	WriteConflicts []WriteConflict `json:"writeConflicts,omitempty"`

	// NeedsContinuation 标记工作流进入终态后后端已注入续跑消息，但续跑 agent 的
	// 回复尚未确认落库。该标记持久化，用于服务崩溃重启后识别「续跑回复因重启丢失」
	// 的工作流并自动重新注入续跑消息（仅一次），避免「工作流跑完但 agent 没继续」。
	// 由 Manager.SetNeedsContinuation 维护；仅当 onWorkflowCompleted 真正注入成功时置位。
	NeedsContinuation bool `json:"needsContinuation,omitempty"`
	// ContinuationInjectedAt 最近一次续跑消息注入成功的时刻（SetNeedsContinuation(true) 维护）。
	// 启动续跑恢复只处理带此字段的工作流：旧数据的 NeedsContinuation 在续跑回合完成后从不清除，
	// 无法区分「续跑被重启打断」和「早已续跑并回复」，一律不再自动注入。
	ContinuationInjectedAt *time.Time `json:"continuationInjectedAt,omitempty"`
	// ContinuationRecoveries 启动时自动重新注入续跑的次数。上限 maxContinuationRecoveries，
	// 保证同一工作流不会在每次部署后被反复注入（幂等）。
	ContinuationRecoveries int `json:"continuationRecoveries,omitempty"`

	// PlanPartial 标记本次工作流的 DAG 是在分析器末次尝试时从闭合 <result> 内的残缺 JSON
	// 中部分挽救而来，可能缺失部分规划节点。透出给 StatusResult、Caveats 与续跑消息。
	PlanPartial bool `json:"planPartial,omitempty"`

	// Caveats 终态保留意见清单，由 Scheduler.computeFinalStatus 统一计算并覆盖写入，
	// 汇总残缺规划、降级完成节点（partial/noop）、中断恢复节点与并发写冲突。
	Caveats []string `json:"caveats,omitempty"`

	// ResumeCount 记录该工作流被显式 Resume 的累计次数（用于观测与排障）。
	ResumeCount int `json:"resumeCount,omitempty"`

	// Revision 单调递增的持久化版本号，由 Repository.SaveWithOptions 在事务内维护。
	Revision int64 `json:"revision,omitempty"`

	// ConfigFingerprint 提交/恢复时生效引擎配置的 16 位 SHA-256 指纹
	// （仅覆盖 Model / DefaultToolProfile / SerializeWrites / GoalMode，不含密钥或 URL）。
	ConfigFingerprint string `json:"configFingerprint,omitempty"`

	// ConfigChangedOnResume 标记工作流在 Resume / Recover 时检测到引擎配置漂移，
	// 透出至 Caveats 供用户知悉。
	ConfigChangedOnResume bool `json:"configChangedOnResume,omitempty"`

	// SteerNotes 记录用户中途通过 Steer/Replan 追加的纠偏指示历史。
	SteerNotes []string `json:"steerNotes,omitempty"`

	// PendingInput 当工作流处于 WorkflowAwaitingInput 时记录挂起待答的用户提问。
	PendingInput *WorkflowInputRequest `json:"pendingInput,omitempty"`

	// PendingInputQueue 当多个并行在途节点在同一排空窗口内先后触发 ask_user_input 时，
	// 暂存后续节点的挂起提问，避免丢弃并行节点的输入请求。
	PendingInputQueue []*WorkflowInputRequest `json:"pendingInputQueue,omitempty"`

	// UserAnswers 按节点归档用户历次对 ask_user_input 的回答，供恢复后的节点作为隔离数据消费。
	UserAnswers []WorkflowUserAnswer `json:"userAnswers,omitempty"`

	// AcceptanceCriteria GoalMode 下由分析器拆解的需求级验收清单（r1..rn，最多 8 条）。
	AcceptanceCriteria []AcceptanceCriterion `json:"acceptanceCriteria,omitempty"`

	// CriteriaVerdicts 最近一次终审节点产出的逐项验收判定与证据引用。
	CriteriaVerdicts []CriterionVerdict `json:"criteriaVerdicts,omitempty"`

	// Origin 提交工作流的那一轮对话的身份（平台 / 会话 / 用户）。续跑等由工作流触发的注入回合
	// 按它做工具权限评估，拿到与原回合相同（且不超过）的工具，而不是以 "system" 身份只拿到
	// 基础工具。为空（历史数据 / 非对话提交）时续跑回合保持旧行为。
	Origin *Origin `json:"origin,omitempty"`

	// 内部索引，不序列化
	nodeIndex map[string]*DAGNode `json:"-"`

	// 编译缓存（由 Compile() 填充，不序列化）
	compiled   bool                `json:"-"`
	topoOrder  []string            `json:"-"` // 拓扑排序后的节点 ID 序列
	reverseAdj map[string][]string `json:"-"` // nodeID → 依赖该节点的节点列表（下游）
	inDegree   map[string]int      `json:"-"` // nodeID → 入度（依赖数）
	roots      []string            `json:"-"` // 入度为 0 的根节点
}

// AcceptanceCriterion 描述 GoalMode 下的一条需求级可验收条目（r1..rn）。
type AcceptanceCriterion struct {
	ID   string `json:"id"`
	Text string `json:"text"`
}

// CriterionVerdict 描述终审节点对单条 AcceptanceCriterion 的验收结论与节点证据引用。
type CriterionVerdict struct {
	ID       string   `json:"id"`
	Status   string   `json:"status"`             // "satisfied" | "unmet"
	Evidence []string `json:"evidence,omitempty"` // 证明满足该条目的合法节点 ID 列表
	Note     string   `json:"note,omitempty"`
}

// WorkflowInputOption 描述工作流提问的一个候选选项。
type WorkflowInputOption struct {
	ID          string `json:"id"`
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
}

// WorkflowInputRequest 描述工作流节点触发 ask_user_input 后等待用户回答的挂起请求。
type WorkflowInputRequest struct {
	QuestionID  string                `json:"questionId"`
	NodeID      string                `json:"nodeId"`
	NodeName    string                `json:"nodeName,omitempty"`
	Question    string                `json:"question"`
	Options     []WorkflowInputOption `json:"options,omitempty"`
	InputHint   string                `json:"inputHint,omitempty"`
	RequestedAt time.Time             `json:"requestedAt"`
}

// WorkflowUserAnswer 归档用户对某个工作流节点提问的回答。
type WorkflowUserAnswer struct {
	QuestionID string    `json:"questionId"`
	NodeID     string    `json:"nodeId"`
	Question   string    `json:"question"`
	Selected   []string  `json:"selected,omitempty"`
	FreeText   string    `json:"freeText,omitempty"`
	Via        string    `json:"via,omitempty"`
	AnsweredAt time.Time `json:"answeredAt"`
}

// Origin 记录提交工作流的对话回合身份，字段与 tools.ToolSessionContext 的权限维度对应。
// 刻意不含 IsSystem：续跑回合永远不以系统会话身份运行。
type Origin struct {
	ChannelType string `json:"channelType,omitempty"` // telegram / web / misskey
	ChatID      string `json:"chatId,omitempty"`
	ChatType    string `json:"chatType,omitempty"`
	UserID      string `json:"userId,omitempty"`
	Username    string `json:"username,omitempty"`
}

// OriginFromSessionContext 从工具会话上下文提取原回合身份；系统会话 / 子代理 / 无用户时返回 nil
// （这些回合没有可继承的真人身份）。
func OriginFromSessionContext(sctx tools.ToolSessionContext) *Origin {
	if sctx.IsSystem || sctx.IsSubagent || sctx.UserID == "" || sctx.SourceChannelType == "" {
		return nil
	}
	o := &Origin{
		ChannelType: sctx.SourceChannelType,
		ChatID:      sctx.ChatID,
		ChatType:    sctx.ChatType,
		UserID:      sctx.UserID,
	}
	for _, id := range sctx.UserIdentifiers {
		if id != "" && id != sctx.UserID {
			o.Username = id
			break
		}
	}
	return o
}

// Compiled returns true if Compile() has been called successfully.
func (wf *Workflow) Compiled() bool { return wf.compiled }

// NewWorkflow 创建工作流并初始化节点索引。
func NewWorkflow(id, requirement string, nodes []*DAGNode) *Workflow {
	wf := &Workflow{
		ID:          id,
		Status:      WorkflowAnalyzing,
		Requirement: requirement,
		Nodes:       nodes,
		CreatedAt:   time.Now(),
		nodeIndex:   make(map[string]*DAGNode, len(nodes)),
	}
	for _, n := range nodes {
		n.Status = NodePending
		wf.nodeIndex[n.ID] = n
	}
	return wf
}

// GetNode 根据 ID 查找节点。
func (wf *Workflow) GetNode(id string) (*DAGNode, bool) {
	n, ok := wf.nodeIndex[id]
	return n, ok
}

// ClearAnalyzeMessage 清空分析阶段的进度文案。
//
// 必须在离开分析阶段时调用（分析成功进入调度，或工作流转入 failed/terminated 终态）。
// 否则残留的「正在调用模型分析需求（第 N/5 次尝试）」会被前端当作实时进度持续渲染，
// 造成「后端早已结束、UI 仍在转圈」的假卡死。
//
// 调用方需自行保证并发安全（Manager 侧持有 m.mu）。
func (wf *Workflow) ClearAnalyzeMessage() {
	wf.AnalyzeMessage = ""
}

// EnsureIndex 确保节点索引已初始化（反序列化后调用）。
// 如果索引为 nil 则构建；如果已存在则保留（避免并发重建）。
func (wf *Workflow) EnsureIndex() {
	if wf.nodeIndex == nil {
		wf.nodeIndex = make(map[string]*DAGNode, len(wf.Nodes))
		for _, n := range wf.Nodes {
			wf.nodeIndex[n.ID] = n
		}
	}
}

// RebuildIndex 强制重建节点索引（当 Nodes 列表发生变化后调用）。
func (wf *Workflow) RebuildIndex() {
	wf.nodeIndex = make(map[string]*DAGNode, len(wf.Nodes))
	for _, n := range wf.Nodes {
		wf.nodeIndex[n.ID] = n
	}
}

// IsTerminal 判断节点状态是否为终态。
func (s NodeStatus) IsTerminal() bool {
	return s == NodeCompleted || s == NodeFailed || s == NodeSkipped
}

// IsTerminal 判断工作流状态是否为终态。
func (s WorkflowStatus) IsTerminal() bool {
	return s == WorkflowCompleted || s == WorkflowFailed || s == WorkflowTerminated
}

// IsRecoverable 判断工作流状态是否可恢复（非终态）。
func (s WorkflowStatus) IsRecoverable() bool {
	return s == WorkflowAnalyzing || s == WorkflowRunning || s == WorkflowInterrupted
}

// ============================================================================
// 视图结构（用于 API 返回）
// ============================================================================

// TreeNode 用于树状展示节点依赖关系。
type TreeNode struct {
	Node     *DAGNode    `json:"node"`
	Children []*TreeNode `json:"children,omitempty"`
}

// NodeFlat 用于平铺展示节点列表。
type NodeFlat struct {
	ID             string     `json:"id"`
	Name           string     `json:"name"`
	Status         NodeStatus `json:"status"`
	Task           string     `json:"task"`
	Result         string     `json:"result,omitempty"`
	Error          string     `json:"error,omitempty"`
	Dependencies   []string   `json:"dependencies,omitempty"`
	Review         bool       `json:"review"`
	RetryCount     int        `json:"retryCount"`
	IterationCount int        `json:"iterationCount"`
	StartedAt      *time.Time `json:"startedAt,omitempty"`
	CompletedAt    *time.Time `json:"completedAt,omitempty"`

	// Outcome 节点自报的结果类别。空值等价 ok。
	//
	// **必须暴露给前端**：workflow 面板走轮询 REST（GET /api/workflows/{id}/nodes），
	// 拿到的是本结构。前端只按 status 渲染（✓/✗/◐），若不带上 outcome，
	// 一个 completed 但 missing_tool 的节点在用户看来就是普通的 ✓——
	// 而它实际上什么都没做成。这正是引入 Outcome 要解决的问题。
	Outcome string `json:"outcome,omitempty"`
	// OutcomeReason 自报原因（一句话），前端用于 hover 展示。
	OutcomeReason string `json:"outcomeReason,omitempty"`
	// ToolProfile 节点工具档位，供前端展示权限面。空值等价 full。
	ToolProfile string `json:"toolProfile,omitempty"`
	// WriteScope 写节点声明的目录/路径前缀列表。
	WriteScope []string `json:"writeScope,omitempty"`
	// Skills 节点绑定的技能名列表。
	Skills []string `json:"skills,omitempty"`
	// InterruptedRuns 节点被崩溃或终止打断的次数。
	InterruptedRuns int `json:"interruptedRuns,omitempty"`
	// InterruptedAt 最近一次中断时刻。
	InterruptedAt *time.Time `json:"interruptedAt,omitempty"`
	// TotalAttempts 跨恢复的累计执行尝试次数。
	TotalAttempts int `json:"totalAttempts,omitempty"`
}

// ToFlat 将 DAGNode 转为精简的 NodeFlat 视图。
func (n *DAGNode) ToFlat() NodeFlat {
	return NodeFlat{
		ID:              n.ID,
		Name:            n.Name,
		Status:          n.Status,
		Task:            n.Task,
		Result:          n.Result,
		Error:           n.Error,
		Dependencies:    n.Dependencies,
		Review:          n.Review,
		RetryCount:      n.RetryCount,
		IterationCount:  n.IterationCount,
		StartedAt:       n.StartedAt,
		CompletedAt:     n.CompletedAt,
		Outcome:         n.Outcome.String(),
		OutcomeReason:   n.OutcomeReason,
		ToolProfile:     string(n.ToolProfile),
		WriteScope:      append([]string(nil), n.WriteScope...),
		Skills:          append([]string(nil), n.Skills...),
		InterruptedRuns: n.InterruptedRuns,
		InterruptedAt:   n.InterruptedAt,
		TotalAttempts:   n.TotalAttempts,
	}
}
