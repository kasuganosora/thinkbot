package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	noop_trace "go.opentelemetry.io/otel/trace/noop"
	"go.uber.org/zap"

	"github.com/kasuganosora/thinkbot/llm"
	"github.com/kasuganosora/thinkbot/subagent"
	"github.com/kasuganosora/thinkbot/util/errs"
	"github.com/kasuganosora/thinkbot/util/idgen"
	"github.com/kasuganosora/thinkbot/util/strutil"
	"github.com/kasuganosora/thinkbot/util/traceid"
)

// ============================================================================
// Analyzer — 需求分析器
//
// 使用 LLM 将用户需求分解为 DAG 节点图。
// LLM 以 JSON 模式输出节点列表，Analyzer 解析后构建 Workflow 领域对象。
// ============================================================================

// Analyzer 分析用户需求并生成 DAG。
type Analyzer struct {
	saMgr  *subagent.SubAgentManager
	tracer trace.Tracer
	ec     EngineConfig
	logger *zap.SugaredLogger
}

// analyzerRetryWait 是第 attempt 次尝试开始前的等待。首次为 0。
// 测试把它换成 0，避免为了断言重试请求把用例拖到数十秒。
var analyzerRetryWait = func(attempt int) time.Duration {
	if attempt <= 1 {
		return 0
	}
	backoff := time.Duration(1<<(attempt-1)) * time.Second
	if backoff > 30*time.Second {
		backoff = 30 * time.Second
	}
	return backoff
}

// modelSamplingCall 准备一次分析/自愈调用。
// 最大输出只有在已经从模型配置得到正数时才发送并保留。
// 温度和 top_p 留给跟随层，从钉住的模型配置解析。
func (a *Analyzer) modelSamplingCall(ctx context.Context, maxTok int, extra ...subagent.Option) (context.Context, []subagent.Option) {
	keep := llm.KeptParams{ReasoningEffort: true}
	opts := append([]subagent.Option{}, extra...)
	if maxTok > 0 {
		keep.MaxTokens = true
		opts = append(opts, subagent.WithMaxTokens(maxTok))
	}
	return llm.WithKeptParams(ctx, keep), opts
}

// liveCall 返回这一次调用应使用的 context 和模型最大输出。
// 已钉住的快照保持不变；否则钉上当前最新快照，只对这一次调用有效。
func (a *Analyzer) liveCall(ctx context.Context) (context.Context, int) {
	max := a.ec.AnalyzerMaxTokens
	if a == nil || a.ec.BindLiveModel == nil {
		return ctx, max
	}
	var liveMax int
	ctx, _, liveMax = a.ec.BindLiveModel(ctx)
	if liveMax > 0 {
		max = liveMax
	}
	return ctx, max
}

// NewAnalyzer 创建分析器。
func NewAnalyzer(saMgr *subagent.SubAgentManager, tp trace.TracerProvider, ec EngineConfig, logger *zap.SugaredLogger) *Analyzer {
	if logger == nil {
		logger = zap.NewNop().Sugar()
	}
	if tp == nil {
		tp = noop_trace.NewTracerProvider()
	}
	return &Analyzer{
		saMgr:  saMgr,
		tracer: tp.Tracer("github.com/kasuganosora/thinkbot/workflow/analyzer"),
		ec:     ec,
		logger: logger.With("stage", "workflow_analyzer"),
	}
}

// maxNodeRetries / maxNodeIterations 限制 LLM 输出的重试/迭代上限，
// 防止恶意或异常输入导致节点无限重试。
const (
	maxNodeRetries    = 10
	maxNodeIterations = 10
	// analyzerExploreSoftSteps is how many LLM rounds the analyzer may spend
	// inspecting the workspace before it is told to emit the DAG.
	analyzerExploreSoftSteps = 6
	// analyzerExploreHardSteps is the absolute step cap. The rounds between
	// soft and hard exist so the nudge can still produce the DAG.
	analyzerExploreHardSteps = 8
)

// analyzerBudgetNudge is injected on the last soft exploration step.
const analyzerBudgetNudge = `Exploration budget is nearly exhausted. Stop calling tools now and output the final DAG JSON. A coarse but valid DAG is required; do not inspect further.`

