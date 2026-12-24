package workflow

import (
	"fmt"
	"sort"
	"strings"
)

const caveatReasonMaxRunes = 160

// computeWorkflowCaveats 汇总工作流在执行期间产生的完成态保留意见（Caveats）。
//
// 保留意见用于区分「表面 completed」与「存在残缺规划 / 降级节点 / 中断恢复 / 并发写冲突」，
// 让上游调用方、状态面板与续跑 agent 如实向用户交代风险，而不是静默报喜。
//
// 汇总范围（输出顺序稳定、确定）：
//  1. PlanPartial：规划阶段末次尝试仅从闭合 <result> 的残缺 JSON 中部分挽救出节点；
//  2. completed 节点的 partial / noop 降级结果（附 OutcomeReason）；
//  3. 执行期间曾发生中断恢复（InterruptedRuns > 0）的节点；
//  4. WriteConflicts（标明是否 destructive）。
func computeWorkflowCaveats(wf *Workflow) []string {
	if wf == nil {
		return nil
	}

	var caveats []string

	if wf.PlanPartial {
		caveats = append(caveats,
			"plan_partial: the workflow DAG was partially salvaged from truncated analyzer output on the final attempt; some originally planned steps may be missing")
	}
	if wf.ConfigChangedOnResume {
		caveats = append(caveats,
			"config_changed_on_resume: workflow model or scheduling settings changed between initial submission and resume")
	}

	for _, n := range wf.Nodes {
		if n == nil {
			continue
		}
		label := formatCaveatNodeLabel(n)
		if n.Status == NodeCompleted && n.Outcome.IsDegraded() {
			reason := strings.TrimSpace(sanitizeFeedback(n.OutcomeReason).Cleaned)
			reason = strings.ReplaceAll(reason, "\n", " ")
			if reason != "" {
				reason, _ = truncateRunesUTF8(reason, caveatReasonMaxRunes, "...")
				caveats = append(caveats, fmt.Sprintf("degraded_node(%s): completed with outcome=%s (%s)", label, n.Outcome, reason))
			} else {
				caveats = append(caveats, fmt.Sprintf("degraded_node(%s): completed with outcome=%s", label, n.Outcome))
			}
		}
		if n.InterruptedRuns > 0 {
			caveats = append(caveats, fmt.Sprintf("interrupted_node(%s): interrupted %d time(s) during execution before resuming", label, n.InterruptedRuns))
		}
		if n.Status == NodeCompleted && n.TotalAttempts > 3 {
			caveats = append(caveats, fmt.Sprintf("high_attempt_node(%s): completed after %d cumulative execution attempts", label, n.TotalAttempts))
		}
	}

	if len(wf.WriteConflicts) > 0 {
		conflicts := make([]WriteConflict, len(wf.WriteConflicts))
		copy(conflicts, wf.WriteConflicts)
		sort.SliceStable(conflicts, func(i, j int) bool {
			return conflicts[i].Path < conflicts[j].Path
		})
		for _, c := range conflicts {
			severity := "non-destructive"
			if c.Destructive {
				severity = "destructive"
			}
			nodes := append([]string(nil), c.NodeIDs...)
			sort.Strings(nodes)
			cleanPath := sanitizeFeedback(c.Path).Cleaned
			caveats = append(caveats, fmt.Sprintf("write_conflict(%s): path %q modified concurrently by nodes [%s]",
				severity, cleanPath, strings.Join(nodes, ", ")))
		}
	}

	if len(caveats) == 0 {
		return nil
	}
	return caveats
}

func formatCaveatNodeLabel(n *DAGNode) string {
	cleanName := strings.TrimSpace(sanitizeFeedback(n.Name).Cleaned)
	if cleanName == "" {
		return n.ID
	}
	return fmt.Sprintf("%s(%s)", n.ID, cleanName)
}
