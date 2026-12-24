package api

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/kasuganosora/thinkbot/agent/core"
	"github.com/kasuganosora/thinkbot/agent/stages"
	"github.com/kasuganosora/thinkbot/auth"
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
//   - 仅允许已登录用户查看与处置归属本人的审批单（Web 严格校验 Channel==web:<uid>，非 Web 渠道校验 bindSvc 身份绑定；管理员除外）；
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

// approvalOwnedByUser 严格校验审批单是否归属当前登录用户，防止非 Web 渠道数字 UserID 与 Web user.ID 碰撞越权。
func (s *Server) approvalOwnedByUser(ctx context.Context, rec *stages.DeferredApproval, user *dao.User) bool {
	if rec == nil || user == nil {
		return false
	}
	if auth.HasPermission(user.Role, auth.PermBotManage) {
		return true
	}
	uidStr := strconv.FormatUint(uint64(user.ID), 10)
	webOwner := webChatID(user.ID)
	if strings.HasPrefix(rec.Channel, "web:") {
		if rec.Channel != webOwner {
			return false
		}
		return rec.UserID == "" || rec.UserID == uidStr || rec.UserID == webOwner
	}
	if rec.UserID == webOwner {
		return true
	}
	if s.bindSvc == nil || strings.TrimSpace(rec.UserID) == "" || strings.TrimSpace(rec.MessageJSON) == "" {
		return false
	}
	var msg core.Message
	if err := json.Unmarshal([]byte(rec.MessageJSON), &msg); err != nil {
		return false
	}
	source := strings.TrimSpace(msg.Source)
	if source == "" && msg.Metadata != nil {
		if ct, ok := msg.Metadata["channel_type"].(string); ok {
			source = strings.TrimSpace(ct)
		}
	}
	if source == "" || source == "web" {
		return false
	}
	mapping, err := s.bindSvc.ResolveBySource(ctx, source, rec.UserID)
	return err == nil && mapping != nil && mapping.UserID == user.ID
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
		if !s.approvalOwnedByUser(c.Request.Context(), rec, user) {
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
			Input:      redactApprovalInputJSON(vault, rec.InputJSON),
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
	if !s.approvalOwnedByUser(c.Request.Context(), rec, user) {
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

	// 将续跑上下文与 HTTP 客户端断开解耦，避免浏览器/代理超时导致已标记 resolved 的工具回合被半途取消。
	execCtx := context.WithoutCancel(c.Request.Context())
	if err := llmStage.ResumeDeferredApproval(execCtx, approvalID, req.Decision, req.Reason); err != nil {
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

// redactApprovalInputJSON redacts secrets in stored tool-call JSON. Structured
// parse-then-redact is required so JSON-escaped values (quotes, \u0026, etc.)
// cannot slip past plain string matching.
func redactApprovalInputJSON(vault *secret.Vault, raw string) string {
	if vault == nil || raw == "" {
		return raw
	}
	if !vault.HasValues() {
		return raw
	}
	var generic any
	if err := json.Unmarshal([]byte(raw), &generic); err == nil {
		redacted := vault.RedactValue(generic)
		if encoded, merr := json.Marshal(redacted); merr == nil {
			return string(encoded)
		}
	}
	return vault.Redact(raw)
}