// analyzerSystemPromptTemplate is the analyzer system prompt.
// Duration and exploration-budget tokens are filled by buildAnalyzerSystemPrompt
// from the same helpers the watchdog uses, so the text cannot drift.
const analyzerSystemPromptTemplate = `You are a task decomposition specialist, a planning agent that turns a complex requirement into an executable DAG of sub-tasks.

## Decomposition Principles

1. Split the requirement into independent, executable sub-tasks.
2. **Default to running sub-tasks in parallel**: add a dependency ONLY when the later task must read the earlier task's output (see "Maximize Parallelism").
3. Mark critical tasks with review=true: any task whose output quality directly affects downstream work must be reviewed.
4. Design a fitting SubAgent role (systemPrompt) for every task.

## Hard Constraints

- Every sub-task runs in an isolated SubAgent equipped with workspace tools governed by its "toolProfile" ("readonly", "analysis", "edit", or "full" — see "Tool Profile" below). Note that "analysis", "edit", and "full" all grant shell command and code execution, and "edit" / "full" also grant file creation and editing. Sub-tasks CAN and SHOULD directly run commands and inspect or modify workspace files within their profile — NEVER generate a placeholder node that claims it cannot call tools, reports an inability to execute commands, or instructs the SubAgent not to use tools granted by its profile.
- Sub-tasks CANNOT call workflow tools ("task", "task_detail", "task_control") or "spawn" sub-agents (no nested workflows or sub-agent delegation); a sub-task may call "ask_user_input" ONLY when genuinely blocked on a missing user decision that cannot be inferred from the workspace.
- Sub-tasks do NOT inherit the user's conversation history: each node only sees its own "task", "systemPrompt", and completed upstream "dependencies" outputs, so "task" descriptions MUST be self-contained with all required context (paths, URLs, constraints, and acceptance criteria).

## Dependency Rules

- "dependencies" lists the prerequisite node IDs (AND semantics: all of them must finish before the node runs).
- Nodes with no dependencies (empty array) run in parallel.
- Example — the dependency graph A→B, A→C, B→D, C→D:
  A: [], B: ["A"], C: ["A"], D: ["B","C"]
  Execution order: A → (B∥C) → D

## Maximize Parallelism (IMPORTANT — this directly determines total runtime)

**Default to no dependency. Fill in "dependencies" ONLY when a real data dependency exists.**

Decision rule: **ask yourself "does B truly need to read A's output before it can start?"**
- Yes (B consumes files / conclusions / interfaces produced by A) → B depends on A.
- No (you are merely used to doing them in order, or they share one umbrella goal) → **do NOT add a dependency**.

The most common mistake: chaining **mutually independent work of the same kind** into a single chain. Such work MUST all run in parallel.

<example>
Correct — reviewing several modules; they are independent, so run them all in parallel and accept once at the end:
n1 review composables/         deps: []
n2 review shared/              deps: []
n3 review api/                 deps: []
n4 review stores/              deps: []
n5 full verification + overall re-review   deps: ["n1","n2","n3","n4"]
Execution: (n1∥n2∥n3∥n4) → n5
</example>

<example>
NEVER do this — chaining independent modules multiplies total runtime for no benefit:
n1 review composables/  deps: []
n2 review shared/       deps: ["n1"]   ← wrong: n2 does not need n1's output
n3 review api/          deps: ["n2"]   ← wrong: same reason
n4 review stores/       deps: ["n3"]   ← wrong: same reason
</example>

Cases that genuinely require sequencing (only these get dependencies):
- "Scaffold the project first" → "then implement features on top of the scaffold" (the latter consumes files produced by the former).
- "Design the database schema first" → "then write the query layer against that schema".
- "Final verification / aggregation / submission" → depends on every work node it verifies (like n5 above).

## Use Your Tools to Scope the Work

You are NOT limited to guessing. You have workspace tools (read files, list directories, search/grep, run read-only commands). **Before decomposing, actually inspect the codebase**: measure how large each module or directory is, count files, look at the structure. Decompose based on what you OBSERVE, not on assumptions — this is exactly how you avoid creating a single node that is far too large to finish.

## Exploration Budget

You may spend at most __EXPLORE_SOFT__ tool rounds inspecting the workspace (absolute cap __EXPLORE_HARD__). When a message says the exploration budget is nearly exhausted, STOP calling tools and emit the DAG immediately. A coarse but valid DAG is better than another inspection pass.

## Execution Budget (CRITICAL — prevents nodes from being force-killed)

Each sub-task node runs in an isolated SubAgent with a HARD wall-clock cap of __NODE_HARD_LIMIT__ (enforced by the system; exceeding it kills the node). A node that breaches the cap can NEVER succeed, and retrying it with the same budget only hits the same cap again. Files the node already wrote survive the kill and are listed on the error, but the node itself still fails.

Therefore:
- If a scope is large — reviewing / analyzing / refactoring an entire big package, a whole top-level directory tree, or hundreds of files in one pass — it will likely breach the cap. **Decompose into finer granules**: one node per module, per sub-directory, or per bounded file set, each small enough to finish comfortably inside the budget.
- Prefer MANY small nodes running **in parallel** over one giant sequential node.
- Keep each node's "task" and "systemPrompt" CONCISE. Verbose nodes bloat the DAG JSON and risk exceeding the output budget.

<example>
Too large — one node reviewing the whole "agent/" tree will blow the __NODE_HARD_COMPOUND__ cap:
n1 review agent/   deps: []   ← wrong: scope too large for one node
Better — split per sub-package, all in parallel:
n1 review "agent/session/"     deps: []
n2 review "agent/stages/"      deps: []
n3 review "agent/memory/"      deps: []
n4 review "agent/engagement/"  deps: []
n5 overall re-review + integrate   deps: ["n1","n2","n3","n4"]
Execution: (n1∥n2∥n3∥n4) → n5
</example>

## Node Fields

- id: unique identifier, e.g. "n1", "n2", ...
- name: short task name
- task: detailed task description (exactly what the SubAgent must do)
- systemPrompt: role definition for the SubAgent (may be empty)
- dependencies: array of prerequisite node IDs (empty array means no dependency)
- review: whether the result needs review (set true for critical / high-risk tasks)
- reviewPrompt: review prompt (optional; empty means the default review rules are used)
- maxRetries: max retries when execution fails (default 2)
- maxIterations: max review iterations (default 3; only applies when review=true)
- feedback: [optional] array of fallback edges used ONLY by "goal mode" — when this node
  fails review, execution rolls back to these upstream nodes and reruns them, forming a
  "work → review → fix → review" loop. It only takes effect when goal mode is enabled for
  the whole task. If you leave it empty, the system automatically wires the final node's
  feedback to its direct upstream work nodes.
- toolProfile: [optional] the workspace-tool tier this node needs — one of
  "readonly" | "analysis" | "edit" | "full". See the section below.
- writeScope: [optional] array of relative workspace directory/file path prefixes this
  write node will modify (e.g. ["frontend/"], ["api/", "cmd/"]). Read-only and analysis
  nodes run in parallel automatically; write nodes with disjoint writeScope prefixes also
  run in parallel, while overlapping or omitted writeScope runs serially to prevent
  concurrent file conflicts.
- skills: [optional] up to 3 skill names chosen strictly from the Available Skills list
  (when provided in the user prompt) whose specialized checks apply to this node. Omit
  when no listed skill applies.

## Tool Profile (least privilege)

Each node runs in a SubAgent that **by default receives the full workspace toolset**,
including shell execution and file deletion. Declare only what the task actually needs:

| profile    | grants                                                                        |
|------------|-------------------------------------------------------------------------------|
| readonly   | list dir, read file, search content                                           |
| analysis   | readonly + run commands / code (tests / lint / build), no file-write tools    |
| edit       | analysis (including command / code execution) + create file, replace in file  |
| full       | everything, including delete and move (use only when required)                |

Rules:

- **Default to the narrowest tier that still lets the node finish.**
- Analysis / review / reporting tasks that only read code → "readonly" (runs concurrently).
- Tasks that must run commands (tests, lint, builds, inspections) without modifying files → "analysis" (runs concurrently).
- Tasks that create or modify files (and may also run commands) → "edit"; when multiple write nodes target disjoint subdirectories, declare "writeScope" (e.g. ["frontend/"]) so they can safely run in parallel.
- Use "full" **only** when the task genuinely needs to delete or move files.
- If you omit this field, the node gets "full" (current behavior). Declaring a narrower
  tier is always preferred when the task allows it.

## Output Format

You MUST return the DAG wrapped in <result> tags, with exactly this JSON structure inside:
{
  "nodes": [
    {
      "id": "n1",
      "name": "<short task name>",
      "task": "<detailed task description>",
      "systemPrompt": "<SubAgent role definition>",
      "dependencies": [],
      "review": false,
      "maxRetries": 2,
      "maxIterations": 3,
      "feedback": [],
      "toolProfile": "edit",
      "writeScope": []
    }
  ]
}

IMPORTANT: this bot serves Chinese end users. Write the "name", "task", "systemPrompt" and
"reviewPrompt" values in Chinese (中文). Preserve all JSON keys and node IDs exactly as
specified above.

## Strict Output Discipline (violations cause a parse failure and a redo)

- Wrap the ENTIRE DAG JSON in <result> and </result> tags. That wrapper is preferred. If you omit it, the reply must be exactly one JSON object (optionally inside a single markdown fence) and must not contain a second JSON value.
- Inside the tags, output **JSON only**. NEVER append any explanation, preamble, or closing remarks inside the tags.
- You MAY include a short line of reasoning BEFORE the <result> opening tag, but the JSON itself must be clean.
- NEVER wrap the inner JSON in a markdown code fence (three backticks).
- The JSON inside <result>...</result> must start with { and end with }, so it is plain text a JSON parser can consume directly.
- Prefer the <result> tags. A single bare JSON object, or one markdown fence that contains only that object, is also accepted. Prose with more than one JSON value, or text that is not JSON, is rejected and must be redone.`

// analyzerSystemPrompt is the prompt sent to the analyzer, with the live
// node hard limit and exploration budget filled in.
var analyzerSystemPrompt = buildAnalyzerSystemPrompt()

// buildAnalyzerSystemPrompt fills the duration and step-budget tokens.
func buildAnalyzerSystemPrompt() string {
	text := analyzerSystemPromptTemplate
	text = strings.ReplaceAll(text, "__NODE_HARD_LIMIT__", nodeHardLimitPhrase())
	text = strings.ReplaceAll(text, "__NODE_HARD_COMPOUND__", nodeHardLimitCompound())
	text = strings.ReplaceAll(text, "__EXPLORE_SOFT__", fmt.Sprintf("%d", analyzerExploreSoftSteps))
	text = strings.ReplaceAll(text, "__EXPLORE_HARD__", fmt.Sprintf("%d", analyzerExploreHardSteps))
	return text
}

