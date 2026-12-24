package api

import (
	"context"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/kasuganosora/thinkbot/auth"
	"github.com/kasuganosora/thinkbot/dao"
	"github.com/kasuganosora/thinkbot/util/errs"
	"github.com/kasuganosora/thinkbot/workflow"
)

// ============================================================================
// Workflow monitoring handlers — read-only queries, crash recovery, and terminate.
//
// Agents create workflows through the task tool.
// A running workflow can be stopped immediately with POST /api/workflows/:wfId/terminate.
// ============================================================================

// workflowOwnedByUser 判断当前登录用户是否有权查看或控制指定工作流：
//   - 拥有 bot.manage 权限的管理员可访问全部工作流；
//   - 普通用户仅可访问本人发起的工作流（Web 会话匹配 Origin.UserID；非 Web 渠道通过 bindSvc 核验身份映射）；
//   - 缺失 Origin 的存量/系统工作流对非管理员默认拒绝（fail closed）。
func (s *Server) workflowOwnedByUser(ctx context.Context, wf *workflow.Workflow, user *dao.User) bool {
	if wf == nil || user == nil {
		return false
	}
	if auth.HasPermission(user.Role, auth.PermBotManage) {
		return true
	}
	if wf.Origin == nil || strings.TrimSpace(wf.Origin.UserID) == "" {
		return false
	}
	uidStr := strconv.FormatUint(uint64(user.ID), 10)
	if wf.Origin.ChannelType == "web" {
		return wf.Origin.UserID == uidStr || wf.Origin.UserID == webChatID(user.ID)
	}
	if wf.Origin.ChannelType != "" && s.bindSvc != nil {
		mapping, err := s.bindSvc.ResolveBySource(ctx, wf.Origin.ChannelType, wf.Origin.UserID)
		return err == nil && mapping != nil && mapping.UserID == user.ID
	}
	return false
}

// authorizeWorkflowAccess 校验当前请求对 wfID 的访问权限。
// 生产路由全部挂载在 cookieAuth 中间件下（ContextKeyUser 必存在）；
// 当独立单元测试未注入 authSvc 直接裸调 handler 时保持向后兼容放行。
func (s *Server) authorizeWorkflowAccess(c *gin.Context, mgr *workflow.Manager, wfID string) (*workflow.Workflow, bool) {
	user := currentUser(c)
	if user == nil {
		if s.authSvc != nil {
			Fail(c, errs.Unauthorized("authentication required"))
			return nil, false
		}
		return nil, true
	}
	if auth.HasPermission(user.Role, auth.PermBotManage) {
		return nil, true
	}
	wf, err := mgr.GetWorkflow(wfID)
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "not found") {
			Fail(c, errs.NotFound("workflow not found"))
		} else {
			Fail(c, errs.Wrap(err, "failed to load workflow"))
		}
		return nil, false
	}
	if !s.workflowOwnedByUser(c.Request.Context(), wf, user) {
		Fail(c, errs.Forbidden("workflow does not belong to current user"))
		return nil, false
	}
	return wf, true
}

