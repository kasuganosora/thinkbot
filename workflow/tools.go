package workflow

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/kasuganosora/thinkbot/agent/tools"
	"github.com/kasuganosora/thinkbot/llm"
	"github.com/kasuganosora/thinkbot/secret"
	"github.com/kasuganosora/thinkbot/util/traceid"
)

// ============================================================================
// Workflow 工具定义
//
// 暴露 3 个 LLM 工具给主 Agent：
//   - task:          提交需求并**阻塞**到工作流进入终态（completed/failed/terminated）才返回
//   - task_detail:   查询节点列表（flat / tree）
//   - task_control:  控制操作（重试节点 / 终止工作流）
//
// task 对工作流是「阻塞式」工具：提交后服务端代为等待直到终态再返回最终状态，
// agent 无需再轮询。旧的 task_status(wait:true) 轮询机制已移除。
//
// ── 工具命名策略 ────────────────────────────────────────────────────
// 主工具命名为 "task"，与主流 LLM 预训练中的 agentic 工具名对齐
// （如 Claude 的 Task 工具、LangChain 的 TaskTool），降低 LLM 适配成本。
//
// ── 反嵌套保证 ──────────────────────────────────────────────────────
// 所有 workflow 工具的 Scopes 均为 ["private", "group"]，
// 这两个 scope 在 appliesTo() 中都带 !sctx.IsSubagent 条件，
// 因此 SubAgent 上下文下 workflow 工具不可见，无法递归创建工作流。
//
// 额外保障：workflow 引擎内部使用独立的 SubAgentManager（见 wire.go），
// 工具解析时恒带 IsSubagent: true 并按节点 toolProfile 白名单过滤，
// 因此 workflow 工具在子节点 SubAgent 中始终不可见。
// ────────────────────────────────────────────────────────────────────