// goalModeAnalyzerHint 在目标模式下追加到分析任务末尾，告知模型本次需要
// 一个可闭环的验收节点。system prompt 是静态的，模型无法从中判断当前请求
// 是否开启了目标模式，必须在任务侧显式说明。
const goalModeAnalyzerHint = `## GOAL MODE IS ENABLED FOR THIS REQUEST

Goal mode is on: the final deliverable is not complete until it has iterated to an acceptable
standard. You MUST follow these rules:

1. Put a **dedicated acceptance node** at the end of the DAG (e.g. "run the tests and confirm they all pass", "read the whole document and verify every requirement is met"). NEVER fold acceptance into a production node.
2. That acceptance node MUST set "review": true, and its reviewPrompt MUST state **concrete, decidable pass criteria** (pass / fail — not "good quality").
3. That acceptance node's "feedback" MUST list the IDs of the work nodes to roll back and redo when review fails (fallback edges are not dependencies and can never form a cycle, so listing several is safe).
4. **Multi-module / multi-stage requests** (e.g. "review N modules one by one, only move on when a module has no new issues, then review everything"):
   - Split each module/stage into a **separate node** and **chain them with dependencies in order** (m1 → m2 → ... → overall review), so the next one starts only after the previous one converges;
   - Set "review": true on every module node with a concrete reviewPrompt (e.g. "check this module item by item; pass only when no issue remains"). Goal mode makes each node review itself repeatedly until it passes, and modules do not interfere with each other;
   - You do NOT need to fill "feedback" on these intermediate nodes (a self-loop is wired automatically) — you only need the final acceptance node's feedback to be correct.
5. **Requirement-level acceptance checklist (optional, recommended)**: alongside "nodes", you may include a top-level "acceptanceCriteria" array of up to 8 concrete, verifiable requirement strings inside <result> (e.g. "acceptanceCriteria": ["All unit tests pass", "GET /items returns 404 for unknown IDs"]). The final acceptance node will be deterministically gated against every listed item.`

// analyzerResultTagRedoHint 在解析失败（缺失 <result> 标签）时附加到下一轮重试的任务末尾，
// 明确告诉模型必须严格用 <result>...</result> 包裹最终 DAG JSON，使「打回重做」真正生效。
const analyzerResultTagRedoHint = `Your previous output was missing the <result>...</result> tags and could not be parsed. You MUST wrap the final DAG JSON strictly between <result> and </result>, for example:
<result>
{ "nodes": [ ... ] }
</result>`

// dagNodeSpec 是分析器输出的单个节点规范。
//
// 刻意定义为**具名类型**而非匿名结构体：截断恢复路径（mapsToDagNodes）构造的是
// 同一批字段，此前那里用匿名结构体重复了一份字段列表（返回类型、make、循环内共三处）。
// 加一个字段就要同步改四处，漏一处就是编译错误或静默丢字段——本次加 toolProfile
// 即踩中。统一成具名类型后，字段只有一处定义。
type dagNodeSpec struct {
	ID           string   `json:"id"`
	Name         string   `json:"name"`
	Task         string   `json:"task"`
	SystemPrompt string   `json:"systemPrompt"`
	Dependencies []string `json:"dependencies"`
	Review       bool     `json:"review"`
	ReviewPrompt string   `json:"reviewPrompt"`
	MaxRetries   int      `json:"maxRetries"`
	// MaxIterations Review 迭代上限。
	MaxIterations int      `json:"maxIterations"`
	Feedback      []string `json:"feedback"`
	// ToolProfile 工具档位（readonly / analysis / edit / full）。
	// 空值合法，表示 full（不过滤）——存量数据与未声明场景都依赖这个默认。
	// 非空但非法的取值在下方 convert 阶段直接报错，不静默降级。
	ToolProfile string `json:"toolProfile"`
	// WriteScope 写节点声明的相对目录/文件路径前缀列表（可选）。
	WriteScope []string `json:"writeScope,omitempty"`
	// Skills 节点绑定的技能名列表（可选，经目录白名单过滤，最多 3 个）。
	Skills []string `json:"skills,omitempty"`
}

// dagSpec 是分析器输出的 DAG 规范（从 LLM JSON 解析）。
type dagSpec struct {
	Nodes              []dagNodeSpec `json:"nodes"`
	AcceptanceCriteria []any         `json:"acceptanceCriteria,omitempty"`
	Partial            bool          `json:"-"` // 标记节点由 recoverTruncatedDAGNodes 从闭合 <result> 内的残缺 JSON 部分挽救而来
}

// AnalyzeResult 保存需求分析的产物与完整性元数据。
type AnalyzeResult struct {
	Nodes              []*DAGNode
	AcceptanceCriteria []AcceptanceCriterion
	Partial            bool // 为 true 表示末次尝试接受了闭合 <result> 内部分挽救的残缺计划
}

// Analyze 分析需求并生成 DAG 节点列表（向后兼容包装，内部委托给 AnalyzePlan）。
func (a *Analyzer) Analyze(ctx context.Context, requirement string, goalMode bool, onProgress ...func(attempt int, phase string)) ([]*DAGNode, error) {
	res, err := a.AnalyzePlan(ctx, requirement, goalMode, onProgress...)
	if err != nil {
		return nil, err
	}
	return res.Nodes, nil
}

