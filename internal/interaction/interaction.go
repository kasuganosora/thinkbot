// Package interaction 提供「向用户提问—等待用户应答」的进程内交互原语，
// 是跨平台 user_choice 工具的核心枢纽。
//
// 设计意图：
//   - 工具侧（user_choice）注册一个 Question 并用 Wait 阻塞等待用户选择；
//   - 各平台 channel（web / telegram / misskey）收到用户输入后，用统一的
//     Answer 结构调用 Resolve 回填结果并唤醒等待者；
//   - channel 与工具之间只通过 questionID 解耦，不侵入彼此的消息主链路。
//
// 进程内单例（DefaultRegistry）即可满足单租户 bot 的需求：多 bot、多 channel
// 共享同一注册表，以 questionID 全局唯一为前提。
package interaction

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

// Status 是问题的生命周期状态。
//
// 状态机（终态不可逆，任何再次变更都返回 ErrAlreadyResolved）：
//
//	pending --Resolve-->   answered
//	pending --deadline-->  timeout
//	pending --Cancel---->  cancelled
type Status string

const (
	// StatusPending 已注册，等待应答。
	StatusPending Status = "pending"
	// StatusAnswered 已被 Resolve 回填。
	StatusAnswered Status = "answered"
	// StatusTimeout 等待超时。
	StatusTimeout Status = "timeout"
	// StatusCancelled 被主动取消（会话中止等）。
	StatusCancelled Status = "cancelled"
	// StatusInterrupted 等待期间同一会话插入了新用户消息，阻塞被中断。
	// 用于「用户阻塞等待选项时又发来新内容」：旧回合的编排拿旧上下文在跑，
	// 继续等只会基于过时上下文生成回复（LLM 看不到新消息），故中断让旧回合
	// 干净终止，新消息由随后独立触发的编排回合处理。
	StatusInterrupted Status = "interrupted"
)

// Kind 区分问题的用途：普通选择 vs 密钥请求 vs 异步工作流提问。
// 空值等价于 KindChoice，保证已有 user_choice 调用零改动兼容。
type Kind string

const (
	KindChoice        Kind = "choice"
	KindSecret        Kind = "secret"
	KindWorkflowInput Kind = "workflow_input"
)

// Mode 选择模式。
type Mode string

const (
	// ModeSingle 单选：只能选一个选项。
	ModeSingle Mode = "single"
	// ModeMulti 多选：可选多个选项。
	ModeMulti Mode = "multi"
)

// Via 应答来源平台。
type Via string

const (
	ViaWeb      Via = "web"
	ViaTelegram Via = "telegram"
	ViaMisskey  Via = "misskey"
	ViaMastodon Via = "mastodon"
	ViaWecom    Via = "wecom"
)

// IsValidMode 判断 Mode 是否合法。
func IsValidMode(m Mode) bool {
	return m == ModeSingle || m == ModeMulti
}

// IsValidVia 判断 Via 是否合法。
func IsValidVia(v Via) bool {
	switch v {
	case ViaWeb, ViaTelegram, ViaMisskey, ViaMastodon, ViaWecom:
		return true
	}
	return false
}

// 包级错误哨兵：调用方一律用 errors.Is 判断，保证 API 语义稳定。
var (
	// ErrQuestionNotFound 问题不存在（未注册或已清理）。
	ErrQuestionNotFound = errors.New("interaction: 问题不存在")
	// ErrDuplicateID 问题 ID 已注册。
	ErrDuplicateID   = errors.New("interaction: 问题 ID 已注册")
	ErrPendingSecret = errors.New("interaction: 本会话已有待回复的密钥请求；请先完成或发送 /cancel-secret 取消")
	// ErrInvalidQuestion 问题字段非法（ID/正文为空等）。
	ErrInvalidQuestion = errors.New("interaction: 问题字段非法")
	// ErrInvalidOptions 选项数量非法（须 1~8 个）。
	ErrInvalidOptions = errors.New("interaction: 选项数量非法")
	// ErrInvalidMode 模式非法。
	ErrInvalidMode = errors.New("interaction: 模式非法")
	// ErrInvalidVia 应答来源非法。
	ErrInvalidVia = errors.New("interaction: 应答来源非法")
	// ErrInvalidSelected 选中下标非法（越界或单选选了多个）。
	ErrInvalidSelected = errors.New("interaction: 选中下标非法")
	// ErrAlreadyResolved 问题已处于终态，不能再变更。
	ErrAlreadyResolved = errors.New("interaction: 问题已处于终态")
	// ErrTimeout 等待超时。
	ErrTimeout = errors.New("interaction: 等待超时")
	// ErrCancelled 问题已取消。
	ErrCancelled = errors.New("interaction: 问题已取消")
	// ErrInterrupted 等待被同一会话的用户新消息中断。
	ErrInterrupted = errors.New("interaction: 等待被用户新消息中断")
)

const (
	// DefaultTimeoutSecs 是 TimeoutSecs 未设置（0 或负值）时的缺省等待秒数。
	DefaultTimeoutSecs = 600
	// MinOptions / MaxOptions 选项数量的合法区间（1~8）。
	// 上限 8 是三平台的交集约束：Telegram inline keyboard 行列有限，
	// Misskey 纯文本编号列表太长可读性差。
	MinOptions = 1
	MaxOptions = 8
)

