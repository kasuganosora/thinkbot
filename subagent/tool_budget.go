package subagent

import "github.com/kasuganosora/thinkbot/llm"

// ToolBudgetError is returned by DelegateStream when the caller set
// WithReportToolBudget and the tool loop stopped on the step guard
// (hard cap or a repeated-call stall) instead of a normal finish.
// Text is whatever the model had already written, so the caller can
// salvage a final answer that landed on the last step.
type ToolBudgetError struct {
	Reason string
	Text   string
}

func (e *ToolBudgetError) Error() string {
	if e == nil || e.Reason == "" {
		return "tool budget exhausted"
	}
	return "tool budget exhausted: " + e.Reason
}

// toolBudget is the caller's exploration limit, read back from options.
type toolBudget struct {
	steps  int
	hard   int
	nudge  string
	report bool
}

func toolBudgetFromOptions(opts []Option) toolBudget {
	probe := &SubAgent{}
	for _, opt := range opts {
		if opt != nil {
			opt(probe)
		}
	}
	return toolBudget{
		steps:  probe.toolSteps,
		hard:   probe.hardToolSteps,
		nudge:  probe.budgetNudge,
		report: probe.reportToolBudget,
	}
}

// delegateToolOptions builds the tool options appended after the caller's
// own options. An explicit caller step budget replaces the manager default;
// hard cap, nudge, and the budget signal are forwarded only when set.
func delegateToolOptions(caller []Option, tools []llm.Tool, managerDefault int) []Option {
	budget := toolBudgetFromOptions(caller)
	steps := budget.steps
	if steps <= 0 {
		steps = managerDefault
	}
	out := []Option{WithTools(tools...), WithToolSteps(steps)}
	if budget.hard > 0 {
		out = append(out, WithHardToolSteps(budget.hard))
	}
	if budget.nudge != "" {
		out = append(out, WithBudgetNudge(budget.nudge))
	}
	if budget.report {
		out = append(out, WithReportToolBudget())
	}
	return out
}
