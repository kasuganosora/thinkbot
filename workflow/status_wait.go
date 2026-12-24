package workflow

// ============================================================================
// task_status 的服务端等待（wait mode）
//
// 背景（真实体验问题）：
//   工作流的分析 + 执行常持续数分钟到数十分钟。旧的 task_status 是「查一次即返回」，
//   于是 LLM 只能自己轮询——反复调用 task_status、每次之间还要靠 sleep 拖时间。
//   实测一次长任务能烧掉 20+ 次工具调用，全是「仍在分析中，让我继续等待」这类空转：
//     · 浪费大量 token 与调用轮次（可能撞上编排循环的步数上限）
//     · 对话记录被无意义的轮询卡片淹没
//     · LLM 自行决定的等待间隔既不稳定也不合理
//
// 解法：把轮询下沉到服务端。
//   agent 调一次 task（提交即阻塞），服务端在函数内阻塞轮询，直到工作流进入终态
//   （completed / failed / terminated）或超时才返回。agent 只在「成功/失败」时被唤醒。
//
// 三条必须守住的边界：
//  1. 必须有超时上限。否则一个卡死的工作流会把 agent 的这次工具调用永久挂住。
//  2. 必须响应 ctx 取消。用户点停止 / 客户端断开时要立刻退出，不能继续空转。
//  3. 超时返回的不是错误，而是「当前快照 + timedOut 标记」。让 agent 能自行决定
//     是继续等还是改用别的策略；报错会迫使它走异常处理分支。
// ============================================================================

import (
	"context"
	"time"
)

const (
	// statusWaitPollInterval 是服务端等待期间的状态查询间隔。
	//
	// 工作流状态变化是分钟级的，3s 足够及时；再密只是徒增 DB 读。
	statusWaitPollInterval = 3 * time.Second

	// statusWaitDefaultTimeout 是 wait 模式的默认超时。
	//
	// 取 10 分钟：既能覆盖多数「分析 + 前几个节点」的耗时，又不会让 agent 的一次
	// 工具调用长时间无响应。超时后 agent 拿到快照，可自行决定是否再等一轮。
	statusWaitDefaultTimeout = 10 * time.Minute

	// statusWaitMaxTimeout 是允许的最大超时上限。
	//
	// 即使调用方传了更大的值也会被截断——无上限等待等于把 agent 挂死。
	statusWaitMaxTimeout = 30 * time.Minute

	// taskBlockingMaxTimeout 是 task 工具「提交即阻塞」的等待上限。
	//
	// 必须 **小于** api/handler_chat.go 里 drainAndSaveInBackground 的 bgCtx 超时（20min）：
	// 客户端断开后由后台 goroutine 继续消费事件并落库，若本阻塞超过那个上限，
	// bgCtx 会先到期→ 最终 assistant 回复（含工作流结果）永远不落库，
	// 用户重连后看到的是一条被腰斩的消息。留 2 分钟余量给落库本身。
	//
	// 改这个值前务必先确认 handler_chat 的 bgCtx 上限，两者必须保持这个偏序关系。
	taskBlockingMaxTimeout = 18 * time.Minute

	// taskReplyReserve 是 task 阻塞等待为本回合剩余工作预留的时间：调用方 ctx 带 deadline
	// （主链路 LLM 墙钟硬上限 agent.hard_timeout，默认 0=不启用，只有运维显式开启才会带
	// deadline）时，等待最多到 deadline 前
	// 这么久就返回 timedOut，让模型还来得及写回复。否则 task 一直阻塞到硬上限，整轮被杀、
	// 用户收不到任何回复（09-27 线上 2 例：task 阻塞 14 分钟以上）。工作流照常在后台跑，
	// 结束后经 onWorkflowCompleted 把结果续跑回原会话。
	taskReplyReserve = 3 * time.Minute

	// taskMinBlockingWait 剩余预算不足它时不再阻塞，提交后立即返回（后台继续跑）。
	taskMinBlockingWait = 20 * time.Second

	// taskBackgroundHint 是 task 等待提前返回（工作流仍在后台跑）时给模型的下一步建议。
	taskBackgroundHint = "The task is still running in the background; this turn's time budget is nearly used up, so the wait returned early. " +
		"Do NOT call task again (that would start a NEW task) and do not poll or sleep. Tell the user it is still running; " +
		"when it finishes, its result is delivered back to this conversation automatically and you will continue from there."
)

// taskWaitBudget 返回 task 本次最多阻塞多久：不超过 max，且在 ctx 有 deadline 时
// 给本回合留出 taskReplyReserve。返回 0 表示不要阻塞（提交后立即返回快照）。
func taskWaitBudget(ctx context.Context, max time.Duration) time.Duration {
	dl, ok := ctx.Deadline()
	if !ok {
		return max
	}
	left := time.Until(dl) - taskReplyReserve
	if left >= max {
		return max
	}
	if left < taskMinBlockingWait {
		return 0
	}
	return left
}

