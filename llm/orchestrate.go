package llm

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"

	"github.com/kasuganosora/thinkbot/agent/core"
	"github.com/kasuganosora/thinkbot/secret"
	"github.com/kasuganosora/thinkbot/util/errs"
	"github.com/kasuganosora/thinkbot/util/traceid"
)

// ============================================================================
// Multi-step orchestration: automatic tool execution loop
// ============================================================================

// OrchestrateConfig holds both provider-level params and orchestration settings.
type OrchestrateConfig struct {
	Params GenerateParams

	// MaxSteps controls the tool auto-execution loop (the "soft" budget).
	//   0  = single LLM call, no auto-execution (default)
	//  >0  = target of at most N LLM calls; the loop may extend past this up to
	//        HardMaxSteps while the model keeps making *new* tool calls (see
	//        loopController), and stops early if it detects a repeat loop.
	//  -1  = unlimited loop until LLM stops producing tool calls
	MaxSteps int

	// HardMaxSteps is the absolute ceiling on LLM calls — the loop never
	// exceeds it regardless of progress. It only takes effect when MaxSteps > 0.
	//   <=0 = auto (MaxSteps * 3)
	//   >0  = explicit ceiling (clamped up to MaxSteps if smaller)
	// This lets a complex task (e.g. a large refactor) automatically extend
	// beyond the soft MaxSteps budget without an operator having to guess the
	// exact number, while still capping runaway loops.
	HardMaxSteps int

	// OnFinish is called once when all steps complete.
	OnFinish func(*GenerateResult)

	// OnStep is called after each step (LLM call + tool round).
	// If the callback returns a non-nil *GenerateParams, it overrides the params
	// for the next step.
	OnStep func(*StepResult) *GenerateParams

	// PrepareStep is called before each step (starting from the second step).
	// It receives the current params and may return new params to override them.
	PrepareStep func(*GenerateParams) *GenerateParams

	// Abort is checked after PrepareStep. A non-nil error ends the run.
	// Subagents use it to surface the compaction circuit breaker, which
	// PrepareStep cannot return directly.
	Abort func() error

	// OnToolResults is called after tools execute but before results are
	// appended to the message history. It can modify, filter, or truncate
	// the results (e.g., for context-window management). If nil, results
	// are used as-is.
	OnToolResults func(step int, results []ToolResultPart) []ToolResultPart

	// ApprovalHandler decides how to handle a tool call marked with RequireApproval.
	ApprovalHandler func(ctx context.Context, call ToolCall) (ToolApprovalResult, error)

	// ToolChoiceForStep overrides tool_choice on a per-step basis.
	// It is consulted immediately before each LLM call. If non-nil, its
	// return value replaces cfg.Params.ToolChoice for that single step.
	// The value must be compatible with GenerateParams.ToolChoice
	// (e.g. "auto" | "none" | "required" | {"type":"function",...}).
	//
	// step is the 0-based iteration index; toolsExecuted reports whether at
	// least one executable tool has already run in this orchestration.
	//
	// Typical use (anti-hallucination gate): force "required" on the first
	// step of a verification task so the model physically cannot emit a
	// final answer without calling a tool, then relax to nil once real tool
	// results exist. See agent/pipeline/verification_gate.go.
	ToolChoiceForStep func(step int, toolsExecuted bool) any

	// ToolDeferral enables lazy loading of deferred tools (Claude-style
	// defer_loading / tool search). When non-nil and the tool list contains
	// deferred tools, the orchestrator hides their Parameters from the model
	// and injects a tool_search tool; deferred tools are loaded on demand
	// (via tool_search or when the model references them by name). The
	// execution map always keeps the full definitions so loaded tools run.
	ToolDeferral *ToolDeferral

	// InterruptCh 实现 Claude-CLI 风格的「边思考/边输出边补充」：用户在 agent
	// 生成过程中追加的内容，由调用方通过此 channel 投递；编排循环会在下一步
	// 边界（或最终答案收尾前）将其作为一条用户消息注入「同一轮」对话，从而
	// 无需先终止当前生成再重新发起。nil 表示不启用。建议带缓冲（如 cap=16），
	// 避免上游在无人消费时阻塞。
	InterruptCh chan string

	// ToolOutput 工具输出截断阈值（行/字节）。零值回退默认。
	ToolOutput ToolOutputConfig

	// ToolOutputSink 落盘指针接收器：当工具输出被截断时把完整原文写入 bot 工作空间，
	// 仅在返回给 LLM 的预览里附指针 + 子 agent 委托提示。nil 表示不启用落盘
	// （退化成 head+tail 截断）。由 Bot 装配时注入（仅当 tool_output.offload 开启）。
	ToolOutputSink ToolOutputOffloadSink

	// BotID 当前编排所属的 bot 标识（仅用于落盘指针的路径定位）。
	// 由调用方（llmroute）从工具调用来源的 ctx 取值后注入，避免 llm 反向依赖 agent/tools。
	BotID string

	// UserRequest 触发本轮编排的用户请求文本（或子代理任务描述）。
	// 供标记了 RequiresUserIntent 的写工具做「是否根植于用户显式意图」的护栏判定。
	// 由调用方（llmroute）注入 env.Message.Text。
	UserRequest string

	// IntentJudge 写操作意图护栏（Layer B）的 LLM 快判客户端。当前轮用户请求
	// 未命中高置信关键词时，由它裁决口语化授权措辞（「发条 misskey」「那你就
	// 发呗」）。nil 时护栏退化为 fail-closed（未命中关键词即拦截，与 LLM 快判
	// 判错同等保守）。由调用方（llmroute）用会话 Provider 构建注入。
	IntentJudge IntentJudgeClient

	// ToolGuard overrides the per-run tool call guard config (repeated identical
	// calls / consecutive failures / streak advisory, see tool_guard.go). nil
	// uses the process-wide source set by SetToolGuardSource, else defaults.
	ToolGuard *ToolGuardConfig
}

// OrchestrateOption configures a multi-step generation request.
type OrchestrateOption func(*OrchestrateConfig)

// WithMaxSteps sets the maximum number of LLM calls in the tool-execution loop.
//
//	0  (default) = single call, no auto tool execution
//	N  (N > 0)   = at most N calls
//	-1           = unlimited, loops until LLM stops requesting tools
func WithMaxSteps(n int) OrchestrateOption {
	return func(c *OrchestrateConfig) { c.MaxSteps = n }
}

// WithHardMaxSteps sets the absolute ceiling on LLM calls. The loop may extend
// past MaxSteps (the soft budget) up to this value while the model keeps making
// new tool calls, but never beyond it.
//
//	<=0 = auto (MaxSteps * 3)
//	>0  = explicit ceiling
func WithHardMaxSteps(n int) OrchestrateOption {
	return func(c *OrchestrateConfig) { c.HardMaxSteps = n }
}

// WithInterruptChannel sets the mid-generation user-append channel (Claude-CLI
// style "add context while the agent is still generating"). See OrchestrateConfig.InterruptCh.
func WithInterruptChannel(ch chan string) OrchestrateOption {
	return func(c *OrchestrateConfig) { c.InterruptCh = ch }
}

// WithOnFinish registers a callback invoked once when all steps complete.
func WithOnFinish(fn func(*GenerateResult)) OrchestrateOption {
	return func(c *OrchestrateConfig) { c.OnFinish = fn }
}

// WithOnStep registers a callback invoked after each step (LLM call + tool round).
func WithOnStep(fn func(*StepResult) *GenerateParams) OrchestrateOption {
	return func(c *OrchestrateConfig) { c.OnStep = fn }
}

// WithPrepareStep registers a callback invoked before each step.
func WithPrepareStep(fn func(*GenerateParams) *GenerateParams) OrchestrateOption {
	return func(c *OrchestrateConfig) { c.PrepareStep = fn }
}

// WithOnToolResults registers a callback invoked after tools execute,
// before results are appended to the message history.
func WithOnToolResults(fn func(int, []ToolResultPart) []ToolResultPart) OrchestrateOption {
	return func(c *OrchestrateConfig) { c.OnToolResults = fn }
}

// WithApprovalHandler registers a function that decides how to handle a tool
// call marked with RequireApproval.
func WithApprovalHandler(fn func(ctx context.Context, call ToolCall) (ToolApprovalResult, error)) OrchestrateOption {
	return func(c *OrchestrateConfig) { c.ApprovalHandler = fn }
}

// WithToolOutputSink 注入落盘指针接收器（见 OrchestrateConfig.ToolOutputSink）。
func WithToolOutputSink(sink ToolOutputOffloadSink) OrchestrateOption {
	return func(c *OrchestrateConfig) { c.ToolOutputSink = sink }
}

// ErrToolApprovalDeferred is returned when a tool approval is deferred.
var ErrToolApprovalDeferred = errors.New("llm: tool approval deferred")

// ToolApprovalDeferredError wraps a deferred approval result.
type ToolApprovalDeferredError struct {
	Approval ToolApprovalResult
}

func (e *ToolApprovalDeferredError) Error() string {
	if e == nil || e.Approval.ApprovalID == "" {
		return ErrToolApprovalDeferred.Error()
	}
	return fmt.Sprintf("%s: %s", ErrToolApprovalDeferred, e.Approval.ApprovalID)
}

func (e *ToolApprovalDeferredError) Is(target error) bool {
	return target == ErrToolApprovalDeferred
}

