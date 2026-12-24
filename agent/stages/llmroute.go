package stages

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	noop_trace "go.opentelemetry.io/otel/trace/noop"
	"go.uber.org/zap"

	"github.com/kasuganosora/thinkbot/agent/bot"
	"github.com/kasuganosora/thinkbot/agent/core"
	"github.com/kasuganosora/thinkbot/agent/memory"
	"github.com/kasuganosora/thinkbot/agent/pipeline"
	"github.com/kasuganosora/thinkbot/agent/route"
	agenttools "github.com/kasuganosora/thinkbot/agent/tools"
	"github.com/kasuganosora/thinkbot/llm"
	"github.com/kasuganosora/thinkbot/secret"
	"github.com/kasuganosora/thinkbot/util/traceid"
)

// ============================================================================
// StreamPublisher — LLM 流式输出发布器
// ============================================================================

// StreamPublisher 发布 LLM 流式增量（文本 + 工具调用）。
// 当 LLMConfig.StreamPublisher 非 nil 时，LLMStage 使用 OrchestrateStream，
// 并将每个增量通过此接口发布，供 SSE handler 实时消费。
type StreamPublisher interface {
	PublishTextDelta(ctx context.Context, traceID, botID, text string)
	PublishToolCall(ctx context.Context, traceID, botID, toolCallID, toolName string, input any)
	PublishToolProgress(ctx context.Context, traceID, botID, toolCallID, toolName string, invocationID string, payload any)
	PublishToolResult(ctx context.Context, traceID, botID, toolCallID, toolName string, invocationID string, output any, errMsg string)
}

// ============================================================================
// ToolResolver — 动态工具解析接口
// ============================================================================

// ToolResolver 根据请求上下文动态解析可用工具列表。
// 如果 LLMConfig.ToolResolver 非 nil，Stage 在构建 GenerateParams 时自动调用，
// 解析出的工具会注入到 GenerateParams.Tools（provider 支持则自动 function calling）。
//
// ToolManager.ResolveForEnvelope 自然满足此接口，无需额外适配。
type ToolResolver interface {
	ResolveForEnvelope(ctx context.Context, env *core.Envelope) ([]llm.Tool, error)
}

// chatSessionIDFromEnvelope 取前端会话 ID（web渠道在注入消息时写进 metadata）。
// 非 web 渠道没有这个概念，返回空串。
func chatSessionIDFromEnvelope(env *core.Envelope) string {
	if env == nil || env.Message.Metadata == nil {
		return ""
	}
	if sid, ok := env.Message.Metadata[agenttools.ExtraKeyChatSessionID].(string); ok {
		return sid
	}
	return ""
}

// messageChannelType 取消息来源平台类型（web/telegram/misskey）。
// Channel 在构建消息时写入 Metadata["channel_type"]；缺失时返回空串，
// 消费方（交互工具）按 web 兜底。
func messageChannelType(msg *core.Message) string {
	if msg == nil || msg.Metadata == nil {
		return ""
	}
	if ct, ok := msg.Metadata["channel_type"].(string); ok {
		return ct
	}
	return ""
}

// messageReplyTarget 取 outbound 回写目标。优先 Metadata["reply_target"]，
// 缺失时回退 Message.Channel（与会话空间同址的平台，如 telegram chatID）。
func messageReplyTarget(msg *core.Message) string {
	if msg == nil {
		return ""
	}
	if msg.Metadata != nil {
		// 注意 any(nil) != "" 的类型陷阱（见上方 hasReplyTarget 注释）。
		if rt, ok := msg.Metadata["reply_target"].(string); ok && rt != "" {
			return rt
		}
	}
	return msg.Channel
}

// lightTierEffort keeps a light-tier turn from inheriting a heavy main-model
// effort. The floor is chosen for the model that actually runs the turn:
// mapping a "medium" setting through a main model with a low/high/max
// vocabulary yields "high", and a reasoning light model can spend the whole
// LightMaxTokens budget on that thinking, returning no content at all.
// GLM-5.2 accepts "low" but serves it as high, so the floor there is
// "minimal" (see llm.LowestReasoningEffort). Explicit off / none / minimal
// settings are preserved; replyEffort still maps them into the model vocabulary.
func lightTierEffort(configured string, model *llm.Model) string {
	e := strings.ToLower(strings.TrimSpace(configured))
	switch e {
	case "", llm.ReasoningProvider, "off", "default", "none", "minimal":
		return e
	}
	id := ""
	if model != nil {
		id = model.ID
	}
	if floor := llm.LowestReasoningEffort(id); floor != "" {
		return floor
	}
	return e
}

// lightTierExhausted reports a light-tier turn that burned its small output
// budget on reasoning and produced no reply body at all. There is no partial
// answer to warn about, so the turn is retried on the full model instead.
//
// budget is the max output tokens actually sent on this turn (0 = unknown).
// A body that is only tool-call DSL or inline thinking does not count: those
// are stripped before send. Some providers (GLM-5.2) report finish_reason
// "stop" rather than "length" when that shared budget is used up; output
// tokens at the sent cap are the same exhaustion.
func lightTierExhausted(lightTier bool, result *llm.GenerateResult, budget int) bool {
	if !lightTier || result == nil {
		return false
	}
	if strings.TrimSpace(CleanOutboundText(result.Text)) != "" {
		return false
	}
	if result.FinishReason == llm.FinishReasonLength {
		return true
	}
	return budget > 0 && result.Usage.OutputTokens >= budget
}

// generationObservability collects the fields needed to audit a turn without
// guessing from side effects. Previously only cumulative usage was logged, so
// "which tier ran", "how many tools fired" and "how big was the largest single
// step prompt" were all invisible — the exact signals required to verify the
// anti-fabrication work.
func generationObservability(env *core.Envelope, result *llm.GenerateResult, lightTier bool) []any {
	if result == nil {
		return nil
	}
	toolCalls, maxStepInput := 0, 0
	for _, step := range result.Steps {
		toolCalls += len(step.ToolCalls)
		if step.Usage.InputTokens > maxStepInput {
			maxStepInput = step.Usage.InputTokens
		}
	}
	tier := route.ModelDefault
	if lightTier {
		tier = route.ModelLight
	}
	// l1_tier vs tier makes a ForceFullTier demotion visible in logs.
	l1Tier := ""
	if env != nil {
		l1Tier = route.ModelOf(env)
	}
	var hidden []string
	if env != nil {
		if v, ok := env.Get(core.KVHiddenTools); ok {
			hidden, _ = v.([]string)
		}
	}
	bypassHits := 0
	if len(hidden) > 0 && result != nil {
		keys := make(map[string]bool, len(hidden))
		for _, name := range hidden {
			base := strings.ToLower(strings.SplitN(name, "__", 2)[0])
			if len(base) >= 4 {
				keys[base] = true
			}
		}
		if len(keys) > 0 {
			for _, cmd := range pipeline.EvidenceFromResult(result).Commands {
				for key := range keys {
					if strings.Contains(cmd, key) {
						bypassHits++
						break
					}
				}
			}
		}
	}
	return []any{
		"tier", tier,
		"l1_tier", l1Tier,
		"upgraded", route.Upgraded(env),
		"tool_calls", toolCalls,
		"max_step_input_tokens", maxStepInput,
		"hidden_tools", len(hidden),
		"exec_bypass_hits", bypassHits,
	}
}

// truncationNotice is appended to a partially generated reply so the user is
// not misled into thinking a truncated answer is complete.
const truncationNotice = "⚠️ 提示：本次回复因达到输出 token 上限被截断，任务可能未完成。"

// appendTruncationNotice keeps the notice an addition to real content. When
// the model produced no body at all, a standalone notice would become the
// entire reply and read as a non-answer. Light-tier turns are retried on the
// full model (see lightTierExhausted); only a full-tier empty reply surfaces
// the notice on its own as a last-resort explanation.
func appendTruncationNotice(text string, lightTier bool) string {
	if strings.TrimSpace(text) != "" {
		return text + "\n\n" + truncationNotice
	}
	if lightTier {
		return text
	}
	return truncationNotice
}

// resolveTools 解析工具列表：优先用 ToolResolver 动态解析，回退到静态 Tools。
func resolveTools(ctx context.Context, cfg LLMConfig, env *core.Envelope) []llm.Tool {
	if cfg.ToolResolver != nil {
		tools, err := cfg.ToolResolver.ResolveForEnvelope(ctx, env)
		if err == nil && len(tools) > 0 {
			return tools
		}
	}
	return cfg.Tools
}

// replySuppressed 检查上游 Stage 是否要求本轮不要发送回复。
//
// 返回 (是否抑制, 原因)。原因仅用于日志与 trace —— 静默丢弃必须可解释，
// 否则运维会把「有意不回复」误判成 Bot 故障。
func replySuppressed(env *core.Envelope) (bool, string) {
	v, ok := env.Get(core.KVSuppressReply)
	if !ok {
		return false, ""
	}
	b, ok := v.(bool)
	if !ok || !b {
		return false, ""
	}
	reason := "unspecified"
	if rv, ok := env.Get(core.KVSuppressReplyReason); ok {
		if s, ok := rv.(string); ok && s != "" {
			reason = s
		}
	}
	return true, reason
}

// modelExplicitlySends 轻量判定模型是否通过 REPLY_CONTROL 显式要求出站。
// 仅用于「上游节奏/engagement 门」与「模型显式意图」冲突时的优先级裁定，
// 不做完整内容清洗；解析失败一律返回 false（即不覆盖上游抑制，行为保守）。
// 解析口径与下方出站链路一致：先剥离 <think> 思考标签，再解析控制块、提取公开内容。
func modelExplicitlySends(text string) bool {
	send, clean, ok := parseReplyControl(memory.StripThinking(text))
	if !ok || !send {
		return false
	}
	return strings.TrimSpace(extractPublicReply(clean)) != ""
}

// isLurkMode 判断当前消息是否处于潜水（只读）渠道。
func isLurkMode(env *core.Envelope) bool {
	if v, ok := env.Get(core.KVLurkMode); ok {
		if b, ok := v.(bool); ok && b {
			return true
		}
	}
	return false
}

// isHeartbeatMode 判断当前消息是否为心跳自主唤醒决策（KVHeartbeatMode=true）。
// 心跳决策是机器解析的 JSON（silent/post/note + 目标），与潜水模式同理：
// 生成结果不得追加人类可读的截断/步数守卫提示语，否则会污染 JSON 导致解析失败。

func isHeartbeatMode(env *core.Envelope) bool {
	if v, ok := env.Get(core.KVHeartbeatMode); ok {
		if b, ok := v.(bool); ok && b {
			return true
		}
	}
	return false
}

// isPrivateChat 判断是否为单对单私聊（1:1 direct message）。
//
// 私聊场景不存在「把内心独白发到公共时间线」的泄露风险，且 bot 在私聊里一言不发
// 会让用户以为 bot 坏了，故回复控制门控的 fail-closed（send:false / 缺块即沉默）在
// 私聊下应反转为 fail-open——见下方 reply-suppress 与 reply-control 两段处理。
//
// 系统触发源（心跳 / 定时任务）即使被标成 private，也不走私聊 fail-open：它们由各自
// 机制（heartbeat 的 decision 字段、cron 的投递目标）单独路由，不应被当作真人私聊强行回复。
func isPrivateChat(env *core.Envelope) bool {
	if env == nil || env.Message.ChatType == "" {
		return false
	}
	if env.Message.Source == core.SourceHeartbeat || env.Message.Source == core.SourceCron {
		return false
	}
	return core.NormalizeChatType(env.Message.ChatType) == core.ChatPrivate
}

// isExplicitlyAddressed reports whether a real person directly addressed the
// bot in this message, so a reply is mandatory even when the model's
// reply-control block says send:false or is missing.
//
// Generalised from the WeCom-only rule:
//   - WeCom: group chats only deliver @-messages, so Mentioned is explicit.
//   - Channels that can tell explicit mentions apart from inherited ones
//     (Misskey: author typed @bot in the body, or replied to the bot's own
//     note) set core.MetaExplicitMention.
//   - Other channels (Telegram, Mastodon, ...) keep their existing behaviour:
//     Mentioned alone is not enough.
//
// Anti-loop: messages from bot accounts and system triggers never force a reply.
func isExplicitlyAddressed(env *core.Envelope) bool {
	if env == nil || env.Message.FromIsBot {
		return false
	}
	if env.Message.Source == core.SourceHeartbeat || env.Message.Source == core.SourceCron {
		return false
	}
	if messageChannelType(&env.Message) == "wecom" {
		return env.Message.Mentioned
	}
	if env.Message.Metadata != nil {
		if b, ok := env.Message.Metadata[core.MetaExplicitMention].(bool); ok && b {
			return true
		}
	}
	return false
}

// isMisskeyPublicMention reports a Misskey mention/reply on a non-DM note.
// The channel frames such notes as ChatPrivate for the prompt, but they are
// public thread replies, so the generic private-chat fail-open must not apply:
// whether to override the model's send:false is decided solely by the
// explicit-mention rule (forceDirectReply: author typed @bot or replied to the
// bot's note, author is not a bot, per-thread cap). Inherited-only mentions
// from a reply chain therefore keep the model's decision.
func isMisskeyPublicMention(env *core.Envelope) bool {
	if env == nil || !env.Message.Mentioned || messageChannelType(&env.Message) != "misskey" {
		return false
	}
	vis, _ := env.Message.Metadata["visibility"].(string)
	return vis != "specified"
}

// isFailOpenOnMissingControl 判断「回复控制块缺失」时是否降级为 fail-open。
//
// 只覆盖 `!parsed`（控制块缺失/解析失败）这一档 —— 那是格式噪音。
// 私聊（排除 Misskey 仅回复链继承的 mention）与「被真人显式 @」（见 isExplicitlyAddressed）
// 适用；被 @ 之后的回复不是广播，且发出前已经过 publicReplyWithAudit 清洗。
func isFailOpenOnMissingControl(env *core.Envelope) bool {
	if env == nil {
		return false
	}
	if isPrivateChat(env) && !isMisskeyPublicMention(env) {
		return true
	}
	return isExplicitlyAddressed(env)
}

// chatContextLabel describes the conversation context for logs. Misskey marks
// mentions/replies as ChatPrivate for prompt framing even when the note is a
// public post, so the label is derived from the note visibility when present.
func chatContextLabel(env *core.Envelope) string {
	if env == nil {
		return "unknown chat"
	}
	if vis, ok := env.Message.Metadata["visibility"].(string); ok && vis != "" {
		switch vis {
		case "public":
			return "public post"
		case "home":
			return "home-timeline post"
		case "followers":
			return "followers-only post"
		case "specified":
			return "direct message"
		}
	}
	if isPrivateChat(env) {
		return "private chat"
	}
	return "group chat"
}

// directReplyNudge is appended to the system prompt when the bot was directly
// addressed but the first generation produced nothing postable.
const directReplyNudge = `

[DIRECT MENTION — REPLY REQUIRED]
The user directly @-mentioned you (or replied to your own post). You MUST answer them now.
Write a short, natural reply inside <public>...</public> and end with @@REPLY_CONTROL@@{"send": true}.`

// regenerateDirectReply re-asks the model once (no tools, single step) for a
// short public reply when the bot was explicitly addressed but the first
// output had nothing postable. Returns "" if it still yields nothing.
func (s *LLMStage) regenerateDirectReply(ctx context.Context, cfg *llm.OrchestrateConfig, env *core.Envelope) string {
	if cfg == nil || s.provider == nil {
		return ""
	}
	retry := *cfg
	retry.Params = cfg.Params
	retry.Params.System = cfg.Params.System + directReplyNudge
	retry.Params.Tools = nil
	retry.Params.ToolChoice = nil
	retry.MaxSteps = 0
	retry.HardMaxSteps = 0
	retry.OnFinish, retry.OnStep, retry.PrepareStep = nil, nil, nil
	res, err := llm.OrchestrateGenerate(ctx, s.provider, &retry)
	if err != nil || res == nil {
		traceid.WithLoggerFrom(ctx, s.logger).Warnw("direct mention: regenerate failed",
			"message_id", env.Message.ID, "err", err)
		return ""
	}
	text := CleanOutboundText(res.Text)
	if _, clean, ok := parseReplyControl(text); ok {
		text = clean
	}
	return strings.TrimSpace(s.publicReplyWithAudit(ctx, env, text))
}