// Option 单个候选选项。
type Option struct {
	// ID 选项的稳定标识。注册时留空则由 RegisterQuestion 按序自动补为
	// "o0"、"o1"…… 。
	//
	// 为什么需要 ID：渲染层（web 卡片 / telegram 按钮 callback_data）回填的是
	// 「用户点了哪个选项」，用下标做线传标识很脆——一旦渲染侧与注册侧的选项
	// 顺序不一致就会静默选错项。统一用 ID 线传、由本包负责 ID→下标的翻译，
	// 内部仍以下标为唯一真值（Answer.Selected）。
	ID string `json:"id"`
	// Label 展示文案（必填）。
	Label string `json:"label"`
	// Description 补充说明，可为空。
	Description string `json:"description,omitempty"`
}

// Question 一次向用户提出的问题。
//
// 设计要点：按值传递并在注册时拷贝入注册表，调用方无法绕过锁改动内部状态；
// Status 由 Registry 统一维护（注册时强制置 pending），外部只读。
type Question struct {
	// ID 全局唯一问题 ID（三个平台 channel 用它回填应答）。
	ID string `json:"id"`
	// BotID 归属 bot（路由与审计用）。
	BotID string `json:"botId,omitempty"`
	// ChatID 归属会话空间（web: sessionID / telegram: chatID / misskey: channelID）。
	// 用于校验应答来自同一会话，防止 A 会话的选择 resolve B 会话的问题。
	ChatID string `json:"chatId,omitempty"`
	// WorkflowID / NodeID 仅 KindWorkflowInput 使用：关联挂起的工作流与节点。
	WorkflowID string `json:"workflowId,omitempty"`
	NodeID     string `json:"nodeId,omitempty"`
	// Question 问题正文。
	Question string `json:"question"`
	// Options 候选选项（KindChoice 须 1~8 个；KindWorkflowInput 可选 0~8 个）。
	Options []Option `json:"options,omitempty"`
	// Mode single / multi。
	Mode Mode `json:"mode,omitempty"`
	// InputHint 自由输入框的引导文案，可为空。
	InputHint string `json:"inputHint,omitempty"`
	// TimeoutSecs 等待超时秒数；注册时为 0（或负）则置 DefaultTimeoutSecs。
	TimeoutSecs int `json:"timeoutSecs,omitempty"`
	// Status 状态机快照（由 Registry 维护，注册时读回）。
	Status Status `json:"status,omitempty"`
	// Kind 问题用途。空值按 KindChoice 处理（向后兼容）。
	Kind Kind `json:"kind,omitempty"`
	// SecretName KindSecret 时要登记的密钥名（占位符 {{secret:name}} 中的 name）。
	SecretName string `json:"secretName,omitempty"`
	// SecretForm requires an explicit request-ID submission, never a chat reply.
	SecretForm bool `json:"secretForm,omitempty"`
	// RegisteredAt 注册时刻（unix 秒），供 ConsumeSecret 惰性判定超时。
	RegisteredAt int64 `json:"registeredAt,omitempty"`
}

// validate 校验问题字段（不含 ID 唯一性，那由 Registry 检查）。
func (q *Question) validate() error {
	if q.ID == "" || q.Question == "" {
		return fmt.Errorf("%w: ID 与问题正文均不能为空", ErrInvalidQuestion)
	}
	if q.Kind == KindSecret {
		if q.SecretName == "" {
			return fmt.Errorf("%w: 密钥请求缺少 SecretName", ErrInvalidQuestion)
		}
		return nil
	}
	if q.Kind == KindWorkflowInput {
		if len(q.Options) > MaxOptions {
			return fmt.Errorf("%w: 工作流提问最多 %d 个选项，实际 %d 个",
				ErrInvalidOptions, MaxOptions, len(q.Options))
		}
		for i, opt := range q.Options {
			if opt.Label == "" {
				return fmt.Errorf("%w: 第 %d 个选项缺少 label", ErrInvalidQuestion, i)
			}
		}
		if q.Mode == "" {
			q.Mode = ModeSingle
		}
		if !IsValidMode(q.Mode) {
			return fmt.Errorf("%w: %q", ErrInvalidMode, q.Mode)
		}
		return nil
	}
	if len(q.Options) < MinOptions || len(q.Options) > MaxOptions {
		return fmt.Errorf("%w: 须为 %d~%d 个，实际 %d 个",
			ErrInvalidOptions, MinOptions, MaxOptions, len(q.Options))
	}
	for i, opt := range q.Options {
		if opt.Label == "" {
			return fmt.Errorf("%w: 第 %d 个选项缺少 label", ErrInvalidQuestion, i)
		}
	}
	if !IsValidMode(q.Mode) {
		return fmt.Errorf("%w: %q", ErrInvalidMode, q.Mode)
	}
	return nil
}

// Answer 用户应答的统一结构，各平台解析后统一回填。
type Answer struct {
	// Selected 选中的选项下标列表（0 起）。可为空（用户只填了自定义输入）。
	Selected []int `json:"selected,omitempty"`
	// CustomInput 用户自由输入的文本，可为空。
	CustomInput string `json:"customInput,omitempty"`
	// Via 应答来源平台。
	Via Via `json:"via,omitempty"`
}