// handleGetSessionWorkflow 返回指定 bot + 会话最近提交的一条工作流。
// GET /api/session-workflow?botId=xxx&sessionId=yyy
//
// 用途：前端刷新页面后 activeWorkflowId 会丢失（它只能从实时 SSE 事件里拿到），
// 工作流卡片随之消失，而工作流本身仍在后台运行。前端载入会话后调用本接口恢复卡片。
//
// 没有匹配时返回 200 + workflow:null（不是 404）——「这个会话没有工作流」是正常状态，
// 不是错误，前端不该为此打印错误日志。
//
// @Summary      会话工作流
// @Description  查询指定 bot + 会话最近提交的工作流（用于页面刷新后恢复卡片）
// @Tags         工作流
// @Produce      json
// @Param        botId      query     string  true   "Bot ID"
// @Param        sessionId  query     string  false  "会话 ID"
// @Success      200        {object}  Response
// @Security     CookieAuth
// @Router       /api/session-workflow [get]
func (s *Server) handleGetSessionWorkflow(c *gin.Context) {
	botID := c.Query("botId")
	if botID == "" {
		// 参数缺失是客户端问题，必须 400 —— 用 errs.New 会落成 500，
		// 让调用方误判为服务端故障。
		Fail(c, errs.BadRequest("botId is required"))
		return
	}

	mgr, err := s.workflowSvc.ManagerForBot(botID)
	if err != nil {
		Fail(c, errs.Wrap(err, "workflow engine not available"))
		return
	}

	wf := mgr.LatestWorkflowForSession(botID, c.Query("sessionId"))
	if wf == nil {
		OK(c, gin.H{"workflow": nil})
		return
	}
	if user := currentUser(c); user != nil && !s.workflowOwnedByUser(c.Request.Context(), wf, user) {
		OK(c, gin.H{"workflow": nil})
		return
	}
	OK(c, gin.H{"workflow": gin.H{
		"id":        wf.ID,
		"status":    wf.Status,
		"nodeCount": len(wf.Nodes),
		"createdAt": wf.CreatedAt,
	}})
}

// handleListWorkflows 列出最近的工作流。
// GET /api/workflows?limit=20
//
// @Summary      工作流列表
// @Description  列出最近的工作流（需要 bot.manage 权限）
// @Tags         工作流
// @Produce      json
// @Param        limit  query     int  false  "返回数量"  default(20)
// @Success      200    {object}  Response
// @Security     CookieAuth
// @Router       /api/workflows [get]
func (s *Server) handleListWorkflows(c *gin.Context) {
	limit := 20
	if v := c.Query("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 && n <= 100 {
			limit = n
		}
	}

	mgr, err := s.workflowSvc.Manager()
	if err != nil {
		Fail(c, errs.Wrap(err, "workflow engine not available"))
		return
	}

	workflows := mgr.ListWorkflows(limit)
	items := make([]gin.H, 0, len(workflows))
	for _, wf := range workflows {
		items = append(items, gin.H{
			"id":          wf.ID,
			"status":      wf.Status,
			"requirement": wf.Requirement,
			"nodeCount":   len(wf.Nodes),
			"createdAt":   wf.CreatedAt,
		})
	}

	OK(c, gin.H{"workflows": items, "total": len(items)})
}

// handleGetWorkflowStatus 查询工作流状态。
// GET /api/workflows/:wfId
//
// @Summary      工作流状态
// @Description  查询指定工作流的详细状态
// @Tags         工作流
// @Produce      json
// @Param        wfId  path      string  true  "工作流 ID"
// @Success      200   {object}  Response
// @Failure      500   {object}  Response
// @Security     CookieAuth
// @Router       /api/workflows/{wfId} [get]
func (s *Server) handleGetWorkflowStatus(c *gin.Context) {
	wfID := c.Param("wfId")

	mgr, err := s.workflowSvc.ManagerForWorkflow(wfID)
	if err != nil {
		Fail(c, errs.Wrap(err, "workflow engine not available"))
		return
	}
	if _, ok := s.authorizeWorkflowAccess(c, mgr, wfID); !ok {
		return
	}

	result, err := mgr.GetStatus(wfID)
	if err != nil {
		Fail(c, errs.Wrap(err, "failed to get workflow status"))
		return
	}
	OK(c, result)
}

// handleGetWorkflowNodes 查询工作流节点列表。
// GET /api/workflows/:wfId/nodes?format=flat|tree
//
// @Summary      工作流节点
// @Description  查询指定工作流的节点列表
// @Tags         工作流
// @Produce      json
// @Param        wfId    path      string  true   "工作流 ID"
// @Param        format  query     string  false  "输出格式 (flat/tree)"  default(flat)
// @Success      200     {object}  Response
// @Failure      500     {object}  Response
// @Security     CookieAuth
// @Router       /api/workflows/{wfId}/nodes [get]
func (s *Server) handleGetWorkflowNodes(c *gin.Context) {
	wfID := c.Param("wfId")
	format := c.DefaultQuery("format", "flat")

	mgr, err := s.workflowSvc.ManagerForWorkflow(wfID)
	if err != nil {
		Fail(c, errs.Wrap(err, "workflow engine not available"))
		return
	}
	if _, ok := s.authorizeWorkflowAccess(c, mgr, wfID); !ok {
		return
	}

	result, err := mgr.ListNodes(wfID, format)
	if err != nil {
		Fail(c, errs.Wrap(err, "failed to list workflow nodes"))
		return
	}
	OK(c, result)
}