// --- HITL 预批准（续跑注入） ---------------------------------------------------
//
// ResumeDeferredApproval 在续跑时把人类决策按「工具名 + 规范化入参哈希」注入 context，
// 使编排层在重新执行被 defer 的工具且入参完全一致时原子单次消费该决策，而不再二次挂起；
// 参数不匹配、哈希为空或重复调用均回退到常规 ApprovalHandler。

type ctxKeyPreApproval struct{}

// WithPreApproval 返回一个携带预批准表的 context。
func WithPreApproval(ctx context.Context, m PreApprovalMap) context.Context {
	return context.WithValue(ctx, ctxKeyPreApproval{}, m)
}

// PreApprovalFromContext 取出预批准表（无则返回 nil）。
func PreApprovalFromContext(ctx context.Context) PreApprovalMap {
	if m, ok := ctx.Value(ctxKeyPreApproval{}).(PreApprovalMap); ok {
		return m
	}
	return nil
}

// --- Orchestrated generate (non-streaming) ---

// OrchestrateGenerate performs a multi-step generation with automatic tool execution.
// If cfg.MaxSteps == 0, it delegates to a single provider call.
func OrchestrateGenerate(ctx context.Context, prov Provider, cfg *OrchestrateConfig) (*GenerateResult, error) {
	// Per-run tool call guard (identical repeats / consecutive failures).
	ctx = withToolGuard(ctx, cfg)
	// Shared per-turn counter for opt-in heavy tools (memory deep recall).
	// Installing the counter does not run recall.
	ctx = WithToolTurnBudget(ctx)
	// Resolve tool schemas
	for i := range cfg.Params.Tools {
		schema, err := resolveSchema(cfg.Params.Tools[i].Parameters)
		if err != nil {
			return nil, errs.Wrapf(err, "llm: tool %q", cfg.Params.Tools[i].Name)
		}
		cfg.Params.Tools[i].Parameters = schema
	}

	// Apply prompt caching policy based on the provider's capabilities.
	applyProviderCachePolicy(&cfg.Params, prov.Name())

	// Build the execution tool list (full schemas), keeping a stable copy
	// before any per-view mutation. If tool deferral is active, split it into
	// a model-facing view that hides deferred tools' Parameters and injects a
	// tool_search tool; the execution map always keeps the full definitions.
	fullTools := make([]Tool, len(cfg.Params.Tools))
	copy(fullTools, cfg.Params.Tools)
	fullTools = stripSandboxPrefixes(fullTools)

	deferActive := false
	// Per-run fork: this run's tool list and step counter live in td only,
	// so a concurrent run on the same (conversation or shared) deferral can
	// never replace them mid-turn. Loaded state is written back at the end.
	td, endDeferralRun := beginDeferralRun(cfg)
	var viewGuard *toolViewGuard
	if td != nil {
		td.SetTools(fullTools)
		if td.HasDeferred() {
			deferActive = true
			cfg.Params.Tools = td.View()
			viewGuard = newToolViewGuard(cfg.Params.Tools)
			fullTools = append(fullTools, td.ExecTool())
		} else {
			cfg.Params.Tools = fullTools
		}
	} else {
		cfg.Params.Tools = fullTools
	}
	defer endDeferralRun()

	compat := CompatForModel(modelIDForParams(cfg.Params))

	// Single-step fast path
	if cfg.MaxSteps == 0 {
		// No orchestration loop, so tool_search cannot be used and deferred
		// tools would expose no schema. Bypass deferral and give the model the
		// full tool list so behavior is well-defined.
		if deferActive {
			cfg.Params.Tools = fullTools
		}
		cfg.Params.Messages = PatchToolCalls(cfg.Params.Messages)
		baseTools := cfg.Params.Tools
		cfg.Params.Tools = sanitizeToolsForModel(baseTools, compat, false)
		result, err := prov.DoGenerate(ctx, cfg.Params)
		if err != nil && compat.RetryOmitUnsupportedSchema && len(baseTools) > 0 && IsToolSchemaRejectedError(err) {
			if logger := traceid.L(ctx); logger != nil {
				logger.Warnw("tool schema rejected on generate, retrying once with validation keywords stripped",
					"provider", prov.Name(), "model", modelIDForParams(cfg.Params))
			}
			cfg.Params.Tools = sanitizeToolsForModel(baseTools, compat, true)
			result, err = prov.DoGenerate(ctx, cfg.Params)
		}
		if err != nil {
			return nil, err
		}
		stepMsgs := buildStepMessages(result.Text, result.Reasoning, result.ReasoningProviderMetadata, result.ToolCalls, nil, &result.Usage)
		step := StepResult{
			Text:            result.Text,
			Reasoning:       result.Reasoning,
			FinishReason:    result.FinishReason,
			RawFinishReason: result.RawFinishReason,
			Usage:           result.Usage,
			ToolCalls:       result.ToolCalls,
			Response:        result.Response,
			Messages:        stepMsgs,
		}
		result.Steps = []StepResult{step}
		result.Messages = stepMsgs
		applyOnStep(cfg, &step)
		if cfg.OnFinish != nil {
			cfg.OnFinish(result)
		}
		return result, nil
	}

	toolMap := buildToolMap(fullTools)
	messages := make([]Message, len(cfg.Params.Messages))
	copy(messages, cfg.Params.Messages)
	messages = PatchToolCalls(messages)

	// Per-run live context handle: lets a tool (compact_context) observe the
	// current messages and schedule a head replacement. A fresh handle per run
	// keeps nested orchestrations (subagents) isolated from the outer loop.
	live := NewLiveContext()
	ctx = WithLiveContext(ctx, live)

	var (
		totalUsage     Usage
		lastResult     *GenerateResult
		allSteps       []StepResult
		allMessages    []Message
		toolsExecuted  bool
		schemaStripped bool
	)

	loop := newLoopController(cfg.MaxSteps, cfg.HardMaxSteps)
	for step := 0; ; step++ {
		// 中途追加：把用户在生成中补充的内容注入当前轮（Claude-CLI 风格）。
		// 在下一步边界消费；若已触及硬上限则不再为追加多跑一步，本轮结束。
		if drainInterruptMessages(ctx, cfg.InterruptCh, &messages) > 0 && loop.atHardLimit(step) {
			break
		}
		if !loop.shouldContinue(step) {
			break
		}
		if step > 0 {
			messages = applyPrepareStep(cfg, messages)
			if err := abortAfterPrepare(cfg); err != nil {
				return nil, err
			}
		}
		messages = PatchToolCalls(messages)

		params := cfg.Params
		params.Messages = messages
		// Refresh the model-facing tool view so tools loaded via tool_search
		// (or auto-loaded on reference) become visible this step.
		if deferActive {
			td.SetStep(step)
			params.Tools = td.View()
			viewGuard.check(ctx, step, params.Tools)
		}
		baseTools := params.Tools
		params.Tools = sanitizeToolsForModel(baseTools, compat, schemaStripped)
		// Re-apply cache breakpoints for the current message set (the
		// last messages may have changed since the initial placement).
		applyProviderCachePolicy(&params, prov.Name())
		// Per-step tool_choice override (anti-hallucination gate, etc.).
		if cfg.ToolChoiceForStep != nil {
			params.ToolChoice = cfg.ToolChoiceForStep(step, toolsExecuted)
		}

		result, err := prov.DoGenerate(ctx, params)
		if err != nil && !schemaStripped && compat.RetryOmitUnsupportedSchema && len(baseTools) > 0 && IsToolSchemaRejectedError(err) {
			schemaStripped = true
			if logger := traceid.L(ctx); logger != nil {
				logger.Warnw("tool schema rejected on generate step, retrying once with validation keywords stripped",
					"provider", prov.Name(), "model", modelIDForParams(params), "step", step)
			}
			params.Tools = sanitizeToolsForModel(baseTools, compat, true)
			result, err = prov.DoGenerate(ctx, params)
		}
		if err != nil {
			return nil, err
		}
		lastResult = result
		totalUsage.Add(&result.Usage)

		// Lazy tool loading: if the model referenced a deferred tool whose
		// schema isn't loaded yet, load it and re-prompt instead of executing
		// with guessed arguments.
		if deferActive {
			if names := loadTriggeredDeferredTools(result.ToolCalls, toolMap, td); len(names) > 0 {
				if logger := traceid.L(ctx); logger != nil {
					logger.Debugw("defer_loading: auto-load on reference", "tools", names)
				}
				for _, n := range names {
					td.Load(n)
				}
				// Execute any sibling tool calls that are already ready
				// (non-deferred or already-loaded deferred tools) so we don't
				// waste a round-trip; only the newly-referenced deferred tools
				// need a re-prompt to be called with proper arguments.
				exclude := make(map[string]bool, len(names))
				for _, n := range names {
					exclude[n] = true
				}
				ready := filterToolCalls(result.ToolCalls, exclude)
				if len(ready) > 0 {
					live.SetSnapshot(messages)
					readyResults, rerr := executeTools(ctx, ready, toolMap, cfg.ApprovalHandler, nil, cfg)
					if rerr != nil {
						var deferred *ToolApprovalDeferredError
						if errors.As(rerr, &deferred) {
							stepMsgs := buildStepMessages(result.Text, result.Reasoning, result.ReasoningProviderMetadata, ready, nil, &result.Usage)
							sr := StepResult{
								Text:                 result.Text,
								Reasoning:            result.Reasoning,
								FinishReason:         result.FinishReason,
								RawFinishReason:      result.RawFinishReason,
								Usage:                result.Usage,
								ToolCalls:            ready,
								Response:             result.Response,
								DeferredToolApproval: &deferred.Approval,
								Messages:             stepMsgs,
							}
							allSteps = append(allSteps, sr)
							allMessages = append(allMessages, stepMsgs...)
							applyOnStep(cfg, &sr)
							result.DeferredToolApproval = &deferred.Approval
							lastResult = result
							break
						}
						return nil, rerr
					}
					toolsExecuted = true
					recordLoopStep(loop, step, ready, result.Text)
					if cfg.OnToolResults != nil {
						readyResults = cfg.OnToolResults(step, readyResults)
					}
					stepMsgs := buildStepMessages(result.Text, result.Reasoning, result.ReasoningProviderMetadata, ready, readyResults, &result.Usage)
					sr := StepResult{
						Text:            result.Text,
						Reasoning:       result.Reasoning,
						FinishReason:    result.FinishReason,
						RawFinishReason: result.RawFinishReason,
						Usage:           result.Usage,
						ToolCalls:       ready,
						ToolResults:     toolCallResultsFromParts(readyResults),
						Response:        result.Response,
						Messages:        stepMsgs,
					}
					allSteps = append(allSteps, sr)
					allMessages = append(allMessages, stepMsgs...)
					applyOnStep(cfg, &sr)
					messages = append(messages, stepMsgs...)
					messages = applyLiveCompaction(ctx, live, messages)
				}
				messages = append(messages, UserMessage(loadNote(names)))
				continue
			}
		}

		// No tool calls or not a tool-calls finish → final step
		if result.FinishReason != FinishReasonToolCalls || len(result.ToolCalls) == 0 || !hasExecutableTools(result.ToolCalls, toolMap) {
			stepMsgs := buildStepMessages(result.Text, result.Reasoning, result.ReasoningProviderMetadata, result.ToolCalls, nil, &result.Usage)
			sr := StepResult{
				Text:            result.Text,
				Reasoning:       result.Reasoning,
				FinishReason:    result.FinishReason,
				RawFinishReason: result.RawFinishReason,
				Usage:           result.Usage,
				ToolCalls:       result.ToolCalls,
				Response:        result.Response,
				Messages:        stepMsgs,
			}
			allSteps = append(allSteps, sr)
			allMessages = append(allMessages, stepMsgs...)
			applyOnStep(cfg, &sr)
			break
		}

		// Execute tools
		live.SetSnapshot(messages)
		toolResults, err := executeTools(ctx, result.ToolCalls, toolMap, cfg.ApprovalHandler, nil, cfg)
		if err != nil {
			var deferred *ToolApprovalDeferredError
			if errors.As(err, &deferred) {
				stepMsgs := buildStepMessages(result.Text, result.Reasoning, result.ReasoningProviderMetadata, result.ToolCalls, nil, &result.Usage)
				sr := StepResult{
					Text:                 result.Text,
					Reasoning:            result.Reasoning,
					FinishReason:         result.FinishReason,
					RawFinishReason:      result.RawFinishReason,
					Usage:                result.Usage,
					ToolCalls:            result.ToolCalls,
					Response:             result.Response,
					DeferredToolApproval: &deferred.Approval,
					Messages:             stepMsgs,
				}
				allSteps = append(allSteps, sr)
				allMessages = append(allMessages, stepMsgs...)
				applyOnStep(cfg, &sr)
				result.DeferredToolApproval = &deferred.Approval
				break
			}
			return nil, err
		}
		toolsExecuted = true

		// 工具请求终止：user_choice 被同一会话的用户新消息打断等。此时旧回合仍持有
		// 旧上下文，继续调 LLM 只会基于过时的上下文生成回复（LLM 看不到新消息），故
		// 干净终止本轮编排，不再生成后续回复；用户插话由随后独立触发的回合处理。
		for _, tr := range toolResults {
			if tr.Halt {
				logLoopStop(ctx, loop, len(allSteps))
				return lastResult, nil
			}
		}

		// Keep loaded deferred tools that were just executed "fresh" so they
		// are not idle-evicted while still relevant.
		if deferActive {
			for _, tc := range result.ToolCalls {
				if t, ok := toolMap[tc.ToolName]; ok && t != nil && t.DeferredLoad {
					td.Touch(tc.ToolName)
				}
			}
		}

		// Update the dynamic loop controller with this step's tool-call
		// signature so it can extend past the soft budget while progressing
		// and stop early if the model gets stuck repeating the same calls.
		recordLoopStep(loop, step, result.ToolCalls, result.Text)

		// Apply post-execution result processing (e.g., truncation).
		if cfg.OnToolResults != nil {
			toolResults = cfg.OnToolResults(step, toolResults)
		}

		stepMsgs := buildStepMessages(result.Text, result.Reasoning, result.ReasoningProviderMetadata, result.ToolCalls, toolResults, &result.Usage)
		sr := StepResult{
			Text:            result.Text,
			Reasoning:       result.Reasoning,
			FinishReason:    result.FinishReason,
			RawFinishReason: result.RawFinishReason,
			Usage:           result.Usage,
			ToolCalls:       result.ToolCalls,
			ToolResults:     toolCallResultsFromParts(toolResults),
			Response:        result.Response,
			Messages:        stepMsgs,
		}
		allSteps = append(allSteps, sr)
		allMessages = append(allMessages, stepMsgs...)
		applyOnStep(cfg, &sr)

		messages = append(messages, stepMsgs...)
		messages = applyLiveCompaction(ctx, live, messages)
	}

	logLoopStop(ctx, loop, len(allSteps))

	if lastResult != nil {
		// 暴露步数守卫停止信号，供上游（llmroute）向用户给出明确提示。
		lastResult.LoopStoppedByGuard = loop.stoppedByGuard(len(allSteps))
		lastResult.LoopStopReason = loop.describeLoopStop(len(allSteps))
		lastResult.Usage = totalUsage
		lastResult.Steps = allSteps
		lastResult.Messages = allMessages
		if lastResult.DeferredToolApproval == nil {
			for i := range allSteps {
				if allSteps[i].DeferredToolApproval != nil {
					lastResult.DeferredToolApproval = allSteps[i].DeferredToolApproval
					break
				}
			}
		}
	}

	logToolCallSummary(ctx, allSteps)

	if cfg.OnFinish != nil && lastResult != nil {
		cfg.OnFinish(lastResult)
	}

	return lastResult, nil
}

