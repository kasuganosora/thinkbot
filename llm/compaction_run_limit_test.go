package llm

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestCompactionRunLimitStopsRepeatedSummaries(t *testing.T) {
	cfg := DefaultCompactionConfig()
	cfg.ContextLength = 800
	cfg.OutputReserve = 50
	cfg.TriggerRatio = 0.5
	cfg.TailTokens = 20
	cfg.TailTurns = 1
	cfg.MinMessagesToCompact = 1
	cfg.MaxCompactions = 2
	c := NewCompactor(cfg)
	prov := &modelCaptureProvider{}
	big := strings.Repeat("alpha ", 2000)
	params := func() GenerateParams {
		return GenerateParams{
			Model: ChatModel("main"),
			Messages: []Message{
				UserMessage(big),
				AssistantMessage("noted"),
				UserMessage(big),
			},
		}
	}
	for i := 0; i < 2; i++ {
		if _, err := c.Compact(context.Background(), params(), prov); err != nil {
			t.Fatalf("compact %d: %v", i+1, err)
		}
	}
	_, err := c.Compact(context.Background(), params(), prov)
	if !errors.Is(err, ErrCompactionRunLimit) {
		t.Fatalf("err=%v, want %v", err, ErrCompactionRunLimit)
	}
	if c.RunLimitError() == nil {
		t.Fatal("circuit breaker error was not retained for the orchestrate abort hook")
	}
}

func TestDefaultCompactionConfigLeavesRunLimitDisabled(t *testing.T) {
	if got := DefaultCompactionConfig().MaxCompactions; got != 0 {
		t.Fatalf("main-agent default MaxCompactions=%d, want 0 (unlimited across turns)", got)
	}
}
