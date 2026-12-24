package workflow

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/kasuganosora/thinkbot/agent/outbound"
	"github.com/kasuganosora/thinkbot/internal/interaction"
	"github.com/kasuganosora/thinkbot/util/errs"
)

// defaultWorkflowInputTimeoutSecs 是工作流挂起等待用户输入的默认过期时长（24 小时）。
const defaultWorkflowInputTimeoutSecs = 24 * 3600

// AnswerInputRequest 描述提交给处于 awaiting_input 工作流的用户作答。
type AnswerInputRequest struct {
	SelectedIDs []string `json:"selectedIds,omitempty"`
	FreeText    string   `json:"freeText,omitempty"`
	Via         string   `json:"via,omitempty"`
}

// AnswerInputResult 描述工作流作答与自动恢复结果。
type AnswerInputResult struct {
	WorkflowID string         `json:"workflowId"`
	QuestionID string         `json:"questionId"`
	Status     WorkflowStatus `json:"status"`
	Resumed    bool           `json:"resumed"`
}

// SetBotID 记录该 Manager 归属的 BotID，用于多 Bot 环境下精确过滤全局 interaction.OnResolved 回调。
func (m *Manager) SetBotID(botID string) {
	m.mu.Lock()
	m.botID = strings.TrimSpace(botID)
	m.mu.Unlock()
}

// SetBotFilter 为未绑定单一 BotID 的兜底 Manager 设置可选过滤谓词，防止抢跑已有专属引擎接管的 Bot 问题。
func (m *Manager) SetBotFilter(fn func(botID string) bool) {
	m.mu.Lock()
	m.botFilter = fn
	m.mu.Unlock()
}

// Close 释放 Manager 订阅的全局回调资源（如 interaction.OnResolved），供 Bot 停止或测试清理调用。
func (m *Manager) Close() {
	m.closed.Store(true)
	m.mu.Lock()
	unsub := m.unsubInteraction
	m.unsubInteraction = nil
	m.mu.Unlock()
	if unsub != nil {
		unsub()
	}
}

// workflowInteractionChatID 从工作流来源推导 interaction.Question.ChatID，
// 与 api/handler_user_choice.go 的 webChatID 命名保持一致（web:<userID>）。
func workflowInteractionChatID(wf *Workflow) string {
	if wf == nil || wf.Origin == nil {
		return ""
	}
	if wf.Origin.ChannelType == "web" && wf.Origin.UserID != "" {
		return "web:" + wf.Origin.UserID
	}
	return wf.Origin.ChatID
}

func buildInteractionQuestionForWorkflow(wf *Workflow) (interaction.Question, []string, bool) {
	if wf == nil || wf.PendingInput == nil {
		return interaction.Question{}, nil, false
	}
	req := wf.PendingInput
	if req.QuestionID == "" {
		req.QuestionID = generateInputQuestionID(wf.ID, req.NodeID)
	}

	opts := make([]interaction.Option, 0, len(req.Options))
	labels := make([]string, 0, len(req.Options))
	for i, o := range req.Options {
		id := o.ID
		if id == "" {
			id = fmt.Sprintf("o%d", i)
		}
		opts = append(opts, interaction.Option{
			ID:          id,
			Label:       o.Label,
			Description: o.Description,
		})
		labels = append(labels, o.Label)
	}

	var registeredAt int64
	if !req.RequestedAt.IsZero() {
		registeredAt = req.RequestedAt.Unix()
	}
	return interaction.Question{
		ID:           req.QuestionID,
		BotID:        wf.BotID,
		ChatID:       workflowInteractionChatID(wf),
		WorkflowID:   wf.ID,
		NodeID:       req.NodeID,
		Question:     req.Question,
		Options:      opts,
		Mode:         interaction.ModeSingle,
		InputHint:    req.InputHint,
		TimeoutSecs:  defaultWorkflowInputTimeoutSecs,
		RegisteredAt: registeredAt,
		Kind:         interaction.KindWorkflowInput,
	}, labels, true
}

// registerPendingInput 在工作流已落盘 WorkflowAwaitingInput 且 m.running 清理完毕后，
// 向 interaction.Default() 注册 KindWorkflowInput 问题、按需触发非 Web 原生投票并发布事件。
func (m *Manager) registerPendingInput(ctx context.Context, wf *Workflow) {
	q, labels, ok := buildInteractionQuestionForWorkflow(wf)
	if !ok {
		return
	}
	req := wf.PendingInput

	reg := interaction.Default()
	if _, err := reg.RegisterQuestion(q); err != nil && !errors.Is(err, interaction.ErrDuplicateID) {
		m.logger.Warnw("failed to register workflow awaiting_input question",
			"workflow_id", wf.ID, "question_id", req.QuestionID, "error", err)
	}

	// Telegram / Misskey 等非 Web 平台若有候选选项，复用已注册的原生投票/按钮创建器。
	if wf.Origin != nil && len(labels) > 0 && wf.Origin.ChannelType != "" && wf.Origin.ChannelType != "web" {
		if creator := interaction.GetPollCreator(wf.Origin.ChannelType); creator != nil {
			if _, err := creator(ctx, req.Question, wf.Origin.ChatID, labels, false, q.TimeoutSecs, q.ID); err != nil {
				m.logger.Warnw("failed to create native poll for workflow awaiting_input",
					"workflow_id", wf.ID, "channel", wf.Origin.ChannelType, "question_id", req.QuestionID, "error", err)
			}
		}
	}

	m.emitWorkflowEvent(ctx, wf.ID, outbound.EventWorkflowAwaitingInput, map[string]any{
		"question_id": req.QuestionID,
		"node_id":     req.NodeID,
		"node_name":   req.NodeName,
		"question":    req.Question,
		"options":     req.Options,
		"input_hint":  req.InputHint,
	})
}