// waitStatusResult 是 wait 模式的返回结构。
//
// 内嵌 StatusResult，保证与非 wait 模式的字段完全一致（agent 无需区分两种返回形态），
// 额外携带等待过程的元信息。
type waitStatusResult struct {
	*StatusResult

	// Waited 本次服务端等待的时长（人类可读，如 "3m12s"）。
	Waited string `json:"waited,omitempty"`

	// TimedOut 为 true 表示等待超时返回，工作流**仍在进行中**。
	// agent 可以再次调用继续等待，或转而检查节点详情。
	TimedOut bool `json:"timedOut,omitempty"`

	// Hint 给 agent 的下一步建议，避免它在超时后瞎猜。
	Hint string `json:"hint,omitempty"`
}

func pausedOrWaitingHint(status WorkflowStatus) (string, bool) {
	switch status {
	case WorkflowPaused:
		return "The task has been paused. Do NOT call task again (that would start a NEW task). " +
			"Tell the user the task is paused; it can be resumed or steered via task_control, " +
			"and when it later finishes its result will be delivered back to this conversation automatically.", true
	case WorkflowAwaitingInput:
		return "The task is suspended awaiting user input (see pendingInput). Do NOT call task again (that would start a NEW task). " +
			"Relay the pending question and options to the user; if they answer via an interactive card it resumes automatically, " +
			"and if they reply in chat text, submit their reply via task_control with action=\"answer\" (using message and/or selectedIds).", true
	default:
		return "", false
	}
}

// waitForTerminal 阻塞轮询工作流状态，直到进入终态、暂停/等待输入、超时或 ctx 被取消。
//
// timeout <= 0 时使用 statusWaitDefaultTimeout；超过 statusWaitMaxTimeout 会被截断。
// onProgress 非 nil 时会在每次轮询后回调，用于把等待进度推送给前端（避免界面看起来卡死）。
//
// 返回的 error 仅代表「查不到这个工作流」这类真实错误；超时不算错误，通过
// waitStatusResult.TimedOut 表达。
func waitForTerminal(
	ctx context.Context,
	mgr *Manager,
	wfID string,
	timeout time.Duration,
	onProgress func(*StatusResult, time.Duration),
) (*waitStatusResult, error) {
	if timeout <= 0 {
		timeout = statusWaitDefaultTimeout
	}
	if timeout > statusWaitMaxTimeout {
		timeout = statusWaitMaxTimeout
	}

	start := time.Now()

	// 先查一次：工作流可能已经结束或已暂停，此时不该白等一个轮询间隔。
	st, err := mgr.GetStatus(wfID)
	if err != nil {
		return nil, err
	}
	if st.Status.IsTerminal() {
		// 阻塞路径已拿到终态并准备返回给 agent —— 标记交付，避免终态事件重复唤醒。
		mgr.markDelivered(wfID)
		return &waitStatusResult{
			StatusResult: st,
			Waited:       time.Since(start).Truncate(time.Second).String(),
		}, nil
	}
	if hint, stopWait := pausedOrWaitingHint(st.Status); stopWait {
		// 非终态暂停/等待用户输入：不调用 markDelivered，释放当前对话回合；
		// 后续恢复跑完进入终态时仍能正常经 tryDeliverToAgent 自动续跑。
		return &waitStatusResult{
			StatusResult: st,
			Waited:       time.Since(start).Truncate(time.Second).String(),
			Hint:         hint,
		}, nil
	}

	deadline := time.After(timeout)
	ticker := time.NewTicker(statusWaitPollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			// 用户停止或连接断开：立即返回当前快照，不再等待。
			// 这里不返回 ctx.Err()，因为「已经拿到的状态」对调用方仍然有用。
			return &waitStatusResult{
				StatusResult: st,
				Waited:       time.Since(start).Truncate(time.Second).String(),
				TimedOut:     true,
				Hint:         "The wait was canceled (the user stopped it or the connection dropped). The task is still running in the background.",
			}, nil

		case <-deadline:
			return &waitStatusResult{
				StatusResult: st,
				Waited:       time.Since(start).Truncate(time.Second).String(),
				TimedOut:     true,
				Hint: "The wait timed out, but the task is still running in the background. Do NOT call task again — " +
					"that would start a NEW task. Use task_detail to inspect sub-task progress, " +
					"or simply tell the user the task is still in progress. NEVER switch to high-frequency polling.",
			}, nil

		case <-ticker.C:
			next, err := mgr.GetStatus(wfID)
			if err != nil {
				// 单次查询失败不终止等待（可能是瞬时 DB 争用），保留上一次快照继续。
				continue
			}
			st = next
			if st.Status.IsTerminal() {
				// 阻塞路径已拿到终态并准备返回给 agent —— 标记交付，避免终态事件重复唤醒。
				mgr.markDelivered(wfID)
				return &waitStatusResult{
					StatusResult: st,
					Waited:       time.Since(start).Truncate(time.Second).String(),
				}, nil
			}
			if hint, stopWait := pausedOrWaitingHint(st.Status); stopWait {
				return &waitStatusResult{
					StatusResult: st,
					Waited:       time.Since(start).Truncate(time.Second).String(),
					Hint:         hint,
				}, nil
			}
			if onProgress != nil {
				onProgress(st, time.Since(start))
			}
		}
	}
}