// validate 校验应答与问题匹配（下标越界、单选多选）。
func (a *Answer) validate(q *Question) error {
	if !IsValidVia(a.Via) {
		return fmt.Errorf("%w: %q", ErrInvalidVia, a.Via)
	}
	if len(a.Selected) == 0 && a.CustomInput == "" {
		return fmt.Errorf("%w: 未选择任何选项且无自定义输入", ErrInvalidSelected)
	}
	seen := make(map[int]bool, len(a.Selected))
	for _, idx := range a.Selected {
		if idx < 0 || idx >= len(q.Options) {
			return fmt.Errorf("%w: 下标 %d 越界（共 %d 个选项）",
				ErrInvalidSelected, idx, len(q.Options))
		}
		if seen[idx] {
			return fmt.Errorf("%w: 下标 %d 重复", ErrInvalidSelected, idx)
		}
		seen[idx] = true
	}
	if q.Mode == ModeSingle && len(a.Selected) > 1 {
		return fmt.Errorf("%w: 单选模式下选了 %d 个", ErrInvalidSelected, len(a.Selected))
	}
	return nil
}

// entry 是注册表中单个问题的完整状态。
type entry struct {
	question Question
	// registeredAt 精确注册时刻（保留纳秒/单调时钟），避免 Unix 秒级截断导致短超时提前最多 1s 触发。
	registeredAt time.Time
	// done 应答/超时/取消时关闭，唤醒所有等待者（close 广播语义）。
	done chan struct{}
	// answer 终态为 answered 时的应答内容（在 done 关闭前写入）。
	answer Answer
}

type resolvedHook struct {
	id uint64
	fn func(Question, Answer)
}

// Registry 是问题等待注册表（并发安全）。
//
// 每个问题一个 entry：Resolve/超时/取消在锁内置终态并关闭 done channel，
// Wait 阻塞在 done 上，天然支持多个等待者同时被唤醒。
type Registry struct {
	mu      sync.Mutex
	entries map[string]*entry
	// sessionQuestions 按会话（botID\x00chatID）索引其 pending 问题，
	// 用于「用户插入新消息时中断该会话所有 pending choice」。
	sessionQuestions map[string][]string
	// store 可选持久化存储（SQLite），用于重启恢复未过期 pending 问题与原子作答落库。
	store Store
	// nextHookID 与 onResolved 维护作答完成后的异步订阅钩子。
	nextHookID uint64
	onResolved []resolvedHook
}

// PollCreator 是平台原生的投票创建函数。
// 各 channel（如 Misskey）在启动时注册自己的实现，
// user_choice 工具对非 web 平台调用此函数创建原生投票帖
// （而非返回 unsupported 降级为纯文本）。
//
// 参数与 MisskeyChannel.CreatePollNote 签名一致：
//
//	ctx: 上下文
//	question: 题目文本
//	replyID: 回复目标帖子 ID（可选）
//	options: 选项文本列表
//	multiple: 是否多选
//	timeoutSecs: 过期时间（秒）
//	questionID: 关联的 interaction questionID
//
// 返回新建帖子 ID（noteID），用于日志和追踪。
type PollCreator func(ctx context.Context, question, replyID string, options []string, multiple bool, timeoutSecs int, questionID string) (string, error)

// pollCreators 按 platform 注册的投票创建器（如 "misskey" → MisskeyChannel.CreatePollNote）。
var (
	pollCreatorsMu sync.RWMutex
	pollCreators   map[string]PollCreator
)

func init() {
	pollCreators = make(map[string]PollCreator)
}

// RegisterPollCreator 为指定 platform 注册投票创建器。
// 覆盖已有注册（同 platform 后注册胜出）。
func RegisterPollCreator(platform string, fn PollCreator) {
	pollCreatorsMu.Lock()
	pollCreators[platform] = fn
	pollCreatorsMu.Unlock()
}

// GetPollCreator 查找指定 platform 的投票创建器。未注册返回 nil。
func GetPollCreator(platform string) PollCreator {
	pollCreatorsMu.RLock()
	defer pollCreatorsMu.RUnlock()
	return pollCreators[platform]
}

// NewRegistry 创建注册表。
func NewRegistry() *Registry {
	return &Registry{
		entries:          make(map[string]*entry),
		sessionQuestions: make(map[string][]string),
	}
}

// sessionKey 生成会话索引键（botID\x00chatID）。用不可见分隔符避免
// botID/chatID 拼接歧义（如 "ab"+"c" 与 "a"+"bc" 碰撞）。
func sessionKey(botID, chatID string) string {
	return botID + "\x00" + chatID
}

// removeSessionQuestionLocked 在持锁状态下从会话索引中移除一个问题。
// key 不存在或问题不在列表中则安全无操作。
func (r *Registry) removeSessionQuestionLocked(key, qid string) {
	ids := r.sessionQuestions[key]
	if len(ids) == 0 {
		return
	}
	out := ids[:0]
	kept := false
	for _, id := range ids {
		if id == qid {
			kept = true
			continue
		}
		out = append(out, id)
	}
	if !kept {
		return
	}
	if len(out) == 0 {
		delete(r.sessionQuestions, key)
	} else {
		r.sessionQuestions[key] = out
	}
}