// workflowToolPromptSection 是工作流工具的提示词段落。
var workflowToolPromptSection = &tools.ToolPromptSection{
	Name:  "workflow_tools",
	Order: 310,
	Content: `# Task Engine

You can use the ` + "`task`" + ` tool to handle complex, multi-step work. The task engine decomposes a requirement into a DAG of sub-tasks, runs them in parallel or in sequence, and supports result review and quality iteration.

## Workflow

1. **Submit**: call ` + "`task`" + ` with the requirement. This call **blocks** — the server runs the workflow to a terminal state (completed / failed / terminated) and returns the final status and progress. No further waiting call is needed.
2. **Inspect (optional)**: call ` + "`task_detail`" + ` to see each sub-task's execution status and result (flat and tree views are supported).
3. **Control**: when a node fails, use ` + "`task_control`" + ` to retry it, or to terminate the whole task.

## task is a blocking tool — never poll, never sleep

Submitting with ` + "`task`" + ` already waits on your behalf until the task is done; the call returns the final result. **There is no separate status-polling tool**, so do not try to call one, and never use ` + "`sleep`" + ` to wait.

Rule of thumb: **want the task result → one ` + "`task`" + ` call → continue once it returns.**

<example>
Correct:
task(...)   → blocks until completed/failed/terminated, then returns the final status
(use task_detail to inspect individual sub-task results if needed)
</example>

<example>
NEVER do this:
task_status(...)        → there is no such tool; task already blocks while it runs
run command: sleep 120  → never sleep to wait for a task
</example>

Key points:
- A timeout is not a failure: if the returned ` + "`timedOut`" + ` is true, the task is still running in the background. Do NOT call ` + "`task`" + ` again (that would start a NEW task). Use ` + "`task_detail`" + ` to inspect progress, or simply tell the user the task is still in progress.
- The ` + "`task`" + ` call may take many minutes; that is expected. The UI shows live progress while it runs. It never blocks past this turn's time limit: if the turn is running out of time it returns early with ` + "`timedOut`" + ` true while the task keeps running, and the finished result is delivered back to this conversation automatically. Tell the user it is still running instead of waiting.

## Default to task for any work that changes files — only read-only lookups are exempt

**Rule (applies to ALL tasks, not just big ones): any task that edits, creates, or modifies files in a repository MUST be submitted with the ` + "`task`" + ` tool.** Do NOT hand-edit the repo by chaining ` + "`read_file`" + ` / ` + "`exec`" + ` / write calls yourself — let the task engine decompose and run it, so the work gets orchestration, progress tracking, and quality review.

This covers work of every size, including edits that look trivial:
- editing or adding code, config, docs, styles, or assets in a project (e.g. "add accessibility support to cfblog", "fix a typo in main.go", "upgrade dependency versions")
- work that spans one file or many — size alone is NOT a reason to go direct
- anything the user will judge by its result (code changes, generated content, ...)

Only skip ` + "`task`" + ` and act directly when the work is **genuinely read-only and produces nothing**:
- answering a question by inspecting existing files (` + "`read_file`" + ` / ` + "`list_dir`" + ` / grep)
- running a single informational command whose output you only report (e.g. ` + "`git status`" + `, ` + "`which`" + `)

When in doubt, submit with ` + "`task`" + `. Routing a small edit through task is cheap; hand-editing a repo and skipping review is not.

## Goal Mode (goalMode)

Passing ` + "`goalMode: true`" + ` to ` + "`task`" + ` enables **closed-loop iteration**. In the default mode, a sub-task that fails review is only patched in place inside that node a limited number of times, and then fails for good. In goal mode, when the final deliverable fails review the engine **automatically rolls back to the upstream work nodes** and reruns them with the review feedback attached, forming a "work → review → fix → review" loop that stops only when review passes or the maximum number of rounds (default 5) is reached.

**CRITICAL**: whenever the requirement contains a **convergence-style acceptance phrase** such as "until … / polish repeatedly / review until no new issues / not done until all pass / meet the bar / converge", you MUST submit it with ` + "`task`" + ` and ` + "`goalMode: true`" + `. **NEVER handle it inline with subagent / delegate in one shot.** Such work is by definition "not done until it meets the bar", which is exactly what goal mode exists for; handling it inline loses the automatic roll-back-and-redo guarantee.

**Enable it (goalMode: true)** when the requirement carries a **convergence requirement** such as "goal / until / ensure / all / thoroughly / polish repeatedly / reach a quality bar":

- "fix all tests until every test passes"
- "refactor this module and ensure both lint and build pass with zero errors"
- "polish this article to publication-ready quality"
- "clean up all TypeScript type errors across the project"
- "review each module one by one until no new issues remain before moving to the next, then run an overall review"

**Leave it off (default false)** for **one-shot deliverables** with no explicit pass bar:

- "compare Redis and Memcached and write a summary" (producing it is finishing it; there is nothing to converge on)
- "translate these three files into English"
- "count how many Go files are in the repository"

Rule of thumb: **does the task have a "not done until it passes" acceptance condition? Yes → goal mode. Just get the work done → no goal mode.**

Once enabled, ` + "`task`" + ` reports ` + "`goalIteration`" + ` / ` + "`goalMaxIterations`" + ` in its return value so you can see which loop round is running. IMPORTANT: goal mode consumes more time and turns because it iterates repeatedly — NEVER abuse it on simple tasks.

## When to use

- The work is complex and must be broken into several sub-tasks.
- Sub-tasks have dependencies (sequential/parallel).
- Critical tasks need quality review.
- Parallel execution would improve throughput.
- The task has an explicit acceptance bar and must iterate until it is met (pass ` + "`goalMode: true`" + ` as well).`,
	Enabled: true,
}

// ============================================================================
// workflow_submit
// ============================================================================

