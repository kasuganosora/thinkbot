package api

import (
	"context"
	"strings"
	"sync"
	"time"

	"go.opentelemetry.io/otel/trace"
	noop_trace "go.opentelemetry.io/otel/trace/noop"
	"go.uber.org/zap"
	"gorm.io/gorm"

	"github.com/kasuganosora/thinkbot/agent/outbound"
	"github.com/kasuganosora/thinkbot/config"
	"github.com/kasuganosora/thinkbot/dao"
	"github.com/kasuganosora/thinkbot/subagent"
	"github.com/kasuganosora/thinkbot/workflow"
)

// ============================================================================
// WorkflowService — 工作流管理服务（懒初始化）
//
// 工作流引擎需要 LLM Provider + SubAgentManager，这些依赖在 API 启动时
// 可能尚未就绪（需要先配置 Bot LLM）。因此采用懒初始化策略：
// 首次调用 API 时从 BotService 获取 LLM Provider 并创建 workflow.Manager。
// ============================================================================

// WorkflowService 管理工作流引擎的生命周期。
type WorkflowService struct {
	db     *gorm.DB
	store  *config.Store
	tp     trace.TracerProvider
	bus    outbound.EventBus
	logger *zap.SugaredLogger
	botSvc *BotService

	mu    sync.Mutex
	mgr   *workflow.Manager
	saMgr *subagent.SubAgentManager
}

// NewWorkflowService 创建工作流服务。
func NewWorkflowService(db *gorm.DB, store *config.Store, tp trace.TracerProvider, bus outbound.EventBus, logger *zap.SugaredLogger, botSvc *BotService) *WorkflowService {
	if tp == nil {
		tp = noop_trace.NewTracerProvider()
	}
	return &WorkflowService{
		db:     db,
		store:  store,
		tp:     tp,
		bus:    bus,
		logger: logger.With("component", "workflow_service"),
		botSvc: botSvc,
	}
}

// Manager 返回工作流管理器（懒初始化）。
//
// **优先复用 BotService 已装配工作区工具的引擎**，只有在没有任何 bot 启动时
// 才退化为自建实例。
//
// 为什么这个优先级至关重要（2026-08-06 线上事故）：本服务负责 Recover /
// Sweeper / UI 重试。自建实例的 WireConfig 没有 ToolMgr，工作流内部 SubAgent
// 因此碰不到工作区 —— 进程重启后 Recover 接管工作流，节点产出从 5000~10000 字的
// 真实审查报告退化成 48~117 字的「我将先探索项目结构…」纯计划，
// 且照样通过 review 被判 completed，等于静默把工作成果丢掉。
func (ws *WorkflowService) Manager() (*workflow.Manager, error) {
	// 优先复用 bot 侧已装配工具的引擎（放在 ws.mgr 之前，避免启动早期在无在线 bot 时初始化了
	// 无工具 ws.mgr 后，即使后续 bot 启动也永久粘滞在无工具兜底实例上）。
	// 刻意不缓存到 ws.mgr：bot 可能重启或切换模型，每次取当前最新的那个。
	if ws.botSvc != nil {
		if shared := ws.botSvc.WorkflowEngine(""); shared != nil {
			return shared, nil
		}
	}

	ws.mu.Lock()
	defer ws.mu.Unlock()

	if ws.botSvc != nil {
		if shared := ws.botSvc.WorkflowEngine(""); shared != nil {
			return shared, nil
		}
	}
	if ws.mgr != nil {
		return ws.mgr, nil
	}

	// 从 BotService 获取 LLM Provider（含当前主模型定义，用于推导分析器 max_tokens）
	provider, model, modelDef, err := ws.botSvc.CreateLLMProvider()
	if err != nil {
		return nil, err
	}

	// 退化路径：没有任何 bot 启动。此时引擎拿不到工作区工具，
	// 代码/文件类节点只能产出计划——workflow.Setup 内部已就此打 WARN。
	mgr, saMgr := workflow.Setup(workflow.WireConfig{
		Provider:       provider,
		Model:          model,
		DB:             ws.db,
		Logger:         ws.logger,
		TracerProvider: ws.tp,
		Store:          ws.store,
		ModelDef:       modelDef,
		EventBus:       ws.bus,
	})
	// 兜底引擎仅接管无活跃专属引擎的 BotID 交互回调，绝不抢跑已启动 Bot 的工作流。
	mgr.SetBotFilter(func(botID string) bool {
		return botID == "" || ws.botSvc == nil || ws.botSvc.WorkflowEngineExact(botID) == nil
	})

	ws.mgr = mgr
	ws.saMgr = saMgr
	ws.logger.Warnw("workflow engine initialized without workspace tools",
		"model", model,
		"reason", "no started bot exposed an equipped engine",
		"impact", "code/file nodes will only produce plans, not actual results")

	return mgr, nil
}

// ManagerForBot 返回归属指定 botID 的工作流管理器；该 bot 未启动时退回到通用 Manager()。
func (ws *WorkflowService) ManagerForBot(botID string) (*workflow.Manager, error) {
	botID = strings.TrimSpace(botID)
	if botID != "" && ws.botSvc != nil {
		if exact := ws.botSvc.WorkflowEngineExact(botID); exact != nil {
			return exact, nil
		}
	}
	return ws.Manager()
}