// defaultRegistry 是进程内共享注册表。
// 单租户单进程部署下足够；工具与 channel 都通过它交互。
var (
	defaultRegistryOnce sync.Once
	defaultRegistry     *Registry
)

// Default 返回进程级单例注册表。
func Default() *Registry {
	defaultRegistryOnce.Do(func() {
		defaultRegistry = NewRegistry()
	})
	return defaultRegistry
}

// SetStore 绑定持久化存储，并从存储恢复所有尚未过期的 pending 问题到内存表
// （已过期的 pending 行会被原子标记为 timeout）。
// 传入 nil 可解绑持久化存储（主要用于测试清理）。
func (r *Registry) SetStore(s Store) (restored int, expired int, err error) {
	r.mu.Lock()
	r.store = s
	r.mu.Unlock()
	if s == nil {
		return 0, 0, nil
	}
	pending, expCount, err := s.LoadPending(time.Now())
	if err != nil {
		return 0, expCount, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, q := range pending {
		if _, exists := r.entries[q.ID]; exists {
			continue
		}
		if q.TimeoutSecs <= 0 {
			q.TimeoutSecs = DefaultTimeoutSecs
		}
		q.Status = StatusPending
		opts := make([]Option, len(q.Options))
		copy(opts, q.Options)
		for i := range opts {
			if opts[i].ID == "" {
				opts[i].ID = fmt.Sprintf("o%d", i)
			}
		}
		q.Options = opts
		var regTime time.Time
		if q.RegisteredAt > 0 {
			regTime = time.Unix(q.RegisteredAt, 0)
		}
		r.entries[q.ID] = &entry{question: q, registeredAt: regTime, done: make(chan struct{})}
		key := sessionKey(q.BotID, q.ChatID)
		r.sessionQuestions[key] = append(r.sessionQuestions[key], q.ID)
		restored++
	}
	return restored, expCount, nil
}

// OnResolved 注册一个在问题被成功作答（Resolve / ResolveFrom）后触发的回调，
// 返回取消订阅函数（用于测试或 Bot 停止时清理）。回调在释放注册表锁后同步调用。
func (r *Registry) OnResolved(fn func(Question, Answer)) func() {
	if fn == nil {
		return func() {}
	}
	r.mu.Lock()
	r.nextHookID++
	id := r.nextHookID
	r.onResolved = append(r.onResolved, resolvedHook{id: id, fn: fn})
	r.mu.Unlock()
	return func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		for i, h := range r.onResolved {
			if h.id == id {
				r.onResolved = append(r.onResolved[:i], r.onResolved[i+1:]...)
				return
			}
		}
	}
}

func entryRegisteredTime(e *entry) time.Time {
	if e == nil {
		return time.Time{}
	}
	if !e.registeredAt.IsZero() && (e.question.RegisteredAt == 0 || e.registeredAt.Unix() == e.question.RegisteredAt) {
		return e.registeredAt
	}
	if e.question.RegisteredAt > 0 {
		return time.Unix(e.question.RegisteredAt, 0)
	}
	return e.registeredAt
}

func isEntryExpired(e *entry, now time.Time) bool {
	if e == nil || e.question.TimeoutSecs <= 0 {
		return false
	}
	regTime := entryRegisteredTime(e)
	return !regTime.IsZero() && now.Sub(regTime) > time.Duration(e.question.TimeoutSecs)*time.Second
}

// RegisterQuestion 注册问题并返回注册后的快照（含规范化后的 TimeoutSecs
// 与初始 Status）。ID 重复或字段非法返回错误。
func (r *Registry) RegisterQuestion(q Question) (Question, error) {
	if err := q.validate(); err != nil {
		return Question{}, err
	}
	if q.TimeoutSecs <= 0 {
		q.TimeoutSecs = DefaultTimeoutSecs
	}
	q.Status = StatusPending
	now := time.Now()
	regTime := now
	if q.RegisteredAt <= 0 {
		q.RegisteredAt = now.Unix()
	} else {
		regTime = time.Unix(q.RegisteredAt, 0)
	}

	var expiredSecrets []string
	r.mu.Lock()
	if _, exists := r.entries[q.ID]; exists {
		r.mu.Unlock()
		return Question{}, fmt.Errorf("%w: %s", ErrDuplicateID, q.ID)
	}
	// A reply has no request ID, so only one pending secret can be unambiguous.
	if q.Kind == KindSecret {
		key := sessionKey(q.BotID, q.ChatID)
		for _, id := range append([]string(nil), r.sessionQuestions[key]...) {
			e := r.entries[id]
			if e == nil || e.question.Kind != KindSecret || e.question.Status != StatusPending {
				continue
			}
			if !isEntryExpired(e, now) {
				r.mu.Unlock()
				return Question{}, ErrPendingSecret
			}
			e.question.Status = StatusTimeout
			close(e.done)
			r.removeSessionQuestionLocked(key, id)
			delete(r.entries, id)
			expiredSecrets = append(expiredSecrets, id)
		}
	}
	// 拷贝 Options 切片，隔离调用方后续修改。
	opts := make([]Option, len(q.Options))
	copy(opts, q.Options)
	// 补齐缺失的选项 ID：渲染层与回填链路都以 ID 为线传标识，绝不能为空。
	for i := range opts {
		if opts[i].ID == "" {
			opts[i].ID = fmt.Sprintf("o%d", i)
		}
	}
	q.Options = opts
	r.entries[q.ID] = &entry{question: q, registeredAt: regTime, done: make(chan struct{})}
	// 登记到会话索引：供 InterruptBySession 在用户插话时快速定位并中断本会话
	// 所有 pending 问题。
	key := sessionKey(q.BotID, q.ChatID)
	r.sessionQuestions[key] = append(r.sessionQuestions[key], q.ID)
	store := r.store
	r.mu.Unlock()

	if store != nil {
		for _, sid := range expiredSecrets {
			_, _ = store.ResolveQuestion(sid, KindSecret, StatusTimeout, nil)
		}
		if err := store.SaveQuestion(q); err != nil {
			// 回滚内存登记，确保内存与持久化存储一致。
			r.mu.Lock()
			if cur, ok := r.entries[q.ID]; ok && cur.question.Status == StatusPending {
				cur.question.Status = StatusCancelled
				close(cur.done)
				r.removeSessionQuestionLocked(key, q.ID)
				delete(r.entries, q.ID)
			}
			r.mu.Unlock()
			return Question{}, fmt.Errorf("interaction: persist question %s: %w", q.ID, err)
		}
	}
	return q, nil
}