// submitToolDef 创建 task 工具。
//
// 提交来源（BotID / 前端会话 ID）在**执行时**从 context 读取
// （`tools.CallOriginFromContext`），由 LLMStage 在编排前注入。
// 不能在注册时捕获：工具是静态注册的（bot 启动时一次），而 bot/会话每次调用才确定。
func submitToolDef(mgr *Manager) tools.ToolDef {
	return tools.ToolDef{
		Category: "workflow",
		Scopes:   []string{"private", "group"},
		Tool: llm.Tool{
			Name:         "task",
			DeferredLoad: false, // 直接暴露工作流工具，避免被 deferred 加载队列排除导致 bot 永远搜不到
			// 注意：DeferredLoad 会在工具未加载时隐藏 Parameters，此时模型只能看到
			// 这段 Description。因此 goalMode 这类关键能力必须在描述里点出来，
			// 否则模型无从得知该参数的存在。
			Description: "Submit complex, multi-step work. For tasks with several steps, multi-file changes, dependencies, or a need for quality review, you MUST prefer this tool over calling tools step by step yourself — it analyzes the requirement, decomposes it into a DAG of sub-tasks, and executes them asynchronously in parallel, with result review and retries. **When the requirement uses acceptance-style wording such as \"until … / polish repeatedly / review until no new issues / not done until all pass / meet the bar\", you MUST submit with goalMode: true, and you MUST NOT handle it inline with subagent/delegate** — goal mode automatically rolls back and redoes the work when review fails, forming a \"work -> review -> fix -> review\" loop until the bar is met. It is designed exactly for tasks with an explicit acceptance bar, such as \"fix all X until every test passes\" or \"review each module until no new issues remain\". **This call is BLOCKING**: the server runs the workflow to a terminal state (completed / failed / terminated) and returns the final status and progress (if this turn is about to hit its time limit it returns early with timedOut: true; the task keeps running and its result is delivered back to this conversation automatically), so you do NOT need — and there is no — a separate status-polling call. When goalMode is enabled, the returned status carries goalIteration / goalMaxIterations so you can see which closed-loop round is running. **NEVER poll and NEVER use sleep to wait; just submit and continue once it returns.**",
			Keywords: []string{
				"目标模式", "goal mode", "闭环", "迭代", "反复打磨", "直到通过",
				"直到…为止", "验收", "达标", "审查到没有", "review 到没有", "收敛",
				"质量审查", "工作流", "workflow", "任务拆解", "并行执行", "DAG",
			},
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"requirement": map[string]any{
						"type":        "string",
						"description": "Description of the work to complete. Be clear and specific, and include every constraint and expected outcome.",
					},
					"maxParallel": map[string]any{
						"type":        "integer",
						"description": "Maximum number of sub-tasks to run in parallel (optional, default 3).",
					},
					"goalMode": map[string]any{
						"type":        "boolean",
						"description": "Goal mode (closed-loop iteration; optional, default false). When enabled, if the final deliverable fails its quality checkpoint, execution automatically rolls back to the corresponding work node and reruns it with the review feedback attached, forming a \"work -> review -> fix -> review\" loop that continues until review passes or the maximum number of rounds is reached. Use it for work that must reach a quality bar through repeated refinement; leave it off for simple tasks.",
					},
				},
				"required": []string{"requirement"},
			},
			Execute: llm.ToolExecuteFunc(func(ctx *llm.ToolExecContext, input any) (any, error) {
				m, ok := input.(map[string]any)
				if !ok {
					return nil, fmt.Errorf("invalid input: expected object")
				}
				requirement, _ := m["requirement"].(string)
				if requirement == "" {
					return nil, fmt.Errorf("requirement is required")
				}
				maxParallel := 0
				if v, ok := m["maxParallel"]; ok {
					if f, ok := v.(float64); ok {
						maxParallel = int(f)
					}
				}
				goalMode := false
				if v, ok := m["goalMode"]; ok {
					if b, ok := v.(bool); ok {
						goalMode = b
					}
				}

				// 提交来源由 LLMStage 在编排前注入 context（静态注册拿不到会话）。
				origin := tools.CallOriginFromContext(ctx)

				// 护栏：会话已有运行中的目标模式工作流时，禁止重复提交新任务。
				// 避免长时工作流进行中，用户的新消息（问进度 / 追加要求）被模型误当成
				// 新需求再次调 task，开出一个重复工作流（2026-09-08 实证：tg 用户问
				// 「完成了吗」被误开第二个 readme 维护工作流）。模型应改为对话回复或
				// 用 task_detail 查进度，而不是再开一个活。
				if origin.SessionID != "" {
					if active := mgr.ActiveGoalModeForSession(origin.BotID, origin.SessionID); active != nil {
						done := 0
						for _, n := range active.Nodes {
							if n.Status == NodeCompleted {
								done++
							}
						}
						if l := traceid.L(ctx); l != nil {
							l.Infow("task submit blocked: active goal-mode workflow exists",
								"session_id", origin.SessionID, "active_wf", active.ID,
								"done", done, "total", len(active.Nodes), "status", string(active.Status))
						}
						return nil, fmt.Errorf("this session already has a running goal-mode workflow %s (%d/%d sub-tasks completed, status=%s). Do NOT submit a duplicate workflow: call task_detail to check progress, or call task_control to terminate it before starting a new one. Wait for the current workflow to finish before submitting follow-up work",
							active.ID, done, len(active.Nodes), active.Status)
					}
				}

				result, err := mgr.Submit(ctx, SubmitRequest{
					Requirement: requirement,
					MaxParallel: maxParallel,
					GoalMode:    goalMode,
					// 记录来源，供前端刷新后按会话恢复卡片、排查时定位工作空间。
					BotID:     origin.BotID,
					SessionID: origin.SessionID,
					// 提交回合的身份：续跑回合据此继承原回合的工具权限（不超过原回合）。
					Origin: submitOrigin(ctx),
				})
				if err != nil {
					return nil, err
				}

				// 提交即阻塞：服务端把工作流跑到终态（completed/failed/terminated）再返回，
				// 对agent 来说 task 就是一个阻塞工具——无需再调轮询工具。
				// 复用与旧 task_status(wait:true) 相同的服务端等待逻辑，并推送进度避免界面卡死。
				var onProgress func(*StatusResult, time.Duration)
				if ctx.SendProgress != nil {
					// 关键：必须在阻塞开始前立刻推一次带 workflowId 的进度。
					//
					// 前端的工作流面板只从工具事件里提取 workflowId 来决定显示哪个工作流。
					// task 改为阻塞后，tool_result 要等工作流全部跑完（可能数十分钟）才到达，
					// 若只依赖 result，整个执行期间面板都不会出现——用户完全看不到进度。
					ctx.SendProgress(taskProgressPayload(result.WorkflowID,
						fmt.Sprintf("工作流已创建（%s），正在分析需求并分解任务…\n", result.WorkflowID)))

					onProgress = func(st *StatusResult, waited time.Duration) {
						ctx.SendProgress(taskProgressPayload(result.WorkflowID,
							fmt.Sprintf("工作流执行中… 状态=%s 已完成 %d/%d 子任务（已等待 %s）\n",
								st.Status, st.Progress.Completed, st.NodeCount,
								waited.Truncate(time.Second))))
					}
				}
				// 等待不越过本回合的墙钟硬上限（见 taskWaitBudget）：提前返回 timedOut，
				// 工作流在后台继续，结束后结果自动续跑回原会话。
				budget := taskWaitBudget(ctx, taskBlockingMaxTimeout)
				if budget <= 0 {
					st, err := mgr.GetStatus(result.WorkflowID)
					if err != nil {
						return nil, err
					}
					return &waitStatusResult{StatusResult: st, Waited: "0s", TimedOut: true, Hint: taskBackgroundHint}, nil
				}
				res, err := waitForTerminal(ctx, mgr, result.WorkflowID, budget, onProgress)
				if err != nil {
					return nil, err
				}
				if ferr := taskFailureResult(res); ferr != nil {
					return nil, ferr
				}
				if res != nil && res.TimedOut && budget < taskBlockingMaxTimeout {
					res.Hint = taskBackgroundHint
				}
				return res, nil
			}),
		},
		PromptSection: workflowToolPromptSection,
	}
}