// handleGetWorkflowEvents 按单调游标 ?after=seq&limit=N 增量查询工作流持久化事件轨迹。
// GET /api/workflows/:wfId/events?after=0&limit=100
func (s *Server) handleGetWorkflowEvents(c *gin.Context) {
	wfID := c.Param("wfId")
	if strings.TrimSpace(wfID) == "" {
		Fail(c, errs.BadRequest("workflow id is required"))
		return
	}

	var afterSeq int64
	if rawAfter := strings.TrimSpace(c.Query("after")); rawAfter != "" {
		v, err := strconv.ParseInt(rawAfter, 10, 64)
		if err != nil || v < 0 {
			Fail(c, errs.BadRequest("invalid after cursor"))
			return
		}
		afterSeq = v
	}
	limit := 100
	if rawLimit := strings.TrimSpace(c.Query("limit")); rawLimit != "" {
		v, err := strconv.Atoi(rawLimit)
		if err != nil || v <= 0 {
			Fail(c, errs.BadRequest("invalid limit"))
			return
		}
		if v > 500 {
			v = 500
		}
		limit = v
	}

	mgr, err := s.workflowSvc.ManagerForWorkflow(wfID)
	if err != nil {
		Fail(c, errs.Wrap(err, "workflow engine not available"))
		return
	}
	if _, ok := s.authorizeWorkflowAccess(c, mgr, wfID); !ok {
		return
	}

	res, err := mgr.ListEvents(wfID, afterSeq, limit)
	if err != nil {
		Fail(c, errs.Wrap(err, "failed to list workflow events"))
		return
	}
	OK(c, res)
}

// handleRecoverWorkflows 恢复所有中断的工作流。
// POST /api/workflows/recover
//
// @Summary      恢复工作流
// @Description  恢复所有中断的工作流
// @Tags         工作流
// @Produce      json
// @Success      200  {object}  Response
// @Security     CookieAuth
// @Router       /api/workflows/recover [post]
func (s *Server) handleRecoverWorkflows(c *gin.Context) {
	result, err := s.workflowSvc.Recover(c.Request.Context())
	if err != nil {
		Fail(c, errs.Wrap(err, "failed to recover workflows"))
		return
	}
	auditLog(c, s.logger, "recover_workflows", "total", result.Total, "resumed", result.Resumed)
	OK(c, result)
}

// handleWorkflowMetrics 查询工作流管理器指标。
// GET /api/workflows/metrics
//
// @Summary      工作流指标
// @Description  返回工作流引擎的全局指标
// @Tags         工作流
// @Produce      json
// @Success      200  {object}  Response
// @Security     CookieAuth
// @Router       /api/workflows/metrics [get]
func (s *Server) handleWorkflowMetrics(c *gin.Context) {
	mgr, err := s.workflowSvc.Manager()
	if err != nil {
		Fail(c, errs.Wrap(err, "workflow engine not available"))
		return
	}

	snapshot := mgr.MetricsSnapshot()
	OK(c, gin.H{
		"submitted":     snapshot.Submitted,
		"completed":     snapshot.Completed,
		"failed":        snapshot.Failed,
		"terminated":    snapshot.Terminated,
		"running":       snapshot.Running,
		"nodeExecuted":  snapshot.NodeExecuted,
		"nodeFailed":    snapshot.NodeFailed,
		"nodeRetries":   snapshot.NodeRetries,
		"nodeReviews":   snapshot.NodeReviews,
		"nodeSkipped":   snapshot.NodeSkipped,
		"persistErrors": snapshot.PersistErrors,
	})
}