// --- Orchestrated stream (multi-step) ---

// OrchestrateStream performs a multi-step streaming generation with automatic
// tool execution. All stream parts from all steps are forwarded through a single
// channel. If cfg.MaxSteps == 0, it delegates directly to the provider.
func OrchestrateStream(ctx context.Context, prov Provider, cfg *OrchestrateConfig) (*StreamResult, error) {
	// Per-run tool call guard (identical repeats / consecutive failures).
	ctx = withToolGuard(ctx, cfg)
	// Shared per-turn counter for opt-in heavy tools (memory deep recall).
	ctx = WithToolTurnBudget(ctx)
	// Resolve tool schemas
	for i := range cfg.Params.Tools {
		schema, err := resolveSchema(cfg.Params.Tools[i].Parameters)
		if err != nil {
			return nil, errs.Wrapf(err, "llm: tool %q", cfg.Params.Tools[i].Name)
		}
		cfg.Params.Tools[i].Parameters = schema
	}

	// Apply prompt caching policy based on the provider's capabilities.
	applyProviderCachePolicy(&cfg.Params, prov.Name())

	// Build the execution tool list (full schemas), keeping a stable copy
	// before any per-view mutation. If tool deferral is active, split it into
	// a model-facing view that hides deferred tools' Parameters and injects a
	// tool_search tool; the execution map always keeps the full definitions.
	fullTools := make([]Tool, len(cfg.Params.Tools))
	copy(fullTools, cfg.Params.Tools)
	fullTools = stripSandboxPrefixes(fullTools)

	deferActive := false
	// Per-run fork: this run's tool list and step counter live in td only,
	// so a concurrent run on the same (conversation or shared) deferral can
	// never replace them mid-turn. Loaded state is written back at the end.
	td, endDeferralRun := beginDeferralRun(cfg)
	var viewGuard *toolViewGuard
	if td != nil {
		td.SetTools(fullTools)
		if td.HasDeferred() {
			deferActive = true
			cfg.Params.Tools = td.View()
			viewGuard = newToolViewGuard(cfg.Params.Tools)
			fullTools = append(fullTools, td.ExecTool())
		} else {
			cfg.Params.Tools = fullTools
		}
	} else {
		cfg.Params.Tools = fullTools
	}

	compat := CompatForModel(modelIDForParams(cfg.Params))

	// Single-step fast path
	if cfg.MaxSteps == 0 {
		// No orchestration loop, so tool_search cannot be used and deferred
		// tools would expose no schema. Bypass deferral and give the model the
		// full tool list so behavior is well-defined.
		if deferActive {
			cfg.Params.Tools = fullTools
		}
		cfg.Params.Messages = PatchToolCalls(cfg.Params.Messages)
		baseTools := cfg.Params.Tools
		cfg.Params.Tools = sanitizeToolsForModel(baseTools, compat, false)
		endDeferralRun()
		if compat.RetryOmitUnsupportedSchema && len(baseTools) > 0 {
			return streamSingleStepWithSchemaRetry(ctx, prov, cfg.Params, baseTools, compat)
		}
		return prov.DoStream(ctx, cfg.Params)
	}

	toolMap := buildToolMap(fullTools)
	messages := make([]Message, len(cfg.Params.Messages))
	copy(messages, cfg.Params.Messages)
	messages = PatchToolCalls(messages)

	// Per-run live context handle (see OrchestrateGenerate).
	live := NewLiveContext()
	ctx = WithLiveContext(ctx, live)

	ch := make(chan StreamPart, 64)
	sr := &StreamResult{Stream: ch}

	go func() {
		defer endDeferralRun()
		send := func(part StreamPart) bool {
			select {
			case ch <- part:
				return true
			case <-ctx.Done():
				return false
			}
		}

		var totalUsage Usage
		var lastFinishReason FinishReason
		var lastRawFinishReason string
		var allSteps []StepResult
		var allMessages []Message
		toolsExecuted := false
		schemaStripped := false

		loop := newLoopController(cfg.MaxSteps, cfg.HardMaxSteps)
		for step := 0; ; step++ {
			if !loop.shouldContinue(step) {
				break
			}
			if step > 0 {
				messages = applyPrepareStep(cfg, messages)
				if err := abortAfterPrepare(cfg); err != nil {
					send(&ErrorPart{Error: err})
					break
				}
			}
			// 中途追加：把用户在流式生成中补充的内容注入当前轮（Claude-CLI 风格）。
			//
			// 必须在每一步边界取用，不能只靠下面「本步没有工具调用」的收尾分支。
			// 长工具链一轮里收尾分支可能一次都不命中，补充会一直留在通道里直到
			// 本轮结束被丢弃。AppendToMessage 返回 true 只代表「投递进通道」，
			// 不代表「被消费」。非流式编排 OrchestrateGenerate 在循环开头取，
			// 这里必须对齐。
			//
			// 取用位置固定在 applyPrepareStep 之后：刚注入的用户消息不应被本步的
			// reducer / compactor 当场压缩掉。
			if drainInterruptMessages(ctx, cfg.InterruptCh, &messages) > 0 && loop.atHardLimit(step) {
				break
			}
			messages = PatchToolCalls(messages)

			params := cfg.Params
			params.Messages = messages
			// Refresh the model-facing tool view so tools loaded via tool_search
			// (or auto-loaded on reference) become visible this step.
			if deferActive {
				td.SetStep(step)
				params.Tools = td.View()
				viewGuard.check(ctx, step, params.Tools)
			}
			baseTools := params.Tools
			// Re-apply cache breakpoints for the current message set.
			applyProviderCachePolicy(&params, prov.Name())
			// Per-step tool_choice override (anti-hallucination gate, etc.).
			if cfg.ToolChoiceForStep != nil {
				params.ToolChoice = cfg.ToolChoiceForStep(step, toolsExecuted)
			}

			var (
				stepText          string
				stepReasoning     string
				stepReasoningMeta map[string]any
				stepToolCalls     []ToolCall
				stepUsage         Usage
				stepResponse      ResponseMetadata
				stepRepGuard      *RepetitionGuard
				stepRepCollapsed  bool
				streamFatal       bool
			)

			for attempt := 0; attempt < 2; attempt++ {
				params.Tools = sanitizeToolsForModel(baseTools, compat, schemaStripped)
				provSR, err := prov.DoStream(ctx, params)
				if err != nil {
					if !schemaStripped && compat.RetryOmitUnsupportedSchema && len(baseTools) > 0 && IsToolSchemaRejectedError(err) {
						schemaStripped = true
						if logger := traceid.L(ctx); logger != nil {
							logger.Warnw("tool schema rejected on stream start, retrying once with validation keywords stripped",
								"provider", prov.Name(), "model", modelIDForParams(params), "step", step)
						}
						continue
					}
					send(&ErrorPart{Error: errs.Wrapf(err, "llm: stream step %d", step)})
					streamFatal = true
					break
				}

				stepText = ""
				stepReasoning = ""
				stepReasoningMeta = nil
				stepToolCalls = nil
				stepUsage = Usage{}
				stepResponse = ResponseMetadata{}
				stepRepGuard = NewRepetitionGuard() // 每步独立检测器
				stepRepCollapsed = false            // 仅记录一次截断，避免日志风暴
				stepEmitted := false
				retrySchema := false
				inBandFatal := false
				prevFinishReason := lastFinishReason
				prevRawFinishReason := lastRawFinishReason

				// 在首包实际内容/工具调用产出前暂存生命周期包（StartPart / StartStepPart / 空 FinishStepPart）：
				// 若首轮触发 1-shot schema 降级重试则直接丢弃暂存包，避免向消费方泄漏重复生命周期事件；
				// 一旦确认产出内容或需透传真实错误，按原序刷出。
				canRetrySchema := !schemaStripped && compat.RetryOmitUnsupportedSchema && len(baseTools) > 0
				var bufferedPreParts []StreamPart
				flushPreParts := func() bool {
					for _, bp := range bufferedPreParts {
						if !send(bp) {
							bufferedPreParts = nil
							return false
						}
					}
					bufferedPreParts = nil
					return true
				}

				for part := range provSR.Stream {
					if retrySchema || inBandFatal {
						// 排空原失败流避免 provider goroutine 阻塞，绝不向外转发残余片段或执行半截工具。
						continue
					}
					switch p := part.(type) {
					case *ErrorPart:
						if !stepEmitted && canRetrySchema && IsToolSchemaRejectedError(p.Error) {
							schemaStripped = true
							retrySchema = true
							bufferedPreParts = nil
							lastFinishReason = prevFinishReason
							lastRawFinishReason = prevRawFinishReason
							stepUsage = Usage{}
							stepResponse = ResponseMetadata{}
							if logger := traceid.L(ctx); logger != nil {
								logger.Warnw("tool schema rejected in stream step, retrying once with validation keywords stripped",
									"provider", prov.Name(), "model", modelIDForParams(params), "step", step)
							}
							continue
						}
						// 非 schema 重试的流内错误属于致命终止：刷出前置生命周期包后转发 ErrorPart，
						// 置 streamFatal=true 并排空底层流，绝不在错误后继续执行工具或追加伪造 StepResult。
						if !flushPreParts() {
							streamFatal = true
							break
						}
						send(part)
						streamFatal = true
						inBandFatal = true
						continue
					case *TextDeltaPart:
						// 重复退化检测：增量检查，触发后丢弃本次及后续 delta，
						// 不再累积、不再透传给消费方（subagent/llmroute 等）。
						//
						// 注意：此处用 continue 而非 break —— break 在 switch 内只跳出
						// switch，会导致每个后续 delta 仍被 send 透传（截断失效）且重复
						// 打 WARN（单日可达数万条日志风暴）。continue 会继续消费流直到
						// provider 自然结束（收到 FinishPart），避免编排 goroutine 在
						// 64 缓冲上阻塞，同时只打一条 WARN。
						if p.Text != "" && !stepRepGuard.Feed(p.Text) {
							if !stepRepCollapsed {
								stepText = stepRepGuard.Text()
								if logger := traceid.L(ctx); logger != nil {
									logger.Warnw("repetition collapse in orchestrate stream step, truncating",
										"step", step)
								}
								stepRepCollapsed = true
							}
							continue
						}
						if p.Text != "" {
							stepEmitted = true
						}
						stepText += p.Text
					case *ReasoningDeltaPart:
						if p.Text != "" {
							stepEmitted = true
						}
						stepReasoning += p.Text
					case *ReasoningEndPart:
						if p.ProviderMetadata != nil {
							stepReasoningMeta = p.ProviderMetadata
						}
					case *StreamToolCallPart:
						stepEmitted = true
						stepToolCalls = append(stepToolCalls, ToolCall{
							ToolCallID:     p.ToolCallID,
							ToolName:       p.ToolName,
							Input:          p.Input,
							RawArguments:   p.RawArguments,
							ArgsParseError: p.ArgsParseError,
						})
					case *FinishStepPart:
						stepUsage = p.Usage
						stepResponse = p.Response
						lastFinishReason = p.FinishReason
						lastRawFinishReason = p.RawFinishReason
					case *FinishPart:
						lastFinishReason = p.FinishReason
						lastRawFinishReason = p.RawFinishReason
						continue
					}

					if !stepEmitted && canRetrySchema {
						bufferedPreParts = append(bufferedPreParts, part)
						continue
					}
					if len(bufferedPreParts) > 0 {
						if !flushPreParts() {
							break
						}
					}
					if !send(part) {
						break
					}
				}
				if retrySchema {
					continue
				}
				if !streamFatal && len(bufferedPreParts) > 0 {
					_ = flushPreParts()
				}
				break
			}
			if streamFatal {
				break
			}

			totalUsage.Add(&stepUsage)

			// Lazy tool loading: if the model referenced a deferred tool whose
			// schema isn't loaded yet, load it and re-prompt instead of executing
			// with guessed arguments.
			if deferActive {
				if names := loadTriggeredDeferredTools(stepToolCalls, toolMap, td); len(names) > 0 {
					if logger := traceid.L(ctx); logger != nil {
						logger.Debugw("defer_loading: auto-load on reference", "tools", names)
					}
					for _, n := range names {
						td.Load(n)
					}
					// Execute any sibling tool calls that are already ready
					// (non-deferred or already-loaded deferred tools) so we don't
					// waste a round-trip; only the newly-referenced deferred tools
					// need a re-prompt to be called with proper arguments.
					exclude := make(map[string]bool, len(names))
					for _, n := range names {
						exclude[n] = true
					}
					ready := filterToolCalls(stepToolCalls, exclude)
					if len(ready) > 0 {
						sendProgress := func(part StreamPart) { send(part) }
						live.SetSnapshot(messages)
						readyResults, rerr := executeTools(ctx, ready, toolMap, cfg.ApprovalHandler, sendProgress, cfg)
						if rerr != nil {
							var deferred *ToolApprovalDeferredError
							if errors.As(rerr, &deferred) {
								stepMsgs := buildStepMessages(stepText, stepReasoning, stepReasoningMeta, ready, nil, &stepUsage)
								stepR := StepResult{
									Text:                 stepText,
									Reasoning:            stepReasoning,
									FinishReason:         lastFinishReason,
									RawFinishReason:      lastRawFinishReason,
									Usage:                stepUsage,
									ToolCalls:            ready,
									Response:             stepResponse,
									DeferredToolApproval: &deferred.Approval,
									Messages:             stepMsgs,
								}
								allSteps = append(allSteps, stepR)
								allMessages = append(allMessages, stepMsgs...)
								applyOnStep(cfg, &stepR)
								break
							}
							send(&ErrorPart{Error: rerr})
							break
						}
						toolsExecuted = true
						recordLoopStep(loop, step, ready, stepText)
						if cfg.OnToolResults != nil {
							readyResults = cfg.OnToolResults(step, readyResults)
						}
						stepMsgs := buildStepMessages(stepText, stepReasoning, stepReasoningMeta, ready, readyResults, &stepUsage)
						stepR := StepResult{
							Text:            stepText,
							Reasoning:       stepReasoning,
							FinishReason:    lastFinishReason,
							RawFinishReason: lastRawFinishReason,
							Usage:           stepUsage,
							ToolCalls:       ready,
							ToolResults:     toolCallResultsFromParts(readyResults),
							Response:        stepResponse,
							Messages:        stepMsgs,
						}
						allSteps = append(allSteps, stepR)
						allMessages = append(allMessages, stepMsgs...)
						applyOnStep(cfg, &stepR)
						messages = append(messages, stepMsgs...)
						messages = applyLiveCompaction(ctx, live, messages)
					}
					messages = append(messages, UserMessage(loadNote(names)))
					continue
				}
			}

			// If context was cancelled during streaming, stop immediately.
			if ctx.Err() != nil {
				break
			}

			// No tool calls or not a tool-calls finish → done
			if lastFinishReason != FinishReasonToolCalls || len(stepToolCalls) == 0 || !hasExecutableTools(stepToolCalls, toolMap) {
				// 收尾前再给一次「中途追加」机会：若用户在本步流式输出期间补充了
				// 内容，则作为用户消息加入上下文并继续循环，让模型结合新内容重新
				// 生成（无需先终止当前生成再补充）。
				if drainInterruptMessages(ctx, cfg.InterruptCh, &messages) > 0 {
					continue
				}
				stepMsgs := buildStepMessages(stepText, stepReasoning, stepReasoningMeta, stepToolCalls, nil, &stepUsage)
				stepR := StepResult{
					Text:            stepText,
					Reasoning:       stepReasoning,
					FinishReason:    lastFinishReason,
					RawFinishReason: lastRawFinishReason,
					Usage:           stepUsage,
					ToolCalls:       stepToolCalls,
					Response:        stepResponse,
					Messages:        stepMsgs,
				}
				allSteps = append(allSteps, stepR)
				allMessages = append(allMessages, stepMsgs...)
				applyOnStep(cfg, &stepR)
				break
			}

			// Execute tools
			sendProgress := func(part StreamPart) { send(part) }
			live.SetSnapshot(messages)
			toolResults, err := executeTools(ctx, stepToolCalls, toolMap, cfg.ApprovalHandler, sendProgress, cfg)
			if err != nil {
				var deferred *ToolApprovalDeferredError
				if errors.As(err, &deferred) {
					stepMsgs := buildStepMessages(stepText, stepReasoning, stepReasoningMeta, stepToolCalls, nil, &stepUsage)
					stepR := StepResult{
						Text:                 stepText,
						Reasoning:            stepReasoning,
						FinishReason:         lastFinishReason,
						RawFinishReason:      lastRawFinishReason,
						Usage:                stepUsage,
						ToolCalls:            stepToolCalls,
						Response:             stepResponse,
						DeferredToolApproval: &deferred.Approval,
						Messages:             stepMsgs,
					}
					allSteps = append(allSteps, stepR)
					allMessages = append(allMessages, stepMsgs...)
					applyOnStep(cfg, &stepR)
					break
				}
				send(&ErrorPart{Error: err})
				break
			}
			toolsExecuted = true

			// 工具请求终止：user_choice 被同一会话的用户新消息打断等。干净终止本轮
			// 编排（不再基于旧上下文生成后续回复），由用户插话触发的独立回合处理新内容。
			halt := false
			for _, tr := range toolResults {
				if tr.Halt {
					halt = true
					break
				}
			}
			if halt {
				break
			}

			// Keep loaded deferred tools that were just executed "fresh" so they
			// are not idle-evicted while still relevant.
			if deferActive {
				for _, tc := range stepToolCalls {
					if t, ok := toolMap[tc.ToolName]; ok && t != nil && t.DeferredLoad {
						td.Touch(tc.ToolName)
					}
				}
			}

			// Update the dynamic loop controller with this step's tool-call
			// signature (same rationale as the non-streaming path).
			recordLoopStep(loop, step, stepToolCalls, stepText)

			// Apply post-execution result processing (e.g., truncation).
			if cfg.OnToolResults != nil {
				toolResults = cfg.OnToolResults(step, toolResults)
			}

			stepMsgs := buildStepMessages(stepText, stepReasoning, stepReasoningMeta, stepToolCalls, toolResults, &stepUsage)
			stepR := StepResult{
				Text:            stepText,
				Reasoning:       stepReasoning,
				FinishReason:    lastFinishReason,
				RawFinishReason: lastRawFinishReason,
				Usage:           stepUsage,
				ToolCalls:       stepToolCalls,
				ToolResults:     toolCallResultsFromParts(toolResults),
				Response:        stepResponse,
				Messages:        stepMsgs,
			}
			allSteps = append(allSteps, stepR)
			allMessages = append(allMessages, stepMsgs...)
			applyOnStep(cfg, &stepR)

			messages = append(messages, stepMsgs...)
			messages = applyLiveCompaction(ctx, live, messages)
		}

		logLoopStop(ctx, loop, len(allSteps))

		// 暴露步数守卫停止信号，供上游（llmroute）向用户给出明确提示。
		sr.LoopStoppedByGuard = loop.stoppedByGuard(len(allSteps))
		sr.LoopStopReason = loop.describeLoopStop(len(allSteps))

		// Populate StreamResult fields before closing the channel.
		sr.Steps = allSteps
		sr.Messages = allMessages
		for i := range allSteps {
			if allSteps[i].DeferredToolApproval != nil {
				sr.DeferredToolApproval = allSteps[i].DeferredToolApproval
				break
			}
		}

		send(&FinishPart{
			FinishReason:    lastFinishReason,
			RawFinishReason: lastRawFinishReason,
			TotalUsage:      totalUsage,
		})

		logToolCallSummary(ctx, allSteps)

		if cfg.OnFinish != nil {
			cfg.OnFinish(&GenerateResult{
				FinishReason:         lastFinishReason,
				RawFinishReason:      lastRawFinishReason,
				Usage:                totalUsage,
				Steps:                allSteps,
				Messages:             allMessages,
				DeferredToolApproval: sr.DeferredToolApproval,
			})
		}

		close(ch)
	}()

	return sr, nil
}

