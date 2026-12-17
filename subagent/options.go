package subagent

import (
	"fmt"
	"time"

	"github.com/kasuganosora/thinkbot/llm"
)

// ============================================================================
// Functional Options
// ============================================================================

// Option 配置 SubAgent 的可选参数。
type Option func(*SubAgent)

// WithSystemPrompt 设置系统提示词。
// 如果不调用此选项，默认使用空字符串（无系统提示词）。
func WithSystemPrompt(prompt string) Option {
	return func(sa *SubAgent) {
		sa.system = prompt
	}
}

// WithTemperature 设置本次调用要带上的温度。
// 应传入模型配置值。-1 表示省略该字段，由编码器丢掉，不会按字面 -1 发送。
func WithTemperature(temp float64) Option {
	return func(sa *SubAgent) {
		t := temp
		sa.temp = &t
	}
}

// WithTopP 设置 LLM 核采样参数（nucleus sampling，0.0 ~ 1.0）。
// 跟随模型（ModelDef.TopP）；不调用时 sa.topP 为 nil，由 Provider 使用默认 top_p。
func WithTopP(topP float64) Option {
	return func(sa *SubAgent) {
		sa.topP = &topP
	}
}

// WithFrequencyPenalty 设置重复惩罚（GLM-5.x 推荐 0.1）：抑制模型反复输出相同 token。
func WithFrequencyPenalty(pen float64) Option {
	return func(sa *SubAgent) {
		p := pen
		sa.frequencyPenalty = &p
	}
}

// WithPresencePenalty 设置存在惩罚（GLM-5.x 推荐 0.05）：抑制已出现 token 再次出现。
func WithPresencePenalty(pen float64) Option {
	return func(sa *SubAgent) {
		p := pen
		sa.presencePenalty = &p
	}
}

// WithReasoningEffort 设置随请求发送的 reasoning_effort（"" = 不发送，由 provider 默认）。
// 内部轻任务（如 workflow 自愈诊断）按 llm.InternalPolicy 压低推理，避免 GLM 缺省 max 推理。
func WithReasoningEffort(effort string) Option {
	return func(sa *SubAgent) {
		if effort == "" {
			sa.reasoningEffort = nil
			return
		}
		e := effort
		sa.reasoningEffort = &e
	}
}

// WithMaxTokens 设置 LLM 最大输出 token 数。
func WithMaxTokens(tokens int) Option {
	return func(sa *SubAgent) {
		if tokens > 0 {
			sa.maxTokens = tokens
		}
	}
}

// WithMaxMessages 设置上下文滑动窗口大小（保留的最大消息条数）。
// 设为 0 表示无限制。
// 默认值：20（约 10 轮对话）。
func WithMaxMessages(max int) Option {
	return func(sa *SubAgent) {
		if max >= 0 {
			sa.ctxMgr = NewContextManager(max)
		}
	}
}

// WithID 设置 SubAgent 的唯一标识符。
func WithID(id string) Option {
	return func(sa *SubAgent) {
		sa.id = id
	}
}

// WithName 设置 SubAgent 的显示名称。
func WithName(name string) Option {
	return func(sa *SubAgent) {
		sa.name = name
	}
}

// WithTools 注入带 Execute 处理函数的工具（LLM function calling）。
// 当同时设置 WithToolSteps（>0）时，SubAgent 会走多步编排回路自动执行这些工具，
// 使其能像主 Agent 一样使用工作空间（exec/读/写/列目录等）。
// 工具通常由 SubAgentManager 从主 Agent 的 ToolManager 解析后注入。
func WithTools(tools ...llm.Tool) Option {
	return func(sa *SubAgent) {
		sa.extraTools = append(sa.extraTools, tools...)
	}
}

// WithToolSteps 设置带工具执行回路时的最大 LLM 步数预算（仅当通过 WithTools
// 注入了可执行工具时生效）。0 = 使用包默认 defaultSubagentToolSteps。
func WithToolSteps(n int) Option {
	return func(sa *SubAgent) {
		if n > 0 {
			sa.toolSteps = n
		}
	}
}