// buildLurkPrompt 构建潜水观察者 prompt：优先用 SOUL.md 人格内容，否则回退到已注入的
// base prompt，再拼接观察者指令。保证「结合 soul.md 模块分析」。
func (s *LLMStage) buildLurkPrompt(env *core.Envelope, basePrompt string) string {
	if v, ok := env.Get(core.KVSoulContent); ok {
		if soul, ok := v.(string); ok {
			if sc := strings.TrimSpace(soul); sc != "" {
				return sc + "\n\n" + lurkObserverInstruction
			}
		}
	}
	if bp := strings.TrimSpace(basePrompt); bp != "" {
		return bp + "\n\n" + lurkObserverInstruction
	}
	return lurkObserverInstruction
}

// ============================================================================
// 回复控制门控（Reply Control Gate）
// ============================================================================
//
// 设计背景（重要，勿回退）：
// 普通回复路径原本「无条件」把 LLM 文本当作 ActionReply 发出——唯一已有的静默出口
// 是「模型纯粹输出了 <think> 思考、清洗后变空」。当模型用自然语言写下「我决定不互动」
// 的独白时，它既不是思考标签、也非空，于是被原样发到公开时间线（见 2026-08-17 故障：
// 频道从只读改为可写后，bot 把内心独白当公开回复发出）。
//
// 修复参照其他门控（lurk 的 {"remember":bool} / heartbeat 的机器解析 JSON）的同一范式：
// 让模型在回复结尾追加一个结构化的「是否出站」控制 JSON，由代码解析裁决。缺失 / 解析
// 失败 / send:false 一律不出站（fail-closed）。这与 lurk_contract.go 的「不靠自然语言
// 枚举、用定义好的布尔信号」哲学一致，且不引入任何语言相关的兜底匹配。

// replyControlDelimiter 是控制块的起始分隔符。选罕见串，避免与普通回复正文冲突。
const replyControlDelimiter = "@@REPLY_CONTROL@@"

// replyControlInstruction 是开启门控时追加到 system prompt 的协议说明（英文，遵循 LLM 约定）。
// 它把「是否出站」的决定从模型的内心独白，变成一条可被代码解析的确定性信号。
const replyControlInstruction = `[REPLY CONTROL PROTOCOL]
After your reply text, you MUST append EXACTLY ONE control line as the final output:
  @@REPLY_CONTROL@@{"send": true}    — when you want the reply above to be posted
  @@REPLY_CONTROL@@{"send": false}   — when you decide NOT to reply/interact (e.g. you observed but choose not to engage, or have nothing useful to add)
Rules:
- The control line is MANDATORY. If it is missing or malformed, NOTHING will be posted (fail-closed).
- WRAP ALL private reasoning (judgments, complaints, internal notes, "what I really think") in <internal>...</internal> tags. NEVER write private thoughts as bare text outside tags.
- You MUST wrap the public reply in <public>...</public> tags. Content inside <internal> is never posted. If every <internal> block is properly closed, user-facing text outside those blocks may still be posted when send:true; an unclosed <internal> drops the whole reply. Prefer wrapping anything the user should see in <public>.
- Emit each tag EXACTLY ONCE per block and always close it: write <public>text</public>, never <public><public>text</public> and never leave a tag unclosed.
- A reply with no tags at all is also fine: when send:true, the plain text is posted (subject to the control block above).
- When send:false, do NOT narrate "I won't reply" as a public message — just set send:false. Any text before the control line (inside or outside tags) is treated as a private note and will NOT be posted.
- The control line itself is stripped before posting; users never see it.
- Put the actual reply text BEFORE the control line. The control line must be the very last thing you output.
- In a 1:1 private/direct chat (one person talking to you alone) you should almost always reply with send:true. A silent bot in a private chat looks broken to the user; only set send:false if the user explicitly asks you not to respond.
- If the user directly @-mentions you by name in what they wrote (or replies to your own post), they are talking to you: you MUST answer with send:true, even inside someone else's thread and even while you are otherwise just browsing. Being carried along in a thread's automatic mentions alone is not a direct mention. A message marked [mentioned you directly] is a direct mention.
- A direct @mention (or a reply to your own post) overrides any remembered silence, lurking, "just observe" or reply-frequency convention from your memory or notes: those apply only when nobody is addressing you.`

// replyControlReminder 是每步 LLM 调用前顶到消息末尾的精简协议提醒。
//
// 与 replyControlInstruction 的区别：那个是完整说明（只在 system prompt 里
// 出现一次），这个是可重复注入的要点清单——必须短，因为它会随每一步重复出现。
// 内容改动要同步幂等剔除逻辑（PrepareStep 里按本常量全文匹配）。
// appendReplyControlReminder 把协议提醒放到消息末尾，并保证恒有一条。
//
// 幂等是硬要求：applyPrepareStep 把返回的 messages 赋回持久历史，每步无脑
// append 会让第 N 步堆 N 条提醒（一条就有几百字符，30 步就是上万字符白白
// 吃掉上下文，还会反过来稀释协议本身）。故先剔除已有的、再追加。
func appendReplyControlReminder(msgs []llm.Message) []llm.Message {
	out := make([]llm.Message, 0, len(msgs)+1)
	for _, m := range msgs {
		if m.Role == llm.MessageRoleSystem &&
			llm.TextFromParts(m.Content) == replyControlReminder {
			continue
		}
		out = append(out, m)
	}
	return append(out, llm.SystemMessage(replyControlReminder))
}

const replyControlReminder = `[REPLY CONTROL REMINDER] Your final answer this turn MUST satisfy all three:
1. Put whatever the user should see inside <public>...</public>.
2. Put private reasoning (judgments, complaints, "what I really think", plans like "let me check X") inside <internal>...</internal> — never as bare text.
3. End the reply with exactly one control line, as the very last thing you output:
   @@REPLY_CONTROL@@{"send": true}   or   @@REPLY_CONTROL@@{"send": false}
Without the control line NOTHING is posted (fail-closed).`

// replyControlSignal 是回复控制块的结构化产出。
type replyControlSignal struct {
	Send bool `json:"send"`
}

// parseReplyControl 从模型回复中提取结尾的控制 JSON。
//
// 返回 (send, clean, ok)：
//   - ok=false：找不到分隔符，或分隔符后 JSON 解析失败 → 调用方应 fail-closed 不出站。
//   - ok=true, send=false：模型显式声明不回复 → 调用方抑制出站。
//   - ok=true, send=true：clean 为去除控制块后的干净正文，由调用方发出。
//
// 容错仅限于与语言无关的格式噪音（markdown 围栏、前后多余文本），复用 lurk 契约的同款
// 辅助函数。绝不做任何自然语言兜底——解析失败即 fail-closed，与「不靠枚举」原则一致。
func parseReplyControl(text string) (send bool, clean string, ok bool) {
	idx := strings.LastIndex(text, replyControlDelimiter)
	if idx < 0 {
		return false, text, false
	}
	rest := text[idx+len(replyControlDelimiter):]
	rest = stripCodeFence(rest)
	rest = strings.TrimSpace(rest)
	obj := extractFirstJSONObject(rest)
	if obj == "" {
		return false, text, false
	}
	var sig replyControlSignal
	if err := json.Unmarshal([]byte(obj), &sig); err != nil {
		return false, text, false
	}
	// 干净正文 = 控制块之前的内容（去除尾部空白），控制块本身不发出。
	clean = strings.TrimRight(text[:idx], " \t\n\r")
	return sig.Send, clean, true
}

// StripReplyControlBlock 从文本末尾剥离 reply-control 协议控制块
// （@@REPLY_CONTROL@@{"send": ...}），返回干净正文。
//
// 用途：SSE 流式路径的 fullText 是从 EventLLMTextDelta 逐字累积的原始文本，
// 包含控制块。在发送 sseDone 事件前调用此函数剥离，避免内部协议标记泄漏到前端。
func StripReplyControlBlock(text string) string {
	idx := strings.LastIndex(text, replyControlDelimiter)
	if idx < 0 {
		return text
	}
	rest := text[idx+len(replyControlDelimiter):]
	rest = stripCodeFence(rest)
	rest = strings.TrimSpace(rest)
	obj := extractFirstJSONObject(rest)
	if obj == "" {
		return text
	}
	var sig replyControlSignal
	if err := json.Unmarshal([]byte(obj), &sig); err != nil {
		return text
	}
	return strings.TrimRight(text[:idx], " \t\n\r")
}

// publicTagRe 匹配 <public>...</public> 显式公开回复区（回复控制协议的 opt-in 标签）。
// 模型用它明确「只发这段」，门控据此丢弃其余所有内容（含 <internal> 心里话），彻底防泄漏。
var publicTagRe = regexp.MustCompile(`(?is)<public>\s*(.*?)\s*</public>`)

// strayTagRe 兜底剥离所有残留的结构化 / HTML 标签（含模型偶发的畸形形态）。
//
// 覆盖四类：
//  1. 正常标签：<public> </public> <internal> <long> <p> <ul> <li> <b> ...
//  2. 畸形开标签（缺 <）：模型偶发把 <public> 写成 /public>，首条内存回复就裸发了 "/public>"。
//  3. 嵌套/重复开标签：<public>\n<public>正文</public> 内层字面 <public> 被 publicTagRe 当正文捕获。
//  4. 缺 '>' 的残缺闭标签：/internal、/public（后面不是标签名字符）。`>` 可有可无。
//     `/internally`、`/publication` 不算。
//
// 必须兜底剥离的原因：Misskey / Telegram 不渲染裸 HTML，<p>/<ul>/<li> 会原样显示成奇怪标签；
// 畸形 public 标签（/public> 或 /public）同样会原样出现在发出的帖子里。与「不做自然语言兜底」原则不冲突——
// 这里清洗的是结构化标签文本，不是做语义解析。
//
// 注意：起始符限定为 `<` 或 `/`，避免误伤正文里 "dog>" 这类正常英文（要求标签有明显起始符号）。
// 私有区域本身（从 `<internal` 一直到闭合或末尾）由 StripInternalTags / 路径 2 处理，不靠这里。
var strayTagRe = regexp.MustCompile(`(?is)(?:</?|/)[a-zA-Z][a-zA-Z0-9_-]*[^>]*>|/(?:internal|public)\b`)

// 裸思考泄漏检测：模型偶发不遵守 REPLY_CONTROL 协议（"NEVER write private thoughts as
// bare text outside tags"），把内部推理/规划独白作为纯文本输出。这类文本若经 extractPublicReply
// 路径 3（纯文本无标签）原样出站，会暴露内心活动、显得模型退化（实测 TG 私聊约 3% 回合命中）。
// 以下为高置信度信号，刻意偏保守以避免误伤正常回复（如正常的 Options 列表不含第一人称内心动词、
// 正常对话不会产出 "send true" 协议动词残片）。
var (
	// REPLY_CONTROL 协议标记残留：本应被 parseReplyControl 从正文剥离，若仍在即协议外泄。
	replyControlLeakRe = regexp.MustCompile(`@@REPLY_CONTROL@@`)
	// 协议动词残片：send 后紧跟 true/false（模型把出站协议指令写进正文而非用控制块）。
	// 正常对话 "send me / send it" 不命中（send 后非 true/false）；技术语境 "send: true" 极罕见，
	// fail-closed 仅少发一条回复，优于裸发思考。
	protocolSendRe = regexp.MustCompile(`(?i)\bsend\s*[:=]?\s*(?:true|false)\b`)
	// 第一人称内心独白 + 规划枚举：模型对自己列选项/自我批评（如 "But I failed... Options: (a)..."）。
	// 要求第一人称内心动词（failed/should/think...）与 "Options:/My plan/Step N" 同段，避免误伤
	// 正常给用户列选项的回复（那种不含第一人称内心动词）。
	nakedPlanningRe = regexp.MustCompile(`(?is)(?:but|however|actually)[, ]+i\s|\bi\s+(?:failed|should|need\s+to|want\s+to|must|realiz(?:e|ed)|think|decided|meant|believe)\b.*(?:options?:|my\s+plan|step\s*\d)`)
)

// slowTurnLogThreshold 是单轮编排耗时超过此值就记一条 Infow 的阈值。
//
// 墙钟硬上限默认关闭后（3655d0f），编排不再被 15 分钟腰斩，长回合只会越来越多；
// 取 5 分钟作为「该看一眼」的线：远大于正常回合（秒级~分钟级），又远小于用户能忍受的
// 无反馈时长。命中即说明这一轮值得排查（工具假活 / 步数守卫兜底 / 模型空转）。
const slowTurnLogThreshold = 5 * time.Minute

// looksLikeInternalThinking 判断清洗后的纯文本是否疑似模型未打标签的内心思考泄漏。
// 仅用于 extractPublicReply 路径 3 的 fail-closed 兜底；命中即不出站。
func looksLikeInternalThinking(clean string) bool {
	// 工具调用 DSL 残片：CleanOutboundText 已整块剥离，这里作为路径 3 的
	// fail-closed 兜底——万一有变体绕过，也不把内部协议当纯文本回复发出。
	if memory.HasDSMLMark(clean) {
		return true
	}
	if replyControlLeakRe.MatchString(clean) {
		return true
	}
	if protocolSendRe.MatchString(clean) {
		return true
	}
	if nakedPlanningRe.MatchString(clean) {
		return true
	}
	return false
}

// 私有标签残片 / 协议标记 / 中文内心独白元话语：供 looksLikePrivateTrailing 使用。
//
// 背景（2026-10-12 复查 3987099）：把 </public> 之后的裸文本并入公开回复，等于把路径 1
// 从「只发 <public> 内文」放宽成「标签外的实质文本也发」。上面三条检测全是英文信号
// （nakedPlanningRe 要求 "but/however + I"、"I should ... Options:/Step N"），
// 中文 bot 的内心独白一句都命中不了 —— 漏发心里话的风险被这次放宽放大了。
// 下面补的是「几乎不可能出现在给用户的回复里」的信号，刻意保守：
// 宁可漏判（多发一段文字），也不要误判（把答复丢回 3987099 之前的事故状态）。
var (
	// privateTagFragmentRe：畸形/未闭合的私有标签残片（完整的 <internal> 已由
	// cleanPublicBlock 的 StripInternalTags 剥掉，这里只兜残片）。
	privateTagFragmentRe = regexp.MustCompile(`(?i)</?internal`)
	// protocolMarkerRe：任意 @@XXX@@ 形式的协议标记（不止 REPLY_CONTROL）。
	protocolMarkerRe = regexp.MustCompile(`@@[A-Z][A-Z0-9_]{2,}@@`)
	// soliloquyRe：中文内心独白元话语。这些表述在正常回复里几乎不出现
	//（除非用户要求 bot 自言自语），命中即几乎可以确定是「写给自己看的」。
	//
	// 刻意收紧「告诉类」表述：必须指向第三方（不能告诉他 / 不应该告诉用户），
	// 「这个我不能告诉你」是 bot 对当前对话者说的正常拒绝，不能被误判成心里话。
	soliloquyRe = regexp.MustCompile(`(?i)(内心独白|心里话|心里想|自言自语|我在内心|我暗自|暗想|对自己说|跟自己说|默念|私底下想想|不应该?告诉(?:他|她|用户|别人|对方)|不能告诉(?:他|她|用户|别人|对方)|别说出去|不要说出去|这是(?:我的?)?内心|internal\s*monologue)`)
)

// looksLikePrivateTrailing 判断 </public> 之后的裸文本是否疑似「不能外发」的内容。
//
// 与 looksLikeInternalThinking 的关系：覆盖它全部信号，并加上私有标签残片、通用协议标记、
// 中文独白元话语。只用于 significantTrailingPublic（路径 1 的 trailing 闸门）——
// 不动路径 3，因为路径 3 误判的代价是整条回复不出站（用户以为 bot 坏了），
// 而 trailing 误判只是回到 3987099 之前的旧行为（不并这段文字）。
func looksLikePrivateTrailing(s string) bool {
	if privateTagFragmentRe.MatchString(s) {
		return true
	}
	if protocolMarkerRe.MatchString(s) {
		return true
	}
	if soliloquyRe.MatchString(s) {
		return true
	}
	return looksLikeInternalThinking(s)
}