// drainInterruptMessages 非阻塞地取出用户在生成过程中通过 InterruptCh 中途
// 追加的内容，作为用户消息追加到 messages，返回本次取出的条数。
//
// 用于 Claude-CLI 风格的「边思考/边输出边补充」：无需终止当前生成即可把新
// 上下文注入同一轮对话。调用方应保证通道带缓冲，因此本函数永不阻塞。
func drainInterruptMessages(ctx context.Context, ch chan string, messages *[]Message) int {
	if ch == nil {
		return 0
	}
	n := 0
	for {
		select {
		case extra := <-ch:
			if strings.TrimSpace(extra) != "" {
				*messages = append(*messages, UserMessage(extra))
				n++
			}
			continue
		default:
		}
		break
	}
	// 可观测性：这是补充**真正进入上下文**的唯一时刻。
	//
	// 「投递成功」（AppendToMessage 返回 true）与「被编排层取用」是两件事，
	// 中间可以隔很久，也可能永远不到。没有这行日志时，只能靠回复变没变来反推。
	if n > 0 {
		if lg := traceid.L(ctx); lg != nil {
			lg.Infow("interrupt: user supplement consumed into context", "count", n)
		}
	}
	return n
}

// ============================================================================
// Step helpers
// ============================================================================

// logToolCallSummary 从所有步骤中汇总工具调用统计并记录日志。
// 记录总调用次数和去重后的工具名称列表。
// truncateStr 截断字符串到 maxRunes 用于日志预览，避免单条工具输出撑爆日志行。
func truncateStr(s string, maxRunes int) string {
	if len(s) <= maxRunes {
		return s
	}
	return s[:maxRunes] + "...(truncated)"
}