// AnalyzePlan 分析需求并生成 DAG 节点列表及完整性元数据。
//
// goalMode 为 true 时进入「目标模式」：分析完成后会自动把最终（无下游）节点的
// review 打开并将其 feedback 回退边接线到直接上游工作节点，从而实现
// 「工作→审查→修复→审查」的全局闭环（详见 wireGoalMode）。
//
// 注意：不强制使用 LLM 的 JSON 响应模式。经验表明 GLM 在
// response_format=json_object 且输入需求较长时，经常返回空 content（HTTP 200 但
// body 为空），导致解析直接失败、整个工作流在分析（准备）阶段就 failed 且无法恢复。
// 改为仅靠 system prompt 约束输出 JSON，并依赖 parseDAGSpec/ExtractJSON 的 markdown
// 容错提取。同时加入重试，偶发的空响应或截断可被自动恢复。
func (a *Analyzer) AnalyzePlan(ctx context.Context, requirement string, goalMode bool, onProgress ...func(attempt int, phase string)) (*AnalyzeResult, error) {
	ctx, span := a.tracer.Start(ctx, "workflow.analyzer.analyze")
	defer span.End()

	logger := traceid.WithLoggerFrom(ctx, a.logger)
	logger.Infow("analyzing requirement", "requirement_len", len(requirement))

	// onProgress 在每次尝试前后上报进度（用于前端展示分析阶段进展，避免「分析中…」长期无变化）。
	fireProgress := func(attempt int, phase string) {
		if len(onProgress) > 0 && onProgress[0] != nil {
			onProgress[0](attempt, phase)
		}
	}

	// 构建分析任务。
	//
	// 目标模式下必须显式告知分析器：system prompt 里 feedback 字段的说明是
	// 「仅当整个任务开启了目标模式时才生效」，但 system prompt 是静态的，
	// 模型无从判断本次请求是否开启。不告知的话它只会留空 feedback、退化为
	// 依赖 wireGoalMode 兜底接线（能跑，但拿不到一个专门的验收节点）。
	task := fmt.Sprintf("Decompose the following requirement into a DAG of sub-tasks:\n\n%s", requirement)
	if goalMode {
		task += "\n\n" + goalModeAnalyzerHint
	}
	skillSection, allowedSkills := buildAnalyzerSkillCatalog(a.ec.SkillCatalog)
	if skillSection != "" {
		task += "\n\n" + skillSection
	}

	// GLM 的空响应退化通常不是单次抖动，而是持续数十秒到数分钟的窗口：
	// 一旦进入该窗口，紧挨着的连续重试会全部撞在同一窗口里失败（实测 90s 内 3 连败）。
	// 因此重试之间采用指数退避，把多次尝试拉开到更宽的时间跨度上，
	// 显著提高"跨过退化窗口后自动恢复"的概率；退避可被 ctx 取消打断。
	const maxAttempts = 5
	var lastErr error
	// analyzerRedoFmtHint：缺失 <result> 包裹标签时的固定格式提醒。一旦触发即持久保留，
	// 跨多次重试只出现一次，提醒模型必须把最终 DAG JSON 放在 <result>...</result> 之间。
	var analyzerRedoFmtHint string
	// analyzerRedoReasons：跨重试累积的【具体】失败原因（解析错误 / 校验违规 / 截断），
	// 去重后逐条回传给模型，让模型明确知道上一轮哪里错了、怎么改，而不是盲目重试。
	var analyzerRedoReasons []string
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		// 分析阶段被显式终止（如外部调用 Control(terminate) 取消了 bgCtx）：
		// 立刻返回，不重试、不污染错误信息。上层会据此标记为 terminated 而非 failed。
		if cerr := ctx.Err(); cerr != nil {
			if errors.Is(cerr, context.DeadlineExceeded) {
				return nil, &analysisTimeoutError{limit: a.ec.AnalyzerMaxDuration, cause: lastErr}
			}
			return nil, errs.Wrap(cerr, "analysis canceled")
		}

		// 首次尝试不等待；后续尝试指数退避（2s, 4s, 8s, 16s，上限 30s）。
		// 重试不改温度：采样只跟随模型配置。
		if wait := analyzerRetryWait(attempt); wait > 0 {
			logger.Infow("backing off before analyzer retry",
				"attempt", attempt, "max_attempts", maxAttempts, "backoff", wait.String())
			select {
			case <-ctx.Done():
				if errors.Is(ctx.Err(), context.DeadlineExceeded) {
					return nil, &analysisTimeoutError{limit: a.ec.AnalyzerMaxDuration, cause: lastErr}
				}
				if lastErr == nil {
					lastErr = ctx.Err()
				}
				return nil, lastErr
			case <-time.After(wait):
			}
		}

		fireProgress(attempt, fmt.Sprintf("正在调用模型分析需求（第 %d/%d 次尝试）", attempt, maxAttempts))

		// The analyzer is a planning agent with workspace tools. Its exploration
		// is step-capped (soft + hard) and nudged to emit the DAG before the
		// phase deadline. Node execution uses a separate, much larger budget.
		// 组装重试时的纠错提示：固定格式提醒（缺失 <result>）+ 累积的具体失败原因。
		// 仅在第 2 次及以后附加，且只在确有可反馈内容时附加。
		effectiveTask := task
		if attempt > 1 {
			if hint := buildAnalyzerRedoHint(analyzerRedoFmtHint, analyzerRedoReasons); hint != "" {
				effectiveTask = task + "\n\n" + hint
			}
		}
		ctx, maxTok := a.liveCall(ctx)
		if maxTok <= 0 {
			maxTok = a.ec.AnalyzerMaxTokens
		}
		// 温度和 top_p 不在这里设置，也不保留。跟随层用钉住的模型配置填上；
		// 配置为 -1 或没有配置时，字段不会出现在请求里。
		callCtx, callOpts := a.modelSamplingCall(ctx, maxTok,
			subagent.WithStuckTimeout(a.ec.AnalyzerStuckTimeout),
			subagent.WithToolSteps(analyzerExploreSoftSteps),
			subagent.WithHardToolSteps(analyzerExploreHardSteps),
			subagent.WithBudgetNudge(analyzerBudgetNudge),
			subagent.WithReportToolBudget(),
		)
		raw, err := a.saMgr.DelegateStream(callCtx, analyzerSystemPrompt, effectiveTask, callOpts...)
		if err != nil {
			var budget *subagent.ToolBudgetError
			if errors.As(err, &budget) {
				// The last step may already contain the DAG. Keep it when it parses completely
				// (or on the final attempt if partially salvaged).
				if spec, perr := parseDAGSpec(budget.Text); perr == nil && (!spec.Partial || attempt == maxAttempts) {
					raw = budget.Text
					err = nil
				} else {
					lastErr = errs.Wrap(fmt.Errorf("%w: %s", errAnalyzerToolBudget, budget.Error()), "analyzer exploration budget exhausted")
					appendAnalyzerReason(&analyzerRedoReasons,
						"Your previous attempt used up the exploration tool budget before emitting a complete, parseable DAG. Inspect less and output the full DAG JSON earlier.")
					logger.Warnw("analyzer exploration budget exhausted, will retry",
						"attempt", attempt, "max_attempts", maxAttempts, "reason", budget.Reason)
					continue
				}
			}
		}
		if err != nil {
			if errors.Is(err, context.DeadlineExceeded) {
				return nil, &analysisTimeoutError{limit: a.ec.AnalyzerMaxDuration, cause: err}
			}
			// 上下文被取消（分析被终止）：不再重试，直接返回清晰错误。
			if errors.Is(err, context.Canceled) {
				return nil, errs.Wrap(err, "analysis canceled")
			}
			lastErr = errs.Wrap(fmt.Errorf("%w: %w", errAnalyzerModel, err), "analyzer LLM call failed")
			logger.Warnw("analyzer LLM call failed, will retry",
				"attempt", attempt, "max_attempts", maxAttempts, "error", err)
			continue
		}

		raw = strings.TrimSpace(raw)
		if raw == "" {
			lastErr = errs.New("analyzer returned empty response")
			logger.Warnw("analyzer returned empty response, will retry",
				"attempt", attempt, "max_attempts", maxAttempts)
			continue
		}

		// 解析 JSON（支持 <result> 包裹、markdown 包裹与混合文本容错提取）
		spec, perr := parseDAGSpec(raw)
		if perr != nil {
			lastErr = errs.Wrap(fmt.Errorf("%w: %v", errAnalyzerParse, perr), "failed to parse analyzer output")
			// 按失败类型把【具体原因】累积进重试提示，下一轮让模型知道错在哪、怎么改：
			if errors.Is(perr, errNoResultTag) {
				// 缺失 <result> 标签：固定格式提醒（持久，不随次数叠加）。
				analyzerRedoFmtHint = analyzerResultTagRedoHint
			} else if looksTruncated(perr) {
				// 被 max_tokens 硬截断：明确告诉模型要缩小 DAG，否则重跑仍会被截。
				appendAnalyzerReason(&analyzerRedoReasons,
					"Your previous output was truncated by the token limit (incomplete JSON, could not be parsed). Reduce the number of nodes and make each node's task/systemPrompt more concise so the entire JSON finishes within a single response.")
			} else if strings.Contains(perr.Error(), "0 nodes") {
				// 解析成功但节点列表为空：提示至少生成一个节点。
				appendAnalyzerReason(&analyzerRedoReasons,
					"Your previous output parsed as JSON, but the \"nodes\" array was empty. Generate at least one node to decompose the requirement into executable sub-tasks.")
			} else {
				// 其它解析错误（非法 JSON 语法）：把具体语法错误回传给模型。
				reason := "JSON parsing inside <result> failed in your previous output: " + jsonErrorText(raw) +
					". Fix it into valid JSON (double-quote all keys, balance all brackets/braces, remove trailing commas, and do not wrap in markdown code fences)."
				appendAnalyzerReason(&analyzerRedoReasons, reason)
			}
			// 输出被 max_tokens 硬截断时，报错只是笼统的 "unexpected end of JSON input"，
			// 极易被误判成「模型不听话」。这里显式点名预算，让日志直接指向可调参数。
			if looksTruncated(perr) {
				logger.Warnw("analyzer output looks TRUNCATED by the output budget, will retry",
					"attempt", attempt, "max_attempts", maxAttempts,
					"raw_len", len(raw),
					"max_tokens", a.ec.AnalyzerMaxTokens,
					"hint", "budget follows the bot's selected model maxTokens; it is shared by reasoning + body on thinking models. Raise maxTokens on that model in provider settings",
					"error", perr)
			} else {
				logger.Warnw("analyzer parse failed, will retry",
					"attempt", attempt, "max_attempts", maxAttempts,
					"raw_len", len(raw), "error", perr)
			}
			continue
		}

		// 闭合 <result> 内 JSON 损坏导致 recoverTruncatedDAGNodes 部分挽救：
		// 非末次尝试绝不默默接受漏节点的残缺计划，附精简提示重试；仅在末次尝试且 DAG 校验
		// 通过时接受并标记 Partial=true。
		if spec.Partial && attempt < maxAttempts {
			lastErr = errs.Wrap(errAnalyzerParse, "analyzer output inside <result> was partially truncated")
			appendAnalyzerReason(&analyzerRedoReasons,
				"Your previous <result> JSON was incomplete or corrupted so only a partial subset of nodes could be parsed. Reduce the number of nodes and keep each node's task/systemPrompt concise so the complete, valid JSON finishes cleanly inside <result>...</result>.")
			logger.Warnw("analyzer output inside <result> was partially recovered, will retry",
				"attempt", attempt, "max_attempts", maxAttempts, "recovered_nodes", len(spec.Nodes))
			continue
		}

		// 转换为领域对象
		nodes := make([]*DAGNode, 0, len(spec.Nodes))
		for _, sn := range spec.Nodes {
			maxRetries := sn.MaxRetries
			if maxRetries <= 0 {
				maxRetries = 2
			} else if maxRetries > maxNodeRetries {
				maxRetries = maxNodeRetries
			}
			maxIter := sn.MaxIterations
			if maxIter <= 0 {
				maxIter = 3
			} else if maxIter > maxNodeIterations {
				maxIter = maxNodeIterations
			}

			// 档位解析：节点未声明时回退到引擎配置的默认档位（配置为空 → full，
			// 向后兼容）；非空非法值 → **报错**。
			//
			// 这里刻意不静默降级：若把 "radonly" 这类拼写错误静默当作 full，
			// 作者会以为自己声明了只读限制而实际没有——这比不声明更危险。
			// 借鉴 gh-aw CTR-023 的精神：拒绝提供虚假安全感的配置。
			//
			// 优先级：节点显式声明 > 引擎配置默认值 > full。
			rawProfile := sn.ToolProfile
			if rawProfile == "" {
				rawProfile = a.ec.DefaultToolProfile
			}
			profile, perr := ParseToolProfile(rawProfile)
			if perr != nil {
				return nil, errs.Wrapf(perr, "node %q has invalid toolProfile", sn.ID)
			}

			filteredSkills, droppedSkills := filterAllowedNodeSkills(sn.Skills, allowedSkills)
			if len(droppedSkills) > 0 {
				logger.Debugw("dropped unknown or excess skills from analyzer node",
					"node_id", sn.ID, "dropped", droppedSkills)
			}

			nodes = append(nodes, &DAGNode{
				ID:            sn.ID,
				Name:          sn.Name,
				Task:          sn.Task,
				SystemPrompt:  sn.SystemPrompt,
				Dependencies:  sn.Dependencies,
				Review:        sn.Review,
				ReviewPrompt:  sn.ReviewPrompt,
				MaxRetries:    maxRetries,
				MaxIterations: maxIter,
				Feedback:      sn.Feedback,
				ToolProfile:   profile,
				WriteScope:    sn.WriteScope,
				Skills:        filteredSkills,
			})
		}

		// 目标模式：自动接线最终节点的 review + feedback 回退边（在校验前完成）。
		if goalMode {
			wireGoalMode(nodes)
		}

		// 校验 DAG（feedback 边不计入 Dependencies，故不影响无环性校验）
		if err := ValidateDAG(nodes); err != nil {
			lastErr = errs.Wrap(err, "generated DAG is invalid")
			// 把具体的 DAG 契约违规原因回传给模型（重复 ID / 依赖未知节点 / 自依赖 / 环等），
			// 让模型知道错在哪个节点、怎么改，而不是盲目重试。
			reason := "The DAG from your previous output failed structural validation: " + err.Error() +
				". Check that every node id is non-empty and unique, every node id referenced in dependencies actually exists, and there are no dependency cycles."
			appendAnalyzerReason(&analyzerRedoReasons, reason)
			logger.Warnw("generated DAG invalid, will retry",
				"attempt", attempt, "max_attempts", maxAttempts, "error", err)
			continue
		}

		if spec.Partial {
			logger.Warnw("accepting partially recovered DAG on final attempt",
				"nodes", len(nodes), "attempt", attempt)
		}
		span.SetAttributes(
			attribute.Int("analyzer.node_count", len(nodes)),
			attribute.Bool("analyzer.plan_partial", spec.Partial),
		)
		logger.Infow("requirement analyzed", "nodes", len(nodes), "attempt", attempt, "partial", spec.Partial)
		for _, n := range nodes {
			logger.Debugw("node", "id", n.ID, "name", n.Name,
				"deps", n.Dependencies, "review", n.Review)
		}
		var criteria []AcceptanceCriterion
		if goalMode {
			criteria = normalizeAcceptanceCriteria(spec.AcceptanceCriteria, 1)
		}
		return &AnalyzeResult{
			Nodes:              nodes,
			AcceptanceCriteria: criteria,
			Partial:            spec.Partial,
		}, nil
	}

	span.RecordError(lastErr)
	return nil, lastErr
}