// taskProgressPayload 构造 task 工具的进度事件 payload。
//
// 三个字段都不可缺：
//   - stream/chunk：前端 appendToolProgress 消费的既有字段，用于往工具卡片追加输出；
//   - workflowId：**前端工作流面板挂载的唯一来源**。task 是阻塞工具，tool_result 要等
//     工作流跑到终态才到达，若进度事件不带它，整个执行期间面板都不会出现。
//
// 前端 SSE 层会原样展开该 payload（services.js 里`...parts.payload`），
// 因此自定义字段能安全透传。
// taskFailureResult turns a failed workflow into a tool error.
// The text is status, duration, and the already-sanitized upstream error.
// It does not include the requirement, the prompt, or the request body.
func taskFailureResult(res *waitStatusResult) error {
	if res == nil || res.StatusResult == nil || res.Status != WorkflowFailed {
		return nil
	}
	waited := strings.TrimSpace(res.Waited)
	if waited == "" {
		waited = "0s"
	}
	detail := strings.TrimSpace(secret.Default().Redact(res.Error))
	msg := fmt.Sprintf("task failed: status=%s waited=%s", res.Status, waited)
	if detail != "" {
		msg += " error=" + detail
	}
	return errors.New(msg)
}

func taskProgressPayload(workflowID, chunk string) map[string]any {
	return map[string]any{
		"stream":     "stdout",
		"workflowId": workflowID,
		"chunk":      chunk,
	}
}