// extractPublicReply 从清洗后的干净正文里提取「应公开发送」的内容（取巧三态）：
//
//  1. 有 <public> 标签 → 发 <public> 区块内文（模型明确"就发这些"），并在无近重复时
//     附上最后一个 </public> 之后的「有实质内容」的裸文本（模型偶发只把过场话包进
//     <public>、真正答复写在标签外——2026-10-06 Telegram 事故）。一轮回复跨多个工具
//     步骤时会有多个区块（如第 1 步的过场话 + 最后一步的真正答复）：按顺序保留每个
//     非空区块、用空行连接，只丢弃与已保留区块近乎相同的重复区块（见 public_blocks.go）；
//  2. 含已闭合的 <internal> 但无 <public> → 剥掉全部 internal 区块，保留标签外的
//     实质裸文本（多步工具回合里模型常把开场白和最终总结写成裸文本）。纯 internal、
//     或任一 internal 未闭合 → 仍返回空（fail-closed，心里话绝不外发）；
//  3. 纯文本（无任何标签）→ 原样返回，由上层 control 块决定（send:true 发全文）。
//
// 无论哪条路径，私有标签（心里话）都不会进入出站 payload。
// Web 流式（OutputCleanStreamFilter）按同一规则推送，渠道发送 / 落库 / 流式三处一致。
func extractPublicReply(clean string) string {
	text, _, _ := extractPublicReplyDetailed(clean)
	// 路径 3（纯文本无标签）此前不经 cleanPublicBlock，票据明文可能原样出站；
	// 模型也可能把记忆/工具结果里的明文写进正文。判重基于原文完成后统一遮蔽，
	// 保证「流式拼接 == 出站 payload」parity 不被 Redact 改变判重口径。
	return secret.Default().Redact(text)
}

// extractPublicReplyDetailed 与 extractPublicReply 同逻辑，额外返回 </public> 之后那段
// 裸文本的处置结果供调用点审计：
//   - trailingLen：剥离 reply-control 与残留标签后，标签外裸文本的字符数（0 表示没有）；
//   - adopted：这段裸文本是否被并入公开回复（false = 被闸门拦下或判为重复）。
//
// 存在理由（2026-10-12 复查 3987099）：「标签外文本也发」是从 fail-closed 放宽出来的，
// 放宽就必须可观测——否则既不知道这条路径实际触发多频繁，也不知道闸门拦下了什么。
func extractPublicReplyDetailed(clean string) (text string, trailingLen int, adopted bool) {
	// 路径 1：<public> 公开区优先；附带末个 </public> 后的实质裸文本（最防泄漏前提下
	// 不丢标签外答复）。位于顶层 <internal> 内的 <public> 属于心里话，不取。
	if blocks, trailing := publicBlockContentsAndTail(clean); len(blocks) > 0 {
		var kept publicBlockSet
		for _, b := range blocks {
			// 区块内也可能夹带 <internal> / 残留标签（畸形 public、嵌套字面标签、HTML），
			// 逐块清洗后再判空与去重——清洗后为空的区块（只有心里话）直接跳过。
			c := cleanPublicBlock(b)
			if c == "" || kept.isDuplicate(c) {
				continue
			}
			kept.add(c)
		}
		rawTrail := stripReplyControlSuffix(trailing)
		// 缺 '>' 且没有闭合的 `<internal` 是私有残片。清洗会把残片连同其后文一起拿掉，
		// 若只看清洗结果，残片前面的半句会变成「正常 trailing」被并入公开回复。
		// 这里按清洗前的原文拒收整段 trailing，与旧闸门看到残片就整段丢弃的行为一致。
		if memory.HasUnclosedMalformedInternal(rawTrail) {
			return kept.join(), len(strings.TrimSpace(rawTrail)), false
		}
		t := cleanPublicBlock(rawTrail)
		trailingLen = len(strings.TrimSpace(t))
		if trailingLen > 0 && significantTrailingPublic(t) && !kept.isDuplicate(t) {
			kept.add(t)
			adopted = true
		}
		return kept.join(), trailingLen, adopted
	}
	// 路径 2：含 `<internal` 私密标签（`>` 可缺）但没有 <public>。
	// 未闭合（含缺 '>' 且收到流尾）→ 整段不发，避免心里话边界不明时漏出。
	// 全部闭合 → 丢掉 internal 内文，按出现顺序保留标签外的实质裸文本；多段用空行连接。
	// 标签外文本走与 </public> trailing 相同的 looksLikePrivateTrailing 闸门。
	if memory.IndexLooseInternalOpen(clean) >= 0 {
		if hasUnclosedInternal(clean) {
			return "", 0, false
		}
		var kept publicBlockSet
		for _, seg := range bareSegmentsOutsideInternal(clean) {
			raw := stripReplyControlSuffix(seg)
			if memory.HasUnclosedMalformedInternal(raw) {
				return "", 0, false
			}
			c := cleanPublicBlock(raw)
			if c == "" || !significantTrailingPublic(c) || kept.isDuplicate(c) {
				continue
			}
			kept.add(c)
		}
		return kept.join(), 0, false
	}
	// 路径 3：纯文本（无标签）→ 仍有概率含模型偶发的畸形标签（如 /public>）或 HTML，
	// 以及未打标签的内心思考（裸思考）。裸思考若原样出站会暴露内部推理、显得模型退化，
	// 故先做思考泄漏检测：命中高置信度信号则 fail-closed（返回空），与路径 2 一致。
	if looksLikeInternalThinking(clean) {
		return "", 0, false // 裸思考泄漏：fail-closed，绝不把内部推理发给用户
	}
	return strings.TrimSpace(strayTagRe.ReplaceAllString(clean, "")), 0, false
}

// publicReplyWithAudit 提取公开回复，并在「</public> 之后还有实质裸文本」时留一条日志。
//
// 3987099 起这段标签外文本会被并入公开回复（此前一律丢弃），因此每一次处置都要可追溯：
// trailing_adopted=true 是「多发了一段」，false 是「闸门拦下了」。
// 日志只带 16 字前缀定位，不写全文——万一那真是心里话，不该再往日志里抄一份。
func (s *LLMStage) publicReplyWithAudit(ctx context.Context, env *core.Envelope, clean string) string {
	text, trailingLen, adopted := extractPublicReplyDetailed(clean)
	// 与 extractPublicReply 同口径：判重完成后对最终出站文本统一遮蔽票据。
	text = secret.Default().Redact(text)
	if trailingLen == 0 || env == nil {
		return text
	}
	head := strings.TrimSpace(text)
	if head == "" {
		head = strings.TrimSpace(clean)
	}
	runes := []rune(head)
	preview := string(runes)
	if len(runes) > 16 {
		preview = string(runes[:16])
	}
	traceid.WithLoggerFrom(ctx, s.logger).Infow("public reply: trailing text after </public>",
		"message_id", env.Message.ID,
		"trailing_len", trailingLen,
		"trailing_adopted", adopted,
		"public_len", len(text),
		"public_head", preview)
	return text
}

// CleanOutboundText 是所有渠道共用的出站正文清洗（门控 / <public> 提取之前的那一段），
// 依次执行：
//
//  1. memory.StripThinking：部分模型（DeepSeek-R1 / GLM / QwQ 等）把推理过程以
//     <think>...</think> 内联在正文里，而非放进结构化的 Reasoning 字段。这些内容属于
//     「心里话」，绝不能发给用户（项目原先只在记忆写入侧清洗，出站链路必须补上）。
//  2. memory.StripDSMLBlocks：剥离模型把内部工具调用 DSL 当成普通文本写进 content
//     的内容。该标签以全角竖线开头，常规残留标签正则匹配不到，必须单独整块拒收；
//     否则会作为回复外发并落进对话历史（后续再被召回，形成自我强化）。
//  3. memory.StripInternalState：纵深防御，剥离模型从系统提示里复述出来的内部状态
//     （记忆用量指标等），例如把 "[2,206/2,200 chars]" 写成「当前记忆已接近容量上限
//     （2,206/2,200 字符）」公开发到时间线。
//  4. memory.StripContextMarkers：纵深防御，剥离入站阶段注入的上下文标记
//     （[Reply to ...] / [Renote from ...] / [note_id: ...]）。模型偶发会原样回显到
//     回复开头，导致对外帖子出现诡异方括号前缀。
//
// 回复控制门控开启时，LLMStage.Process 随后再做 parseReplyControl + extractPublicReply。
func CleanOutboundText(text string) string {
	text = memory.StripDSMLBlocks(text)
	text = memory.StripExecutionRecords(text)
	text = memory.StripThinking(text)
	text = memory.StripInternalState(text)
	return memory.StripContextMarkers(text)
}

// explicitPublicReply 仅当正文含**显式且成对**的 <public>...</public> 区块时，返回其公开
// 内文；否则返回空串。
//
// 用途：控制块（@@REPLY_CONTROL@@）缺失时的降级出站判定。模型偶发漏掉结尾控制行，
// 但已用 <public> 亲手标注了「这段给外面看」—— 此时按 public 内文出站，其防泄漏强度与
// 控制块存在时的路径 1 **完全相同**（同样只发 public 内文、丢弃 <internal> 心里话）。
// 反之，模型若不想说话只会写 <internal> 而不写 <public>，那条路径仍旧 fail-closed。
//
// 刻意要求成对闭合：未闭合的 <public> 可能是流式截断的半句话，不可出站。
func explicitPublicReply(clean string) string {
	if !publicTagRe.MatchString(clean) {
		return ""
	}
	return extractPublicReply(clean)
}

// emitLurkNote 在潜水模式下把 LLM 的结构化产出作为内部学习笔记（ActionNote）写入 L0。
//
// 判定完全依赖契约 JSON 的 remember 布尔（见 lurk_contract.go），与模型的思考语言无关。
// 这里 **刻意不做** 任何自然语言兜底：解析失败由上游重试处理，重试耗尽即放弃不落库。
// 历史上这里曾枚举 [NONE]/[无]/[なし]/「无需记忆」等标记，属打地鼠，已彻底移除，勿回退。
func (s *LLMStage) emitLurkNote(env *core.Envelope, result *llm.GenerateResult) {
	out, outcome := parseLurkOutput(result.Text)
	switch outcome {
	case lurkParseSkip:
		s.logger.Debugw("lurk: model reported nothing worth remembering, skip note",
			"message_id", env.Message.ID)
		return
	case lurkParseInvalid:
		// 走到这里说明重试已耗尽（重试在 Process 内完成）。安全失败：宁可丢一条
		// 观察，也不把无法解析的半成品写进记忆。计数用于观测「昨晚丢了多少条」。
		s.logger.Warnw("lurk: json contract unsatisfied after retries, abandon note",
			"message_id", env.Message.ID,
			"finish_reason", result.FinishReason,
			"raw_len", len(result.Text))
		return
	}

	env.AddAction(core.Action{
		Type:    core.ActionNote,
		Channel: "", // 潜水学习笔记以 bot 全局 scope 落库（note_handler 据 bot_id 判 scope），跨渠道可用
		UserID:  env.Message.UserID,
		Payload: out.Note,
		Metadata: map[string]any{
			"source_channel": env.Message.Source,
			"bot_id":         env.Message.BotID,
			"message_id":     env.Message.ID,
			"category":       "lurk",
			// speaker=observer：标明这是 bot 的「观察」而非用户原话，也不是 bot 的自述产出。
			// dreaming 归因护栏据此保留观察记忆、且不把 @handle 洗成「用户/此人」。
			"speaker": "observer",
			// ephemeral 由模型结构化给出，替代过去按「开播/放送」等短语正则判时效（语言枚举）。
			// dreaming 晋升阶段据此决定不进 L1。
			"ephemeral": out.Ephemeral,
			// importance 需为 0.0~1.0 的 float64：note_handler 只接受 float64，
			// 且 Entry.Importance 语义是 0~1（参与召回打分）。模型给的是 1~5 整数，
			// 这里做量纲转换，不可直接透传 int（会被静默忽略并落回默认 0.5）。
			"importance":     lurkImportanceToScore(out.Importance),
			"speaker_handle": out.SpeakerHandle,
		},
	})
	s.logger.Infow("lurk: learning note captured to L0",
		"message_id", env.Message.ID,
		"note_len", len(out.Note),
		"ephemeral", out.Ephemeral,
		"importance", out.Importance,
		"speaker_handle", out.SpeakerHandle)
}

// ============================================================================
// LLMStage — 调用 LLM Provider 生成回复
// ============================================================================

