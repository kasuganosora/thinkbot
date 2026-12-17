package workflow

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/kasuganosora/thinkbot/llm"
	"github.com/kasuganosora/thinkbot/subagent"
)

func TestAnnotateHardKill_IncludesWrittenArtifacts(t *testing.T) {
	node := &DAGNode{WrittenOps: map[string][]string{
		"src/kept.go":    {"replace"},
		"notes/draft.md": {"write", "replace"},
	}}
	err := annotateHardKill(errors.New("node \"n1\" execution failed: subagent 超过硬上限 2h0m0s 被强制终止（看门狗兜底）"), node)
	msg := err.Error()
	for _, want := range []string{
		"超过硬上限",
		"看门狗",
		"已记录的写入进度",
		"2 个路径",
		"3 次操作",
		"notes/draft.md: write, replace",
		"src/kept.go: replace",
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("summary missing %q\n%s", want, msg)
		}
	}
	if !isNonRetryable(err) {
		t.Fatal("annotated hard kill must stay non-retryable")
	}

	empty := annotateHardKill(errors.New("subagent 超过硬上限 2h0m0s 被强制终止（看门狗兜底）"), &DAGNode{})
	if !strings.Contains(empty.Error(), "没有落盘的文件写入") {
		t.Fatalf("empty summary: %s", empty)
	}

	other := annotateHardKill(errors.New("upstream exploded"), node)
	if strings.Contains(other.Error(), "已记录的写入进度") {
		t.Fatalf("non-hard-kill error was annotated: %s", other)
	}
}

// tickingHardKillProvider records a write, then keeps emitting tokens until
// the watchdog hard-kills the stream.
type tickingHardKillProvider struct{}

func (p *tickingHardKillProvider) Name() string { return "tick" }
func (p *tickingHardKillProvider) DoGenerate(context.Context, llm.GenerateParams) (*llm.GenerateResult, error) {
	return nil, errors.New("generate unused")
}
func (p *tickingHardKillProvider) DoStream(ctx context.Context, _ llm.GenerateParams) (*llm.StreamResult, error) {
	if rec := llm.PathRecorderFromContext(ctx); rec != nil {
		rec.RecordWrite("out/partial.md", "write")
	}
	ch := make(chan llm.StreamPart, 8)
	go func() {
		defer close(ch)
		ticker := time.NewTicker(20 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				select {
				case ch <- &llm.TextDeltaPart{Text: "x"}:
				case <-ctx.Done():
					return
				}
			}
		}
	}()
	return &llm.StreamResult{Stream: ch}, nil
}

func TestExecute_HardKillErrorIncludesRecordedWrites(t *testing.T) {
	prev := nodeStuckTimeout
	nodeStuckTimeout = 500 * time.Millisecond
	t.Cleanup(func() { nodeStuckTimeout = prev })

	exec := NewExecutor(subagent.NewSubAgentManager(&tickingHardKillProvider{}, "test-model"), nil, nil)
	node := &DAGNode{
		ID:         "n1",
		Name:       "write report",
		Task:       "write the report",
		WrittenOps: map[string][]string{"src/kept.go": {"replace"}},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	_, err := exec.Execute(ctx, node)
	if err == nil {
		t.Fatal("expected hard kill")
	}
	msg := err.Error()
	if !strings.Contains(msg, "超过硬上限") || strings.Contains(msg, "卡死看门狗终止") {
		t.Fatalf("expected watchdog hard kill, got %s", msg)
	}
	for _, want := range []string{"out/partial.md: write", "src/kept.go: replace", "已记录的写入进度"} {
		if !strings.Contains(msg, want) {
			t.Errorf("node error missing %q\n%s", want, msg)
		}
	}
	if !isNonRetryable(err) {
		t.Fatal("hard-killed node error must stay non-retryable")
	}
}