// asBool 宽松解析布尔入参。
//
// LLM 生成的 JSON 里布尔值经常写成字符串（"true"）或数字（1），
// 严格断言会让参数被静默忽略、功能看似「没生效」。
func asBool(v any) bool {
	switch x := v.(type) {
	case bool:
		return x
	case string:
		return x == "true" || x == "True" || x == "1" || x == "yes"
	case float64:
		return x != 0
	case int:
		return x != 0
	}
	return false
}

// asInt 宽松解析整数入参（JSON 数字会被解成 float64，LLM 也可能给字符串）。
func asInt(v any) int {
	switch x := v.(type) {
	case float64:
		return int(x)
	case int:
		return x
	case int64:
		return int(x)
	case string:
		n, err := strconv.Atoi(x)
		if err != nil {
			return 0
		}
		return n
	}
	return 0
}

// ============================================================================
// workflow_nodes
// ============================================================================

// nodesToolDef 创建 task_detail 工具。
func nodesToolDef(mgr *Manager) tools.ToolDef {
	return tools.ToolDef{
		Category: "workflow",
		Scopes:   []string{"private", "group"},
		Tool: llm.Tool{
			Name:         "task_detail",
			DeferredLoad: false, // 直接暴露工作流工具，避免被 deferred 加载队列排除导致 bot 永远搜不到
			Description:  "Query the detailed status of every sub-task in a task, including task description, execution result, error message, and dependencies. Two response formats are supported: flat (a sequential flat list) and tree (a tree built from the dependency graph, suited to UI rendering).",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"taskId": map[string]any{
						"type":        "string",
						"description": "Task ID.",
					},
					"format": map[string]any{
						"type":        "string",
						"enum":        []string{"flat", "tree"},
						"description": "Response format: flat (flat list) or tree (tree structure). Default flat.",
					},
				},
				"required": []string{"taskId"},
			},
			Execute: llm.ToolExecuteFunc(func(ctx *llm.ToolExecContext, input any) (any, error) {
				m, ok := input.(map[string]any)
				if !ok {
					return nil, fmt.Errorf("invalid input: expected object")
				}
				wfID, _ := m["taskId"].(string)
				if wfID == "" {
					return nil, fmt.Errorf("taskId is required")
				}
				format, _ := m["format"].(string)
				if format == "" {
					format = "flat"
				}
				return mgr.ListNodes(wfID, format)
			}),
		},
	}
}

// ============================================================================
// workflow_control
// ============================================================================

