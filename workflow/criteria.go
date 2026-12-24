package workflow

import (
	"context"
	"fmt"
	"strings"
)

const (
	// maxAcceptanceCriteria 限制 GoalMode 需求级验收清单最多包含 8 条（r1..r8）。
	maxAcceptanceCriteria = 8

	// maxCriteriaCorrectionRetries 仅存在覆盖缺口或引用缺陷（无 unmet_criterion）时，
	// 轻量无工具补证修正的最大重试次数（对齐 NOCA MAX_ASSESSMENT_CORRECTIONS = 2）。
	maxCriteriaCorrectionRetries = 2
)

// reviewCriteriaContext 通过 context.Context 传递给 Executor.Review / reviewVerdictOnly，
// 避免破坏 NodeExecutor.Review(ctx, node, product) 签名兼容性。
type reviewCriteriaContext struct {
	Criteria        []AcceptanceCriterion
	EligibleNodeIDs []string
	// CorrectionHint 非空时表示这是对上一轮审查 JSON 的轻量无工具补证修正调用。
	CorrectionHint string
	// PriorVerdicts 保存上一轮被拒收的判定清单，供无工具补证修正参考。
	PriorVerdicts []CriterionVerdict
}

type reviewCriteriaCtxKey struct{}

func withReviewCriteria(ctx context.Context, rc reviewCriteriaContext) context.Context {
	if len(rc.Criteria) == 0 {
		return ctx
	}
	cp := reviewCriteriaContext{
		Criteria:        append([]AcceptanceCriterion(nil), rc.Criteria...),
		EligibleNodeIDs: append([]string(nil), rc.EligibleNodeIDs...),
		CorrectionHint:  rc.CorrectionHint,
		PriorVerdicts:   cloneCriteriaVerdicts(rc.PriorVerdicts),
	}
	return context.WithValue(ctx, reviewCriteriaCtxKey{}, cp)
}

func reviewCriteriaFromContext(ctx context.Context) (reviewCriteriaContext, bool) {
	if ctx == nil {
		return reviewCriteriaContext{}, false
	}
	rc, ok := ctx.Value(reviewCriteriaCtxKey{}).(reviewCriteriaContext)
	if !ok || len(rc.Criteria) == 0 {
		return reviewCriteriaContext{}, false
	}
	return rc, true
}

func cloneAcceptanceCriteria(src []AcceptanceCriterion) []AcceptanceCriterion {
	if len(src) == 0 {
		return nil
	}
	out := make([]AcceptanceCriterion, len(src))
	copy(out, src)
	return out
}

func cloneCriteriaVerdicts(src []CriterionVerdict) []CriterionVerdict {
	if len(src) == 0 {
		return nil
	}
	out := make([]CriterionVerdict, len(src))
	for i, v := range src {
		out[i] = v
		if len(v.Evidence) > 0 {
			out[i].Evidence = append([]string(nil), v.Evidence...)
		}
	}
	return out
}