// errNoResultTag means the output has neither a closed <result> pair nor one
// unambiguous JSON value. The analyzer retries with a format hint.
var errNoResultTag = errors.New("analyzer output missing <result>...</result> tags")

// Failure classes surfaced to the workflow manager. They are distinct so a
// phase deadline is not reported as an unstable model service.
var (
	errAnalyzerParse      = errors.New("analyzer output unparsable")
	errAnalyzerToolBudget = errors.New("analyzer tool budget exhausted")
	errAnalyzerModel      = errors.New("analyzer model call failed")
)

// analysisTimeoutError is the analysis-phase wall-clock deadline.
// cause is the last underlying failure, when one was already known.
type analysisTimeoutError struct {
	limit time.Duration
	cause error
}

func (e *analysisTimeoutError) Error() string {
	if e == nil {
		return "analysis timed out"
	}
	if e.cause != nil {
		return fmt.Sprintf("analysis timed out after %s: %v", e.limit, e.cause)
	}
	return fmt.Sprintf("analysis timed out after %s", e.limit)
}

func (e *analysisTimeoutError) Unwrap() error { return e.cause }

func isAnalysisTimeout(err error) bool {
	var te *analysisTimeoutError
	return errors.As(err, &te) || errors.Is(err, context.DeadlineExceeded)
}