// controlToolDef 创建 task_control 工具。
func controlToolDef(mgr *Manager) tools.ToolDef {
	return tools.ToolDef{
		Category: "workflow",
		Scopes:   []string{"private", "group"},
		Tool: llm.Tool{
			Name:         "task_control",
			DeferredLoad: false, // 直接暴露工作流工具，避免被 deferred 加载队列排除导致 bot 永远搜不到
			Description:  "Perform a control operation on a task. Supported actions: 1) retry - rerun a specific failed/skipped sub-task; 2) pause - gracefully pause a running task (lets in-flight nodes finish without starting new ones); 3) resume - continue a paused/failed/interrupted/terminated task from its unfinished nodes; 4) steer - update guidance and incrementally replan remaining work while keeping completed nodes; 5) answer - submit the user's answer (option IDs and/or free-text message) to a task in status=awaiting_input and resume execution; 6) terminate - cancel the whole task.\n\nIMPORTANT: NEVER call terminate while the task is in the analysis phase (status=analyzing). During analysis the workflow is waiting on model inference to decompose the requirement, so there is no progress output for a while (first-token latency on reasoning models can reach tens of seconds). This is normal, not a hang, and terminating here kills a workflow that would have succeeded. Wait until it reaches running (sub-tasks generated), and only consider terminate if a node is genuinely stuck. If the requirement itself was wrong, fix it and submit again instead of terminating.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"taskId": map[string]any{
						"type":        "string",
						"description": "Task ID.",
					},
					"action": map[string]any{
						"type":        "string",
						"enum":        []string{"retry", "pause", "resume", "steer", "answer", "terminate"},
						"description": "Action type: retry, pause, resume, steer, answer, or terminate.",
					},
					"nodeId": map[string]any{
						"type":        "string",
						"description": "ID of the sub-task node to retry (required only when action=retry).",
					},
					"message": map[string]any{
						"type":        "string",
						"description": "New steering guidance (required when action=steer) or the user's free-text reply (when action=answer).",
					},
					"selectedIds": map[string]any{
						"type":        "array",
						"items":       map[string]any{"type": "string"},
						"description": "Selected option IDs from pendingInput.options when action=answer.",
					},
					"force": map[string]any{
						"type":        "boolean",
						"description": "Only for action=steer: when true, immediately interrupt in-flight nodes instead of waiting for them to finish (default false).",
					},
				},
				"required": []string{"taskId", "action"},
			},
			Execute: llm.ToolExecuteFunc(func(ctx *llm.ToolExecContext, input any) (any, error) {
				m, ok := input.(map[string]any)
				if !ok {
					return nil, fmt.Errorf("invalid input: expected object")
				}
				wfID, _ := m["taskId"].(string)
				action, _ := m["action"].(string)
				nodeID, _ := m["nodeId"].(string)
				message, _ := m["message"].(string)
				force, _ := m["force"].(bool)
				var selectedIDs []string
				if rawSel, ok := m["selectedIds"].([]any); ok {
					for _, item := range rawSel {
						if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
							selectedIDs = append(selectedIDs, strings.TrimSpace(s))
						}
					}
				} else if strSel, ok := m["selectedIds"].([]string); ok {
					for _, s := range strSel {
						if strings.TrimSpace(s) != "" {
							selectedIDs = append(selectedIDs, strings.TrimSpace(s))
						}
					}
				}
				if wfID == "" {
					return nil, fmt.Errorf("taskId is required")
				}
				if action == "" {
					return nil, fmt.Errorf("action is required")
				}
				var callCtx context.Context = context.Background()
				if ctx != nil && ctx.Context != nil {
					callCtx = ctx
				}
				return mgr.Control(callCtx, wfID, ControlRequest{
					Action:      ControlAction(action),
					NodeID:      nodeID,
					Message:     message,
					SelectedIDs: selectedIDs,
					Force:       force,
				})
			}),
		},
	}
}

// ============================================================================
// RegisterTools — 注册所有工作流工具
// ============================================================================

// RegisterTools 将工作流工具注册到 ToolManager。
//
// 注册的工具：
//   - task:          提交复杂多步骤任务；该调用会**阻塞**到工作流进入终态才返回
//   - task_detail:   查询子任务详情
//   - task_control:  控制操作（重试/终止）
//
// 使用示例：
//
//	wfMgr := workflow.Setup(wireCfg)
//	workflow.RegisterTools(toolMgr, wfMgr)
func RegisterTools(mgr *tools.ToolManager, wfMgr *Manager) error {
	return mgr.RegisterMany(
		submitToolDef(wfMgr),
		nodesToolDef(wfMgr),
		controlToolDef(wfMgr),
	)
}

// submitOrigin 取提交 task 的对话回合身份（LLMStage 注入的会话上下文），没有则返回 nil。
func submitOrigin(ctx *llm.ToolExecContext) *Origin {
	if ctx == nil {
		return nil
	}
	sctx, ok := tools.SessionContextFromContext(ctx)
	if !ok {
		return nil
	}
	return OriginFromSessionContext(sctx)
}