// WithHardToolSteps sets the absolute LLM-step ceiling for one tool loop.
// Zero leaves the historical behavior (no hard step cap). A positive value
// stops the loop even while the model keeps making new tool calls.
func WithHardToolSteps(n int) Option {
	return func(sa *SubAgent) {
		if n > 0 {
			sa.hardToolSteps = n
		}
	}
}

// WithBudgetNudge installs a user message injected once, on the last soft
// step, telling the model to stop exploring and answer.
func WithBudgetNudge(text string) Option {
	return func(sa *SubAgent) {
		sa.budgetNudge = text
	}
}

// WithReportToolBudget makes DelegateStream return *ToolBudgetError when the
// step guard ends the turn. Partial text is on the error.
func WithReportToolBudget() Option {
	return func(sa *SubAgent) {
		sa.reportToolBudget = true
	}
}

// WithResponseFormat 设置响应格式（如 JSON 模式）。
func WithResponseFormat(format *llm.ResponseFormat) Option {
	return func(sa *SubAgent) {
		sa.responseFormat = format
	}
}

// WithCallTimeout 设置 DelegateMany 调用的超时时间（固定一刀切），覆盖
// SubAgentManager 的默认 delegateTimeout（120s）。设为 0 表示不覆盖（用管理器默认）。
// 注意：仅对 DelegateMany 生效——Delegate 已收敛为 DelegateStream 的薄封装，
// 受卡死看门狗保护（WithStuckTimeout），不再受此一刀切超时约束。
func WithCallTimeout(d time.Duration) Option {
	return func(sa *SubAgent) {
		sa.callTimeout = d
	}
}

// WithChatTimeout 设置持久 subagent（Spawn/Chat）单次交互的墙钟硬上限。
// 覆盖默认的 defaultChatHardTimeout（10min）。防止工具挂死/LLM 假活时 Chat
// 无限阻塞调用方 goroutine。仅对持久 subagent 的 Chat 生效；
// Delegate/DelegateStream/DelegateMany 走各自的卡死看门狗，不受此影响。
func WithChatTimeout(d time.Duration) Option {
	return func(sa *SubAgent) {
		if d > 0 {
			sa.chatTimeout = d
		}
	}
}

// WithStuckTimeout 设置 DelegateStream 卡死看门狗的阈值（连续无 token 输出的容忍时长）。
// 仅对 DelegateStream（流式委托）生效。设为 0 表示使用包默认 defaultDelegateStuckTimeout(180s)。
//
// 看门狗逻辑（与 sandbox 卡死看门狗一致）：
//   - 只要 LLM 持续输出 token（哪怕很慢）就不杀——正常处理超长 prompt（如 86 个 lint 问题）
//     不会因固定超时被迫中断；
//   - 只有连续 stuckTimeout 无任何 token（且已过首 token 宽限期）才判定「卡死」并终止；
//   - 硬上限 = stuckTimeout × delegateHardTimeoutFactor（派生，不写死）是「总运行时间」的
//     绝对兜底上限（墙钟），只拦「永远在吐 token 但永不结束」的失控流；正常持续吐 token
//     的 agent 不会被 hard 杀掉（倍数取较大值，避免误杀慢任务，见 delegateHardTimeoutFactor）。
func WithStuckTimeout(d time.Duration) Option {
	return func(sa *SubAgent) {
		sa.stuckTimeout = d
	}
}