// handleContinueWorkflow 手动重触发工作流续跑。
// POST /api/workflows/:wfId/continue
func (s *Server) handleContinueWorkflow(c *gin.Context) {
	wfID := c.Param("wfId")

	mgr, err := s.workflowSvc.ManagerForWorkflow(wfID)
	if err != nil {
		Fail(c, errs.Wrap(err, "workflow engine not available"))
		return
	}
	if _, ok := s.authorizeWorkflowAccess(c, mgr, wfID); !ok {
		return
	}

	if err := mgr.TriggerContinuation(wfID); err != nil {
		// 非终态（wfId 还在跑）属客户端误用 → 400；引擎未装配等属服务端问题 → 500。
		if strings.Contains(err.Error(), "not terminal") {
			Fail(c, errs.BadRequest(err.Error()))
		} else {
			Fail(c, errs.Wrap(err, "failed to continue workflow"))
		}
		return
	}

	auditLog(c, s.logger, "continue_workflow", "workflow", wfID)
	OK(c, gin.H{"workflowId": wfID, "status": "continuing"})
}

// handleTerminateWorkflow cancels a running workflow and persists terminated.
// POST /api/workflows/:wfId/terminate
func (s *Server) handleTerminateWorkflow(c *gin.Context) {
	wfID := c.Param("wfId")
	if strings.TrimSpace(wfID) == "" {
		Fail(c, errs.BadRequest("workflow id is required"))
		return
	}

	mgr, err := s.workflowSvc.ManagerForWorkflow(wfID)
	if err != nil {
		Fail(c, errs.Wrap(err, "workflow engine not available"))
		return
	}
	if _, ok := s.authorizeWorkflowAccess(c, mgr, wfID); !ok {
		return
	}
	if err := mgr.Terminate(wfID); err != nil {
		Fail(c, errs.Wrap(err, "failed to terminate workflow"))
		return
	}
	auditLog(c, s.logger, "terminate_workflow", "workflow", wfID)
	OK(c, gin.H{"workflowId": wfID, "status": "terminated"})
}

// handleResumeWorkflow continues a stopped workflow from its unfinished nodes.
// POST /api/workflows/:wfId/resume
func (s *Server) handleResumeWorkflow(c *gin.Context) {
	wfID := c.Param("wfId")
	if strings.TrimSpace(wfID) == "" {
		Fail(c, errs.BadRequest("workflow id is required"))
		return
	}

	mgr, err := s.workflowSvc.ManagerForWorkflow(wfID)
	if err != nil {
		Fail(c, errs.Wrap(err, "workflow engine not available"))
		return
	}
	if _, ok := s.authorizeWorkflowAccess(c, mgr, wfID); !ok {
		return
	}
	if err := mgr.Resume(wfID); err != nil {
		Fail(c, errs.Wrap(err, "failed to resume workflow"))
		return
	}
	auditLog(c, s.logger, "resume_workflow", "workflow", wfID)
	OK(c, gin.H{"workflowId": wfID, "status": "running"})
}

// handlePauseWorkflow gracefully pauses a running workflow without killing in-flight nodes.
// POST /api/workflows/:wfId/pause
func (s *Server) handlePauseWorkflow(c *gin.Context) {
	wfID := c.Param("wfId")
	if strings.TrimSpace(wfID) == "" {
		Fail(c, errs.BadRequest("workflow id is required"))
		return
	}

	mgr, err := s.workflowSvc.ManagerForWorkflow(wfID)
	if err != nil {
		Fail(c, errs.Wrap(err, "workflow engine not available"))
		return
	}
	if _, ok := s.authorizeWorkflowAccess(c, mgr, wfID); !ok {
		return
	}
	if err := mgr.Pause(wfID); err != nil {
		Fail(c, errs.Wrap(err, "failed to pause workflow"))
		return
	}
	auditLog(c, s.logger, "pause_workflow", "workflow", wfID)
	OK(c, gin.H{"workflowId": wfID, "status": "paused"})
}