func logToolCallSummary(ctx context.Context, steps []StepResult) {
	totalCalls := 0
	toolSet := make(map[string]struct{})

	for _, step := range steps {
		for _, tc := range step.ToolCalls {
			totalCalls++
			toolSet[tc.ToolName] = struct{}{}
		}
	}

	if totalCalls == 0 {
		return
	}

	// 去重排序后的工具名列表
	uniqueTools := make([]string, 0, len(toolSet))
	for name := range toolSet {
		uniqueTools = append(uniqueTools, name)
	}
	sort.Strings(uniqueTools)

	// 可观测：把每次工具调用的「名称=结果片段」列出，失败也会以输出字符串
	// 形式落在 Output 里（如搜索 500 的错误文本），便于事后定位工具问题。
	details := make([]string, 0, totalCalls)
	for _, step := range steps {
		for _, tc := range step.ToolCalls {
			entry := tc.ToolName
			for _, tr := range step.ToolResults {
				if tr.ToolCallID != tc.ToolCallID {
					continue
				}
				s := fmt.Sprintf("%v", tr.Output)
				if len(s) > 1000 {
					s = s[:1000] + "...(truncated)"
				}
				entry += "=" + s
				break
			}
			details = append(details, entry)
		}
	}

	logger := traceid.L(ctx)
	if logger == nil {
		return
	}

	logger.Infow("tool call summary",
		"total_calls", totalCalls,
		"unique_tools", uniqueTools,
		"steps", len(steps),
		"details", details,
	)
}