// SecretReplyChatID scopes browser requests to a conversation as well as a user.
// Non-web platforms already identify the conversation in chatID. An empty result
// means a web caller lacks the required session and must not register/consume.
func SecretReplyChatID(chatID, sessionID string) string {
	if !strings.HasPrefix(chatID, "web:") {
		return chatID
	}
	if sessionID == "" {
		return ""
	}
	return chatID + "\x00" + sessionID
}

// ConsumeSecret 尝试把 text 作为该会话某个 pending 密钥请求的应答消费掉。
// 命中时原子置 answered 并唤醒等待者，返回登记的密钥名；未命中返回 ("", false)。
//
// 由入站网关在 InterruptBySession 之前调用：命中后调用方不应再把消息投递进
// pipeline（明文绝不能进 LLM 上下文）。内部消费不走 Answer.validate（密钥请求
// 没有选项语义），但仍在同一把锁内完成，避免与 InterruptBySession 竞态。
func (r *Registry) ConsumeSecret(botID, chatID, text string) (string, bool) {
	name, expired, ok := r.TakeSecretReply(botID, chatID, text)
	if !ok || expired {
		return "", false
	}
	return name, true
}

// TakeSecretReply claims the next reply atomically. Even an expired request
// claims one reply for safe disposal: a late credential must not become chat.
func (r *Registry) TakeSecretReply(botID, chatID, text string) (name string, expired, ok bool) {
	key := sessionKey(botID, chatID)
	var (
		store  Store
		hitID  string
		status Status
	)
	r.mu.Lock()
	for _, qid := range append([]string(nil), r.sessionQuestions[key]...) {
		e := r.entries[qid]
		if e == nil || e.question.Kind != KindSecret || e.question.Status != StatusPending || e.question.SecretForm {
			continue
		}
		expired = isEntryExpired(e, time.Now())
		if expired {
			e.question.Status = StatusTimeout
		} else {
			e.answer = Answer{CustomInput: text}
			e.question.Status = StatusAnswered
		}
		status = e.question.Status
		hitID = qid
		name = e.question.SecretName
		store = r.store
		close(e.done)
		r.removeSessionQuestionLocked(key, qid)
		delete(r.entries, qid)
		ok = true
		break
	}
	r.mu.Unlock()
	// 安全铁律：KindSecret 仅更新状态，绝不持久化明文答案（ans 恒传 nil）。
	if ok && store != nil {
		_, _ = store.ResolveQuestion(hitID, KindSecret, status, nil)
	}
	return name, expired, ok
}

// ClaimSecretForm atomically authenticates and completes one browser request.
// Unknown IDs (including after a restart), other owners, IM requests and expired
// requests cannot turn submitted text into ordinary chat. The value is not stored here.
func (r *Registry) ClaimSecretForm(id, botID, chatID string, cancel bool) (Question, error) {
	r.mu.Lock()
	e := r.entries[id]
	if e == nil || e.question.Kind != KindSecret || !e.question.SecretForm || e.question.BotID != botID || e.question.ChatID != chatID || chatID == "" {
		r.mu.Unlock()
		return Question{}, ErrQuestionNotFound
	}
	if e.question.Status != StatusPending {
		r.mu.Unlock()
		return Question{}, ErrAlreadyResolved
	}
	expired := isEntryExpired(e, time.Now())
	switch {
	case cancel:
		e.question.Status = StatusCancelled
	case expired:
		e.question.Status = StatusTimeout
	default:
		e.question.Status = StatusAnswered
	}
	status := e.question.Status
	snap := e.question
	store := r.store
	close(e.done)
	r.removeSessionQuestionLocked(sessionKey(botID, chatID), id)
	delete(r.entries, id)
	r.mu.Unlock()

	if store != nil {
		_, _ = store.ResolveQuestion(id, KindSecret, status, nil)
	}
	if expired && !cancel {
		return Question{}, ErrTimeout
	}
	return snap, nil
}