// handleSteerWorkflow injects steering guidance and incrementally replans remaining nodes.
// POST /api/workflows/:wfId/steer
func (s *Server) handleSteerWorkflow(c *gin.Context) {
	wfID := c.Param("wfId")
	if strings.TrimSpace(wfID) == "" {
		Fail(c, errs.BadRequest("workflow id is required"))
		return
	}

	var req workflow.SteerRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		Fail(c, errs.BadRequest("invalid steer request body"))
		return
	}
	if strings.TrimSpace(req.Message) == "" {
		Fail(c, errs.BadRequest("message is required"))
		return
	}

	mgr, err := s.workflowSvc.ManagerForWorkflow(wfID)
	if err != nil {
		Fail(c, errs.Wrap(err, "workflow engine not available"))
		return
	}
	if _, ok := s.authorizeWorkflowAccess(c, mgr, wfID); !ok {
		return
	}
	res, err := mgr.Steer(c.Request.Context(), wfID, req)
	if err != nil {
		Fail(c, errs.Wrap(err, "failed to steer workflow"))
		return
	}
	auditLog(c, s.logger, "steer_workflow", "workflow", wfID, "preserved", res.PreservedNodes, "new_nodes", res.NewNodes)
	OK(c, res)
}

// handleAnswerWorkflowInput 提交对处于 awaiting_input 工作流的回答并自动恢复执行。
// POST /api/workflows/:wfId/answer
func (s *Server) handleAnswerWorkflowInput(c *gin.Context) {
	wfID := strings.TrimSpace(c.Param("wfId"))
	if wfID == "" {
		Fail(c, errs.BadRequest("workflow id is required"))
		return
	}

	var req workflow.AnswerInputRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		Fail(c, errs.BadRequest("invalid answer request body"))
		return
	}
	req.FreeText = strings.TrimSpace(req.FreeText)
	if len(req.SelectedIDs) == 0 && req.FreeText == "" {
		Fail(c, errs.BadRequest("selectedIds and freeText cannot both be empty"))
		return
	}
	if req.Via == "" {
		req.Via = "web"
	}

	mgr, err := s.workflowSvc.ManagerForWorkflow(wfID)
	if err != nil {
		Fail(c, errs.Wrap(err, "workflow engine not available"))
		return
	}
	if _, ok := s.authorizeWorkflowAccess(c, mgr, wfID); !ok {
		return
	}

	res, err := mgr.AnswerInput(wfID, req)
	if err != nil {
		Fail(c, errs.Wrap(err, "failed to submit workflow answer"))
		return
	}
	auditLog(c, s.logger, "answer_workflow_input", "workflow", wfID, "question_id", res.QuestionID)
	OK(c, res)
}

// handleRetryWorkflowNode 重试工作流中的指定节点。
// POST /api/workflows/:wfId/nodes/:nodeId/retry
func (s *Server) handleRetryWorkflowNode(c *gin.Context) {
	wfID := c.Param("wfId")
	nodeID := c.Param("nodeId")

	mgr, err := s.workflowSvc.ManagerForWorkflow(wfID)
	if err != nil {
		Fail(c, errs.Wrap(err, "workflow engine not available"))
		return
	}
	if _, ok := s.authorizeWorkflowAccess(c, mgr, wfID); !ok {
		return
	}

	result, err := mgr.Control(c.Request.Context(), wfID, workflow.ControlRequest{
		Action: workflow.ActionRetry,
		NodeID: nodeID,
	})
	if err != nil {
		Fail(c, errs.Wrap(err, "failed to retry workflow node"))
		return
	}

	auditLog(c, s.logger, "retry_workflow_node", "workflow", wfID, "node", nodeID)

	// 返回前端期望的 {workflowId, nodeId, status} 格式
	status := "running"
	if result != nil && !result.Success {
		status = "failed"
	}
	OK(c, gin.H{
		"workflowId": wfID,
		"nodeId":     nodeID,
		"status":     status,
	})
}