func buildToolMap(tools []Tool) map[string]*Tool {
	m := make(map[string]*Tool, len(tools))
	for i := range tools {
		m[tools[i].Name] = &tools[i]
	}
	return m
}

// loadTriggeredDeferredTools returns the names of tool calls that reference a
// deferred tool whose schema is not yet loaded. Such calls should trigger a
// load + re-prompt rather than execution with guessed arguments.
func loadTriggeredDeferredTools(calls []ToolCall, toolMap map[string]*Tool, d *ToolDeferral) []string {
	var names []string
	for _, tc := range calls {
		t, ok := toolMap[tc.ToolName]
		if !ok || t == nil {
			continue
		}
		if t.DeferredLoad && !d.IsLoaded(tc.ToolName) {
			names = append(names, tc.ToolName)
		}
	}
	return names
}

// filterToolCalls returns the subset of calls whose tool name is NOT in the
// exclude set. Used to execute the ready sibling tool calls while deferring
// newly-referenced (not-yet-loaded) deferred tools to a re-prompt.
func filterToolCalls(calls []ToolCall, exclude map[string]bool) []ToolCall {
	out := make([]ToolCall, 0, len(calls))
	for _, tc := range calls {
		if !exclude[tc.ToolName] {
			out = append(out, tc)
		}
	}
	return out
}

// SandboxToolPrefix is the prefix used for sandbox-scoped tools. It is stripped
// before tools are presented to the LLM so the model sees generic names
// (exec, read_file, …) without knowing about the sandbox implementation.
const SandboxToolPrefix = "sandbox_"

// stripSandboxPrefixes returns a copy of tools with the SandboxToolPrefix
// removed from tool names. Tools whose stripped name would collide with an
// existing non-sandbox tool keep their original name.
func stripSandboxPrefixes(tools []Tool) []Tool {
	existing := make(map[string]bool)
	for _, t := range tools {
		if !strings.HasPrefix(t.Name, SandboxToolPrefix) {
			existing[t.Name] = true
		}
	}

	out := make([]Tool, len(tools))
	for i, t := range tools {
		out[i] = t // struct copy
		if stripped, ok := strings.CutPrefix(t.Name, SandboxToolPrefix); ok {
			if stripped != "" && !existing[stripped] {
				out[i].Name = stripped
			}
		}
	}
	return out
}

func hasExecutableTools(toolCalls []ToolCall, toolMap map[string]*Tool) bool {
	for _, tc := range toolCalls {
		if t, ok := toolMap[tc.ToolName]; ok && t.Execute != nil {
			return true
		}
	}
	return false
}

// buildStepMessages creates the messages produced by a step: an assistant
// message (text/reasoning/tool-calls) and optionally a tool message.
func buildStepMessages(text, reasoning string, reasoningMeta map[string]any, toolCalls []ToolCall, toolResults []ToolResultPart, usage *Usage) []Message {
	vault := secret.Default()
	var assistantParts []MessagePart
	if reasoning != "" {
		// reasoning 不脱敏：部分 provider（扩展思考）要求 thinking block 原样回传，
		// 改动内容会破坏 API 契约。票据主要经工具参数/结果进入，那里已硬闸遮蔽。
		assistantParts = append(assistantParts, ReasoningPart{Text: reasoning, ProviderMetadata: reasoningMeta})
	}
	if text != "" {
		assistantParts = append(assistantParts, TextPart{Text: vault.Redact(text)})
	}
	for _, tc := range toolCalls {
		// LLM 可能把从记忆/工具结果里读到的明文直接写进参数，回灌前统一遮蔽。
		// 无参调用或参数解析失败时 tc.Input 可能为 nil 或 typed-nil map；统一回灌为 {}
		// 避免下一轮向 OpenAI/Grok 发送 "null" 或向 Anthropic 省略 tool_use.input 导致 HTTP 400。
		replayInput := tc.Input
		if replayInput == nil {
			replayInput = map[string]any{}
		} else if m, ok := replayInput.(map[string]any); ok && m == nil {
			replayInput = map[string]any{}
		}
		assistantParts = append(assistantParts, ToolCallPart{
			ToolCallID: tc.ToolCallID,
			ToolName:   tc.ToolName,
			Input:      vault.RedactValue(replayInput),
		})
	}

	msgs := []Message{{Role: MessageRoleAssistant, Content: assistantParts, Usage: usage}}
	if len(toolResults) > 0 {
		redacted := make([]ToolResultPart, len(toolResults))
		for i, r := range toolResults {
			r.Result = vault.RedactValue(r.Result)
			redacted[i] = r
		}
		msgs = append(msgs, ToolMessage(redacted...))
	}
	return msgs
}

func applyOnStep(cfg *OrchestrateConfig, stepResult *StepResult) {
	if cfg.OnStep == nil {
		return
	}
	if override := cfg.OnStep(stepResult); override != nil {
		// Preserve Tools from override if provided, otherwise keep original
		if len(override.Tools) == 0 {
			override.Tools = cfg.Params.Tools
		}
		cfg.Params = *override
	}
}

// applyLiveCompaction applies a head replacement scheduled by a tool through
// the run's LiveContext (compact_context). No-op when nothing is pending.
func applyLiveCompaction(ctx context.Context, live *LiveContext, messages []Message) []Message {
	out, ok := live.applyPending(messages)
	if ok {
		if logger := traceid.L(ctx); logger != nil {
			logger.Infow("context_compact_applied",
				"messages_before", len(messages),
				"messages_after", len(out),
				"est_tokens_before", EstimateMessagesTokens(messages),
				"est_tokens_after", EstimateMessagesTokens(out))
		}
	}
	return out
}

func abortAfterPrepare(cfg *OrchestrateConfig) error {
	if cfg == nil || cfg.Abort == nil {
		return nil
	}
	return cfg.Abort()
}

func applyPrepareStep(cfg *OrchestrateConfig, messages []Message) []Message {
	if cfg.PrepareStep == nil {
		return messages
	}
	cfg.Params.Messages = messages
	if override := cfg.PrepareStep(&cfg.Params); override != nil {
		// Preserve Tools from override if provided, otherwise keep original
		if len(override.Tools) == 0 {
			override.Tools = cfg.Params.Tools
		}
		cfg.Params = *override
	}
	return cfg.Params.Messages
}

func toolCallResultsFromParts(parts []ToolResultPart) []ToolResult {
	out := make([]ToolResult, len(parts))
	for i, p := range parts {
		out[i] = ToolResult{
			ToolCallID: p.ToolCallID,
			ToolName:   p.ToolName,
			Output:     p.Result,
		}
	}
	return out
}

// ============================================================================
// Tool execution (with approval + parallel execution)
// ============================================================================

type pendingToolExec struct {
	idx  int
	tc   ToolCall
	tool *Tool
}