// reconcileAwaitingInputs 在崩溃恢复阶段对账所有处于 awaiting_input 的工作流：
//   - 若无有效 PendingInput 或等待已超过 24h 上限，自动按超时失败收尾并清理挂起问题；
//   - 若仍在有效等待期内且内存 interaction 注册表缺失该问题（如无独立 Store 的内存模式），静默补注册。
func (m *Manager) reconcileAwaitingInputs(_ context.Context, matchBot func(*Workflow) bool) {
	wfs, err := m.repo.FindByStatus(WorkflowAwaitingInput)
	if err != nil {
		m.logger.Warnw("awaiting_input recovery: failed to scan workflows", "error", err)
		return
	}
	now := time.Now()
	maxAge := staleThreshold(WorkflowAwaitingInput)
	reg := interaction.Default()
	for _, wf := range wfs {
		if wf == nil || (matchBot != nil && !matchBot(wf)) {
			continue
		}
		if wf.PendingInput == nil {
			m.forceFailStale(wf, maxAge)
			continue
		}
		ref := wf.PendingInput.RequestedAt
		if ref.IsZero() {
			ref = wf.UpdatedAt
		}
		if !ref.IsZero() && maxAge > 0 && now.Sub(ref) > maxAge {
			m.forceFailStale(wf, now.Sub(ref))
			continue
		}
		if _, lerr := reg.Lookup(wf.PendingInput.QuestionID); lerr != nil {
			if q, _, ok := buildInteractionQuestionForWorkflow(wf); ok {
				if _, rerr := reg.RegisterQuestion(q); rerr != nil && !errors.Is(rerr, interaction.ErrDuplicateID) {
					m.logger.Warnw("awaiting_input recovery: failed to re-register question",
						"workflow_id", wf.ID, "question_id", q.ID, "error", rerr)
				}
			}
		}
	}
}

// cancelPendingInput 取消并清理挂起的 interaction 问题（用于 Terminate / Steer / restartFromNode）。
func (m *Manager) cancelPendingInput(questionID string) {
	if strings.TrimSpace(questionID) == "" {
		return
	}
	reg := interaction.Default()
	_ = reg.Cancel(questionID)
	reg.CleanupFinal(questionID)
}

// advanceOrClearPendingInput 弹出下一个排队中的并行节点提问（若有），返回是否还有下一题待答。
func advanceOrClearPendingInput(wf *Workflow) bool {
	if len(wf.PendingInputQueue) > 0 {
		next := wf.PendingInputQueue[0]
		wf.PendingInputQueue = wf.PendingInputQueue[1:]
		if len(wf.PendingInputQueue) == 0 {
			wf.PendingInputQueue = nil
		}
		wf.PendingInput = next
		return next != nil
	}
	wf.PendingInput = nil
	return false
}

