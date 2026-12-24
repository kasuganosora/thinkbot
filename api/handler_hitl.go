package api

import (
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/kasuganosora/thinkbot/agent/stages"
	"github.com/kasuganosora/thinkbot/dao"
	"github.com/kasuganosora/thinkbot/secret"
	"github.com/kasuganosora/thinkbot/util/errs"
)

// ============================================================================
// HITL 工具审批生产 REST 接口
//
//   GET  /api/approvals/pending?botId=...
//   POST /api/approvals/:approvalId/resolve
//
// 安全边界：
//   - 仅允许已登录用户查看与处置归属本人的审批单（校验 rec.UserID / web:<userID>）；
//   - 跨用户操作一律返回 403 Forbidden；
//   - 列表返回前对 InputJSON / Reason 执行 Vault 脱敏，且不暴露内部 MessageJSON；
//   - 放行/拒绝经对应 Bot 的 LLMStage.ResumeDeferredApproval 执行（复用 PR 8 规范 SHA-256
//     参数哈希绑定与原子 status='pending' 跃迁，并发重复提交返回 409 Conflict）。
// ============================================================================

type pendingApprovalItem struct {
	ApprovalID string    `json:"approvalId"`
	BotID      string    `json:"botId"`
	MessageID  string    `json:"messageId"`
	TraceID    string    `json:"traceId"`
	Channel    string    `json:"channel"`
	UserID     string    `json:"userId"`
	ToolName   string    `json:"toolName"`
	ToolCallID string    `json:"toolCallId"`
	Input      string    `json:"input"`
	Decision   string    `json:"decision"`
	Reason     string    `json:"reason"`
	Status     string    `json:"status"`
	CreatedAt  time.Time `json:"createdAt"`
	UpdatedAt  time.Time `json:"updatedAt"`
}

type resolveApprovalRequest struct {
	Decision string `json:"decision"`
	Reason   string `json:"reason"`
}

// approvalOwnedByUser 严格校验审批单是否归属当前登录用户。
func approvalOwnedByUser(rec *stages.DeferredApproval, user *dao.User) bool {
	if rec == nil || user == nil {
		return false
	}
	uidStr := strconv.FormatUint(uint64(user.ID), 10)
	webOwner := webChatID(user.ID)
	if rec.UserID != "" {
		return rec.UserID == uidStr || rec.UserID == webOwner
	}
	return rec.Channel != "" && rec.Channel == webOwner
}

// handleListPendingApprovals 列出归属当前登录用户的 pending 工具审批单。
// GET /api/approvals/pending?botId=...
func (s *Server) handleListPendingApprovals(c *gin.Context) {
	user := currentUser(c)
	if user == nil {
		Fail(c, errs.Unauthorized("authentication required"))
		return
	}
	if s.botSvc == nil {
		Fail(c, errs.New("bot service not available"))
		return
	}
	store, err := s.botSvc.HITLStore()
	if err != nil {
		Fail(c, errs.Wrap(err, "hitl approval store not available"))
		return
	}

	botID := strings.TrimSpace(c.Query("botId"))
	rows, err := store.ListPending(c.Request.Context(), botID, "")
	if err != nil {
		Fail(c, errs.Wrap(err, "failed to list pending approvals"))
		return
	}

	vault := secret.Default()
	items := make([]pendingApprovalItem, 0, len(rows))
	for i := range rows {
		rec := &rows[i]
		if !approvalOwnedByUser(rec, user) {
			continue
		}
		items = append(items, pendingApprovalItem{
			ApprovalID: rec.ApprovalID,
			BotID:      rec.BotID,
			MessageID:  rec.MessageID,
			TraceID:    rec.TraceID,
			Channel:    rec.Channel,
			UserID:     rec.UserID,
			ToolName:   rec.ToolName,
			ToolCallID: rec.ToolCallID,
			Input:      vault.Redact(rec.InputJSON),
			Decision:   rec.Decision,
			Reason:     vault.Redact(rec.Reason),
			Status:     rec.Status,
			CreatedAt:  rec.CreatedAt,
			UpdatedAt:  rec.UpdatedAt,
		})
	}
	OK(c, gin.H{"approvals": items, "total": len(items)})
}

// handleResolveApproval 审批放行或拒绝一条挂起的 HITL 工具审批单。
// POST /api/approvals/:approvalId/resolve
func (s *Server) handleResolveApproval(c *gin.Context) {
	user := currentUser(c)
	if user == nil {
		Fail(c, errs.Unauthorized("authentication required"))
		return
	}
	approvalID := strings.TrimSpace(c.Param("approvalId"))
	if approvalID == "" {
		Fail(c, errs.BadRequest("approvalId is required"))
		return
	}

	var req resolveApprovalRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		Fail(c, errs.BadRequest("invalid resolve request body"))
		return
	}
	req.Decision = strings.TrimSpace(req.Decision)
	req.Reason = strings.TrimSpace(req.Reason)
	if req.Decision != "approved" && req.Decision != "rejected" {
		Fail(c, errs.BadRequest("decision must be \"approved\" or \"rejected\""))
		return
	}

	if s.botSvc == nil {
		Fail(c, errs.New("bot service not available"))
		return
	}
	store, err := s.botSvc.HITLStore()
	if err != nil {
		Fail(c, errs.Wrap(err, "hitl approval store not available"))
		return
	}

	rec, err := store.Load(c.Request.Context(), approvalID)
	if err != nil {
		Fail(c, errs.Wrap(err, "failed to load approval"))
		return
	}
	if rec == nil {
		Fail(c, errs.NotFound("approval not found"))
		return
	}
	if !approvalOwnedByUser(rec, user) {
		Fail(c, errs.Forbidden("approval does not belong to current user"))
		return
	}
	if rec.Status != "pending" {
		Fail(c, errs.Conflict("approval is already resolved"))
		return
	}

	llmStage := s.botSvc.LLMStageExact(rec.BotID)
	if llmStage == nil {
		Fail(c, errs.Conflict("target bot is not running"))
		return
	}

	if err := llmStage.ResumeDeferredApproval(c.Request.Context(), approvalID, req.Decision, req.Reason); err != nil {
		if errors.Is(err, stages.ErrApprovalNotPending) {
			Fail(c, errs.Conflict("approval is already resolved"))
			return
		}
		Fail(c, errs.Wrap(err, "failed to resolve deferred approval"))
		return
	}

	auditLog(c, s.logger, "resolve_approval", "approval", approvalID, "bot_id", rec.BotID, "decision", req.Decision)
	OK(c, gin.H{
		"approvalId": approvalID,
		"botId":      rec.BotID,
		"decision":   req.Decision,
		"status":     "resolved",
	})
}