// analysisFailureMessage is the user-facing analysis error.
// It separates a phase timeout, a parse failure, exploration-budget
// exhaustion, and an upstream model error.
func analysisFailureMessage(err error, limit time.Duration) string {
	if err == nil {
		return "需求分析失败"
	}
	timeout := isAnalysisTimeout(err)
	switch {
	case timeout && errors.Is(err, errAnalyzerToolBudget):
		return fmt.Sprintf("需求分析超时（超过 %s）：探查步数预算已用尽，模型尚未输出可解析的 DAG", limitLabel(limit))
	case timeout && errors.Is(err, errAnalyzerParse):
		return fmt.Sprintf("需求分析超时（超过 %s）：模型输出无法解析为 DAG", limitLabel(limit))
	case timeout:
		return fmt.Sprintf("需求分析超时（超过 %s）。分析阶段未在时限内完成，请稍后重试", limitLabel(limit))
	case errors.Is(err, errAnalyzerToolBudget):
		return "需求分析失败: 探查步数预算已用尽，模型没有在步数上限内输出可解析的 DAG"
	case errors.Is(err, errAnalyzerParse):
		return "需求分析失败: 模型输出无法解析为 DAG"
	case errors.Is(err, errAnalyzerModel):
		// SafeErrorText prefers a structured LLMError. Its text is the
		// sanitized provider diagnostic (status, param, type) and does not
		// include upstream free text or secrets.
		detail := llm.SafeErrorText(err)
		if detail == "" || detail == "request failed" || detail == "analyzer LLM call failed" {
			detail = "模型调用失败"
		}
		return "需求分析失败: 模型调用出错（" + detail + "）"
	default:
		detail := llm.SafeErrorText(err)
		if detail == "" {
			detail = "未知错误"
		}
		return "需求分析失败: " + detail
	}
}

func limitLabel(limit time.Duration) string {
	if limit <= 0 {
		return "时限"
	}
	return limit.String()
}

// extractResultTag 从文本中提取最后一个 <result>...</result> 包裹的内容。
// 取最后一个闭合对（最可能是最终答案），避免把中间推理步骤里的标签误当作结果。
// 找不到合法配对时返回 ("", false)。
func extractResultTag(s string) (string, bool) {
	lower := strings.ToLower(s)
	const closeTag = "</result>"
	ci := strings.LastIndex(lower, closeTag)
	if ci < 0 {
		return "", false
	}
	const openTag = "<result>"
	oi := strings.LastIndex(lower[:ci], openTag)
	if oi < 0 {
		return "", false
	}
	inner := s[oi+len(openTag) : ci]
	return inner, true
}

// modelJSONPayload isolates the JSON text a model meant to return.
// A closed <result> pair wins. When the tags are absent, only one
// unambiguous JSON value is accepted (the whole reply, one markdown fence,
// or exactly one top-level object/array with no second brace outside it).
// An opening tag without a close is treated as truncated and is not guessed.
func modelJSONPayload(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", errNoResultTag
	}
	if inner, ok := extractResultTag(raw); ok {
		return strings.TrimSpace(inner), nil
	}
	if strings.Contains(strings.ToLower(raw), "<result>") {
		return "", errNoResultTag
	}
	if body, ok := unambiguousJSONPayload(raw); ok {
		return body, nil
	}
	return "", errNoResultTag
}

// unambiguousJSONPayload accepts raw only when it contains exactly one
// top-level JSON value and ExtractJSON can parse that value. A second
// object, or leftover braces, is ambiguous and rejected.
func unambiguousJSONPayload(raw string) (string, bool) {
	s := strings.TrimSpace(strings.TrimPrefix(raw, "\ufeff"))
	if body, ok := unwrapSingleFence(s); ok {
		s = strings.TrimSpace(body)
	}
	spans := topLevelJSONSpans(s)
	if len(spans) != 1 {
		return "", false
	}
	rest := withoutFirst(s, spans[0])
	if strings.ContainsAny(rest, "{[") {
		return "", false
	}
	var probe any
	if err := strutil.ExtractJSON(spans[0], &probe); err != nil {
		return "", false
	}
	return spans[0], true
}

// ambiguousJSON reports more than one top-level JSON value, including
// inside a single <result> body or one markdown fence.
func ambiguousJSON(body string) bool {
	s := strings.TrimSpace(body)
	if inner, ok := unwrapSingleFence(s); ok {
		s = strings.TrimSpace(inner)
	}
	return len(topLevelJSONSpans(s)) > 1
}

func unwrapSingleFence(s string) (string, bool) {
	s = strings.TrimSpace(s)
	if !strings.HasPrefix(s, "```") {
		return "", false
	}
	rest := s[3:]
	nl := strings.IndexByte(rest, '\n')
	if nl < 0 {
		return "", false
	}
	rest = rest[nl+1:]
	end := strings.LastIndex(rest, "```")
	if end < 0 {
		return "", false
	}
	if strings.TrimSpace(rest[end+3:]) != "" {
		return "", false
	}
	return strings.TrimSpace(rest[:end]), true
}

func topLevelJSONSpans(s string) []string {
	var spans []string
	for i := 0; i < len(s); {
		c := s[i]
		if c != '{' && c != '[' {
			i++
			continue
		}
		close := byte('}')
		if c == '[' {
			close = ']'
		}
		frag, ok := balancedSpan(s[i:], c, close)
		if !ok {
			// An unclosed outer value is truncated, not a second candidate.
			break
		}
		spans = append(spans, frag)
		i += len(frag)
	}
	return spans
}

func balancedSpan(s string, open, close byte) (string, bool) {
	if s == "" || s[0] != open {
		return "", false
	}
	depth := 0
	inStr := false
	esc := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if inStr {
			if esc {
				esc = false
				continue
			}
			if c == '\\' {
				esc = true
				continue
			}
			if c == '"' {
				inStr = false
			}
			continue
		}
		switch c {
		case '"':
			inStr = true
		case open:
			depth++
		case close:
			depth--
			if depth == 0 {
				return s[:i+1], true
			}
		}
	}
	return "", false
}

func withoutFirst(s, span string) string {
	i := strings.Index(s, span)
	if i < 0 {
		return s
	}
	return s[:i] + s[i+len(span):]
}

// parseDAGSpec parses model output into a dagSpec.
// It accepts a <result> pair, or one unambiguous bare JSON value or markdown fence, and can recover a truncated node list.
// More than one top-level JSON value is ambiguous and rejected.
func parseDAGSpec(raw string) (*dagSpec, error) {
	body, err := modelJSONPayload(raw)
	if err != nil {
		return nil, err
	}
	if ambiguousJSON(body) {
		return nil, errs.New("ambiguous JSON: multiple top-level values")
	}
	raw = body

	// 清理 markdown 代码块包裹
	if strings.HasPrefix(raw, "```") {
		orig := raw
		lines := strings.Split(raw, "\n")
		var sb strings.Builder
		inBlock := false
		for _, line := range lines {
			if strings.HasPrefix(line, "```") {
				inBlock = !inBlock
				continue
			}
			if inBlock {
				sb.WriteString(line)
				sb.WriteString("\n")
			}
		}
		raw = sb.String()
		if raw == "" {
			// 没有代码块结束符，直接去除开头的 ```json
			raw = strings.TrimSpace(strings.TrimPrefix(strings.TrimPrefix(orig, "```json"), "```"))
		}
	}

	var spec dagSpec
	if err := strutil.ExtractJSON(raw, &spec); err == nil {
		if len(spec.Nodes) == 0 {
			return nil, errs.New("analyzer returned 0 nodes")
		}
		return &spec, nil
	}

	// ---- 截断恢复：闭合 <result>...</result> 内 JSON 缺损或被截断时，扫描提取完整对象。
	// 标记 Partial=true，使 AnalyzePlan 在非末次尝试时主动重试，仅在末次尝试且 DAG 校验通过后
	// 才接受并对外显式标注 PlanPartial。
	if recovered, ok := recoverTruncatedDAGNodes(raw); ok && len(recovered.Nodes) > 0 {
		recovered.Partial = true
		return recovered, nil
	}

	return nil, errs.Wrapf(strutil.ExtractJSON(raw, &spec), "invalid JSON: %s", strutil.Truncate(raw, 200))
}