// WithSkipTools 跳过 SubAgentManager 的工具注入。
//
// 正常情况下 SubAgentManager.SetToolResolver 后，所有 Delegate/DelegateStream/
// DelegateMany 调用都会自动注入主 Agent 在子 Agent 场景可用的工具（exec/读/写等），
// 使子 Agent 能操作工作空间。但某些场景是纯 LLM 任务（如工作流需求分析器 Analyzer），
// 只需模型输出结构化 JSON，不需要任何工具能力；被注入工具后会误走
// OrchestrateStream 多步编排循环，导致不必要的延迟或卡死。
//
// 传入此选项后，DelegateStream 即使在 SetToolResolver 生效的情况下也不会注入工具，
// 等效于走无工具的简单 LLM 流式调用。
func WithSkipTools() Option {
	return func(sa *SubAgent) {
		sa.skipTools = true
	}
}

// WithToolAllowlist 把 SubAgent 可用工具限制在白名单内。
//
// 空列表 = 不限制（保持现状行为）。未列出的工具在注入阶段就被过滤掉，
// 对 SubAgent 完全不可见——不是调用时拒绝，而是它根本不知道有这些工具。
//
// 用途：工作流节点按任务性质声明工具档位（如「只需要读」的节点不注入
// exec / write / delete），把 blast radius 收敛到任务实际需要的范围。
// 本包不定义档位语义，只提供过滤能力；档位映射由调用方（workflow）维护。
//
// 与 WithSkipTools 的关系：skipTools 优先级更高——两者同时存在时以 skipTools 为准
// （SubAgentManager 的工具注入整个被跳过，白名单无从生效）。
func WithToolAllowlist(names ...string) Option {
	// 拷贝一份，避免调用方后续修改切片影响已创建的 SubAgent。
	cp := append([]string(nil), names...)
	return func(sa *SubAgent) {
		sa.toolAllowlist = cp
	}
}

// toolAllowlistFrom 从选项列表中提取白名单，返回 nil 表示未设置。
//
// 与 hasSkipTools 同构：Option 是 func(*SubAgent)，无法直接读取，
// 故用一个哨兵 SubAgent 应用所有选项后取其终值。
func toolAllowlistFrom(opts ...Option) []string {
	var probe SubAgent
	for _, o := range opts {
		o(&probe)
	}
	return probe.toolAllowlist
}

// filterToolsByName 按白名单过滤工具。
//
// allow 为空 → 原样返回（不限制）。
// 白名单里不存在的名字被静默忽略——工具集可能随部署变化，
// 硬报错会让旧配置在新环境直接崩掉。
//
// 注意：过滤后可能为空（如白名单全是过时名字）。调用方应在过滤后为空
// 而原始非空时打日志告警，否则表现为「节点突然没有工具」且无任何线索。
func filterToolsByName(tools []llm.Tool, allow []string) []llm.Tool {
	if len(allow) == 0 {
		return tools
	}
	want := make(map[string]bool, len(allow))
	for _, n := range allow {
		want[n] = true
	}
	filtered := make([]llm.Tool, 0, len(tools))
	for _, t := range tools {
		if want[t.Name] {
			filtered = append(filtered, t)
		}
	}
	return filtered
}

// applyToolAllowlist 按调用方声明的白名单过滤将要注入的工具。
//
// 返回过滤后的工具，以及 emptied 标志：过滤后为空但原始非空。
// emptied 为 true 说明白名单与实际可用工具严重不匹配（工具改名、未注册、
// 或档位映射表过时），**调用方必须告警**——否则表现为「节点突然没有工具」
// 且日志里毫无线索，排查成本极高。
func applyToolAllowlist(tools []llm.Tool, opts []Option) ([]llm.Tool, bool) {
	allow := toolAllowlistFrom(opts...)
	filtered := filterToolsByName(tools, allow)
	return filtered, len(filtered) == 0 && len(tools) > 0
}

// String 返回 SubAgent 的可读描述。
func (sa *SubAgent) String() string {
	sa.mu.Lock()
	defer sa.mu.Unlock()
	name := sa.name
	if name == "" {
		name = sa.id
	}
	return fmt.Sprintf("SubAgent(%s, model=%s, turns=%d)", name, sa.model, sa.totalTurns)
}