func executeTools(
	ctx context.Context,
	toolCalls []ToolCall,
	toolMap map[string]*Tool,
	approvalHandler func(context.Context, ToolCall) (ToolApprovalResult, error),
	sendProgress func(StreamPart),
	cfg *OrchestrateConfig,
) ([]ToolResultPart, error) {
	results := make([]ToolResultPart, len(toolCalls))
	pending := make([]pendingToolExec, 0, len(toolCalls))
	guard := toolGuardFrom(ctx)
	refused := make([]bool, len(toolCalls))
	seenThisStep := make(map[string]int)

	// Phase 1: resolve tools and check approvals (sequential, user-facing).
	for i, tc := range toolCalls {
		tool, ok := toolMap[tc.ToolName]
		if !ok || tool.Execute == nil {
			results[i] = ToolResultPart{
				ToolCallID: tc.ToolCallID,
				ToolName:   tc.ToolName,
				Result:     ToolErrorText(fmt.Errorf("tool %q not found or has no execute handler", tc.ToolName)),
				IsError:    true,
			}
			continue
		}
		// Tool call guard: blocked tools / identical repeats are refused
		// before approval and execution.
		if msg := guard.precheck(tc, seenThisStep); msg != "" {
			results[i] = ToolResultPart{ToolCallID: tc.ToolCallID, ToolName: tc.ToolName, Result: msg, IsError: true}
			refused[i] = true
			continue
		}
		// Malformed tool arguments: never execute or prompt for approval with
		// silently nil/corrupted arguments. Redact raw input before truncating.
		if tc.ArgsParseError != "" {
			redactedRaw := secret.Default().Redact(tc.RawArguments)
			snippet := truncateRunes(redactedRaw, maxToolArgRawSnippetRunes)
			parseErr := fmt.Errorf("invalid JSON arguments for tool %q: %s (raw prefix: %q). Fix the JSON syntax and call the tool again with valid JSON arguments.",
				tc.ToolName, secret.Default().Redact(tc.ArgsParseError), snippet)
			resultText := ToolErrorText(parseErr)
			if notice := guard.recordParseError(tc.ToolName); notice != "" {
				resultText += "\n\n" + notice
			}
			if sendProgress != nil {
				sendProgress(&StreamToolErrorPart{
					ToolCallID: tc.ToolCallID,
					ToolName:   tc.ToolName,
					Error:      parseErr,
				})
			}
			results[i] = ToolResultPart{
				ToolCallID: tc.ToolCallID,
				ToolName:   tc.ToolName,
				Result:     resultText,
				IsError:    true,
			}
			refused[i] = true
			continue
		}

		if tool.RequireApproval {
			if approvalHandler == nil {
				results[i] = ToolResultPart{
					ToolCallID: tc.ToolCallID,
					ToolName:   tc.ToolName,
					Result:     ToolErrorText(errors.New("tool execution denied: no approval handler")),
					IsError:    true,
				}
				continue
			}

			// HITL 续跑：若 context 中携带针对该工具名且规范化入参哈希一致的未消费预批准，
			// 原子单次消费并采用该决策；参数不匹配、空哈希或已消费均回退到 ApprovalHandler。
			if pre := PreApprovalFromContext(ctx); pre != nil {
				if approval, ok := pre.Consume(tc.ToolName, tc.Input); ok {
					if approval.ToolName == "" {
						approval.ToolName = tc.ToolName
					}
					approval.ToolCallID = tc.ToolCallID
					approval.Input = tc.Input
					switch approval.Decision {
					case "", ToolApprovalApproved:
						// 放行执行
					case ToolApprovalRejected:
						results[i] = ToolResultPart{
							ToolCallID: tc.ToolCallID,
							ToolName:   tc.ToolName,
							Result:     rejectedToolResultText(approval),
							IsError:    true,
						}
						continue
					case ToolApprovalDeferred:
						return nil, &ToolApprovalDeferredError{Approval: approval}
					}
					pending = append(pending, pendingToolExec{idx: i, tc: tc, tool: tool})
					continue
				}
			}

			approval, err := approvalHandler(ctx, tc)
			if err != nil {
				return nil, errs.Wrapf(err, "llm: approval handler for %q", tc.ToolName)
			}
			// 补全工具上下文，供 HITL 续跑锚点按工具名预批准 / 重建调用。
			if approval.ToolName == "" {
				approval.ToolName = tc.ToolName
			}
			approval.ToolCallID = tc.ToolCallID
			approval.Input = tc.Input
			switch approval.Decision {
			case "", ToolApprovalApproved:
				// Continue to execution below.
			case ToolApprovalRejected:
				results[i] = ToolResultPart{
					ToolCallID: tc.ToolCallID,
					ToolName:   tc.ToolName,
					Result:     rejectedToolResultText(approval),
					IsError:    true,
				}
				continue
			case ToolApprovalDeferred:
				return nil, &ToolApprovalDeferredError{Approval: approval}
			default:
				return nil, fmt.Errorf("llm: unknown approval decision %q for %q", approval.Decision, tc.ToolName)
			}
		}

		pending = append(pending, pendingToolExec{idx: i, tc: tc, tool: tool})
	}

	// Phase 2: execute approved tools in parallel.
	if len(pending) == 1 {
		results[pending[0].idx] = runTool(ctx, pending[0].tc, pending[0].tool, sendProgress, cfg)
	} else if len(pending) > 1 {
		var wg sync.WaitGroup
		wg.Add(len(pending))
		for _, p := range pending {
			go func(p pendingToolExec) {
				defer wg.Done()
				results[p.idx] = runTool(ctx, p.tc, p.tool, sendProgress, cfg)
			}(p)
		}
		wg.Wait()
	}

	for i, notice := range guard.record(toolCalls, results, refused) {
		annotateToolResult(&results[i], notice)
	}
	return results, nil
}

func rejectedToolResultText(approval ToolApprovalResult) string {
	if approval.Reason != "" {
		return "tool execution denied by user: " + approval.Reason
	}
	return "tool execution denied by user"
}

// inputPreview 将工具入参压缩为短预览，用于事件轨迹审计，避免大载荷进入内存 sink。
func inputPreview(v any) string {
	s := fmt.Sprintf("%v", v)
	if len(s) > 300 {
		return s[:300] + "...(truncated)"
	}
	return s
}

// userIntentSocialKeywords 是「写操作意图护栏」（Layer B）的零成本快速通道：
// 当工具标记了 RequiresUserIntent（如 misskey 的 follow/unfollow/post/react
// 等写动作），用户请求文本命中这些高置信关键词时直接放行，省一次 LLM 调用。
// 未命中不直接判死——交由 IntentJudge（LLM 快判，见 intent_judge.go）裁决，
// 覆盖口语化措辞（「发条 misskey」「那你就发呗」）。关键词表因此只收无歧义
// 的高置信词，有歧义的（如裸平台名 misskey、react/提到/note）刻意不收：
// 只读查询（「帮我查一下 misskey 上的用户」）同样会命中这些词。
var userIntentSocialKeywords = []string{
	"关注", "取关", "取消关注", "follow", "unfollow",
	"发帖", "发动态", "发一条", "发条", "发个", "发一个", "发一下", "发布", "发一帖",
	"来一条", "整一条", "发上去", "发出去", "发过去",
	"renote", "点赞", "点个赞",
	"私信", "转推", "转发", "发到", "推送到",
}

// isUserIntentGrounded 判断用户请求文本是否命中高置信社交意图关键词。
// 仅作为 LLM 快判前的快速通道，不再承担兜底职责。
func isUserIntentGrounded(userReq string) bool {
	if userReq == "" {
		return false
	}
	low := strings.ToLower(userReq)
	for _, kw := range userIntentSocialKeywords {
		if strings.Contains(low, strings.ToLower(kw)) {
			return true
		}
	}
	return false
}

// intentLookbackMessageWindow / intentLookbackMaxUserMsgs 是交给 LLM 快判器的
// 回看窗口：从消息历史末尾最多回看多少条消息、其中最多采纳多少条用户消息。
// 窗口刻意收窄：只覆盖「上一两轮刚授权、本轮换个说法重试」的场景，不把久远
// 的授权无限放大成永久通行证。
const (
	intentLookbackMessageWindow = 12
	intentLookbackMaxUserMsgs   = 3
)

// collectRecentUserMsgs 收集回看窗口内的近期用户消息文本（时间正序），供
// IntentJudge 参考「上一轮授权、本轮换说法」场景。只统计 user 角色消息，
// assistant/system/tool 不参与——防止模型自我说服绕过护栏。
func collectRecentUserMsgs(msgs []Message) []string {
	if len(msgs) == 0 {
		return nil
	}
	start := len(msgs) - intentLookbackMessageWindow
	if start < 0 {
		start = 0
	}
	var out []string
	for i := len(msgs) - 1; i >= start && len(out) < intentLookbackMaxUserMsgs; i-- {
		if msgs[i].Role != MessageRoleUser {
			continue
		}
		var sb strings.Builder
		for _, part := range msgs[i].Content {
			if tp, ok := part.(TextPart); ok {
				sb.WriteString(tp.Text)
			}
		}
		out = append(out, sb.String())
	}
	if len(out) == 0 {
		return nil
	}
	// 反转成时间正序
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out
}

// intentCheckResult 意图护栏的综合判定结果。
type intentCheckResult struct {
	grounded bool
	reason   string
}

// checkUserIntentGrounded 综合判定本次写工具调用是否根植于用户显式意图：
//
//  1. 当前轮用户请求命中高置信关键词 → 直接放行（零 LLM 成本的快速通道）；
//  2. 注入了 IntentJudge（LLM 快判器）→ 由 LLM 结合当前轮 + 近期用户消息
//     裁决，覆盖「发条 misskey」「那你就发呗」等口语措辞；
//  3. 未注入快判器（旧装配/测试）→ fail-closed，保持拦截。
//
// 关键词表刻意不全（只收无歧义词，见 userIntentSocialKeywords 注释）——漏词
// 由 LLM 快判兜住，这正是引入 Layer B LLM 裁决的原因。
func checkUserIntentGrounded(ctx context.Context, toolName, userReq string, msgs []Message, cfg *OrchestrateConfig) intentCheckResult {
	if isUserIntentGrounded(userReq) {
		return intentCheckResult{grounded: true, reason: "keyword fast-path"}
	}
	if cfg == nil || cfg.IntentJudge == nil {
		return intentCheckResult{grounded: false, reason: "no intent judge configured (fail-closed)"}
	}
	judge := NewIntentJudge(cfg.IntentJudge, intentJudgeTimeout)
	verdict := judge.Grounded(ctx, toolName, userReq, collectRecentUserMsgs(msgs))
	return intentCheckResult{grounded: verdict.grounded, reason: verdict.reason}
}

