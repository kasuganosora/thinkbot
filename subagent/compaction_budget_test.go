package subagent

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/kasuganosora/thinkbot/llm"
)

func TestAutoCompactFactoryReceivesContextAndTriggerCap(t *testing.T) {
	prov := newMockProvider()
	sa := New(prov, "m",
		WithAutoCompact(),
		WithCompactionFactory(func() *llm.Compactor {
			cfg := llm.DefaultCompactionConfig()
			cfg.ContextLength = 1_000_000
			cfg.TriggerCap = 48_000
			cfg.MaxCompactions = 4
			return llm.NewCompactor(cfg).SetLogger(nil)
		}),
	)
	defer sa.Close()
	got := sa.compactor.Config()
	if got.ContextLength != 1_000_000 || got.TriggerCap != 48_000 || got.MaxCompactions != 4 {
		t.Fatalf("compactor config = %+v", got)
	}
}

func TestAutoCompactDefaultInstallsRunLimit(t *testing.T) {
	sa := New(newMockProvider(), "m", WithAutoCompact())
	defer sa.Close()
	if sa.compactor == nil {
		t.Fatal("expected auto compactor")
	}
	if got := sa.compactor.Config().MaxCompactions; got != llm.DefaultMaxCompactionsPerRun {
		t.Fatalf("MaxCompactions=%d, want %d", got, llm.DefaultMaxCompactionsPerRun)
	}
}

// hugeThenToolProvider returns a tool call for orchestrated steps and a short
// summary when the compactor calls without tools.
type hugeThenToolProvider struct {
	calls int
}

func (p *hugeThenToolProvider) Name() string { return "huge" }

func (p *hugeThenToolProvider) DoGenerate(_ context.Context, params llm.GenerateParams) (*llm.GenerateResult, error) {
	p.calls++
	if len(params.Tools) == 0 {
		return &llm.GenerateResult{Text: "summary", FinishReason: llm.FinishReasonStop}, nil
	}
	id := "c1"
	if p.calls > 1 {
		id = "c2"
	}
	return &llm.GenerateResult{
		FinishReason: llm.FinishReasonToolCalls,
		ToolCalls: []llm.ToolCall{{
			ToolCallID: id,
			ToolName:   "read_file",
			Input:      map[string]any{"path": id},
		}},
	}, nil
}

func (p *hugeThenToolProvider) DoStream(ctx context.Context, params llm.GenerateParams) (*llm.StreamResult, error) {
	return nil, errors.New("stream not supported")
}

func TestSubAgentCompactionCircuitBreakerAbortsRun(t *testing.T) {
	cfg := llm.DefaultCompactionConfig()
	cfg.ContextLength = 400
	cfg.OutputReserve = 20
	cfg.TriggerRatio = 0.5
	cfg.TailTokens = 10
	cfg.TailTurns = 1
	cfg.MinMessagesToCompact = 1
	cfg.ToolOutputThreshold = 100_000
	cfg.MaxCompactions = 1
	prov := &hugeThenToolProvider{}
	blob := strings.Repeat("x", 8000)
	sa := New(prov, "m",
		WithCompactor(llm.NewCompactor(cfg)),
		WithTools(llm.Tool{
			Name:        "read_file",
			Description: "read",
			Execute: func(*llm.ToolExecContext, any) (any, error) {
				return blob, nil
			},
		}),
		WithToolSteps(6),
		WithHardToolSteps(6),
	)
	defer sa.Close()
	_, err := sa.Chat(context.Background(), "inspect the repository")
	if !errors.Is(err, llm.ErrCompactionRunLimit) {
		t.Fatalf("err=%v, want compaction circuit breaker", err)
	}
}