// AnswerInput 提交对 awaiting_input 工作流的回答，并在所有挂起提问均获答后自动恢复执行。
// 支持选项 ID、纯自由文本或二者同时提交。
func (m *Manager) AnswerInput(wfID string, req AnswerInputRequest) (*AnswerInputResult, error) {
	wfID = strings.TrimSpace(wfID)
	if wfID == "" {
		return nil, errs.BadRequest("workflow id is required")
	}
	req.FreeText = strings.TrimSpace(req.FreeText)
	if len(req.SelectedIDs) == 0 && req.FreeText == "" {
		return nil, errs.BadRequest("selectedIds and freeText cannot both be empty")
	}

	wf, err := m.repo.Get(wfID)
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "not found") {
			return nil, errs.NotFound(fmt.Sprintf("workflow %s not found", wfID))
		}
		return nil, err
	}
	if wf.Status != WorkflowAwaitingInput || wf.PendingInput == nil {
		return nil, errs.Conflict(fmt.Sprintf("workflow %s is %s and not awaiting user input", wfID, wf.Status))
	}

	pending := wf.PendingInput
	optByID := make(map[string]struct {
		idx   int
		label string
	}, len(pending.Options))
	for i, o := range pending.Options {
		id := o.ID
		if id == "" {
			id = fmt.Sprintf("o%d", i)
		}
		optByID[id] = struct {
			idx   int
			label string
		}{idx: i, label: o.Label}
	}

	selectedLabels := make([]string, 0, len(req.SelectedIDs))
	selectedIndices := make([]int, 0, len(req.SelectedIDs))
	for _, sid := range req.SelectedIDs {
		entry, ok := optByID[sid]
		if !ok {
			return nil, errs.BadRequest(fmt.Sprintf("unknown option id %q", sid))
		}
		selectedLabels = append(selectedLabels, entry.label)
		selectedIndices = append(selectedIndices, entry.idx)
	}

	via := interaction.Via(strings.TrimSpace(req.Via))
	if !interaction.IsValidVia(via) {
		via = interaction.ViaWeb
	}

	questionID := pending.QuestionID
	wf.UserAnswers = append(wf.UserAnswers, WorkflowUserAnswer{
		QuestionID: questionID,
		NodeID:     pending.NodeID,
		Question:   pending.Question,
		Selected:   selectedLabels,
		FreeText:   req.FreeText,
		Via:        string(via),
		AnsweredAt: time.Now(),
	})
	hasNextQuestion := advanceOrClearPendingInput(wf)

	if err := m.repo.SaveWithOptions(wf, SaveOptions{ExpectedRevision: wf.Revision}); err != nil {
		if errors.Is(err, ErrStaleRevision) {
			return nil, errs.Conflict("workflow input was already answered or modified concurrently")
		}
		return nil, errs.Wrap(err, "failed to persist workflow user answer")
	}

	// 同步将当前题目的 interaction 注册表与持久化行置为 answered；
	// 因 wf.PendingInput 已先经 CAS 推进或清空，OnResolved 钩子会幂等跳过，不会二次 Resume。
	if questionID != "" {
		reg := interaction.Default()
		_ = reg.Resolve(questionID, interaction.Answer{
			Selected:    selectedIndices,
			CustomInput: req.FreeText,
			Via:         via,
		})
		reg.CleanupFinal(questionID)
	}

	if hasNextQuestion {
		m.registerPendingInput(context.Background(), wf)
		return &AnswerInputResult{
			WorkflowID: wfID,
			QuestionID: questionID,
			Status:     WorkflowAwaitingInput,
			Resumed:    false,
		}, nil
	}

	if err := m.Resume(wfID); err != nil {
		return nil, errs.Wrap(err, "answer recorded but failed to resume workflow")
	}
	return &AnswerInputResult{
		WorkflowID: wfID,
		QuestionID: questionID,
		Status:     WorkflowRunning,
		Resumed:    true,
	}, nil
}

// onInteractionResolved 监听全局 interaction.OnResolved 回调：
// 当用户通过 /api/user-choice/:questionId/answer 或 Telegram/Misskey 原生按钮作答
// KindWorkflowInput 问题时，同步回填答案并恢复对应工作流（使 HTTP 响应返回前状态已落盘）。
func (m *Manager) onInteractionResolved(q interaction.Question, ans interaction.Answer) {
	if m.closed.Load() {
		return
	}
	if q.Kind != interaction.KindWorkflowInput || strings.TrimSpace(q.WorkflowID) == "" {
		return
	}
	m.mu.RLock()
	ownerBotID := m.botID
	botFilter := m.botFilter
	m.mu.RUnlock()
	if ownerBotID != "" && q.BotID != ownerBotID {
		return
	}
	if botFilter != nil && !botFilter(q.BotID) {
		return
	}

	m.applyInteractionAnswer(q, ans)
}

func (m *Manager) applyInteractionAnswer(q interaction.Question, ans interaction.Answer) {
	wf, err := m.repo.Get(q.WorkflowID)
	if err != nil {
		return
	}
	if wf.Status != WorkflowAwaitingInput || wf.PendingInput == nil || wf.PendingInput.QuestionID != q.ID {
		return
	}

	selectedLabels := make([]string, 0, len(ans.Selected))
	for _, idx := range ans.Selected {
		if idx >= 0 && idx < len(wf.PendingInput.Options) {
			selectedLabels = append(selectedLabels, wf.PendingInput.Options[idx].Label)
		} else if idx >= 0 && idx < len(q.Options) {
			selectedLabels = append(selectedLabels, q.Options[idx].Label)
		}
	}

	wf.UserAnswers = append(wf.UserAnswers, WorkflowUserAnswer{
		QuestionID: q.ID,
		NodeID:     wf.PendingInput.NodeID,
		Question:   wf.PendingInput.Question,
		Selected:   selectedLabels,
		FreeText:   strings.TrimSpace(ans.CustomInput),
		Via:        string(ans.Via),
		AnsweredAt: time.Now(),
	})
	hasNextQuestion := advanceOrClearPendingInput(wf)

	if err := m.repo.SaveWithOptions(wf, SaveOptions{ExpectedRevision: wf.Revision}); err != nil {
		if !errors.Is(err, ErrStaleRevision) {
			m.logger.Warnw("failed to persist interaction answer to workflow",
				"workflow_id", wf.ID, "question_id", q.ID, "error", err)
		}
		return
	}
	interaction.Default().CleanupFinal(q.ID)

	if hasNextQuestion {
		m.registerPendingInput(context.Background(), wf)
		return
	}

	if err := m.Resume(wf.ID); err != nil {
		m.logger.Warnw("failed to auto-resume workflow after interaction answer",
			"workflow_id", wf.ID, "question_id", q.ID, "error", err)
	}
}