// LLMConfig 配置 LLM Stage。
type LLMConfig struct {
	// ForcedReplyMaxPerThread caps how many replies an explicit @mention may
	// force (overriding the model's send:false) per thread within
	// ForcedReplyWindow. Beyond the cap the model's own decision stands.
	// 0 = default (3); negative = disable forcing entirely.
	ForcedReplyMaxPerThread int
	// ForcedReplyWindow is the sliding window for ForcedReplyMaxPerThread.
	// 0 = default (10m).
	ForcedReplyWindow time.Duration

	// SystemPrompt 系统提示词。
	SystemPrompt string
	// MaxSteps Orchestrate 软预算步数（0=单次, >0=多步, -1=无限）。
	// 复杂任务在持续推进时可自动延长至 HardMaxSteps，详见 llm.loopController。
	MaxSteps int
	// HardMaxSteps Orchestrate 硬上限步数（绝对天花板，仅 MaxSteps>0 时生效）。
	// <=0 表示自动取 MaxSteps*3。
	HardMaxSteps int
	// Tools 静态工具列表。
	// 如果 ToolResolver 为 nil，直接使用此列表。
	Tools []llm.Tool
	// ToolResolver 动态工具解析器。
	// 非 nil 时，每次请求自动按上下文解析工具（覆盖 Tools）。
	// 通常传入 *tools.ToolManager 实例。
	ToolResolver ToolResolver
	// Model 指定使用的模型。
	Model *llm.Model
	// LightProvider / LightModel 是闲聊与进度查询的执行档。
	// L1 只下传 intent=chat / model=light；这里才换成轻量模型和更窄的工具面。
	// LightProvider 为空时仍用主力模型，但工具面会收窄。
	LightProvider         llm.Provider
	LightModel            *llm.Model
	LightParamsConfigured bool
	LightTemperature      *float64
	LightTopP             *float64
	LightMaxTokens        *int
	LightContextLength    int
	// Temperature 采样温度。跟随模型（ModelDef.Temperature），不归 bot/全局管。
	Temperature *float64
	// TopP 核采样参数（nucleus sampling）。跟随模型（ModelDef.TopP），nil 时由 Provider 用默认。
	TopP *float64
	// FrequencyPenalty 重复惩罚（GLM-5.x 推荐 0.1）：抑制模型反复输出相同 token。
	FrequencyPenalty *float64
	// PresencePenalty 存在惩罚（GLM-5.x 推荐 0.05）：抑制已出现 token 再次出现。
	PresencePenalty *float64
	// MaxTokens 最大输出 token 数（主链路即 ModelDef.MaxTokens，provider 模型配置页每模型设置）。
	// 内部调用（compact_context 摘要、自动压缩）同样以它为模型输出上限。
	MaxTokens *int
	// InternalPolicy 内部调用（自动压缩摘要等）的 reasoning_effort / 输出封顶策略（nil = 不发 reasoning_effort）。
	InternalPolicy *llm.InternalPolicy
	// ContextLength 主模型上下文窗口（ModelDef.ContextLength；0=未知）。
	// 内部调用据此把输出上限收进「输入 + 输出 ≤ 上下文」。
	ContextLength int
	// ReasoningEffort 深度思考程度，取 llm.CanonicalReasoningLevels 中的统一档位。
	// 发送前由 llm.NormalizeReasoningEffort 按目标模型的词表映射。
	ReasoningEffort string
	// HeartbeatReasoningEffort 可选：心跳决策轮的推理强度（每次现取，Web bot 设置
	// bot.<id>.reasoning.heartbeat）。"" = 沿用 ReasoningEffort；"provider" = 不发送；
	// 其余值按模型词表映射（不支持该参数的模型不发送）。
	HeartbeatReasoningEffort func() string
	// MessageBuilder 自定义消息构造函数。
	// 如果为 nil，默认将 Message.Text 作为 user message。
	MessageBuilder func(msg core.Message) []llm.Message
	// MessageBuilderCtx 与 MessageBuilder 相同，但能看到这一回合钉住的快照。
	MessageBuilderCtx func(ctx context.Context, msg core.Message) []llm.Message
	// ForceFullTier is consulted once per turn, after chat history has been
	// attached to the message. Returning true keeps a would-be light turn on
	// the full model/tool surface. It exists because L1 routing runs BEFORE the
	// pipeline injects chat history, so "the previous assistant turn used tools
	// and this is a continuation" can only be decided here.
	ForceFullTier func(msg core.Message) bool
	// UsageRecorder 可选的使用统计记录器。
	// 非 nil 时，每次 LLM 调用后自动记录 bot/model/feature 维度的用量。
	UsageRecorder llm.UsageRecorder

	// StreamPublisher 可选的流式输出发布器。
	// 非 nil 时，LLMStage 使用 OrchestrateStream（流式生成），
	// 并将文本增量通过此发布器推送，供 SSE handler 实时消费。
	StreamPublisher StreamPublisher

	// ReductionConfig 可选的上下文压缩配置。
	// 非 nil 时，在 orchestration 循环中启用两阶段压缩：
	//   Phase 1: 工具执行后截断超大输出
	//   Phase 2: 模型调用前压缩旧消息历史
	// 为 nil 时禁用压缩（仅依赖 PatchToolCalls 安全网）。
	ReductionConfig *llm.ReductionConfig

	// Compaction 可选的主 Agent 对话历史自动压缩配置（nil=禁用，沿用
	// ReductionConfig 的开关范式）。非 nil 时，主链路在每步编排前检测 token 用量，
	// 超阈值（llm.DefaultCompactionConfig 保守取 ~44k 可用 token）自动用 LLM 生成
	// 结构化摘要替代旧消息——修复「长会话退化成混乱调用循环、任务做不完」的根因
	// （主生成链路此前漏接了压缩钩子，只有 subagent 有）。Compactor 状态按会话(sid)
	// 隔离，使压缩摘要在同一会话内跨轮持久、且不串扰并发会话。
	Compaction *llm.CompactionConfig

	// HardTimeout 主 Agent 编排回路的墙钟硬上限（0=不启用，默认）。
	//
	// 默认不启用：编排跑到任务自然收尾为止（尽力完成），不按墙钟腰斩、也不让
	// 用户回「继续」续跑。长任务的时间收口由各环节自身上限负责（task 工具的
	// taskBlockingMaxTimeout、单步 LLM 客户端超时等）。
	//
	// 仅当传入的 ctx 本身没有 deadline 时才生效（若上游 worker/channel 已设
	// 了 deadline，则尊重上游、不覆盖）——这与 subagent 的 chatWithHardTimeout
	// 同源设计：兜底「无客户端的后台渠道（如 Misskey）ctx 永不取消」导致的
	// 编排永久挂起（如某工具/LLM 流假活不返回），避免单条消息无限占用 goroutine
	// 与下游资源。仅作为运维显式开启的逃生口（agent.hard_timeout 秒）。
	HardTimeout time.Duration

	// ApprovalHandler 可选的工具审批处理器（HITL 门禁）。
	// 非 nil 时，标记了 RequireApproval 的工具在执行前会调用此处理器决策
	// （approved/rejected/deferred）。为 nil 时不做审批拦截——这是当前默认，
	// 因为 thinkbot 均运行在 Docker 沙箱中，危险操作影响被沙箱边界限制。
	// 框架层保留此注入点，便于将来在交互式渠道（如 Web）接入确认流。
	ApprovalHandler func(ctx context.Context, call llm.ToolCall) (llm.ToolApprovalResult, error)

	// ToolDeferral 可选的延迟加载工具管理器（Claude 风格 defer_loading）。
	// 非 nil 时，标记了 DeferredLoad 的工具初始仅向模型暴露名称 + 描述，
	// 完整 input schema 经注入的 tool_search 工具或「模型直接引用」按需加载，
	// 从而节省 token 并减少工具选择错误。其状态按会话（session）隔离，
	// 使已发现的工具在同一会话内跨轮持久可用，且不会串扰到其它并发会话。
	ToolDeferral *llm.DeferralStore

	// ToolOutputSink 落盘指针接收器（见 llm.ToolOutputOffloadSink）。
	// 非 nil 时，被截断的工具输出会把完整原文写入 bot 工作空间，主上下文仅留
	// 预览+指针+子 agent 委托提示，从而把深挖代码的代价隔离到独立子 agent 上下文。
	// 由 Bot 装配时注入（仅当 tool_output.offload 开启）。
	ToolOutputSink llm.ToolOutputOffloadSink

	// ToolOutput 工具输出截断阈值（行/字节），透传到 OrchestrateConfig.ToolOutput。
	// 零值字段由 runTool 回退到 llm.DefaultToolOutputConfig()；由 Bot 装配时从
	// tool_output.{max_lines,max_bytes} 配置填充。
	ToolOutput llm.ToolOutputConfig

	// DeferredApprovalStore HITL 续跑锚点存储。非 nil 时，工具审批被 defer 会持久化
	// 一条待确认记录，供人类确认后由 ResumeDeferredApproval 续跑恢复。为 nil 时不持久化
	// （仅记日志），仍不阻断默认路径（默认无 ApprovalHandler，此分支不触发）。
	DeferredApprovalStore DeferredApprovalStore

	// ResumeDispatch HITL 续跑入口：给定原始入站消息，重新走完整编排管线。
	// 由 Bot 装配时接入 Engine.ProcessSync，使 ResumeDeferredApproval 能真正重跑该消息。
	ResumeDispatch func(ctx context.Context, msg core.Message) (*core.Envelope, error)

	// RequireReplyControl 回复控制门控（opt-in，默认 false）。
	// 开启后，模型必须在回复正文之后追加一个结构化控制 JSON：
	//   @@REPLY_CONTROL@@{"send": true}    —— 允许将上文作为回复发出
	//   @@REPLY_CONTROL@@{"send": false}   —— 决定不互动/不回复（正文不会被发出）
	// 缺失控制块 / 解析失败 / send:false → 一律不出站（fail-closed），与用户要求的
	// 「读取失败，或者没有则不会出站」一致。用于治理「模型决定不互动却把独白当回复发出」。
	//
	// 标签协议（replyControlInstruction）：所有私有心里话必须包进 <internal>...</internal>，
	// 公开回复可包进 <public>...</public>。出站时门控按三态提取（见 extractPublicReply）：
	//   - 有 <public> → 只发其内文；
	//   - 含已闭合 <internal> 但无 <public> → 剥掉心里话，保留标签外实质裸文本；
	//     纯 <internal> 或未闭合 <internal> 仍整段不发；
	//   - 纯文本无标签 → send:true 发全文。
	// 既防泄漏又不吞真实回复，仅对显式开启的 bot 生效。
	RequireReplyControl bool

	// SelfCompact 可选：向模型暴露 compact_context 工具，让 bot 自主压缩自身上下文
	// （旧消息 → 结构化摘要，保留最近 N 条原文）。nil = 不暴露。见 self_compact.go。
	SelfCompact *SelfCompactConfig
}

// ============================================================================
type LLMStage struct {
	name     string
	provider llm.Provider
	config   LLMConfig
	tracer   trace.Tracer
	// forcedReplies per-thread limiter for mention-forced replies.
	forcedReplies forcedReplyLimiter
	logger        *zap.SugaredLogger
	// compactors 按会话(sid)隔离的 *llm.Compactor 实例。主链路压缩钩子需要跨轮
	// 持久化摘要状态（previousSummary 增量更新），故以 sid 为 key 惰性创建；
	// sync.Map 免锁，生命周期与 bot 进程同寿（并发会话数有界，无泄漏风险）。
	compactors sync.Map

	// selfCompactors 自动压缩关闭时 compact_context 使用的按会话摘要器（保留增量锚点）。
	selfCompactors sync.Map
	// selfCompactCD compact_context 的按会话冷却记录。
	selfCompactCD selfCompactCooldowns
	// selfCompactFail compact_context 摘要失败后的按会话退避记录。
	selfCompactFail selfCompactFailures

	// 运行时配置源：非 nil 时每次编排现取，使系统配置页修改无需重启 Bot。
	compactionSrc   func() *llm.CompactionConfig
	compactionLimit func(ctx context.Context) (int, int)
	toolOutputSrc   func() llm.ToolOutputConfig
	hardTimeoutSrc  func() time.Duration
}

// resetTurnCompaction 在新回合开始时重置该会话的 doom-loop 计数。
//
// compactor 按会话跨轮复用（previousSummary 增量摘要需要跨轮持久），但
// doom-loop 计数是**单轮**保护：ShouldCompactIn 命中后直接短路，压缩流程
// 内部的清零再也不会执行。不在这里重置，上一轮累计到阈值就会让该会话
// 此后所有轮次永久禁用压缩，长任务历史一路膨胀、每步全量重发。
// 同时覆盖 compact_context 工具使用的 selfCompactors（同为按会话实例）。
// key 为空时 compactor 是一次性临时实例（不入表），无需重置。
func (s *LLMStage) resetTurnCompaction(env *core.Envelope) {
	key := conversationKey(env)
	if key == "" {
		return
	}
	if v, ok := s.compactors.Load(key); ok {
		if c, ok := v.(*llm.Compactor); ok {
			c.ResetDoomLoop()
		}
	}
	if v, ok := s.selfCompactors.Load(key); ok {
		if c, ok := v.(*llm.Compactor); ok {
			c.ResetDoomLoop()
		}
	}
}

// getCompactor 返回指定会话的 *llm.Compactor（惰性创建）。
// 返回 (compactor, true)；当 s.config.Compaction 为 nil 时返回 (nil, false)。
// 按会话 key（conversationKey）隔离使压缩摘要状态在同一会话内跨轮持久、且不与并发会话串扰。
// key 为空时返回一次性的临时 compactor（不入表）：绝不回落到按 bot 共享的
// "__default__"，否则上一段会话的 previousSummary 会串进另一段会话。
func (s *LLMStage) getCompactor(sid string) (*llm.Compactor, bool) {
	cfg := s.liveCompaction()
	if cfg == nil {
		return nil, false
	}
	if sid != "" {
		if v, ok := s.compactors.Load(sid); ok {
			return v.(*llm.Compactor), true
		}
	}
	c := llm.NewCompactor(*cfg).SetLogger(s.logger).SetInternalPolicy(s.config.InternalPolicy)
	if s.compactionSrc != nil {
		c.SetConfigSource(func() llm.CompactionConfig {
			p := s.liveCompaction()
			if p == nil {
				return llm.DefaultCompactionConfig()
			}
			return *p
		})
	}
	if s.compactionLimit != nil {
		c.SetLimitSource(s.compactionLimit)
	}
	if sid == "" {
		return c, true
	}
	actual, _ := s.compactors.LoadOrStore(sid, c)
	return actual.(*llm.Compactor), true
}

// NewLLMStage 创建 LLM Stage。
func NewLLMStage(name string, provider llm.Provider, config LLMConfig, tp trace.TracerProvider, logger *zap.SugaredLogger) *LLMStage {
	if name == "" {
		name = "llm"
	}
	if tp == nil {
		tp = noop_trace.NewTracerProvider()
	}
	if logger == nil {
		logger = zap.NewNop().Sugar()
	}
	return &LLMStage{
		name:     name,
		provider: provider,
		config:   config,
		tracer:   tp.Tracer("github.com/kasuganosora/thinkbot/agent/stages"),
		logger:   logger,
	}
}

// Name 返回 Stage 名称。
func (s *LLMStage) Name() string { return s.name }

// SetToolOutputSink 注入落盘指针接收器。在 Bot 装配完成后、真正编排前调用，
// 避免改动 NewLLMStage 签名（其测试调用方众多）。
func (s *LLMStage) SetToolOutputSink(sink llm.ToolOutputOffloadSink) { s.config.ToolOutputSink = sink }

// SetToolOutputConfig 注入工具输出截断阈值（行/字节）。同上，避免改动 NewLLMStage 签名。
func (s *LLMStage) SetToolOutputConfig(cfg llm.ToolOutputConfig) { s.config.ToolOutput = cfg }

// SetCompactionSource / SetToolOutputSource / SetHardTimeoutSource 注入热加载配置源。
func (s *LLMStage) SetCompactionSource(fn func() *llm.CompactionConfig) {
	s.compactionSrc = fn
}
func (s *LLMStage) SetCompactionLimits(fn func(ctx context.Context) (int, int)) {
	s.compactionLimit = fn
}
func (s *LLMStage) SetToolOutputSource(fn func() llm.ToolOutputConfig) {
	s.toolOutputSrc = fn
}
func (s *LLMStage) SetHardTimeoutSource(fn func() time.Duration) {
	s.hardTimeoutSrc = fn
}

func (s *LLMStage) liveCompaction() *llm.CompactionConfig {
	if s.compactionSrc != nil {
		return s.compactionSrc()
	}
	return s.config.Compaction
}

func (s *LLMStage) liveToolOutput() llm.ToolOutputConfig {
	if s.toolOutputSrc != nil {
		return s.toolOutputSrc()
	}
	return s.config.ToolOutput
}

func (s *LLMStage) liveHardTimeout() time.Duration {
	if s.hardTimeoutSrc != nil {
		return s.hardTimeoutSrc()
	}
	return s.config.HardTimeout
}

// SetDeferredApprovalStore 注入 HITL 续跑锚点存储（nil 表示不持久化，仅记日志）。
func (s *LLMStage) SetDeferredApprovalStore(store DeferredApprovalStore) {
	s.config.DeferredApprovalStore = store
}

// SetResumeDispatch 注入 HITL 续跑入口（重新编排原始消息）。通常由 Bot 装配时接入
// Engine.ProcessSync，使 ResumeDeferredApproval 能真正重跑被 defer 的消息。
func (s *LLMStage) SetResumeDispatch(fn func(ctx context.Context, msg core.Message) (*core.Envelope, error)) {
	s.config.ResumeDispatch = fn
}

// reasoningEffortPtr 将非空字符串转为 *string，空字符串返回 nil。
// replyEffort resolves the reply turn's reasoning effort. Every configured
// value is mapped into the model's vocabulary first, so a family that only
// accepts low/high/max never receives an out-of-vocabulary value (e.g. medium)
// and models without reasoning_effort support get nothing. Empty / provider /
// off / default mean "do not send the parameter".
func replyEffort(effort string, model *llm.Model) *string {
	e := strings.ToLower(strings.TrimSpace(effort))
	switch e {
	case "", llm.ReasoningProvider, "off", "default":
		return nil
	}
	id := ""
	if model != nil {
		id = model.ID
	}
	return reasoningEffortPtr(llm.NormalizeReasoningEffort(id, e))
}

// heartbeatEffort resolves the reasoning effort of a heartbeat decision turn.
func heartbeatEffort(setting string, model *llm.Model, current *string) *string {
	switch setting = strings.ToLower(strings.TrimSpace(setting)); setting {
	case "":
		return current
	case llm.ReasoningProvider, "off", "default":
		return nil
	}
	id := ""
	if model != nil {
		id = model.ID
	}
	return reasoningEffortPtr(llm.NormalizeReasoningEffort(id, setting))
}

