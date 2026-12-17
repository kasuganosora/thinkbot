package subagent

import (
	"testing"
	"time"

	"github.com/kasuganosora/thinkbot/llm"
)

func TestDelegateToolOptions_CallerBudgetOverridesDefault(t *testing.T) {
	caller := delegateToolOptions([]Option{
		WithToolSteps(6),
		WithHardToolSteps(8),
		WithBudgetNudge("STOP-NOW"),
		WithReportToolBudget(),
	}, []llm.Tool{{Name: "list_dir", Description: "list"}}, 25)
	sa := New(nil, "m", caller...)
	if sa.toolSteps != 6 || sa.hardToolSteps != 8 || sa.budgetNudge != "STOP-NOW" || !sa.reportToolBudget {
		t.Fatalf("caller budget lost: steps=%d hard=%d nudge=%q report=%v",
			sa.toolSteps, sa.hardToolSteps, sa.budgetNudge, sa.reportToolBudget)
	}
	if len(sa.extraTools) != 1 || sa.extraTools[0].Name != "list_dir" {
		t.Fatalf("tools=%v", sa.extraTools)
	}

	fallback := delegateToolOptions(nil, []llm.Tool{{Name: "list_dir", Description: "list"}}, 25)
	sa = New(nil, "m", fallback...)
	if sa.toolSteps != 25 || sa.hardToolSteps != 0 || sa.reportToolBudget {
		t.Fatalf("manager default not preserved: steps=%d hard=%d report=%v",
			sa.toolSteps, sa.hardToolSteps, sa.reportToolBudget)
	}
}

func TestHardTimeoutFor_UsesSingleFactor(t *testing.T) {
	if got := HardTimeoutFor(12 * time.Minute); got != 12*time.Minute*delegateHardTimeoutFactor {
		t.Fatalf("HardTimeoutFor(12m)=%s", got)
	}
	if HardTimeoutFor(0) != 0 {
		t.Fatal("non-positive stuck must not invent a cap")
	}
}
