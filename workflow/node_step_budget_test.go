package workflow

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kasuganosora/thinkbot/agent/prompt"
	"github.com/kasuganosora/thinkbot/agent/tools"
	"github.com/kasuganosora/thinkbot/llm"
	"github.com/kasuganosora/thinkbot/subagent"
)

// stepBudgetProvider keeps calling probe_tool until it sees the budget nudge.
type stepBudgetProvider struct {
	mu        sync.Mutex
	toolCalls int
	sawNudge  bool
	comply    bool
	review    bool
}

func (p *stepBudgetProvider) Name() string { return "steps" }

func (p *stepBudgetProvider) DoGenerate(context.Context, llm.GenerateParams) (*llm.GenerateResult, error) {
	return &llm.GenerateResult{Text: "done", FinishReason: llm.FinishReasonStop}, nil
}

func (p *stepBudgetProvider) DoStream(_ context.Context, params llm.GenerateParams) (*llm.StreamResult, error) {
	p.mu.Lock()
	withTools := len(params.Tools) > 0
	if withTools {
		p.toolCalls++
	}
	n := p.toolCalls
	nudged := false
	for _, m := range params.Messages {
		if strings.Contains(llm.TextFromParts(m.Content), "budget is nearly exhausted") {
			nudged = true
			p.sawNudge = true
		}
	}
	comply, review := p.comply, p.review
	p.mu.Unlock()

	ch := make(chan llm.StreamPart, 4)
	go func() {
		defer close(ch)
		if !withTools || (comply && nudged) {
			text := "finished from the artifacts already on disk"
			if review || !withTools {
				text = `{"passed":true,"feedback":""}`
			}
			ch <- &llm.TextDeltaPart{Text: text}
			ch <- &llm.FinishStepPart{FinishReason: llm.FinishReasonStop}
			return
		}
		ch <- &llm.StreamToolCallPart{
			ToolCallID: fmt.Sprintf("c-%d", n),
			ToolName:   "probe_tool",
			Input:      map[string]any{"i": n},
		}
		ch <- &llm.FinishStepPart{FinishReason: llm.FinishReasonToolCalls}
	}()
	return &llm.StreamResult{Stream: ch}, nil
}

func (p *stepBudgetProvider) snapshot() (calls int, sawNudge bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.toolCalls, p.sawNudge
}

func newStepBudgetExecutor(t *testing.T, prov *stepBudgetProvider) *Executor {
	t.Helper()
	tm := tools.NewToolManager(prompt.NewRegistry(), nil, nil)
	if err := tm.Register(tools.ToolDef{
		Tool: llm.Tool{
			Name:        "probe_tool",
			Description: "probe",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"i": map[string]any{"type": "integer"},
				},
			},
			Execute: llm.ToolExecuteFunc(func(*llm.ToolExecContext, any) (any, error) {
				return "ok", nil
			}),
		},
	}); err != nil {
		t.Fatal(err)
	}
	sa := subagent.NewSubAgentManager(prov, "test-model")
	sa.SetDefaultToolSteps(25)
	sa.SetToolResolver(tm, tools.ToolSessionContext{Channel: "web"})
	return NewExecutor(sa, nil, nil)
}

func TestExecuteAppliesHardToolStepsAndNudge(t *testing.T) {
	prov := &stepBudgetProvider{comply: true}
	e := newStepBudgetExecutor(t, prov)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if _, err := e.Execute(ctx, &DAGNode{ID: "n1", Name: "build", Task: "edit the package"}); err != nil {
		calls, saw := prov.snapshot()
		t.Fatalf("execute: %v (calls=%d nudge=%v)", err, calls, saw)
	}
	calls, saw := prov.snapshot()
	if !saw {
		t.Fatal("execute did not inject the budget nudge")
	}
	if calls > 25 || calls >= nodeToolHardSteps {
		t.Fatalf("complying execute did not stop on the nudge, calls=%d hard=%d", calls, nodeToolHardSteps)
	}
}

func TestExecuteHardCapStopsARunawayToolLoop(t *testing.T) {
	prov := &stepBudgetProvider{comply: false}
	e := newStepBudgetExecutor(t, prov)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	_, err := e.Execute(ctx, &DAGNode{ID: "n1", Name: "build", Task: "edit the package"})
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	calls, _ := prov.snapshot()
	if calls != nodeToolHardSteps {
		t.Fatalf("tool calls=%d, want hard cap %d", calls, nodeToolHardSteps)
	}
}

func TestReviewAppliesHardToolStepsAndNudge(t *testing.T) {
	prov := &stepBudgetProvider{comply: true, review: true}
	e := newStepBudgetExecutor(t, prov)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if _, err := e.Review(ctx, &DAGNode{ID: "n1", Name: "build", Task: "check the package"}, "product"); err != nil {
		calls, saw := prov.snapshot()
		t.Fatalf("review: %v (calls=%d nudge=%v)", err, calls, saw)
	}
	calls, saw := prov.snapshot()
	if !saw {
		t.Fatal("review did not inject the budget nudge")
	}
	if calls > 25 || calls >= nodeToolHardSteps {
		t.Fatalf("review calls=%d, hard=%d", calls, nodeToolHardSteps)
	}
}