func reasoningEffortPtr(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// Process 调用 LLM 生成回复。
func (s *LLMStage) Process(ctx context.Context, env *core.Envelope) (*core.Envelope, error) {
	ctx, span := s.tracer.Start(ctx, "stage.llm.orchestrate",
		trace.WithAttributes(
			attribute.String("llm.provider", s.provider.Name()),
			attribute.String("message.id", env.Message.ID),
			attribute.String("trace.id", traceid.FromContext(ctx)),
		))
	defer span.End()

	logger := traceid.WithLoggerFrom(ctx, s.logger)

	// 新回合开始：重置该会话的 doom-loop 计数（单轮保护，不可跨轮累积）。
	// 必须在编排启动前做，否则上一轮锁死会让本轮从第一步起就禁用压缩。
	s.resetTurnCompaction(env)

	// 单轮耗时观测：3655d0f 起墙钟硬上限默认关闭（defaultLLMHardTimeout=0，编排尽力跑完），
	// 时间收口只剩步数守卫与单步 LLM 客户端超时。没有墙钟兜底就必须留痕——否则「这一轮
	// 到底跑了多久、是不是挂住了」只能靠用户盯着前端徽标猜。超过阈值记一条 Infow，
	// 正常回合只在 Debug 级留一句，不刷屏。
	turnStarted := time.Now()
	defer func() {
		elapsed := time.Since(turnStarted)
		if elapsed >= slowTurnLogThreshold {
			logger.Infow("llm stage: slow turn",
				"message_id", env.Message.ID,
				"bot_id", env.Message.BotID,
				"elapsed", elapsed.String(),
				"elapsed_ms", elapsed.Milliseconds())
			return
		}
		logger.Debugw("llm stage: turn finished",
			"message_id", env.Message.ID,
			"elapsed_ms", elapsed.Milliseconds())
	}()

	// 标记主回复功能维度为 "reply"：使「按功能额度」与计费看板能区分用户回复与其他功能
	// （dreaming / subagent / memory 等）。嵌套调用（subagent / workflow / memory）会在各自
	// ctx 覆盖此值，故此处仅在不曾设置时才注入，避免覆盖外层已有标记。
	if llm.StatsFeatureFromContext(ctx) == "" {
		ctx = llm.WithStatsFeature(ctx, "reply")
	}

	// 注入工具调用来源（bot + 前端会话）。工具是**静态注册**的、自身拿不到会话，
	// 需要按会话归属做事的工具从 context 读取它 —— 例如工作流提交要记录来源会话，
	// 好让前端刷新页面后把工作流卡片恢复出来。
	ctx = agenttools.ContextWithCallOrigin(ctx, agenttools.CallOrigin{
		BotID:     env.Message.BotID,
		SessionID: chatSessionIDFromEnvelope(env),
	})
	// 密钥保险库按 bot 隔离：执行咽喉点据此只还原本 bot 名下的占位符。
	// 子代理 / spawn 都派生自这个 ctx，自动继承同一归属。
	ctx = secret.WithBot(ctx, env.Message.BotID)

	// 注入本轮消息元信息（平台类型 / 会话空间 / 回写目标）：交互类工具
	// （user_choice 等）据此判断应答平台与渲染路径。
	ctx = agenttools.ContextWithMessageMeta(ctx, agenttools.MessageMeta{
		BotID:       env.Message.BotID,
		UserID:      env.Message.UserID,
		Source:      env.Message.Source,
		ChatID:      env.Message.Channel,
		ChannelType: messageChannelType(&env.Message),
		ReplyTarget: messageReplyTarget(&env.Message),
	})

	// 注入本轮工具会话上下文（平台 / 会话 / 用户身份）：spawn 等在执行期再解析工具的
	// 工具据此让子代理按父回合的身份做权限评估（只带 BotID 会落进「敏感工具默认禁止」，
	// 子代理拿不到 exec / 浏览器 / web / 文件工具）。
	ctx = agenttools.ContextWithSessionContext(ctx, agenttools.SessionContextForEnvelope(env))

	// 注入「直接回复语境」标记：对方 @ 了 Bot 或回复了 Bot（Mentioned=true）时，
	// Channel 工具可据此禁用「手动发孤立帖」类能力（如 misskey_create_note），
	// 强制走框架自动串接回复，避免重复发文。该值在 Orchestrate 全程透传到工具执行。
	ctx = llm.WithDirectReply(ctx, env.Message.Mentioned)

	// 注入更宽的「入站回复语境」标记：框架对**任何**带 reply_target 的入站帖
	// 都会自动串接回复（含未 @ Bot 的普通 timeline 帖）。此时若 Channel 工具再手动
	// 发一条新帖，同一条入站帖就会收到两条发文。据此让工具层禁用「手动发孤立帖」，
	// 强制走框架自动串接回复，避免重复发文。覆盖 IsDirectReply 未触达的未 @ 场景。
	// HasReplyTarget：Metadata 是 map[string]any，缺失 key 时返回 any(nil)，
	// 直接用 `!= ""` 比较会得到 any(nil) != any("") == true（永远为真），
	// 导致工具层「手动发孤立帖」永远被禁。必须类型断言判非空字符串。
	hasReplyTarget := false
	if v, ok := env.Message.Metadata["reply_target"].(string); ok && v != "" {
		hasReplyTarget = true
	}
	ctx = llm.WithInboundReply(ctx, llm.InboundReply{
		Source:         env.Message.Source,
		HasReplyTarget: hasReplyTarget,
	})

	// 构建消息
	var messages []llm.Message
	if s.config.MessageBuilderCtx != nil {
		messages = s.config.MessageBuilderCtx(ctx, env.Message)
	} else if s.config.MessageBuilder != nil {
		messages = s.config.MessageBuilder(env.Message)
	} else {
		content := env.Message.Text
		// 心跳等触发源用独立 InjectContext 作为对话内容：Text 故意留空，
		// 避免被 note_capture 当作「用户原文」写入 L0 长期记忆（见 docs/heartbeat-redesign.md §7）。
		if content == "" && env.Message.InjectContext != "" {
			content = env.Message.InjectContext
		}
		messages = []llm.Message{llm.UserMessage(content)}
	}

	// 解析 system prompt：优先从 Envelope KV 读取动态组装的 prompt（PromptStage 注入），
	// 回退到 LLMConfig.SystemPrompt 静态配置（向后兼容）。
	// 并将延迟注入的 pipeline 警告（token 预算、循环检测等）合并到 system prompt 末尾。
	systemPrompt := s.config.SystemPrompt
	if v, ok := env.Get("system.prompt"); ok {
		if sp, ok := v.(string); ok && sp != "" {
			systemPrompt = sp
		}
	}
	systemPrompt = core.MergeWarnings(env, systemPrompt)
	if env.Message.Source != core.SourceHeartbeat && !isHeartbeatMode(env) {
		systemPrompt = systemPrompt + "\n\n" + memory.ConductNote()
	}

	// 潜水（只读）模式：切换为「观察者」prompt —— 结合 SOUL.md 人格，把思考
	// 导向「从这条帖子里学到什么」，而非「如何回复」。仍可正常调用 LLM。
	lurkMode := isLurkMode(env)
	heartbeatMode := isHeartbeatMode(env)
	lightTier := route.WantsLight(env) && !lurkMode && !heartbeatMode
	if !lurkMode && !heartbeatMode && !route.Upgraded(env) &&
		route.ModelOf(env) == route.ModelLight && route.HasInlineMedia(env) {
		// INFO 级：带 inline 媒体的回合被强制留在全量档。否则「L1 选了 light、
		// 实际却跑主模型」在日志里无法解释，也难以定位纯文本模型拒收媒体 part
		// 导致的整轮空回复（见 route.WantsLight）。
		logger.Infow("light tier suppressed by inline media",
			"message_id", env.Message.ID,
			"intent", route.IntentOf(env))
	}
	if lightTier && s.config.ForceFullTier != nil && s.config.ForceFullTier(env.Message) {
		// A task is still in progress (the previous assistant turn used tools),
		// or the history otherwise says this is an execution turn. L1 cannot see
		// that history yet, so demote the tier here instead.
		lightTier = false
		logger.Infow("light tier suppressed by conversation state",
			"message_id", env.Message.ID,
			"intent", route.IntentOf(env))
	}
	if lurkMode {
		// INFO 级：让「潜水模式激活」在默认日志下清晰可观测，而非只能靠下游 skip/captured 间接推断。
		logger.Infow("lurk: observing read-only channel",
			"channel", env.Message.Source,
			"platform", env.Message.Channel)
		systemPrompt = s.buildLurkPrompt(env, systemPrompt)
	} else if v, ok := env.Get(core.KVMemoryRecall); ok {
		// 非潜水模式：把召回的长期记忆（含潜水学到的经验）拼入 system prompt，
		// 让 bot 在真人交互时带「实时经验」——这是「人味」闭环的读侧。
		// 潜水模式下不注入，避免观察者自身陷入记忆回环。
		if recall, ok := v.(string); ok && recall != "" {
			systemPrompt = systemPrompt + "\n\n" + recall
		}
	}

	// 回复控制门控（opt-in）：开启时追加协议说明，让模型在回复结尾追加结构化
	// 「是否出站」控制 JSON。仅对显式开启的 bot 生效，不影响其它 bot。
	//
	// 心跳唤醒例外：它是系统自主触发、不是回复用户消息，其出站由 heartbeat 的
	// decision 字段经 ChannelPoster 单独处理，REPLY_CONTROL 的 send 对它无意义。
	// 而心跳的 InjectContext 已经要求「只输出一个 JSON 对象」，两套协议同时出现时
	// 模型会把它们合并成 [{decision…}, {"send":false}] 数组
	// （2026-08-29 实测：决策被静默降级丢弃）。故心跳路径不注入本协议。
	// 同一条件后续还要用来挂「逐步提醒」，抽出来避免两处判定漂移。
	replyControlActive := s.config.RequireReplyControl &&
		env.Message.Source != core.SourceHeartbeat && !env.IsOutreach()
	if replyControlActive {
		systemPrompt = systemPrompt + "\n\n" + replyControlInstruction
	}
	if note := route.StatusNote(env); note != "" {
		systemPrompt = systemPrompt + "\n\n" + note
	}
	if lightTier {
		systemPrompt = systemPrompt + "\n\nYou are on the light tier. Answer briefly with the tools you have. If the task needs files, the network, a workflow, or a stronger model, call route_upgrade and do not answer."
	}

	// 解析工具列表
	tools := resolveTools(ctx, s.config, env)
	// 潜水观察者不调用任何工具：纯推理，杜绝副作用（如经工具发帖），
	// 确保「只看不发」在工具层也成立。
	// 反应/点赞同样 awareness-only：软 prompt 挡不住 function calling，必须在这里卸工具。
	if lurkMode || core.IsReactionAck(&env.Message) {
		tools = nil
	}
	execProvider := s.provider
	execModel := s.config.Model
	temp := s.config.Temperature
	topP := s.config.TopP
	maxTok := s.config.MaxTokens
	snap := bot.LLMSnapshotFrom(ctx)
	if snap != nil && snap.MainModel != nil {
		execModel = snap.MainModel
		temp = snap.MainDef.Temperature
		topP = snap.MainDef.TopP
		if snap.MainDef.MaxTokens > 0 {
			mt := snap.MainDef.MaxTokens
			maxTok = &mt
		} else {
			maxTok = nil
		}
	}
	if lightTier {
		if snap != nil {
			if snap.Light != nil && snap.LightModel != nil {
				if s.config.LightProvider != nil {
					execProvider = s.config.LightProvider
				} else {
					execProvider = snap.Light
				}
				execModel = snap.LightModel
				temp = snap.LightDef.Temperature
				topP = snap.LightDef.TopP
				if snap.LightDef.MaxTokens > 0 {
					mt := snap.LightDef.MaxTokens
					maxTok = &mt
				} else {
					maxTok = nil
				}
			}
		} else {
			if s.config.LightProvider != nil {
				execProvider = s.config.LightProvider
			}
			if s.config.LightModel != nil {
				execModel = s.config.LightModel
				if s.config.LightParamsConfigured || s.config.LightTemperature != nil || s.config.LightTopP != nil || s.config.LightMaxTokens != nil {
					temp = s.config.LightTemperature
					topP = s.config.LightTopP
					maxTok = s.config.LightMaxTokens
				}
			}
		}
		tools = route.NarrowTools(tools)
		tools = append(tools, route.NewUpgradeTool(env))
	}
	if env.Message.Source != core.SourceHeartbeat && !isHeartbeatMode(env) {
		// 预算吃紧时先摘记忆块：召回块是成对标签包住的（memory.StripRecallBlocks），
		// 整块摘掉即可把额度让给对话历史——对话历史丢了就补不回来，记忆下一轮还能再召回。
		// 必须先于 contextBudgetNote：提示里的占用数字要反映摘除之后的真实用量。
		if pct, ok := s.contextBudgetPercent(ctx, env, systemPrompt, messages); ok && pct >= contextBudgetRecallDropPct {
			if trimmed := memory.StripRecallBlocks(systemPrompt); trimmed != systemPrompt {
				logger.Infow("context budget: dropped recalled memory block to free window",
					"used_pct", pct, "chars_freed", len(systemPrompt)-len(trimmed))
				systemPrompt = trimmed
			}
		}
		if note := s.contextBudgetNote(ctx, env, systemPrompt, messages); note != "" {
			systemPrompt = systemPrompt + "\n\n" + note
		}
	}

	// 自主上下文压缩工具（compact_context）：按轮构造，闭包捕获本轮会话信息。
	// 复制切片再追加，避免写入 ToolResolver/静态 Tools 的共享底层数组。
	if !lightTier && s.shouldOfferSelfCompact(env, tools) {
		withCompact := make([]llm.Tool, 0, len(tools)+3)
		withCompact = append(withCompact, tools...)
		withCompact = append(withCompact, s.newCompactContextTool(env, messages), s.newContextRemainingTool(env, messages))
		if s.config.SelfCompact != nil && s.config.SelfCompact.History != nil {
			withCompact = append(withCompact, s.newSearchContextTool(env))
		}
		tools = withCompact
	}

	// 第 0 步也要带协议提醒：applyPrepareStep 只在 step > 0 触发（首轮没有
	// 上一步的历史可压缩，这是对的），所以只靠 PrepareStep 的话单步轮次
	// 一条提醒都拿不到。这里把提醒顶到初始消息末尾（用户消息之后、生成之前），
	// 后续每步由 PrepareStep 幂等重顶，全程恒有一条。
	if replyControlActive {
		messages = appendReplyControlReminder(messages)
	}

	// 构建参数。推理档位必须按「实际执行模型」归一化：light tier 跑的是
	// LightModel，若沿用主模型词表，中档会被翻成高档，推理型 light 模型
	// 会把 1024 输出预算全花在思考上、一个字正文都不吐（见 lightTierEffort）。
	effort := s.config.ReasoningEffort
	if lightTier {
		effort = lightTierEffort(effort, execModel)
	}
	params := llm.GenerateParams{
		Model:            execModel,
		System:           systemPrompt,
		Messages:         messages,
		Tools:            tools,
		Temperature:      temp,
		TopP:             topP,
		FrequencyPenalty: s.config.FrequencyPenalty,
		PresencePenalty:  s.config.PresencePenalty,
		MaxTokens:        maxTok,
		ReasoningEffort:  replyEffort(effort, execModel),
	}

	// 潜水模式：强制结构化 JSON 输出，使「是否值得记忆」成为一个与语言无关的布尔，
	// 而非需要代码去枚举匹配的自然语言标记（[NONE]/[なし]/「无需记忆」……）。
	//
	// 用 json_object 而非 json_schema：实测 bigmodel 接受 json_schema 但 **不强制**
	// required 字段（少返字段照样 200），依赖它会得到虚假的安全感 —— 字段校验一律
	// 在 Go 侧做（parseLurkOutput）。
	// 采样温度保持模型配置，不在这里改写。
	if lurkMode {
		params.ResponseFormat = &llm.ResponseFormat{Type: llm.ResponseFormatJSONObject}
	}

	// 心跳自主唤醒决策模式：与潜水模式同机制——强制 JSON 结构化输出 + 低温，
	// 使「是否发言 / 发到哪个渠道 / 发什么」成为结构化字段，杜绝自由文本歧义
	// （LLM 换个说法表达「静默」就被程序解析失败）。仅心跳消息（KVHeartbeatMode=true）
	// 生效，正常对话无影响。决策产出的真实发帖由心跳 Executor 经 ChannelPoster 路由，
	// 不走通用出站（心跳恒设 KVSuppressReply）。
	if v, ok := env.Get(core.KVHeartbeatMode); ok {
		if b, ok := v.(bool); ok && b {
			params.ResponseFormat = &llm.ResponseFormat{Type: llm.ResponseFormatJSONObject}
			if s.config.HeartbeatReasoningEffort != nil {
				params.ReasoningEffort = heartbeatEffort(s.config.HeartbeatReasoningEffort(), params.Model, params.ReasoningEffort)
			}
		}
	}

	// 输出上限和推理档已经按钉住的快照算过。采样温度和 top_p 不保留，
	// 跟随层始终用模型配置（-1 则省略）。
	ctx = llm.WithKeptParams(ctx, llm.KeptParams{MaxTokens: true, ReasoningEffort: true})
	cfg := &llm.OrchestrateConfig{
		Params:       params,
		MaxSteps:     s.config.MaxSteps,
		HardMaxSteps: s.config.HardMaxSteps,
		// 把本轮的「用户中途追加」通道透传给编排循环（Claude-CLI 风格），
		// 让生成中的用户补充能注入同一轮对话。
		InterruptCh: core.InterruptChannelFromContext(ctx),
		// 写操作意图护栏（Layer B）：把触发本轮的用户请求文本透传，供标记了
		// RequiresUserIntent 的写工具（如 misskey follow/post/react）判定调用
		// 是否根植于用户显式意图。子代理场景下 env.Message.Text 即其任务描述。
		UserRequest: env.Message.Text,
		// 同一护栏的 LLM 快判客户端：关键词未命中时由 LLM 裁决口语化授权措辞
		// （「发条 misskey」），沿用会话模型。参照 ApprovalHandler 的注入方式。
		// 快判与主回复走同一模型，必须用该模型的词表。直接传配置值会把
		// "medium" 发给只接受 low/high/max 的模型，请求 400 后护栏 fail-closed，
		// 合法的写操作被误拦。
		IntentJudge: llm.NewProviderIntentJudge(s.provider, s.config.Model, replyEffort(s.config.ReasoningEffort, s.config.Model)),
	}

	// 注入工具审批处理器（HITL 门禁）。为 nil 时 orchestrator 不做拦截。
	if s.config.ApprovalHandler != nil {
		cfg.ApprovalHandler = s.config.ApprovalHandler
	}

	// 注入延迟加载工具管理器（defer_loading / tool search）。为 nil 时
	// orchestrator 不做拦截。按当前会话（conversationKey：session / chat 会话 /
	// bot+来源+channel）解析各自的 ToolDeferral 实例，保证延迟加载状态在同一会话内
	// 跨轮持久、且不与其它并发会话串扰；编排循环另为每轮 Fork 独立快照
	// （llm.ToolDeferral.Fork），并发轮次不会互相覆盖工具列表。
	if s.config.ToolDeferral != nil {
		cfg.ToolDeferral = s.config.ToolDeferral.ForSession(conversationKey(env))
	}

	// 注入落盘指针接收器：被截断的工具输出把完整原文写入工作空间，主上下文
	// 仅留预览+指针+子 agent 委托提示，把深挖代码的代价隔离到独立子 agent 上下文。
	if s.config.ToolOutputSink != nil {
		cfg.ToolOutputSink = s.config.ToolOutputSink
		// botID 直接用消息归属（env.Message.BotID），比依赖 ctx 透传的 CallOrigin 更稳健。
		cfg.BotID = env.Message.BotID
	}
	// 截断阈值：从 LLMConfig.ToolOutput 透传（零值字段在 runTool 内回退默认）。
	cfg.ToolOutput = s.liveToolOutput()

	// 防偷懒门禁：环境类问题确定性强制"先调工具再作答"。
	// VerificationGateMiddleware 已在 LLMStage 之前对用户问题做确定性分类，
	// 命中时在本 Envelope 上标记 verify.required。这里把它落地为
	// OrchestrateConfig.ToolChoiceForStep：第一步强制 tool_choice=required，
	// 模型在拿到真实工具结果前无法 finalize；首次工具执行后复位为 auto，
	// 允许基于真实结果合成最终答案。无可用工具时不强制（避免 required 死循环）。
	if v, ok := env.Get("verify.required"); ok && v == true && len(tools) > 0 {
		cfg.ToolChoiceForStep = func(step int, toolsExecuted bool) any {
			if !toolsExecuted {
				return "required"
			}
			return nil
		}
	}

	// 上下文压缩：两阶段。
	//   阶段1（OnToolResults）：工具执行后截断超大单条输出（ReductionConfig）。
	//   阶段2（PrepareStep）：模型调用前压缩旧消息历史。
	//     - ReductionConfig → reducer 钩子（历史 pruning）。
	//     - Compaction → compactor 钩子（超阈值时 LLM 摘要，修复长会话退化）。
	//   二者可叠加：先跑 reducer 原地压缩，再交 compactor 判定是否需 LLM 摘要。
	//   compactor 按会话隔离（getCompactor），摘要状态跨轮持久、不串扰并发会话。
	var prepareStep func(*llm.GenerateParams) *llm.GenerateParams
	if s.config.ReductionConfig != nil {
		rc := *s.config.ReductionConfig
		cfg.OnToolResults = llm.NewOnToolResultsCallback(rc)
		prepareStep = llm.NewReducePrepareStepCallback(rc)
	}
	if s.liveCompaction() != nil && !lightTier {
		if compactor, ok := s.getCompactor(conversationKey(env)); ok {
			// 摘要走 Light（快模型）：压缩一旦因 trigger_cap 开始触发，每次摘要都是
			// 一次完整生成，用主模型会把省下来的时间又吃回去。
			// ⚠️ provider 与 model 必须配套，缺任一个就整体退回主链路，
			// 否则会把主模型的 id 发给另一家的客户端。
			var summaryTarget *llm.CompactionSummaryTarget
			if snap != nil {
				if snap.Light != nil && snap.LightModel != nil {
					lightProv := snap.Light
					if s.config.LightProvider != nil {
						lightProv = s.config.LightProvider
					}
					summaryTarget = &llm.CompactionSummaryTarget{
						Provider:      lightProv,
						Model:         snap.LightModel,
						MaxTokens:     snap.LightDef.MaxTokens,
						ContextLength: snap.LightDef.ContextLength,
						Temperature:   snap.LightDef.Temperature,
						TopP:          snap.LightDef.TopP,
					}
				}
			} else if s.config.LightProvider != nil && s.config.LightModel != nil {
				lightMax := 0
				if s.config.LightMaxTokens != nil {
					lightMax = *s.config.LightMaxTokens
				}
				summaryTarget = &llm.CompactionSummaryTarget{
					Provider:      s.config.LightProvider,
					Model:         s.config.LightModel,
					MaxTokens:     lightMax,
					ContextLength: s.config.LightContextLength,
					Temperature:   s.config.LightTemperature,
					TopP:          s.config.LightTopP,
				}
			}
			compactHook := llm.CompactionPrepareStepWithTarget(compactor, s.provider, summaryTarget)(ctx)
			base := prepareStep
			prepareStep = func(p *llm.GenerateParams) *llm.GenerateParams {
				if base != nil {
					if bp := base(p); bp != nil {
						p = bp
					}
				}
				if cp := compactHook(p); cp != nil {
					return cp
				}
				return p
			}
		}
	}
	// 回复控制协议的「逐步提醒」：每一步 LLM 调用前把精简协议顶到消息末尾。
	//
	// 协议只写在 system prompt 里时，工具往返一多，模型就会漏掉控制块。
	// 缺失与输出截断无关（finish_reason 仍是 stop）。漏掉之后私聊走 fail-open，
	// 会把裸写的内心独白和正文一起发出去。
	//
	// 包在压缩钩子**外面**：prepareStep 会裁剪历史，提醒必须在裁剪之后追加，
	// 否则可能被当成旧消息裁掉，或落在被压缩段落中间。
	//
	// ⚠️ 必须幂等：applyPrepareStep 会把返回的 messages 赋回持久历史，
	// 每步无脑 append 会让第 30 步堆 30 条提醒。这里先剔除上一步注入的那条
	// 再追加，保证恒有一条、且始终在最末（注意力最强处）。
	if replyControlActive {
		base := prepareStep
		prepareStep = func(p *llm.GenerateParams) *llm.GenerateParams {
			if base != nil {
				if bp := base(p); bp != nil {
					p = bp
				}
			}
			np := *p
			np.Messages = appendReplyControlReminder(p.Messages)
			return &np
		}
	}
	if prepareStep != nil {
		cfg.PrepareStep = prepareStep
	}

	logger.Debugw("llm stage: starting orchestrate",
		"message_id", env.Message.ID,
		"provider", s.provider.Name(),
		"max_steps", s.config.MaxSteps,
		"hard_max_steps", s.config.HardMaxSteps,
		"streaming", s.config.StreamPublisher != nil)

	var result *llm.GenerateResult
	// 墙钟硬上限兜底（默认不启用）：仅当传入 ctx 无 deadline 时才叠加（尊重上游已有的
	// deadline，不覆盖）。这与 subagent.chatWithHardTimeout 同源——后台渠道
	//（Misskey）的 ctx 无客户端可取消，若编排内某工具/LLM 流假活不返回，
	// 会导致单条消息永久挂起 + goroutine/资源泄漏。此处用墙钟 deadline 收口。
	// hardTimeout<=0（默认）时不设上限，编排尽力跑完。
	workCtx, workCancel := ctx, func() {}
	hardTimeout := s.liveHardTimeout()
	if hardTimeout > 0 {
		if _, hasDeadline := ctx.Deadline(); !hasDeadline {
			workCtx, workCancel = context.WithTimeout(ctx, hardTimeout)
		}
	}
	defer workCancel()
	// 逐步累计已完成步骤的用量：硬超时时编排返回 error 而不带结果，
	// 靠它把超时回合已经花掉的 token 记进 stats，并给用户回一句（见 hardTimeoutResult）。
	partial := &partialSteps{}
	cfg.OnStep = partial.wrap(cfg.OnStep)
	// WithStatsSkip: StatsRecordingProvider 会跳过 Orchestrate 内部的每次调用，
	// 由下方 recordUsage() 统一记录合并后的总用量到 journal + stats
	statsCtx := llm.WithStatsSkip(workCtx)
	// 潜水模式强制走非流式：潜水产出没有实时观众（不发帖、只落库），
	// 流式只会让「解析 JSON → 不合规则重试」的控制流复杂化。
	if s.config.StreamPublisher != nil && !lurkMode && !heartbeatMode && !lightTier {
		var err error
		result, err = s.processStream(statsCtx, env, cfg, logger)
		if err != nil {
			span.RecordError(err)
			if errors.Is(err, context.Canceled) {
				logger.Debugw("llm stage: stream orchestrate canceled (client disconnected)",
					"message_id", env.Message.ID,
					"err", err)
				return env, &core.PipelineError{
					Stage:   s.name,
					Message: "LLM stream orchestrate canceled",
					Cause:   err,
				}
			}
			if errors.Is(err, context.DeadlineExceeded) {
				// 墙钟硬上限触发（HardTimeout）：编排总时长超限被强制终止，
				// 避免后台渠道消息无限挂起。明确归因，区别于普通 provider 错误。
				logger.Warnw("llm stage: stream orchestrate hard-timeout (wall-clock cap exceeded)",
					"message_id", env.Message.ID,
					"hard_timeout", hardTimeout.String(),
					"steps_done", partial.len(),
					"err", err)
				timeoutRes, notify := s.hardTimeoutResult(env, partial, hardTimeout, lurkMode, heartbeatMode)
				if !notify {
					recordUsage(ctx, s.config.UsageRecorder, env, execModel, s.name, timeoutRes)
					return env, &core.PipelineError{
						Stage:   s.name,
						Message: "LLM stream orchestrate exceeded hard timeout",
						Cause:   err,
					}
				}
				result, err = timeoutRes, nil
			}
		}
		if err != nil && isContentSafetyError(err) {
			// 内容安全审核被拒（BigModel 1301 等）：用户内容触发平台策略，
			// 属业务边界而非系统故障，降级为 WARN 避免监控噪音。
			logger.Warnw("llm stage: stream orchestrate failed (content safety)",
				"message_id", env.Message.ID,
				"err", err)
		} else if err != nil {
			logger.Errorw("llm stage: stream orchestrate failed",
				"message_id", env.Message.ID,
				"err", err)
		}
		if err != nil {
			return env, &core.PipelineError{
				Stage:   s.name,
				Message: "LLM stream orchestrate failed",
				Cause:   err,
			}
		}
	} else {
		var err error
		result, err = llm.OrchestrateGenerate(statsCtx, execProvider, cfg)
		if err != nil {
			span.RecordError(err)
			if errors.Is(err, context.Canceled) {
				logger.Debugw("llm stage: orchestrate canceled (client disconnected)",
					"message_id", env.Message.ID,
					"err", err)
				return env, &core.PipelineError{
					Stage:   s.name,
					Message: "LLM orchestrate canceled",
					Cause:   err,
				}
			}
			if errors.Is(err, context.DeadlineExceeded) {
				// 墙钟硬上限触发（HardTimeout）：编排总时长超限被强制终止。
				logger.Warnw("llm stage: orchestrate hard-timeout (wall-clock cap exceeded)",
					"message_id", env.Message.ID,
					"hard_timeout", hardTimeout.String(),
					"steps_done", partial.len(),
					"err", err)
				timeoutRes, notify := s.hardTimeoutResult(env, partial, hardTimeout, lurkMode, heartbeatMode)
				if !notify {
					recordUsage(ctx, s.config.UsageRecorder, env, execModel, s.name, timeoutRes)
					return env, &core.PipelineError{
						Stage:   s.name,
						Message: "LLM orchestrate exceeded hard timeout",
						Cause:   err,
					}
				}
				result, err = timeoutRes, nil
			}
		}
		if err != nil && isContentSafetyError(err) {
			// 内容安全审核被拒（BigModel 1301 等）：用户内容触发平台策略，
			// 属业务边界而非系统故障，降级为 WARN 避免监控噪音。
			logger.Warnw("llm stage: orchestrate failed (content safety)",
				"message_id", env.Message.ID,
				"err", err)
		} else if err != nil {
			logger.Errorw("llm stage: orchestrate failed",
				"message_id", env.Message.ID,
				"err", err)
		}
		if err != nil {
			return env, &core.PipelineError{
				Stage:   s.name,
				Message: "LLM orchestrate failed",
				Cause:   err,
			}
		}
	}

	// light tier 的输出预算只有 1024，推理型 light 模型可能把额度全花在
	// 思考上、一个字正文都不吐。这不是「回复被截断」（没有半成品可 warn），
	// 而是这一档没能回答问题 —— 自动升到主模型重跑，别把纯提示当回复发出。
	sentMax := 0
	if params.MaxTokens != nil && *params.MaxTokens > 0 {
		sentMax = *params.MaxTokens
	}
	autoUpgrade := lightTierExhausted(lightTier, result, sentMax)
	if autoUpgrade {
		logger.Warnw("light tier exhausted output budget without a reply, upgrading to full model",
			"message_id", env.Message.ID,
			"steps", len(result.Steps),
			"tokens", result.Usage.TotalTokens)
	}
	// A light-tier turn has no exec/file tools, so any action-completion claim
	// it makes ("build passed", "change is done") is unbacked by construction.
	// Retry on the full tier instead of letting that claim reach the user.
	claimUpgrade := lightTier && !route.Upgraded(env) && pipeline.HasCompletionClaim(pipeline.ClaimVisibleText(result.Text))
	if claimUpgrade {
		logger.Warnw("light tier claimed a completed action without tools, upgrading to full model",
			"message_id", env.Message.ID,
			"steps", len(result.Steps),
			"reply_len", len(result.Text))
	}
	if lightTier && (route.UpgradeRequested(env) || autoUpgrade || claimUpgrade) && !route.Upgraded(env) {
		route.MarkUpgraded(env)
		env.ClearActions()
		recordUsage(ctx, s.config.UsageRecorder, env, execModel, s.name, result)
		return s.Process(ctx, env)
	}

	// ── 重复退化安检（流式 + 非流式共用）───────────────────────────────
	// 流式路径已在 processStream 内做增量检测，此处作为兜底再次检查
	// （防御流式检测阈值未触发但完整文本已明显退化的边界情况）。
	// 非流式路径则完全依赖此处的静态检测。
	if cleaned, truncated := llm.DetectStaticRepetition(result.Text); truncated {
		logger.Warnw("repetition collapse detected in final output, truncating",
			"message_id", env.Message.ID,
			"original_len", len(result.Text),
			"truncated_len", len(cleaned))
		result.Text = cleaned
	}

	// 记录 OTel 属性
	span.SetAttributes(
		attribute.Int("llm.steps", len(result.Steps)),
		attribute.Int("llm.total_tokens", result.Usage.TotalTokens),
		attribute.Int("llm.input_tokens", result.Usage.InputTokens),
		attribute.Int("llm.output_tokens", result.Usage.OutputTokens),
		attribute.String("llm.finish_reason", string(result.FinishReason)),
	)

	// 可观测：把 bot 最终回复正文落日志，便于事后 grep「bot 到底说了什么」。
	replyLog := result.Text
	if len(replyLog) > 4000 {
		replyLog = replyLog[:4000] + "...(truncated)"
	}
	genFields := []any{
		"message_id", env.Message.ID,
		"steps", len(result.Steps),
		"tokens", result.Usage.TotalTokens,
		"finish_reason", result.FinishReason,
		"reply", replyLog,
	}
	genFields = append(genFields, generationObservability(env, result, lightTier)...)
	logger.Infow("llm stage: generation complete", genFields...)

	// 可观测：若编排层因工具审批被 defer（RequireApproval + ApprovalHandler
	// 返回 deferred），记录信号并落锚点，供人类确认后续跑恢复。
	// 当前默认无 ApprovalHandler，此分支通常不触发（见下方注释）。
	if result.DeferredToolApproval != nil {
		da := result.DeferredToolApproval
		logger.Warnw("llm stage: tool approval deferred (HITL pending)",
			"message_id", env.Message.ID,
			"approval_id", da.ApprovalID,
			"tool", da.ToolName,
			"reason", da.Reason)

		// 锚点：持久化被 defer 的审批，供续跑恢复（resume 入口）。
		// store 为 nil 时安全跳过（仅记日志）；默认路径无 ApprovalHandler，此分支不触发。
		if s.config.DeferredApprovalStore != nil {
			if rec, berr := BuildDeferredApproval(da, env.Message); berr != nil {
				logger.Warnw("hitl: build deferred record failed", "err", berr, "approval_id", da.ApprovalID)
			} else if berr := s.config.DeferredApprovalStore.Persist(context.Background(), rec); berr != nil {
				logger.Warnw("hitl: persist deferred approval failed", "err", berr, "approval_id", da.ApprovalID)
			}
		}
		// 事件锚点（进入可观测轨迹）。
		if sink := core.EventSinkFromContext(ctx); sink != nil {
			sink.Emit(ctx, core.Event{
				Kind:   core.EventHitlDeferred,
				Source: "hitl",
				Payload: map[string]any{
					"approval_id": da.ApprovalID,
					"tool":        da.ToolName,
					"message_id":  env.Message.ID,
					"reason":      da.Reason,
				},
			})
		}

		// 阻断半成品回复：本 Stage 是唯一产出 ActionReply 之处，下方 return 已在
		// ActionReply 生成（见文件末尾）之前，故回复天然被阻断；标记供下游/可观测识别。
		env.Set(core.KVLLMDeferred, true)
		env.Set("llm.result", result)
		return env, nil
	}

	// 记录使用统计
	recordUsage(ctx, s.config.UsageRecorder, env, execModel, s.name, result)

	// 潜水模式：校验结构化产出，不合规则重试。必须放在下方 FinishReasonLength
	// 提示语拼接之前 —— 那段会污染 result.Text，破坏 JSON 解析。
	if lurkMode {
		result = s.retryLurkUntilValid(statsCtx, cfg, result, logger, env)
	}

	// 若 LLM 因达到输出 token 上限被截断，追加提示，
	// 避免用户误以为任务已完成（实际可能只生成了半成品回复）。
	// 只陈述事实，不请用户回「继续」续跑——把中断成本转嫁给用户是本项目的
	// 反模式（用户明确要求：尽力完成，不要老问用户同意）。
	// 潜水模式不拼接：产出是给机器解析的 JSON，不是给人看的回复。
	//
	// 注意：部分 provider（如 GLM-5.2）在「思考+正文」共享预算耗尽时，
	// 把 finish_reason 报成 "stop" 而非 "length"，但 usage.outputTokens 已达
	// max_tokens 上限。因此不能只看 FinishReasonLength，还要用 usage 触顶兜底，
	// 否则会被静默截断（回复写到一半断掉、毫无提示）。
	// 正文为空时不能把提示语单独发出去：那会变成一条「答非所问」的回复。
	// light tier 的空正文轮次已由上方自动升级重跑（见 lightTierExhausted）。
	// 触顶判断用本轮实际发出的上限。light tier 会把上限压到 LightMaxTokens，
	// 再拿主模型的 MaxTokens 去比，1024 的耗尽永远达不到，截断提示和升级都不会触发。
	hitCap := result.FinishReason == llm.FinishReasonLength
	if !hitCap && sentMax > 0 && result.Usage.OutputTokens >= sentMax {
		hitCap = true
	}
	if hitCap && !lurkMode && !heartbeatMode {
		result.Text = appendTruncationNotice(result.Text, lightTier)
	}

	// 若编排循环因步数守卫（撞硬上限或陷入重复循环）而停止，追加提示，
	// 避免用户把「步数预算耗尽、Bot 主动停下」误判为卡死。只陈述事实与原因，
	// 不请用户回「继续」续跑（同上：不把中断成本转嫁给用户）。
	if result.LoopStoppedByGuard && !heartbeatMode {
		result.Text += "\n\n⚠️ 提示：本次任务因达到工具调用步数上限（" +
			result.LoopStopReason + "）被暂停，可能尚未全部完成。"
		// 归一结束原因：模型仍在 tool-calls（想继续），但本轮回合已被守卫
		// 强制结束。置为 stop 以免前端把 finish_reason=tool-calls 误判为
		// 「Bot 仍在调用工具 / 卡住」。
		result.FinishReason = llm.FinishReasonStop
	}

	// 潜水模式：只记不发 —— 把思考结果作为内部学习笔记写入 L0，绝不发帖。
	// 这一支在「回复抑制」判定之前返回：无论 engagement 是否判定发言，
	// 潜水都保持「看而学」，不产出任何 ActionReply（避免 outbound 守卫的 dropped 告警）。
	if lurkMode {
		s.emitLurkNote(env, result)
		return env, nil
	}

	// 将回复添加为 Action
	// 使用 reply_target 作为 outbound 回复目标（由 Channel 在 Inbound 时设置）
	replyTarget := env.Message.Channel // 默认使用 Channel（向后兼容）
	if env.Message.Metadata != nil {
		if rt, ok := env.Message.Metadata["reply_target"]; ok {
			if s, ok := rt.(string); ok && s != "" {
				replyTarget = s
			}
		}
	}

	// 抑制检查：上游（如 engagement 参与度评估 / 节奏门）判定「此刻不该说话」时，
	// 默认不产出 ActionReply —— 但 LLM 已经跑完、结果仍存进 KV，
	// 供记忆写入等下游 Stage 使用。即「照样听、照样想、照样记，只是不说出口」。
	//
	// 这一步是必要的：本Stage 是全项目唯一产出 ActionReply 的地方，
	// 若不在此拦截，上游的静默决策对实际发送没有任何约束力。
	//
	// 优先级裁定（重要，勿回退）：当 REPLY_CONTROL 协议开启、且模型在结尾显式给出
	// send:true 并带有可公开发送的内容时，以模型的确定性信号为准、放行出站；
	// 上游节奏/engagement 启发式门退化为「模型未显式 opt-in 时的兜底」。这与本项目
	// 「出站与否由模型确定性信号裁决，而非启发式」的整体设计一致（见本文件
	// REPLY_CONTROL 设计注释）。修复前节奏门（rhythm_speak_tendency）会在模型已用
	// <public>+send:true 给出真实回复（如群内被问技术问题时）仍整条吞掉。
	// 注：潜水(lurk)/全局静音(mute) 由更早分支或 OutboundGuard 兜底，不会因此漏出发。
	if suppressed, reason := replySuppressed(env); suppressed {
		if core.IsHardSuppressReason(reason) {
			// 硬权限门（passive_mode_unmentioned、unanswered_outreach、reaction_notification、
			// target_is_pure_renote 等）绝不被覆盖——私聊亦然：物理不可回复（纯 Renote）
			// 或不应自主发言（未@、未回应熔断）。只能 fail-closed。
			span.SetAttributes(
				attribute.Bool("reply.suppressed", true),
				attribute.String("reply.suppress_reason", reason),
			)
			logger.Infow("reply suppressed: hard gate (not overridable)",
				"message_id", env.Message.ID,
				"reason", reason,
				"text_len", len(result.Text))
			env.Set("llm.result", result)
			env.Set(core.KVCaptureSuppressedExchange, true)
			return env, nil
		}
		if isPrivateChat(env) {
			// 单对单私聊：软门（节奏/engagement 节流）一律不抑制——私聊里 bot 一言不发会让
			// 用户以为 bot 坏了，且私聊无「刷屏打扰他人」顾虑。直接放行，继续往下走
			// reply-control 解析（模型仍可通过 reply-control 决定实际发什么内容）。
			// 注意：不设置 KVCaptureSuppressedExchange——私聊是要说话的，不是「想了不说」。
			span.SetAttributes(attribute.Bool("reply.private_bypass_soft_gate", true))
			logger.Infow("private chat: bypassing soft suppress gate (will reply)",
				"message_id", env.Message.ID, "chat", chatContextLabel(env), "original_reason", reason)
		} else {
			// 非私聊软门：模型显式 send:true 可覆盖（确定性意图优先），否则 fail-closed 静默。
			override := s.config.RequireReplyControl && modelExplicitlySends(result.Text)
			if !override {
				span.SetAttributes(
					attribute.Bool("reply.suppressed", true),
					attribute.String("reply.suppress_reason", reason),
				)
				logger.Infow("reply suppressed: not sending to channel",
					"message_id", env.Message.ID,
					"reason", reason,
					"text_len", len(result.Text))
				env.Set("llm.result", result)
				// 告知 note-capture：本条虽被门禁抑制（不说出口），用户原文仍须落 L0
				// 记忆——「照样记，只是不说出口」。修复前抑制分支不产出 ActionReply，
				// note-capture 无 reply 可据 → passive 模式下记忆零写入（2026-09-01 定位）。
				env.Set(core.KVCaptureSuppressedExchange, true)
				return env, nil
			}
			// 模型显式 send:true → 放行（仅软启发式门被覆盖，硬权限门已在上层排除）。
			span.SetAttributes(attribute.Bool("reply.override_suppress_by_model", true))
			logger.Infow("reply suppress overridden by model REPLY_CONTROL send:true",
				"message_id", env.Message.ID, "original_reason", reason)
		}
	}

	// 共享出站清洗（思考内容 / 内部状态 / 上下文标记），见 CleanOutboundText。
	// 由于后续 clean / pub 均由 replyText 派生，此处一处调用即可覆盖所有出站路径。
	replyText := CleanOutboundText(result.Text)

	// 回复控制门控（opt-in）：解析结尾控制 JSON，失败/缺失/send:false 一律不出站。
	// 放在「清洗后空检查」之前——若模型 send:true 但正文为空，后续空检查会照常拦截；
	// 若 send:false，这里已提前 return，独白绝不外发。
	if s.config.RequireReplyControl && !env.IsOutreach() {
		send, clean, parsed := parseReplyControl(replyText)
		// 被显式 @ 的强制回复：每条消息至多判定一次（判定即占用一次 per-thread 限额）。
		forcedOnce := sync.OnceValue(func() bool { return s.forceDirectReply(env) })
		switch {
		case !parsed:
			// 控制块缺失或解析失败。先做一次降级判定：模型偶发漏掉结尾控制行，但已用
			// <public> 显式标注了公开区 —— 那是它亲手给出的「这段给外面看」，据此出站的
			// 防泄漏强度与控制块存在时完全一致（只发 public 内文、丢弃 <internal>）。
			// 不做这个降级，就会因为一行格式噪音把「真人 @ 提及」的回复整条静默吞掉
			// （实测 GLM 漏控制行 + 重复 <public> 开标签，导致被 @ 后完全没回复）。
			pub := explicitPublicReply(replyText)
			if pub == "" && ((isPrivateChat(env) && !isMisskeyPublicMention(env)) || forcedOnce()) {
				// 兜底：缺失控制块也不该让 bot 一言不发（用户会以为 bot 坏了），
				// 把清洗后的纯文本当作回复发出（剥离 thinking/内部标记/私密标签）。
				pub = s.publicReplyWithAudit(ctx, env, clean)
			}
			if strings.TrimSpace(pub) == "" && forcedOnce() {
				// 被显式 @ 却无可发内容：再问一次，绝不发空。
				pub = s.regenerateDirectReply(ctx, cfg, env)
				span.SetAttributes(attribute.Bool("reply.direct_mention_regenerated", true))
			}
			if pub == "" {
				// 无显式公开区、且私聊兜底也无内容 → fail-closed，不出站（独白绝不外发）。
				span.SetAttributes(attribute.Bool("reply.control_missing", true))
				logger.Infow("reply suppressed: missing/invalid reply-control block (fail-closed)",
					"message_id", env.Message.ID,
					"raw_len", len(result.Text))
				env.Set("llm.result", result)
				return env, nil
			}
			span.SetAttributes(
				attribute.Bool("reply.control_missing", true),
				attribute.Bool("reply.public_block_fallback", true),
			)
			logger.Infow("reply-control block missing, falling back to explicit <public> block",
				"message_id", env.Message.ID,
				"raw_len", len(result.Text),
				"public_len", len(pub))
			replyText = pub

		case !send:
			if env.IsOutreach() {
				// 规则已经决定必须发出：忽略模型的 send:false。
				span.SetAttributes(attribute.Bool("reply.outreach_force_send", true))
				logger.Infow("outreach force-send: ignoring model send=false",
					"message_id", env.Message.ID)
				replyText = s.publicReplyWithAudit(ctx, env, clean)
				if strings.TrimSpace(replyText) == "" {
					replyText = strings.TrimSpace(clean)
				}
				break
			}
			forced := forcedOnce()
			if forced || (isPrivateChat(env) && !isMisskeyPublicMention(env)) {
				// 被显式 @（作者亲手 @bot / 回复 bot 帖子）：必须回复，忽略 send:false。
				// 私聊（1:1）反转为 fail-open：私聊里 bot 一言不发会让用户以为 bot 坏了，
				// 且私聊无「把内心独白发到公共时间线」的泄露风险。尽量提取可发内容（<public>
				// 优先，否则清洗后的纯文本）；提取不到任何内容（如模型只写了 <internal> 私密
				// 心话而无 <public>）时才仍不发出——那是「没话可说」，而非「拒绝回复」。
				pub := s.publicReplyWithAudit(ctx, env, clean)
				if strings.TrimSpace(pub) == "" && forced {
					pub = s.regenerateDirectReply(ctx, cfg, env)
					span.SetAttributes(attribute.Bool("reply.direct_mention_regenerated", true))
				}
				if strings.TrimSpace(pub) == "" {
					span.SetAttributes(attribute.Bool("reply.private_no_postable_content", true))
					logger.Infow("reply suppressed: no postable content after send:false override",
						"message_id", env.Message.ID, "chat", chatContextLabel(env))
					env.Set("llm.result", result)
					return env, nil
				}
				span.SetAttributes(attribute.Bool("reply.private_fail_open", true))
				span.SetAttributes(attribute.Bool("reply.direct_mention_forced", forced))
				logger.Infow("reply-control send:false overridden (fail-open)",
					"message_id", env.Message.ID, "chat", chatContextLabel(env),
					"direct_mention", forced)
				replyText = pub
			} else {
				span.SetAttributes(attribute.Bool("reply.model_declined", true))
				logger.Infow("reply suppressed: model declared send=false",
					"message_id", env.Message.ID)
				env.Set("llm.result", result)
				return env, nil
			}

		default:
			// send:true —— 提取应公开发送的内容（见 extractPublicReply 的三态逻辑）。
			replyText = s.publicReplyWithAudit(ctx, env, clean)
			if strings.TrimSpace(replyText) == "" && forcedOnce() {
				replyText = s.regenerateDirectReply(ctx, cfg, env)
			}
			if strings.TrimSpace(replyText) == "" {
				// send:true 但提取不到公开内容：模型只写了 <internal>、internal 未闭合，
				// 或正文确实为空。这些情况都不应外发（fail-closed，绝不泄漏私密）。
				span.SetAttributes(attribute.Bool("reply.internal_only_no_public", true))
				logger.Infow("reply suppressed: send:true but no public content (internal-only or empty)",
					"message_id", env.Message.ID)
				env.Set("llm.result", result)
				return env, nil
			}
		}
	}

	// 纵深防御 + parity 统一：无论是否走 reply-control 门控，最终出站正文都在此
	// 遮蔽已登记密钥。门控路径已在 publicReplyWithAudit 内遮蔽过（此处 no-op）；
	// 非门控路径（RequireReplyControl=false / outreach）此前只到 CleanOutboundText，
	// 在这里补上，保证「流式拼接 == 出站 payload」对所有配置都成立。
	// 放在门控判重之后、空检查之前：不改判重口径（判重基于原文，Redact 只动最终文本）。
	replyText = secret.Default().Redact(replyText)

	if strings.TrimSpace(replyText) == "" {
		// 清洗后为空说明模型这轮只输出了思考内容，没有真正要说的话。
		// 此时发送空消息毫无意义（且部分 Channel 会报错），跳过发送。
		span.SetAttributes(attribute.Bool("reply.empty_after_strip", true))
		logger.Infow("reply skipped: empty after stripping thinking content",
			"message_id", env.Message.ID,
			"raw_len", len(result.Text))
		env.Set("llm.result", result)
		return env, nil
	}

	// 完成断言校验：本 Stage 是唯一产出 ActionReply 之处，放在所有清洗/门控
	// 之后、发送之前，覆盖全部出站路径。默认只告警，不改写用户可见文本——
	// 先靠真实对话统计误报率，再决定是否收紧为拦截或追加提示。
	if finding := DetectUnbackedCompletionClaim(replyText, collectToolResults(result)); finding.Level != "" {
		span.SetAttributes(
			attribute.Bool("reply.unbacked_completion_claim", true),
			attribute.String("reply.claim_level", finding.Level),
		)
		logger.Warnw("completion claim without tool evidence",
			"message_id", env.Message.ID,
			"trace_id", env.Message.TraceID,
			"level", finding.Level,
			"claims", finding.Claims,
			"artifacts", finding.Artifacts,
			"unsupported", finding.UnsupportedArtifacts,
			"tool_results", finding.ToolResultCount)
		env.Set("completion_claim_finding", finding)
	}

	actionMeta := map[string]any{
		"source_channel": env.Message.Source,  // ChannelReplyHandler 路由必需
		"trace_id":       env.Message.TraceID, // WebChannel 路由必需
		"finish_reason":  string(result.FinishReason),
		"usage":          result.Usage,
		"tool_calls":     result.ToolCalls,
		"steps":          len(result.Steps),
	}
	if sid := chatSessionIDFromEnvelope(env); sid != "" {
		actionMeta["session_id"] = sid
		actionMeta[agenttools.ExtraKeyChatSessionID] = sid
	}
	if env.Message.UserID != "" {
		actionMeta["user_id"] = env.Message.UserID
	}
	env.AddAction(core.Action{
		Type:     core.ActionReply,
		Channel:  replyTarget,
		UserID:   env.Message.UserID,
		Payload:  replyText,
		Metadata: core.CopyEngagementOutboundMeta(env, actionMeta),
	})

	// 在 Envelope KV 中存储完整结果
	env.Set("llm.result", result)

	return env, nil
}

// ResumeDeferredApproval 是 HITL 续跑入口：人类确认（approve/reject）后调用。
//
// 流程：加载被 defer 的审批记录 → 标记 resolved → 把人类决策按「工具名」注入预批准
// context → 通过 ResumeDispatch 重新编排原始消息（携带该 context）。重新编排时，
// 编排层在 executeTools 中命中预批准表，直接采用该决策而不再二次挂起，从而真正
// 完成此前被暂停的工具调用并产出最终回复。
//
// decision 取值："approved" / "rejected"。
func (s *LLMStage) ResumeDeferredApproval(ctx context.Context, approvalID, decision, reason string) error {
	store := s.config.DeferredApprovalStore
	if store == nil {
		return fmt.Errorf("hitl: no deferred approval store configured")
	}

	var dec llm.ToolApprovalDecision
	switch decision {
	case "approved":
		dec = llm.ToolApprovalApproved
	case "rejected":
		dec = llm.ToolApprovalRejected
	default:
		return fmt.Errorf("hitl: invalid approval decision %q (must be \"approved\" or \"rejected\")", decision)
	}

	rec, err := store.Load(ctx, approvalID)
	if err != nil {
		return err
	}
	if rec == nil {
		return fmt.Errorf("hitl: approval %s not found", approvalID)
	}
	if rec.Status != "pending" {
		return fmt.Errorf("%w: %s (status=%s)", ErrApprovalNotPending, approvalID, rec.Status)
	}

	if s.config.ResumeDispatch == nil {
		return fmt.Errorf("hitl: no resume dispatch configured for approval %s", approvalID)
	}

	// 计算规范化入参哈希并反序列化原始消息：若持久化记录损坏，先失败不提前改库状态。
	inputHash, err := llm.CanonicalInputJSONHash(rec.InputJSON)
	if err != nil {
		return fmt.Errorf("hitl: invalid stored tool input for approval %s: %w", approvalID, err)
	}
	var msg core.Message
	if err := json.Unmarshal([]byte(rec.MessageJSON), &msg); err != nil {
		return fmt.Errorf("hitl: restore message failed: %w", err)
	}

	// 原子消费 pending 状态（WHERE approval_id = ? AND status = 'pending'），
	// 并发续跑仅首个调用者成功，其余直接收到 ErrApprovalNotPending。
	if err := store.MarkResolved(ctx, approvalID, decision, reason); err != nil {
		return err
	}

	// 人类决策 → 按「工具名 + 规范化入参哈希」单次绑定预批准。
	pre := llm.PreApprovalMap{
		rec.ToolName: llm.NewPreApprovalEntry(rec.ToolName, inputHash, llm.ToolApprovalResult{
			Decision:   dec,
			ApprovalID: approvalID,
			Reason:     reason,
		}),
	}
	rctx := llm.WithPreApproval(ctx, pre)

	if sink := core.EventSinkFromContext(rctx); sink != nil {
		sink.Emit(rctx, core.Event{
			Kind:   core.EventHitlResumed,
			Source: "hitl",
			Payload: map[string]any{
				"approval_id": approvalID,
				"tool":        rec.ToolName,
				"decision":    decision,
				"reason":      reason,
			},
		})
	}

	if _, err := s.config.ResumeDispatch(rctx, msg); err != nil {
		return fmt.Errorf("hitl: resume dispatch failed: %w", err)
	}
	return nil
}

// appendStepText joins multi-step assistant text with a single newline when the
// previous chunk does not already end with one and the next does not start with
// one. Avoids gluing "等栞娜查查"+"查完啦" into "等栞娜查查查完啦" across tool steps.
func appendStepText(dst, next string) string {
	if next == "" {
		return dst
	}
	if dst == "" {
		return next
	}
	if strings.HasSuffix(dst, "\n") || strings.HasPrefix(next, "\n") {
		return dst + next
	}
	return dst + "\n" + next
}

// processStream 使用 OrchestrateStream 执行流式生成，
// 将文本增量通过 StreamPublisher 实时发布，最终返回完整的 GenerateResult。
//
// 注意：stream channel 只能消费一次，因此这里手动组装 GenerateResult，
// 而不是调用 StreamResult.ToResult()（后者会再次 range 已关闭的 channel）。
func (s *LLMStage) processStream(ctx context.Context, env *core.Envelope, cfg *llm.OrchestrateConfig, logger *zap.SugaredLogger) (*llm.GenerateResult, error) {
	streamCtx, streamCancel := context.WithCancel(ctx)
	defer streamCancel()

	streamResult, err := llm.OrchestrateStream(streamCtx, s.provider, cfg)
	if err != nil {
		return nil, err
	}

	traceID := env.Message.TraceID
	botID := env.Message.BotID
	publisher := s.config.StreamPublisher

	result := &llm.GenerateResult{}

	// 重复退化检测器：增量检测流式输出中的重复 collapse（如 "NN BB NN BB..."）。
	// 触发后立即停止消费 stream channel，截断已累积文本至最后正常位置。
	repGuard := llm.NewRepetitionGuard()

	// reply-control 控制块过滤：只作用于推给前端的增量，result.Text 仍保留原文，
	// 由下游 parseReplyControl 解析 send 信号（控制语义不变）。控制块在流里几乎
	// 总是被切成多段，必须跨 delta 过滤，见 ReplyControlStreamFilter。
	var rcFilter ReplyControlStreamFilter
	// 出站标签清洗（与 Process 里的共享出站清洗同口径）：丢弃 <think>/<internal> 块、
	// 去掉 <public> 标签保留内文、去掉残留标签。串在 reply-control 过滤之后，
	// 使 Web 渠道推送的 delta 与其他渠道最终发出的内容一致。门控条件与 Process 相同。
	ocFilter := NewOutputCleanStreamFilter(s.config.RequireReplyControl && !env.IsOutreach())
	publishText := func(text string) {
		if text != "" {
			publisher.PublishTextDelta(ctx, traceID, botID, text)
		}
	}
	feedText := func(delta string) { publishText(ocFilter.Feed(rcFilter.Feed(delta))) }
	// flushText 在非文本事件（工具调用等）之前放行 reply-control 过滤扣住的尾部，保证顺序。
	// 标签过滤的状态（如尚未闭合的 <internal>）跨工具事件保留：result.Text 是各步文本的拼接，
	// 门控也是在拼接后的全文上判定的。
	flushText := func() { publishText(ocFilter.Feed(rcFilter.Flush())) }
	// endText 在流结束时放行所有仍扣住的内容（未闭合的 think/internal 块直接丢弃）。
	endText := func() {
		flushText()
		publishText(ocFilter.Flush())
	}

	// needStepSep：上一步生成已结束（FinishStep / 工具调用），下一段文本属于新步骤，
	// 拼接时插入换行，避免跨步汉字粘连（「等栞娜查查」+「查完啦」→「等栞娜查查查完啦」）。
	needStepSep := false

	// 单次消费 stream channel，同时转发 text delta 到 EventBus
	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case part, ok := <-streamResult.Stream:
			if !ok {
				goto streamDone
			}
			switch p := part.(type) {
			case *llm.TextDeltaPart:
				text := p.Text
				if needStepSep && text != "" {
					needStepSep = false
					prev := result.Text
					result.Text = appendStepText(result.Text, text)
					if added := result.Text[len(prev):]; added != text {
						// 插入了分隔符：先推分隔符再推正文（与 result.Text 一致）。
						feedText(added[:len(added)-len(text)])
					}
				} else {
					result.Text += text
				}
				// 重复退化检测：在发布到前端之前先检查增量是否导致 collapse
				if text != "" && !repGuard.Feed(text) {
					// 检测到重复退化：截断已累积文本，取消上游流并等待收尾以安全读取 Steps/Messages。
					// 扣住的尾部属于被截断的退化区，直接丢弃，不再放行。
					rcFilter = ReplyControlStreamFilter{}
					ocFilter = NewOutputCleanStreamFilter(ocFilter.replyTags)
					result.Text = repGuard.Text()
					logger.Warnw("repetition collapse detected in stream, truncating",
						"message_id", env.Message.ID,
						"cut_index", repGuard.CutIndex(),
						"original_len", len(result.Text)+len(text),
						"truncated_len", len(result.Text))
					streamCancel()
					for range streamResult.Stream {
					}
					goto streamDone
				}
				if text != "" {
					feedText(text)
				}
			case *llm.ReasoningDeltaPart:
				result.Reasoning += p.Text
			case *llm.StreamToolCallPart:
				needStepSep = true
				result.ToolCalls = append(result.ToolCalls, llm.ToolCall{
					ToolCallID:     p.ToolCallID,
					ToolName:       p.ToolName,
					Input:          p.Input,
					RawArguments:   p.RawArguments,
					ArgsParseError: p.ArgsParseError,
				})
				flushText()
				publisher.PublishToolCall(ctx, traceID, botID, p.ToolCallID, p.ToolName, p.Input)
			case *llm.ToolProgressPart:
				flushText()
				publisher.PublishToolProgress(ctx, traceID, botID, p.ToolCallID, p.ToolName, p.InvocationID, p.Content)
			case *llm.StreamToolResultPart:
				result.ToolResults = append(result.ToolResults, llm.ToolResult{
					ToolCallID:   p.ToolCallID,
					ToolName:     p.ToolName,
					InvocationID: p.InvocationID,
					Output:       p.Output,
				})
				flushText()
				publisher.PublishToolResult(ctx, traceID, botID, p.ToolCallID, p.ToolName, p.InvocationID, p.Output, "")
			case *llm.StreamToolErrorPart:
				// 工具执行失败：把错误作为结果事件下发，使前端卡片能正常收尾
				// （error 状态），而不是永远停留在 running。
				errMsg := ""
				if p.Error != nil {
					errMsg = p.Error.Error()
				}
				result.ToolResults = append(result.ToolResults, llm.ToolResult{
					ToolCallID:   p.ToolCallID,
					ToolName:     p.ToolName,
					InvocationID: p.InvocationID,
					Output:       errMsg,
				})
				flushText()
				publisher.PublishToolResult(ctx, traceID, botID, p.ToolCallID, p.ToolName, p.InvocationID, nil, errMsg)
			case *llm.FinishStepPart:
				needStepSep = true
				result.Response = p.Response
				if result.Usage.TotalTokens == 0 {
					result.Usage = p.Usage
					result.FinishReason = p.FinishReason
					result.RawFinishReason = p.RawFinishReason
				}
			case *llm.FinishPart:
				result.FinishReason = p.FinishReason
				result.RawFinishReason = p.RawFinishReason
				result.Usage = p.TotalUsage
			case *llm.ErrorPart:
				streamCancel()
				return nil, p.Error
			}
		}
	}