// looksTruncated 判断解析错误是否源于「输出被硬截断」而非「模型格式不对」。
//
// 被 max_tokens 截断时 encoding/json 只会报 "unexpected end of JSON input"
// 一类的输入提前结束错误，和「模型返回了说明文字」在日志里长得几乎一样。
// 区分开来，才能把排查方向直接指向输出预算而不是提示词。
func looksTruncated(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "unexpected end of json") ||
		strings.Contains(msg, "unexpected eof")
}

// appendAnalyzerReason 去重地把一条失败原因加入累积列表（同一原因跨多次重试只保留一条）。
func appendAnalyzerReason(reasons *[]string, reason string) {
	for _, r := range *reasons {
		if r == reason {
			return
		}
	}
	*reasons = append(*reasons, reason)
}

// buildAnalyzerRedoHint 把「缺失 <result> 的固定格式提醒」+「跨重试累积的具体失败原因」
// 拼成回传给模型的中文纠错提示。两者皆空时返回空串（不附加任何内容）。
func buildAnalyzerRedoHint(fmtHint string, reasons []string) string {
	if fmtHint == "" && len(reasons) == 0 {
		return ""
	}
	var sb strings.Builder
	if fmtHint != "" {
		sb.WriteString(fmtHint)
	}
	if len(reasons) > 0 {
		if sb.Len() > 0 {
			sb.WriteString("\n\n")
		}
		sb.WriteString("## Your previous output failed parsing or validation — fix every issue below and redo\n")
		for _, r := range reasons {
			sb.WriteString("- ")
			sb.WriteString(r)
			sb.WriteString("\n")
		}
	}
	return sb.String()
}

// jsonErrorText 从 LLM 输出中提取干净、可操作的 JSON 语法错误文本。
// 优先取 <result> 内部内容；剥离 markdown 代码块后交给 ExtractJSON 取真实语法错误，
// 并截到合理长度，避免把大段原始输出塞回模型提示里。
func jsonErrorText(raw string) string {
	inner := raw
	if s, ok := extractResultTag(raw); ok {
		inner = s
	}
	inner = strings.TrimSpace(inner)
	if strings.HasPrefix(inner, "```") {
		if i := strings.Index(inner, "\n"); i >= 0 {
			inner = inner[i+1:]
		}
		if j := strings.LastIndex(inner, "```"); j >= 0 {
			inner = inner[:j]
		}
		inner = strings.TrimSpace(inner)
	}
	var spec dagSpec
	if err := strutil.ExtractJSON(inner, &spec); err != nil {
		msg := err.Error()
		if len(msg) > 300 {
			msg = msg[:300]
		}
		return msg
	}
	return "unknown JSON error"
}

// recoverTruncatedDAGNodes 从被截断的 LLM 输出中恢复完整的 DAG 节点。
//
// 当模型输出因 max_tokens 限制被截断时，JSON 数组的末尾通常不完整（缺少闭合的
// } 或 ]）。本函数通过括号配平扫描提取 nodes 数组中每个结构完整的对象，
// 丢弃尾部截断的部分，用恢复出的完整节点重新组装 dagSpec。
//
// 返回 (recoveredSpec, true) 表示成功恢复了至少一个节点；
// 返回 (nil, false) 表示无法恢复（输出中不存在任何完整节点对象）。
func recoverTruncatedDAGNodes(raw string) (*dagSpec, bool) {
	// 先尝试用 ExtractJSON 提取最外层 { } 对象（可能 "nodes" 值被截断但外层完整）
	var outer map[string]any
	if err := strutil.ExtractJSON(raw, &outer); err == nil {
		if nodesRaw, ok := outer["nodes"]; ok {
			// nodes 可能是完整数组或截断数组
			if arr, ok := nodesRaw.([]any); ok {
				if recovered := extractCompleteObjects(arr); len(recovered) > 0 {
					if nodes := mapsToDagNodes(recovered); len(nodes) > 0 {
						return &dagSpec{Nodes: nodes}, true
					}
				}
			}
		}
	}

	// 外层对象也解析失败：直接在原始文本中扫描 [ ... ] 内的完整对象
	// 找到 "nodes": [ 之后的内容，逐个提取完整 { ... } 块
	arrStart := strings.Index(raw, `"nodes"`)
	if arrStart < 0 {
		return nil, false
	}
	bracketStart := strings.Index(raw[arrStart:], "[")
	if bracketStart < 0 {
		return nil, false
	}
	arrContent := raw[arrStart+bracketStart+1:]

	var completeObjs []map[string]any
	pos := 0
	for pos < len(arrContent) {
		// 跳过空白和逗号
		for pos < len(arrContent) && (arrContent[pos] == ' ' || arrContent[pos] == '\n' || arrContent[pos] == '\r' || arrContent[pos] == '\t' || arrContent[pos] == ',') {
			pos++
		}
		if pos >= len(arrContent) || arrContent[pos] != '{' {
			break // 遇到了非 { 字符（可能是 ] 或 EOF），说明后续无更多完整对象
		}

		objStr, balanced := extractBalancedGo(arrContent[pos:], '{', '}')
		if !balanced {
			break // 当前对象不完整，后续也不会有完整的了
		}

		var obj map[string]any
		if err := json.Unmarshal([]byte(objStr), &obj); err != nil {
			pos += len(objStr) + 1 // 跳过这个无法解析的对象
			continue
		}
		completeObjs = append(completeObjs, obj)
		pos += len(objStr)
	}

	if len(completeObjs) == 0 {
		return nil, false
	}
	if nodes := mapsToDagNodes(completeObjs); len(nodes) > 0 {
		return &dagSpec{Nodes: nodes}, true
	}
	return nil, false
}

// extractBalancedGo 是 Go 原生实现的括号配平扫描（与 strutil.extractBalanced 逻辑一致，
// 但返回 (string, bool) 以便在 analyzer 包内使用，避免循环依赖）。
func extractBalancedGo(s string, open, close byte) (string, bool) {
	if len(s) == 0 || s[0] != open {
		return "", false
	}
	depth := 0
	inStr := false
	esc := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if inStr {
			if esc {
				esc = false
			} else if c == '\\' {
				esc = true
			} else if c == '"' {
				inStr = false
			}
			continue
		}
		switch c {
		case '"':
			inStr = true
		case open:
			depth++
		case close:
			depth--
			if depth == 0 {
				return s[:i+1], true
			}
		}
	}
	return "", false
}

// extractCompleteObjects 从 []any 数组中提取所有可序列化为完整 JSON 的元素。
// 对于截断场景，末尾元素通常是 map[string]any 且包含不完整的字符串值，
// json.Marshal 会失败；这些元素将被丢弃。
func extractCompleteObjects(arr []any) []map[string]any {
	var result []map[string]any
	for _, item := range arr {
		obj, ok := item.(map[string]any)
		if !ok {
			continue
		}
		// 验证该对象可以合法序列化（字段值都是完整类型）
		if _, err := json.Marshal(obj); err != nil {
			continue // 截断导致的半成品对象，丢弃
		}
		result = append(result, obj)
	}
	return result
}

func coalesceString(m map[string]any, key string) string {
	if v, ok := m[key].(string); ok {
		return v
	}
	return ""
}

