package workflow

import (
	"context"
	"errors"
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

// exploreProvider keeps calling list_dir with a fresh argument until it sees
// the exploration nudge, then either emits the DAG or keeps calling.
type exploreProvider struct {
	mu       sync.Mutex
	calls    int
	sawNudge bool
	comply   bool
}

func (p *exploreProvider) Name() string { return "explore" }
func (p *exploreProvider) DoGenerate(context.Context, llm.GenerateParams) (*llm.GenerateResult, error) {
	return nil, errors.New("stream not supported")
}
func (p *exploreProvider) DoStream(_ context.Context, params llm.GenerateParams) (*llm.StreamResult, error) {
	p.mu.Lock()
	p.calls++
	n := p.calls
	nudged := false
	for _, m := range params.Messages {
		if strings.Contains(llm.TextFromParts(m.Content), "Exploration budget is nearly exhausted") {
			nudged = true
			p.sawNudge = true
		}
	}
	comply := p.comply
	p.mu.Unlock()

	ch := make(chan llm.StreamPart, 4)
	go func() {
		defer close(ch)
		if comply && nudged {
			ch <- &llm.TextDeltaPart{Text: "<result>" + testDAGJSON + "</result>"}
			ch <- &llm.FinishStepPart{FinishReason: llm.FinishReasonStop}
			return
		}
		ch <- &llm.StreamToolCallPart{
			ToolCallID: fmt.Sprintf("c-%d", n),
			ToolName:   "list_dir",
			Input:      map[string]any{"i": n},
		}
		ch <- &llm.FinishStepPart{FinishReason: llm.FinishReasonToolCalls}
	}()
	return &llm.StreamResult{Stream: ch}, nil
}

func (p *exploreProvider) snapshot() (calls int, sawNudge bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls, p.sawNudge
}

func newExploringAnalyzer(t *testing.T, prov *exploreProvider) *Analyzer {
	t.Helper()
	tm := tools.NewToolManager(prompt.NewRegistry(), nil, nil)
	if err := tm.Register(tools.ToolDef{
		Tool: llm.Tool{
			Name:        "list_dir",
			Description: "list a directory",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"i": map[string]any{"type": "integer"},
				},
			},
			Execute: llm.ToolExecuteFunc(func(ctx *llm.ToolExecContext, input any) (any, error) {
				return "a.go", nil
			}),
		},
	}); err != nil {
		t.Fatal(err)
	}
	sa := subagent.NewSubAgentManager(prov, "test-model")
	// The production manager default is larger than the analyzer budget.
	// The analyzer must keep its own cap.
	sa.SetDefaultToolSteps(25)
	sa.SetToolResolver(tm, tools.ToolSessionContext{Channel: "web"})
	return NewAnalyzer(sa, nil, EngineConfig{
		AnalyzerMaxTokens:    1024,
		AnalyzerStuckTimeout: 30 * time.Second,
	}, nil)
}

func TestAnalyzer_ExplorationBudgetNudgesThenEmitsDAG(t *testing.T) {
	prev := analyzerRetryWait
	analyzerRetryWait = func(int) time.Duration { return 0 }
	t.Cleanup(func() { analyzerRetryWait = prev })

	prov := &exploreProvider{comply: true}
	a := newExploringAnalyzer(t, prov)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	nodes, err := a.Analyze(ctx, "split this requirement", false)
	if err != nil {
		calls, saw := prov.snapshot()
		t.Fatalf("analyze: %v (calls=%d nudge=%v)", err, calls, saw)
	}
	if len(nodes) != 1 || nodes[0].ID != "n1" {
		t.Fatalf("nodes=%v", nodes)
	}
	calls, saw := prov.snapshot()
	if !saw {
		t.Fatal("model was not nudged to stop exploring")
	}
	if calls > analyzerExploreHardSteps {
		t.Fatalf("exploration calls=%d, hard cap=%d", calls, analyzerExploreHardSteps)
	}
	if calls >= 25 {
		t.Fatalf("analyzer used the manager default step budget, calls=%d", calls)
	}
}

func TestAnalyzer_ExplorationBudgetExhaustedIsDistinct(t *testing.T) {
	prev := analyzerRetryWait
	analyzerRetryWait = func(int) time.Duration { return 0 }
	t.Cleanup(func() { analyzerRetryWait = prev })

	prov := &exploreProvider{comply: false}
	a := newExploringAnalyzer(t, prov)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	_, err := a.Analyze(ctx, "split this requirement", false)
	if !errors.Is(err, errAnalyzerToolBudget) {
		t.Fatalf("err=%v, want tool budget", err)
	}
	calls, _ := prov.snapshot()
	const maxAttempts = 5
	if calls == 0 || calls > maxAttempts*analyzerExploreHardSteps {
		t.Fatalf("calls=%d, want 1..%d", calls, maxAttempts*analyzerExploreHardSteps)
	}
	msg := analysisFailureMessage(err, 20*time.Minute)
	if !strings.Contains(msg, "探查步数预算已用尽") || strings.Contains(msg, "模型服务不稳定") {
		t.Fatalf("budget message=%q", msg)
	}
}