// CancelSecret cancels only the current session's pending secret request.
// It also cleans an expired request so users can explicitly leave secret mode.
func (r *Registry) CancelSecret(botID, chatID string) (string, bool) {
	key := sessionKey(botID, chatID)
	var (
		store Store
		hitID string
		name  string
		ok    bool
	)
	r.mu.Lock()
	for _, id := range append([]string(nil), r.sessionQuestions[key]...) {
		e := r.entries[id]
		if e == nil || e.question.Kind != KindSecret || e.question.Status != StatusPending {
			continue
		}
		e.question.Status = StatusCancelled
		hitID = id
		name = e.question.SecretName
		store = r.store
		close(e.done)
		r.removeSessionQuestionLocked(key, id)
		delete(r.entries, id)
		ok = true
		break
	}
	r.mu.Unlock()
	if ok && store != nil {
		_, _ = store.ResolveQuestion(hitID, KindSecret, StatusCancelled, nil)
	}
	return name, ok
}

// HasPendingSecret 报告该会话是否有尚未过期的 pending 密钥请求（只读，不消费）。
// 供渠道在打日志 / 合并引用之前判断要不要先走密钥拦截。
func (r *Registry) HasPendingSecret(botID, chatID string) bool {
	key := sessionKey(botID, chatID)
	now := time.Now()
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, qid := range r.sessionQuestions[key] {
		e, ok := r.entries[qid]
		if !ok || e.question.Kind != KindSecret || e.question.Status != StatusPending {
			continue
		}
		if isEntryExpired(e, now) {
			continue
		}
		return true
	}
	return false
}

// Lookup 返回问题的只读快照（不存在返回 ErrQuestionNotFound）。
// 对无活跃 Wait 协程守护的异步问题（如 KindWorkflowInput）执行惰性过期检查。
func (r *Registry) Lookup(questionID string) (Question, error) {
	var expiredStore Store
	var expiredKind Kind
	r.mu.Lock()
	e, ok := r.entries[questionID]
	if !ok {
		r.mu.Unlock()
		return Question{}, fmt.Errorf("%w: %s", ErrQuestionNotFound, questionID)
	}
	if e.question.Status == StatusPending && isEntryExpired(e, time.Now()) {
		e.question.Status = StatusTimeout
		if key := sessionKey(e.question.BotID, e.question.ChatID); key != "" {
			r.removeSessionQuestionLocked(key, questionID)
		}
		close(e.done)
		expiredStore = r.store
		expiredKind = e.question.Kind
	}
	// 必须在锁内拷贝 Status 与 Options：Resolve/finalize 会写 Status，
	// 解锁后再读 e.question 会与并发 Resolve 形成 data race。
	snap := e.question
	opts := make([]Option, len(snap.Options))
	copy(opts, snap.Options)
	r.mu.Unlock()
	if expiredStore != nil {
		_, _ = expiredStore.ResolveQuestion(questionID, expiredKind, StatusTimeout, nil)
	}
	snap.Options = opts
	return snap, nil
}

// Resolve 回填应答并唤醒所有等待者。
//
// 已处于终态（answered/timeout/cancelled）返回 ErrAlreadyResolved；
// 校验失败返回对应错误且不改状态。
func (r *Registry) Resolve(questionID string, ans Answer) error {
	return r.resolveWithOwner(questionID, "", ans)
}

// ResolveFrom 是带「会话归属校验」的 Resolve：只有来自问题所属会话空间的
// 应答才被接受。
//
// 为什么必须有这道校验：questionID 会随事件流下发到渲染层，若回填接口只认
// questionID，任何登录态请求都能替别的会话作答（A 会话的人替 B 会话点选）。
// chatID 传空表示调用方无法提供会话上下文（如内部调用），此时退回 Resolve
// 的行为——**注意这是宽松分支，对外接口必须传值**。
func (r *Registry) ResolveFrom(questionID, chatID string, ans Answer) error {
	return r.resolveWithOwner(questionID, chatID, ans)
}

func (r *Registry) resolveWithOwner(questionID, chatID string, ans Answer) error {
	r.mu.Lock()
	snap, storedAns, store, hooks, err := r.applyLocked(questionID, ans, chatID)
	r.mu.Unlock()
	if err != nil {
		if errors.Is(err, ErrTimeout) && store != nil {
			_, _ = store.ResolveQuestion(questionID, snap.Kind, StatusTimeout, nil)
		}
		return err
	}
	if store != nil {
		var ansPtr *Answer
		if snap.Kind != KindSecret {
			ansCopy := storedAns
			ansPtr = &ansCopy
		}
		_, _ = store.ResolveQuestion(questionID, snap.Kind, StatusAnswered, ansPtr)
	}
	for _, h := range hooks {
		h.fn(snap, storedAns)
	}
	return nil
}