// groundedRefusal 生成未根植写操作的拦截消息，明确告知模型原因，促其停止循环。
func groundedRefusal(toolName string) string {
	return fmt.Sprintf("NOT EXECUTED — nothing was posted or changed. Tool %q requires explicit user authorization: could not confirm that the user explicitly requested this social write action (post/follow/like/renote/etc.), so this write call was blocked and NOT executed. Do NOT tell the user it was completed; state honestly that nothing was sent and ask the user to explicitly confirm the action to perform.", toolName)
}

func runTool(ctx context.Context, tc ToolCall, tool *Tool, sendProgress func(StreamPart), cfg *OrchestrateConfig) ToolResultPart {
	// invocationID：本次「实际执行」的服务端唯一标识。它与模型下发的
	// ToolCallID 相互独立，用于在日志与前端稳定地区分「来自哪次调用」。
	invocationID := newInvocationID()

	var progressFn func(content any)
	if sendProgress != nil {
		progressFn = func(content any) {
			sendProgress(&ToolProgressPart{
				ToolCallID:   tc.ToolCallID,
				ToolName:     tc.ToolName,
				InvocationID: invocationID,
				Content:      content,
			})
		}
	}

	execCtx := &ToolExecContext{
		Context:      ctx,
		ToolCallID:   tc.ToolCallID,
		ToolName:     tc.ToolName,
		InvocationID: invocationID,
		SendProgress: progressFn,
		UserRequest:  cfg.UserRequest,
	}

	// 写操作意图护栏（Layer B）：标记 RequiresUserIntent 的写工具（如 misskey
	// follow/unfollow/post/react）仅在用户请求显式包含社交意图、或 LLM 快判器
	// （IntentJudge，见 intent_judge.go）认定用户显式授权时才执行；否则视为
	// 模型自发外发，在执行前拦截并明确告知原因。这样既保留 web 端用户明确要求的
	// 社交调用，又根绝无关任务中途的脱轨写操作（2026-08 实测：cfblog 代码任务中模型
	// 陷入脱轨循环，狂调 misskey 写工具，同时文本反复「停止、回到任务」却停不下来）。
	if tool.RequiresUserIntent {
		check := checkUserIntentGrounded(ctx, tc.ToolName, execCtx.UserRequest, cfg.Params.Messages, cfg)
		if lg := traceid.L(ctx); lg != nil {
			lg.Infow("intent_gate", "tool", tc.ToolName, "grounded", check.grounded, "reason", check.reason)
		}
		if !check.grounded {
			return ToolResultPart{
				ToolCallID:   tc.ToolCallID,
				ToolName:     tc.ToolName,
				InvocationID: invocationID,
				Result:       groundedRefusal(tool.Name),
				IsError:      true,
			}
		}
	}

	// 事件轨迹（append-only，C1 深层集成）：记录工具「调用发起」与「返回」。
	// call 为 log-only（不进模型上下文，仅供审计/可观测）；
	// result 为 surface（工具返回会进入模型上下文，与 harness 的 surface 语义一致）。
	sink := core.EventSinkFromContext(ctx)
	sink.Emit(ctx, core.Event{
		Kind:    core.EventToolCall,
		Source:  "tool:" + tc.ToolName,
		Surface: false,
		Payload: map[string]any{"invocation_id": invocationID, "input_preview": inputPreview(tc.Input)},
	})

	// 唯一咽喉点：入参里的占位符在此还原为真实值，仅供工具执行使用。
	// tc.Input 本身保持占位符形态，供下游日志 / 事件 / 前端回显使用——
	// 真实值绝不写回 tc.Input，否则 input_preview 与 StreamToolResultPart 会泄露。
	// 按 bot 还原：只认本 bot 名下与全局条目，别的 bot 的占位符原样保留。
	// 归属优先取 ctx（编排入口注入），回落 cfg.BotID（仅落盘指针场景会设）。
	vaultBot := secret.BotFromContext(ctx)
	if vaultBot == "" && cfg != nil {
		vaultBot = cfg.BotID
	}
	execInput := secret.Default().Resolve(vaultBot, tc.Input)
	output, err := tool.Execute(execCtx, execInput)
	// 工具返回后立即遮蔽：output 会流向日志预览、StreamToolResultPart、
	// ToolResultPart.Result 三处，必须在源头改掉。
	output = secret.Default().RedactValue(output)
	if err != nil {
		// 错误信息常含完整 URL（token 可能在 query/path 里），同样要遮蔽。
		safeErr := fmt.Errorf("%s", secret.Default().Redact(err.Error()))
		sink.Emit(ctx, core.Event{
			Kind:    core.EventToolResult,
			Source:  "tool:" + tc.ToolName,
			Surface: true,
			Payload: map[string]any{"invocation_id": invocationID, "is_error": true, "error": safeErr.Error()},
		})
		// 可观测性：每次工具返回都带 trace_id 落日志（server 端可实时按 trace 追踪，
		// 不再只能等 turn 末聚合 summary）。
		if lg := traceid.L(ctx); lg != nil {
			lg.Infow("tool_result", "tool", tc.ToolName, "invocation_id", invocationID, "is_error", true, "error", safeErr.Error(), "input_preview", inputPreview(tc.Input))
		}
		if sendProgress != nil {
			sendProgress(&StreamToolErrorPart{
				ToolCallID:   tc.ToolCallID,
				ToolName:     tc.ToolName,
				InvocationID: invocationID,
				Error:        safeErr,
			})
		}
		return ToolResultPart{
			ToolCallID:   tc.ToolCallID,
			ToolName:     tc.ToolName,
			InvocationID: invocationID,
			Result:       ToolErrorText(safeErr),
			IsError:      true,
			Halt:         execCtx.halt,
		}
	}
	sink.Emit(ctx, core.Event{
		Kind:    core.EventToolResult,
		Source:  "tool:" + tc.ToolName,
		Surface: true,
		Payload: map[string]any{"invocation_id": invocationID, "is_error": false, "output_len": len(fmt.Sprintf("%v", output))},
	})
	// 可观测性：每次工具返回都带 trace_id 落日志（output 预览截断，避免日志膨胀）。
	// input_preview 记入参（300 字符截断，与事件轨迹同函数）：2026-09-01 复盘
	// 「bot 搜记忆答不上」时无法从日志还原查询关键词，自此可审计调用意图。
	if lg := traceid.L(ctx); lg != nil {
		lg.Infow("tool_result", "tool", tc.ToolName, "invocation_id", invocationID, "is_error", false, "output_preview", truncateStr(fmt.Sprintf("%v", output), 1000), "input_preview", inputPreview(tc.Input))
	}

	// Apply output truncation to prevent context bloat.
	// 阈值优先用编排配置，零值回退默认；落盘指针仅在注入了 sink 且能取到
	// botID（工具调用来源）时启用——完整原文写入工作空间，主上下文只留预览+指针。
	truncCfg := cfg.ToolOutput
	if truncCfg.MaxLines <= 0 {
		truncCfg.MaxLines = DefaultToolOutputConfig().MaxLines
	}
	if truncCfg.MaxBytes <= 0 {
		truncCfg.MaxBytes = DefaultToolOutputConfig().MaxBytes
	}
	var truncOpts []TruncateOption
	if cfg.ToolOutputSink != nil && cfg.BotID != "" {
		truncOpts = append(truncOpts, WithOffload(cfg.BotID, tc.ToolCallID, cfg.ToolOutputSink))
	}
	truncResult := TruncateOutput(output, TruncationConfig{MaxLines: truncCfg.MaxLines, MaxBytes: truncCfg.MaxBytes}, truncOpts...)
	finalOutput := truncResult.Output

	if sendProgress != nil {
		sendProgress(&StreamToolResultPart{
			ToolCallID:   tc.ToolCallID,
			ToolName:     tc.ToolName,
			InvocationID: invocationID,
			Input:        tc.Input,
			Output:       output,
		})
	}
	return ToolResultPart{
		ToolCallID:   tc.ToolCallID,
		ToolName:     tc.ToolName,
		InvocationID: invocationID,
		Result:       finalOutput,
		Halt:         execCtx.halt,
	}
}

// ToolErrorPrefix 标在失败工具结果的最前面。OpenAI 兼容接口（GLM 等）的 tool 消息没有
// is_error 字段，IsError 到不了模型，模型只看到一段文字，曾把失败/被拦截的发帖当成功
// 汇报给用户（09-27 两次）。统一加前缀让失败在任何 provider 下都不含糊。
const ToolErrorPrefix = "TOOL ERROR — the call failed and its action was NOT carried out; do not tell the user it succeeded. Details: "

// ToolErrorText 把工具执行错误格式化为给模型看的结果文本（带 ToolErrorPrefix）。
func ToolErrorText(err error) string {
	if err == nil {
		return ""
	}
	return ToolErrorPrefix + err.Error()
}