func coalesceStringSlice(m map[string]any, key string) []string {
	if v, ok := m[key].([]any); ok {
		s := make([]string, 0, len(v))
		for _, item := range v {
			if str, ok := item.(string); ok {
				s = append(s, str)
			}
		}
		return s
	}
	if v, ok := m[key].(string); ok && v != "" {
		return []string{v}
	}
	return nil
}

// mapsToDagNodes 将 []map[string]any 转换为 dagSpec.Nodes 的匿名结构体切片。
// 用于截断恢复场景：从 LLM 截断输出中提取的完整对象需要映射到强类型节点。
func mapsToDagNodes(objs []map[string]any) []dagNodeSpec {
	nodes := make([]dagNodeSpec, 0, len(objs))
	for _, obj := range objs {
		node := dagNodeSpec{
			ID:           coalesceString(obj, "id"),
			Name:         coalesceString(obj, "name"),
			Task:         coalesceString(obj, "task"),
			SystemPrompt: coalesceString(obj, "systemPrompt"),
			ReviewPrompt: coalesceString(obj, "reviewPrompt"),
			Dependencies: coalesceStringSlice(obj, "dependencies"),
			Feedback:     coalesceStringSlice(obj, "feedback"),
			ToolProfile:  coalesceString(obj, "toolProfile"),
			WriteScope:   coalesceStringSlice(obj, "writeScope"),
			Skills:       coalesceStringSlice(obj, "skills"),
		}
		if v, ok := obj["review"].(bool); ok {
			node.Review = v
		}
		if v, ok := obj["maxRetries"].(float64); ok {
			node.MaxRetries = int(v)
		}
		if v, ok := obj["maxIterations"].(float64); ok {
			node.MaxIterations = int(v)
		}
		nodes = append(nodes, node)
	}
	return nodes
}

const (
	maxAnalyzerSkillCatalogItems = 20
	maxAnalyzerSkillDescRunes    = 160
	maxAnalyzerSkillPlanRunes    = 120
	maxNodeSkills                = 3
)

// buildAnalyzerSkillCatalog 将轻量技能摘要目录格式化为分析器用户消息的末尾段落，
// 同时返回小写名 → 规范名的白名单映射。静态 analyzerSystemPrompt 不受影响。
func buildAnalyzerSkillCatalog(fn func() []WorkflowSkillSummary) (string, map[string]string) {
	if fn == nil {
		return "", nil
	}
	raw := fn()
	if len(raw) == 0 {
		return "", nil
	}

	allowed := make(map[string]string, len(raw))
	var sb strings.Builder
	sb.WriteString("## Available Skills (optional)\n")
	sb.WriteString("You may attach up to 3 skill names from this exact list to any node's \"skills\" array when relevant. Do NOT invent skill names outside this list.\n")

	count := 0
	for _, item := range raw {
		name := strings.TrimSpace(item.Name)
		if name == "" {
			continue
		}
		key := strings.ToLower(name)
		if _, dup := allowed[key]; dup {
			continue
		}
		allowed[key] = name
		count++
		if count > maxAnalyzerSkillCatalogItems {
			continue
		}
		desc := strings.ReplaceAll(strings.TrimSpace(sanitizeFeedback(item.Description).Cleaned), "\n", " ")
		desc, _ = truncateRunesUTF8(desc, maxAnalyzerSkillDescRunes, "...")
		fmt.Fprintf(&sb, "- %s: %s", name, desc)
		if plan := strings.ReplaceAll(strings.TrimSpace(sanitizeFeedback(item.PlanningNotes).Cleaned), "\n", " "); plan != "" {
			plan, _ = truncateRunesUTF8(plan, maxAnalyzerSkillPlanRunes, "...")
			fmt.Fprintf(&sb, " (planning: %s)", plan)
		}
		sb.WriteByte('\n')
	}
	if len(allowed) == 0 {
		return "", nil
	}
	return strings.TrimRight(sb.String(), "\n"), allowed
}

// filterAllowedNodeSkills 按白名单过滤去重分析器输出的技能名，最多保留 maxNodeSkills 个。
// 未知/幻觉技能名静默剔除并在第二返回值上报，绝不因此导致整张 DAG 失败。
func filterAllowedNodeSkills(requested []string, allowed map[string]string) (kept, dropped []string) {
	if len(requested) == 0 {
		return nil, nil
	}
	seen := make(map[string]struct{}, len(requested))
	for _, raw := range requested {
		name := strings.TrimSpace(raw)
		if name == "" {
			continue
		}
		key := strings.ToLower(name)
		canonical, ok := allowed[key]
		if !ok {
			dropped = append(dropped, name)
			continue
		}
		if _, dup := seen[canonical]; dup {
			continue
		}
		if len(kept) >= maxNodeSkills {
			dropped = append(dropped, canonical)
			continue
		}
		seen[canonical] = struct{}{}
		kept = append(kept, canonical)
	}
	return kept, dropped
}

// GenerateWorkflowID 生成工作流 ID。
func GenerateWorkflowID() string {
	return idgen.New("wf")
}

// maxFeedbackEdges 单个目标模式节点允许的最大回退边数（防御性上限）。
const maxFeedbackEdges = 8

// wireGoalMode 在目标模式下自动接线「目标模式闭环」：
//   - 强制所有节点 review=true：目标模式下每个模块/阶段都应迭代到审查通过才算完成，
//     而非一次产出即终态。这同时支持「单任务反复打磨」与「多模块逐模块门禁」——
//     模块间由依赖链保证顺序（前一个收敛后下一个才开始），每个模块自带收敛循环。
//   - 回退边（feedback）兜底：LLM 已显式指定的保留；否则按节点角色自动接线：
//     · 非终点节点（有下游依赖它）→ 自环，闭环时仅重跑自身，不波及下游，
//     从而支持「逐模块收敛后才进入下一步」的串联门禁；
//     · 终点节点（无人依赖）→ 回退到直接上游工作节点（Dependencies），
//     形成「工作→审查→修复→审查」的全局闭环；
//     · 单节点工作流（终点即起点、无依赖）→ 回退到自身。
//
// 注意：feedback 边不写入 Dependencies，因此不影响拓扑排序与无环性校验。
func wireGoalMode(nodes []*DAGNode) {
	if len(nodes) == 0 {
		return
	}

	// 找出终点节点：没有任何其他节点以它为依赖。
	isDependency := make(map[string]bool, len(nodes))
	for _, n := range nodes {
		for _, dep := range n.Dependencies {
			isDependency[dep] = true
		}
	}

	for _, n := range nodes {
		// 目标模式下所有节点进入「收敛循环」：强制开启 review。
		if !n.Review {
			n.Review = true
		}

		// 回退边：LLM 已指定则保留；否则按节点角色兜底。
		if len(n.Feedback) > 0 {
			continue
		}
		if isDependency[n.ID] {
			// 非终点（有下游依赖它）：自环。闭环时只重跑自身，不波及下游，
			// 支持「逐模块收敛后才进入下一步」的串联门禁。
			n.Feedback = []string{n.ID}
			continue
		}
		// 终点节点。
		if len(n.Dependencies) == 0 {
			// 单节点工作流：回退到自身（带审查意见重跑）。
			n.Feedback = []string{n.ID}
			continue
		}
		// 复制直接上游（去重 + 上限防御），形成「工作→审查→修复→审查」闭环。
		seen := make(map[string]bool, len(n.Dependencies))
		fb := make([]string, 0, len(n.Dependencies))
		for _, dep := range n.Dependencies {
			if seen[dep] {
				continue
			}
			seen[dep] = true
			fb = append(fb, dep)
			if len(fb) >= maxFeedbackEdges {
				break
			}
		}
		n.Feedback = fb
	}
}