// applyLocked 在持锁状态下校验并回填应答。
// chatID 非空时做会话归属校验：Question.ChatID 为空则跳过（老数据/非会话场景），
// 有则必须相等。ChatID 校验与 apply 在同一把锁内完成，避免
// 「先检查再 Resolve」窗口里被偷来的 questionID 抢先回填。
func (r *Registry) applyLocked(questionID string, ans Answer, chatID string) (Question, Answer, Store, []resolvedHook, error) {
	e, ok := r.entries[questionID]
	if !ok {
		return Question{}, Answer{}, nil, nil, fmt.Errorf("%w: %s", ErrQuestionNotFound, questionID)
	}
	if chatID != "" {
		want := e.question.ChatID
		if want != "" && want != chatID {
			return Question{}, Answer{}, nil, nil, fmt.Errorf("%w: 应答来自会话 %q，问题属于会话 %q",
				ErrQuestionNotFound, chatID, want)
		}
	}
	if e.question.Status != StatusPending {
		return Question{}, Answer{}, nil, nil, fmt.Errorf("%w: 当前状态 %s", ErrAlreadyResolved, e.question.Status)
	}
	if isEntryExpired(e, time.Now()) {
		e.question.Status = StatusTimeout
		if key := sessionKey(e.question.BotID, e.question.ChatID); key != "" {
			r.removeSessionQuestionLocked(key, questionID)
		}
		close(e.done)
		return e.question, Answer{}, r.store, nil, ErrTimeout
	}
	if err := ans.validate(&e.question); err != nil {
		return Question{}, Answer{}, nil, nil, err
	}
	sel := make([]int, len(ans.Selected))
	copy(sel, ans.Selected)
	storedAns := Answer{Selected: sel, CustomInput: ans.CustomInput, Via: ans.Via}
	e.answer = storedAns
	e.question.Status = StatusAnswered
	if key := sessionKey(e.question.BotID, e.question.ChatID); key != "" {
		r.removeSessionQuestionLocked(key, questionID)
	}
	close(e.done)

	snap := e.question
	opts := make([]Option, len(snap.Options))
	copy(opts, snap.Options)
	snap.Options = opts

	hooks := make([]resolvedHook, len(r.onResolved))
	copy(hooks, r.onResolved)
	return snap, storedAns, r.store, hooks, nil
}

// IndicesForOptionIDs 把渲染层回填的选项 ID 列表翻译成内部下标列表。
//
// 未知 ID 一律报 ErrInvalidSelected —— 静默丢弃会让用户「点了却没生效」，
// 比直接报错难查得多。
func (r *Registry) IndicesForOptionIDs(questionID string, ids []string) ([]int, error) {
	q, err := r.Lookup(questionID)
	if err != nil {
		return nil, err
	}
	index := make(map[string]int, len(q.Options))
	for i, opt := range q.Options {
		index[opt.ID] = i
	}
	out := make([]int, 0, len(ids))
	for _, id := range ids {
		idx, ok := index[id]
		if !ok {
			return nil, fmt.Errorf("%w: 未知选项 ID %q", ErrInvalidSelected, id)
		}
		out = append(out, idx)
	}
	return out, nil
}

// Cancel 主动取消问题（会话中止等场景），等待者收到 ErrCancelled。
// 已是终态时返回 ErrAlreadyResolved，不存在返回 ErrQuestionNotFound。
func (r *Registry) Cancel(questionID string) error {
	return r.finalize(questionID, StatusCancelled)
}

// Wait 阻塞等待问题到达终态，返回终态快照与应答（仅 answered 态有意义）。
//
// 超时语义：本方法用 ctx 控制等待，同时以问题自身的 TimeoutSecs 为上限——
// 到达问题超时上限时置 timeout 终态（谁先到算谁）；ctx 取消同样会取消问题
// （工具的执行 ctx 被中止意味着本轮编排已终止，继续等待没有意义）。
func (r *Registry) Wait(ctx context.Context, questionID string) (Question, Answer, error) {
	r.mu.Lock()
	e, ok := r.entries[questionID]
	if !ok {
		r.mu.Unlock()
		return Question{}, Answer{}, fmt.Errorf("%w: %s", ErrQuestionNotFound, questionID)
	}
	budget := time.Duration(e.question.TimeoutSecs) * time.Second
	if regTime := entryRegisteredTime(e); budget > 0 && !regTime.IsZero() {
		elapsed := time.Since(regTime)
		if elapsed >= budget {
			budget = time.Millisecond
		} else {
			budget -= elapsed
		}
	}
	r.mu.Unlock()

	if budget > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, budget)
		defer cancel()
	}

	select {
	case <-e.done:
		// 终态：answered / timeout / cancelled。
		r.mu.Lock()
		snap := e.question
		opts := make([]Option, len(snap.Options))
		copy(opts, snap.Options)
		snap.Options = opts
		ans := e.answer
		sel := make([]int, len(ans.Selected))
		copy(sel, ans.Selected)
		ans.Selected = sel
		status := snap.Status
		r.mu.Unlock()
		switch status {
		case StatusAnswered:
			return snap, ans, nil
		case StatusCancelled:
			return snap, Answer{}, ErrCancelled
		case StatusInterrupted:
			return snap, Answer{}, ErrInterrupted
		default: // StatusTimeout
			return snap, Answer{}, ErrTimeout
		}
	case <-ctx.Done():
		// 等待方 ctx 结束：编排被中止，或等待预算（问题自身 TimeoutSecs /
		// 外层 deadline）先于用户作答到达。此时必须把问题落到终态，否则
		// 注册表里会留下永远 pending 的悬挂条目。
		//
		// 终态语义按原因区分：deadline 到了是 timeout，主动取消是 cancelled
		// （此前一律走 Cancel 置 cancelled，与包头状态机文档不符，
		//  且让「超时」与「被中止」在监控上不可区分）。
		err := ctx.Err()
		status := StatusCancelled
		timedOut := errors.Is(err, context.DeadlineExceeded)
		if timedOut {
			status = StatusTimeout
		}
		// 竞态兜底：用户可能正好在 ctx 结束的同一瞬间完成 Resolve。
		// 那种情况下问题已是 answered，绝不能把它改写成超时并丢弃应答
		// ——用户明明点了，回合却告诉模型「超时」是最难查的一类错。
		if ferr := r.finalize(questionID, status); errors.Is(ferr, ErrAlreadyResolved) {
			r.mu.Lock()
			snap := e.question
			ans := e.answer
			r.mu.Unlock()
			if snap.Status == StatusAnswered {
				return snap, ans, nil
			}
			if snap.Status == StatusInterrupted {
				return snap, Answer{}, ErrInterrupted
			}
		}
		if timedOut {
			return Question{ID: questionID}, Answer{}, ErrTimeout
		}
		return Question{ID: questionID}, Answer{}, fmt.Errorf("%w: %v", ErrCancelled, err)
	}
}