streamDone:
	endText()

	result.Steps = streamResult.Steps
	result.Messages = streamResult.Messages
	// 透传 defer 审批信号：OrchestrateStream 已将 DeferredToolApproval 挂到
	// StreamResult，但此处手动组装 GenerateResult（未走 ToResult），必须显式读回，
	// 否则流式路径下审批信号会丢失（进黑洞）。
	result.DeferredToolApproval = streamResult.DeferredToolApproval

	logger.Debugw("llm stage: stream completed",
		"message_id", env.Message.ID,
		"steps", len(result.Steps),
		"text_len", len(result.Text))

	return result, nil
}

// recordUsage 从 Envelope 提取 bot_id，构建 UsageMetric 并异步记录。
// recorder 为 nil 时跳过。
func recordUsage(ctx context.Context, recorder llm.UsageRecorder, env *core.Envelope, model *llm.Model, feature string, result *llm.GenerateResult) {
	if recorder == nil {
		return
	}
	// 功能维度以 ctx 里显式注入的标签为准（reply / heartbeat / cron / dreaming ...）。
	//
	// 调用方传进来的 feature 是 **stage 名**（"llm" / "reply"），而额度墙
	// （CostRecordingProvider）读的是 ctx 标签 —— 两套命名若各自落库，
	// 计费看板按功能下钻就永远对不上用户配置的预算键（用户填 "reply"，
	// 表里记的是 "llm"，预算进度恒为 0）。故 ctx 有标签时一律以 ctx 为准，
	// stage 名仅作无标签时的兜底。
	if f := llm.StatsFeatureFromContext(ctx); f != "" {
		feature = f
	}
	botID := ""
	if v, ok := env.Get("bot.id"); ok {
		if s, ok := v.(string); ok {
			botID = s
		}
	}
	modelID := ""
	if model != nil {
		modelID = model.ID
	}
	toolCalls := 0
	steps := len(result.Steps)
	for _, step := range result.Steps {
		toolCalls += len(step.ToolCalls)
	}
	// 请求数 = 本轮编排实际发生的 LLM 调用次数。
	//
	// 一条 UsageMetric 在这里代表**整轮编排**（多步工具循环 = 多次 LLM 调用），
	// 而 Usage 是这些调用的总和。若按 1 个请求入库，「总请求数」被低估、
	// 「平均每请求 token」会虚高一个量级（线上实测 7 万+ token/请求）。
	requests := steps
	if requests <= 0 {
		requests = 1
	}
	recorder.RecordUsage(ctx, llm.UsageMetric{
		BotID:     botID,
		At:        time.Now(),
		Model:     modelID,
		Feature:   feature,
		Channel:   env.Message.Channel,
		Usage:     result.Usage,
		ToolCalls: toolCalls,
		Steps:     steps,
		Requests:  requests,
	})
}

// isContentSafetyError 判断错误是否为平台「内容安全审核」类拒绝（如 BigModel
// 1301 / contentFilter）。这类错误由用户内容触发平台策略，属业务边界而非系统故障，
// 不应记为 ERROR 告警。采用字符串宽松匹配（错误经多层包装后已退化为纯文本，
// 与 workflow/retry_classify.go 的「Loose」哲学一致），仅匹配确定性特征。
func isContentSafetyError(err error) bool {
	if err == nil {
		return false
	}
	var le *llm.LLMError
	if errors.As(err, &le) && le != nil && le.Reason == llm.ErrorReasonContentPolicy {
		return true
	}
	msg := strings.ToLower(err.Error())
	markers := []string{
		`"code":"1301"`, `"code": "1301"`,
		"内容安全审核", "触发平台内容",
		"contentfilter", "content_filter",
	}
	for _, m := range markers {
		if strings.Contains(msg, m) {
			return true
		}
	}
	return false
}