// ManagerForWorkflow 先解析目标工作流的归属 BotID，再精确路由到该 Bot 的工作流管理器，
// 避免多 Bot 同时运行时把控制请求发错引擎（丢失活跃 Scheduler 或挂错工作区沙箱）。
func (ws *WorkflowService) ManagerForWorkflow(wfID string) (*workflow.Manager, error) {
	wfID = strings.TrimSpace(wfID)
	if wfID != "" {
		if botID := ws.resolveWorkflowBotID(wfID); botID != "" {
			return ws.ManagerForBot(botID)
		}
	}
	return ws.Manager()
}

// resolveWorkflowBotID 查询指定工作流的 BotID：优先查 DB，若 DB 无记录（纯内存测试场景）
// 则扫描各在线 Bot 引擎的内存仓储。
func (ws *WorkflowService) resolveWorkflowBotID(wfID string) string {
	if ws.db != nil {
		var model dao.WorkflowModel
		if err := ws.db.First(&model, "id = ?", wfID).Error; err == nil {
			if wf, derr := workflow.FromModel(&model); derr == nil && wf != nil && wf.BotID != "" {
				return wf.BotID
			}
		}
	}
	if ws.botSvc != nil {
		for botID, mgr := range ws.botSvc.AllWorkflowEngines() {
			if mgr == nil {
				continue
			}
			if st, err := mgr.GetStatus(wfID); err == nil && st != nil {
				return botID
			}
		}
	}
	return ""
}

// Close 关闭工作流引擎。
func (ws *WorkflowService) Close() {
	ws.mu.Lock()
	defer ws.mu.Unlock()
	if ws.mgr != nil {
		ws.mgr.Close()
	}
	if ws.saMgr != nil {
		ws.saMgr.CloseAll()
	}
}

// Recover 恢复中断的工作流（优先按 Bot 归属分派给对应在线 Bot 的工作流引擎）。
func (ws *WorkflowService) Recover(ctx context.Context) (*workflow.RecoveryResult, error) {
	if ws.botSvc != nil {
		engines := ws.botSvc.AllWorkflowEngines()
		if len(engines) > 0 {
			combined := &workflow.RecoveryResult{}
			onlineBots := make(map[string]bool, len(engines))
			var anyMgr *workflow.Manager
			for botID, mgr := range engines {
				onlineBots[botID] = true
				if mgr == nil {
					continue
				}
				if anyMgr == nil {
					anyMgr = mgr
				}
				res, err := mgr.RecoverForBot(ctx, botID)
				if err != nil {
					ws.logger.Warnw("workflow recovery failed for bot engine", "bot_id", botID, "err", err)
					continue
				}
				mergeRecoveryResult(combined, res)
			}
			// 兜底：仅恢复无 BotID 或所属 Bot 未在线的存量工作流，绝不跨引擎重复恢复在线 Bot 工作流。
			if anyMgr != nil {
				if res, err := anyMgr.RecoverExcludingBots(ctx, onlineBots); err == nil {
					mergeRecoveryResult(combined, res)
				}
			}
			return combined, nil
		}
	}
	mgr, err := ws.Manager()
	if err != nil {
		return nil, err
	}
	return mgr.Recover(ctx)
}

func mergeRecoveryResult(dst, src *workflow.RecoveryResult) {
	if dst == nil || src == nil {
		return
	}
	dst.Total += src.Total
	dst.Resumed += src.Resumed
	dst.Reanalyzed += src.Reanalyzed
	dst.Failed += src.Failed
	dst.Continued += src.Continued
	dst.WorkflowIDs = append(dst.WorkflowIDs, src.WorkflowIDs...)
}

// StartSweeper 启动卡死工作流看门狗（进程级）。按在线 Bot 引擎分派扫描，避免跨 Bot 误判。
func (ws *WorkflowService) StartSweeper(ctx context.Context) {
	ws.logger.Infow("workflow stuck-watchdog starting", "interval", "2m")
	go func() {
		ticker := time.NewTicker(2 * time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if ws.botSvc != nil {
					engines := ws.botSvc.AllWorkflowEngines()
					if len(engines) > 0 {
						for botID, mgr := range engines {
							mgr.SweepStaleForBot(ctx, botID)
						}
						continue
					}
				}
				mgr, err := ws.Manager()
				if err != nil {
					// 引擎尚未初始化（未配置 LLM），下一轮再试。
					continue
				}
				mgr.SweepStale(ctx)
			}
		}
	}()
}

// StartQuotaWatch 启动配额续跑看门狗（进程级）。按在线 Bot 引擎分派续跑，
// 确保配额恢复的工作流仍跑在归属 Bot 的工作空间沙箱上。
func (ws *WorkflowService) StartQuotaWatch(ctx context.Context) {
	ws.logger.Infow("workflow quota-watchdog starting", "interval", "30s")
	go func() {
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if ws.botSvc != nil {
					engines := ws.botSvc.AllWorkflowEngines()
					if len(engines) > 0 {
						for botID, mgr := range engines {
							mgr.ResumeQuotaInterruptedForBot(ctx, botID)
						}
						continue
					}
				}
				mgr, err := ws.Manager()
				if err != nil {
					// 引擎尚未初始化（未配置 LLM），下一轮再试。
					continue
				}
				mgr.ResumeQuotaInterrupted(ctx)
			}
		}
	}()
}
