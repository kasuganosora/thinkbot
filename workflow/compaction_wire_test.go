package workflow

import (
	"testing"

	"go.uber.org/zap"

	"github.com/kasuganosora/thinkbot/config"
	"github.com/kasuganosora/thinkbot/llm"
)

func TestSubagentCompactionConfigPinsModelWindowAndTriggerCap(t *testing.T) {
	cc := config.DefaultCompactionConfig()
	cc.TriggerCap = 48_000
	cc.MaxPerRun = 5
	got := subagentCompactionConfig(cc, 1_000_000, 128_000)
	if got.ContextLength != 1_000_000 || got.OutputReserve != 128_000 || got.TriggerCap != 48_000 || got.MaxCompactions != 5 {
		t.Fatalf("config=%+v", got)
	}
	cc.MaxPerRun = 0
	got = subagentCompactionConfig(cc, 100, 10)
	if got.MaxCompactions != llm.DefaultMaxCompactionsPerRun {
		t.Fatalf("default per-run cap=%d, want %d", got.MaxCompactions, llm.DefaultMaxCompactionsPerRun)
	}
}

func TestCompactionFactoryReadsStoreAndModel(t *testing.T) {
	store := config.NewStore(nil)
	store.SetTemporary(config.KeyCompactionTriggerCap, "48000")
	store.SetTemporary(config.KeyCompactionMaxPerRun, "3")
	fn := subagentCompactionFactory(WireConfig{
		Store:    store,
		Logger:   zap.NewNop().Sugar(),
		ModelDef: &config.ModelDef{ContextLength: 1_000_000, MaxTokens: 32_000},
	})
	c := fn()
	if c == nil {
		t.Fatal("nil compactor")
	}
	got := c.Config()
	if got.ContextLength != 1_000_000 || got.TriggerCap != 48_000 || got.OutputReserve != 32_000 || got.MaxCompactions != 3 {
		t.Fatalf("factory config=%+v", got)
	}
}