// normalizeAcceptanceCriteria 将分析器输出的原始验收清单（支持 string 或 {id,text} 对象）
// 规范化为编号连续的 r1..rn（或从 startIdx 起编号），去重、去空并截断至 maxAcceptanceCriteria 条。
func normalizeAcceptanceCriteria(raw []any, startIdx int) []AcceptanceCriterion {
	if len(raw) == 0 {
		return nil
	}
	if startIdx <= 0 {
		startIdx = 1
	}
	seen := make(map[string]struct{}, len(raw))
	out := make([]AcceptanceCriterion, 0, len(raw))
	for _, item := range raw {
		if len(out) >= maxAcceptanceCriteria {
			break
		}
		var text string
		switch v := item.(type) {
		case string:
			text = strings.TrimSpace(v)
		case map[string]any:
			if t, ok := v["text"].(string); ok {
				text = strings.TrimSpace(t)
			} else if d, ok := v["description"].(string); ok {
				text = strings.TrimSpace(d)
			}
		}
		if text == "" {
			continue
		}
		key := strings.ToLower(text)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, AcceptanceCriterion{
			ID:   fmt.Sprintf("r%d", startIdx+len(out)),
			Text: text,
		})
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// mergeAcceptanceCriteria 在 Steer 重规划时保留既有条目，并按需追加不重复的新要求（总上限 8 条）。
func mergeAcceptanceCriteria(existing, extra []AcceptanceCriterion) []AcceptanceCriterion {
	if len(existing) == 0 && len(extra) == 0 {
		return nil
	}
	out := make([]AcceptanceCriterion, 0, len(existing)+len(extra))
	seen := make(map[string]struct{}, len(existing)+len(extra))
	usedIDs := make(map[string]struct{}, len(existing)+len(extra))
	nextNum := 1
	nextCriterionID := func() string {
		for {
			cand := fmt.Sprintf("r%d", nextNum)
			nextNum++
			if _, taken := usedIDs[strings.ToLower(cand)]; !taken {
				usedIDs[strings.ToLower(cand)] = struct{}{}
				return cand
			}
		}
	}
	for _, c := range existing {
		text := strings.TrimSpace(c.Text)
		if text == "" {
			continue
		}
		if len(out) >= maxAcceptanceCriteria {
			break
		}
		id := strings.TrimSpace(c.ID)
		if id != "" {
			usedIDs[strings.ToLower(id)] = struct{}{}
		}
		seen[strings.ToLower(text)] = struct{}{}
		out = append(out, AcceptanceCriterion{ID: id, Text: text})
	}
	for i := range out {
		if out[i].ID == "" {
			out[i].ID = nextCriterionID()
		}
	}
	for _, c := range extra {
		if len(out) >= maxAcceptanceCriteria {
			break
		}
		text := strings.TrimSpace(c.Text)
		if text == "" {
			continue
		}
		key := strings.ToLower(text)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, AcceptanceCriterion{
			ID:   nextCriterionID(),
			Text: text,
		})
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// eligibleEvidenceNodeIDs 计算当前时刻可用于证明验收条目满足的合法节点 ID 列表（按 DAG 节点顺序）：
//   - 前序/其它节点：Status == NodeCompleted && Outcome != OutcomeNoop && !Outcome.IsBlocked()
//   - 当前自审节点自身：产出非空且 Outcome != OutcomeNoop && !Outcome.IsBlocked()
func eligibleEvidenceNodeIDs(wf *Workflow, currentNode *DAGNode, currentProduct string) []string {
	if wf == nil {
		return nil
	}
	var out []string
	for _, n := range wf.Nodes {
		if n == nil {
			continue
		}
		if currentNode != nil && n.ID == currentNode.ID {
			if strings.TrimSpace(currentProduct) != "" && n.Outcome != OutcomeNoop && !n.Outcome.IsBlocked() {
				out = append(out, n.ID)
			}
			continue
		}
		if n.Status == NodeCompleted && n.Outcome != OutcomeNoop && !n.Outcome.IsBlocked() {
			out = append(out, n.ID)
		}
	}
	return out
}

// criteriaValidationResult 表示对审查输出中 criteria 数组的确定性门控校验结论。
type criteriaValidationResult struct {
	Valid           bool
	MissingCoverage []string
	UnmetCriteria   []string
	InvalidEvidence []string
	EligibleNodeIDs []string
}

// OnlyCitationOrCoverageGap 为 true 表示不存在 unmet 条目，仅缺少条目覆盖或证据引用不规范，
// 可通过轻量无工具补证修正解决（无需重跑工作节点）。
func (r criteriaValidationResult) OnlyCitationOrCoverageGap() bool {
	return !r.Valid && len(r.UnmetCriteria) == 0 && (len(r.MissingCoverage) > 0 || len(r.InvalidEvidence) > 0)
}

// CorrectionPrompt 生成用于轻量无工具补证修正的纯英文纠偏提示。
func (r criteriaValidationResult) CorrectionPrompt() string {
	var sb strings.Builder
	sb.WriteString("Your previous review verdict JSON failed deterministic acceptance-criteria validation:\n")
	if len(r.MissingCoverage) > 0 {
		fmt.Fprintf(&sb, "- Missing coverage for criterion ID(s): %s\n", strings.Join(r.MissingCoverage, ", "))
	}
	for _, reason := range r.InvalidEvidence {
		fmt.Fprintf(&sb, "- Invalid evidence: %s\n", reason)
	}
	if len(r.EligibleNodeIDs) > 0 {
		fmt.Fprintf(&sb, "Eligible evidence node IDs you may cite: [%s]\n", strings.Join(r.EligibleNodeIDs, ", "))
	} else {
		sb.WriteString("Eligible evidence node IDs: (none — mark unverified criteria as \"unmet\" and set \"passed\": false)\n")
	}
	sb.WriteString("Re-emit ONLY the corrected single-line verdict JSON with every criterion ID r1..rn covered and valid evidence node IDs (or set status=\"unmet\" and passed=false if genuinely not met).")
	return sb.String()
}

// FailureFeedback 生成用于强制翻转 passed=false 并驱动 GoalMode 闭环回退的明确反馈。
func (r criteriaValidationResult) FailureFeedback() string {
	var parts []string
	if len(r.UnmetCriteria) > 0 {
		parts = append(parts, fmt.Sprintf("Unmet acceptance criteria: %s", strings.Join(r.UnmetCriteria, ", ")))
	}
	if len(r.MissingCoverage) > 0 {
		parts = append(parts, fmt.Sprintf("Unverified acceptance criteria (missing from review verdict): %s", strings.Join(r.MissingCoverage, ", ")))
	}
	if len(r.InvalidEvidence) > 0 {
		parts = append(parts, fmt.Sprintf("Insufficient or invalid evidence citations: %s", strings.Join(r.InvalidEvidence, "; ")))
	}
	if len(parts) == 0 {
		return "Acceptance criteria verification failed."
	}
	return "Acceptance criteria gate rejected completion: " + strings.Join(parts, " | ") +
		". Complete the missing requirement(s) and ensure verifiable evidence is produced."
}

// validateCriteriaVerdicts 对审查模型返回的 criteria 清单执行确定性三道门控校验：
//  1. 全覆盖检查：wf.AcceptanceCriteria 中每条 r1..rn 必须全部出现；
//  2. 满足度检查：任一条目 status != "satisfied" 判 unmet_criterion；
//  3. 真实证据检查：每条 satisfied 至少引用 1 个在 wf 中真实存在的合法节点 ID
//     （前序节点须 completed 且非 noop/blocked；当前自审节点须产出非空且非 noop/blocked）。
func validateCriteriaVerdicts(wf *Workflow, currentNode *DAGNode, currentProduct string, verdicts []CriterionVerdict) criteriaValidationResult {
	res := criteriaValidationResult{
		EligibleNodeIDs: eligibleEvidenceNodeIDs(wf, currentNode, currentProduct),
	}
	if wf == nil || len(wf.AcceptanceCriteria) == 0 {
		res.Valid = true
		return res
	}

	nodesByID := make(map[string]*DAGNode, len(wf.Nodes))
	for _, n := range wf.Nodes {
		if n != nil {
			nodesByID[n.ID] = n
		}
	}

	verdictByID := make(map[string]CriterionVerdict, len(verdicts))
	for _, v := range verdicts {
		id := strings.ToLower(strings.TrimSpace(v.ID))
		if id != "" {
			verdictByID[id] = v
		}
	}

	for _, c := range wf.AcceptanceCriteria {
		cid := strings.TrimSpace(c.ID)
		v, ok := verdictByID[strings.ToLower(cid)]
		if !ok {
			res.MissingCoverage = append(res.MissingCoverage, cid)
			continue
		}
		status := strings.ToLower(strings.TrimSpace(v.Status))
		if status != "satisfied" {
			label := cid
			if note := strings.TrimSpace(v.Note); note != "" {
				label = fmt.Sprintf("%s (%s)", cid, note)
			} else if strings.TrimSpace(c.Text) != "" {
				label = fmt.Sprintf("%s (%s)", cid, strings.TrimSpace(c.Text))
			}
			res.UnmetCriteria = append(res.UnmetCriteria, label)
			continue
		}

		// status == "satisfied": 必须至少引用 1 个真实合法证据节点，且不得夹带任何非法节点 ID。
		var cited []string
		for _, ev := range v.Evidence {
			if e := strings.TrimSpace(ev); e != "" {
				cited = append(cited, e)
			}
		}
		if len(cited) == 0 {
			res.InvalidEvidence = append(res.InvalidEvidence, fmt.Sprintf("%s: satisfied criterion must cite at least one evidence node ID", cid))
			continue
		}
		for _, evID := range cited {
			target, exists := nodesByID[evID]
			if !exists {
				res.InvalidEvidence = append(res.InvalidEvidence, fmt.Sprintf("%s: cited unknown node %q", cid, evID))
				continue
			}
			if currentNode != nil && evID == currentNode.ID {
				if strings.TrimSpace(currentProduct) == "" {
					res.InvalidEvidence = append(res.InvalidEvidence, fmt.Sprintf("%s: cited current node %q has empty output", cid, evID))
				} else if currentNode.Outcome == OutcomeNoop || currentNode.Outcome.IsBlocked() {
					res.InvalidEvidence = append(res.InvalidEvidence, fmt.Sprintf("%s: cited current node %q has ineligible outcome %q", cid, evID, currentNode.Outcome))
				}
				continue
			}
			if target.Status != NodeCompleted {
				res.InvalidEvidence = append(res.InvalidEvidence, fmt.Sprintf("%s: cited node %q is not completed (status=%s)", cid, evID, target.Status))
				continue
			}
			if target.Outcome == OutcomeNoop || target.Outcome.IsBlocked() {
				res.InvalidEvidence = append(res.InvalidEvidence, fmt.Sprintf("%s: cited node %q has ineligible outcome %q", cid, evID, target.Outcome))
			}
		}
	}

	res.Valid = len(res.MissingCoverage) == 0 && len(res.UnmetCriteria) == 0 && len(res.InvalidEvidence) == 0
	return res
}

// parseCriteriaVerdictsFromProbe 从审查 JSON 对象中提取可选的 criteria 验收数组。
func parseCriteriaVerdictsFromProbe(probe map[string]any) []CriterionVerdict {
	raw, exists := probe["criteria"]
	if !exists || raw == nil {
		return nil
	}
	items, ok := raw.([]any)
	if !ok || len(items) == 0 {
		return nil
	}
	out := make([]CriterionVerdict, 0, len(items))
	for _, item := range items {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		id, _ := m["id"].(string)
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		status, _ := m["status"].(string)
		status = strings.ToLower(strings.TrimSpace(status))
		note, _ := m["note"].(string)
		note = strings.TrimSpace(note)

		var evidence []string
		switch ev := m["evidence"].(type) {
		case []any:
			for _, e := range ev {
				if s, ok := e.(string); ok && strings.TrimSpace(s) != "" {
					evidence = append(evidence, strings.TrimSpace(s))
				}
			}
		case string:
			if strings.TrimSpace(ev) != "" {
				evidence = append(evidence, strings.TrimSpace(ev))
			}
		}
		out = append(out, CriterionVerdict{
			ID:       id,
			Status:   status,
			Evidence: evidence,
			Note:     note,
		})
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// formatReviewCriteriaBlock 为终审节点和 reviewVerdictOnly 生成需求级验收清单与 JSON 约束块（纯英文指令）。
func formatReviewCriteriaBlock(rc reviewCriteriaContext) string {
	if len(rc.Criteria) == 0 {
		return ""
	}
	var sb strings.Builder
	sb.WriteString("## Goal Acceptance Criteria Checklist (MANDATORY)\n")
	sb.WriteString("Evaluate EVERY criterion below and include a \"criteria\" array in your final verdict JSON:\n")
	for _, c := range rc.Criteria {
		fmt.Fprintf(&sb, "- %s: %s\n", c.ID, strings.TrimSpace(c.Text))
	}
	if len(rc.EligibleNodeIDs) > 0 {
		fmt.Fprintf(&sb, "\nEligible evidence node IDs (completed, non-noop, non-blocked): [%s]\n",
			strings.Join(rc.EligibleNodeIDs, ", "))
	} else {
		sb.WriteString("\nEligible evidence node IDs: (none)\n")
	}
	sb.WriteString("Rules for \"criteria\":\n")
	sb.WriteString("- Every criterion ID above MUST appear in \"criteria\".\n")
	sb.WriteString("- Use status \"satisfied\" ONLY when backed by at least one eligible node ID in \"evidence\"; otherwise use \"unmet\" and set \"passed\": false.\n")
	sb.WriteString("- NEVER fabricate node IDs or cite incomplete/noop/blocked nodes.\n")
	sb.WriteString("- Required JSON shape: {\"passed\": true, \"criteria\": [{\"id\": \"r1\", \"status\": \"satisfied\", \"evidence\": [\"n1\"], \"note\": \"\"}], \"notes\": \"\"}\n")
	sb.WriteString("  or {\"passed\": false, \"feedback\": \"...\", \"criteria\": [{\"id\": \"r1\", \"status\": \"unmet\", \"evidence\": [], \"note\": \"...\"}], \"notes\": \"\"}")
	if len(rc.PriorVerdicts) > 0 {
		sb.WriteString("\n\nPrior criteria verdicts submitted:\n")
		for _, pv := range rc.PriorVerdicts {
			fmt.Fprintf(&sb, "- %s: status=%s evidence=[%s]", pv.ID, pv.Status, strings.Join(pv.Evidence, ", "))
			if strings.TrimSpace(pv.Note) != "" {
				fmt.Fprintf(&sb, " note=%q", strings.TrimSpace(pv.Note))
			}
			sb.WriteByte('\n')
		}
	}
	if strings.TrimSpace(rc.CorrectionHint) != "" {
		sb.WriteString("\n\n## Correction Required\n")
		sb.WriteString(strings.TrimSpace(rc.CorrectionHint))
	}
	return sb.String()
}