// finalize 把 pending 问题置为指定终态并唤醒等待者。
// 已是终态返回 ErrAlreadyResolved，不存在返回 ErrQuestionNotFound。
func (r *Registry) finalize(questionID string, status Status) error {
	r.mu.Lock()
	e, ok := r.entries[questionID]
	if !ok {
		r.mu.Unlock()
		return fmt.Errorf("%w: %s", ErrQuestionNotFound, questionID)
	}
	if e.question.Status != StatusPending {
		r.mu.Unlock()
		return fmt.Errorf("%w: 当前状态 %s", ErrAlreadyResolved, e.question.Status)
	}
	e.question.Status = status
	kind := e.question.Kind
	if key := sessionKey(e.question.BotID, e.question.ChatID); key != "" {
		r.removeSessionQuestionLocked(key, questionID)
	}
	close(e.done)
	store := r.store
	r.mu.Unlock()

	if store != nil {
		_, _ = store.ResolveQuestion(questionID, kind, status, nil)
	}
	return nil
}

// cleanup 移除已到终态的问题条目（当前由后续按需清理，保持注册表不膨胀；
// pending 问题绝不能被清理，否则等待者永远阻塞在无人的 entry 上）。
func (r *Registry) cleanup(questionID string) {
	r.mu.Lock()
	if e, ok := r.entries[questionID]; ok && e.question.Status != StatusPending {
		delete(r.entries, questionID)
	}
	r.mu.Unlock()
}

// CleanupFinal 移除指定问题（仅终态可移除）。供工具在 Wait 返回后调用，
// 防止长跑进程的注册表无限增长。
func (r *Registry) CleanupFinal(questionID string) {
	r.cleanup(questionID)
}

// InterruptBySession 中断指定会话（botID+chatID）下所有 pending 的回合内选择问题。
//
// 用于「用户阻塞等待选择期间，又在同一会话插入新消息」的场景：此时旧回合的
// 编排仍持有旧上下文在跑，继续等待只会基于过时的上下文生成回复（LLM 根本没看到
// 新消息）。中断阻塞让旧回合干净终止，新消息由随后独立触发的编排回合正常处理。
//
// 仅中断回合内同步等待的普通 KindChoice（含历史空 Kind），刻意跳过：
//   - KindSecret（非阻塞密钥请求，防止追问导致后续密钥明文进 LLM）
//   - KindWorkflowInput（后台异步工作流挂起提问，用户继续聊天不应误杀后台任务）
func (r *Registry) InterruptBySession(botID, chatID string) int {
	key := sessionKey(botID, chatID)
	r.mu.Lock()
	all := r.sessionQuestions[key]
	if len(all) == 0 {
		r.mu.Unlock()
		return 0
	}
	var qids, keep []string
	for _, qid := range all {
		if e, ok := r.entries[qid]; ok && e.question.Status == StatusPending &&
			(e.question.Kind == KindSecret || e.question.Kind == KindWorkflowInput) {
			keep = append(keep, qid)
			continue
		}
		qids = append(qids, qid)
	}
	// 清空该会话待中断列表：后续新问题会重新进入索引，属另一轮交互。
	if len(keep) > 0 {
		r.sessionQuestions[key] = keep
	} else {
		delete(r.sessionQuestions, key)
	}
	r.mu.Unlock()

	n := 0
	for _, qid := range qids {
		// finalize 落到 interrupted 终态并关闭 done 唤醒等待者；已是终态（竞态）
		// 则跳过。终态后立即从 entries 清理，避免长跑进程注册表泄漏。
		if r.finalize(qid, StatusInterrupted) == nil {
			n++
		}
		r.cleanup(qid)
	}
	return n
}

// AbortPending 取消仍处于 pending 的问题并立刻从注册表移除。
// 用于投票/消息创建失败：CleanupFinal 对 pending 是空操作（不能直接删 pending，
// 否则 Wait 会永远卡在无人关闭的 done 上），必须先 Cancel 落到终态再清理。
func (r *Registry) AbortPending(questionID string) {
	_ = r.Cancel(questionID)
	r.CleanupFinal(questionID)
}

// PendingCount 返回当前 pending 的问题数（测试与监控用）。
func (r *Registry) PendingCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, e := range r.entries {
		if e.question.Status == StatusPending {
			n++
		}
	}
	return n
}
