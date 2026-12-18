package workflow

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/kasuganosora/thinkbot/llm"
	"github.com/kasuganosora/thinkbot/subagent"
)

type diagnosisPromptRecorder struct {
	mu     sync.Mutex
	system string
	task   string
}

func (p *diagnosisPromptRecorder) Name() string { return "diag" }

func (p *diagnosisPromptRecorder) DoGenerate(context.Context, llm.GenerateParams) (*llm.GenerateResult, error) {
	return &llm.GenerateResult{FinishReason: llm.FinishReasonStop}, nil
}

func (p *diagnosisPromptRecorder) DoStream(_ context.Context, params llm.GenerateParams) (*llm.StreamResult, error) {
	p.mu.Lock()
	p.system = params.System
	if len(params.Messages) > 0 {
		p.task = llm.TextFromParts(params.Messages[len(params.Messages)-1].Content)
	}
	p.mu.Unlock()
	ch := make(chan llm.StreamPart, 2)
	go func() {
		defer close(ch)
		ch <- &llm.TextDeltaPart{Text: `<result>{"category":"other","confidence":0.4,"reason":"unclear","suggested_action":"escalate"}</result>`}
	}()
	return &llm.StreamResult{Stream: ch}, nil
}

func (p *diagnosisPromptRecorder) snapshot() (system, task string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.system, p.task
}

func TestTrySelfHealPassesFailureAndConfiguredLog(t *testing.T) {
	const logPath = "/var/log/app/thinkbot.console.log"
	rec := &diagnosisPromptRecorder{}
	sa := subagent.NewSubAgentManager(rec, "test-model")
	a := NewAnalyzer(sa, nil, EngineConfig{
		AnalyzerMaxTokens:    1024,
		AnalyzerStuckTimeout: 5 * time.Second,
		LogFilePath:          logPath,
	}, nil)
	wf := &Workflow{ID: "wf", Requirement: "fix the build"}
	node := &DAGNode{ID: "n1", Name: "compile", Task: "run the build", Error: ""}
	wf.Nodes = []*DAGNode{node}
	s := &Scheduler{
		wf:       wf,
		analyzer: a,
		logger:   zap.NewNop().Sugar(),
	}
	lastErr := errors.New("exceeded hard timeout while compiling UNIQUE-ERR-77")
	if s.trySelfHeal(context.Background(), node, lastErr) {
		t.Fatal("non-actionable diagnosis should not take over the node")
	}
	if node.Error == "" || !strings.Contains(node.Error, "UNIQUE-ERR-77") {
		t.Fatalf("node.Error=%q, want the real failure", node.Error)
	}
	system, task := rec.snapshot()
	if !strings.Contains(task, "UNIQUE-ERR-77") {
		t.Fatalf("diagnosis task missing the failure:\n%s", task)
	}
	if !strings.Contains(task, logPath) || !strings.Contains(system, logPath) {
		t.Fatalf("diagnosis prompt missing configured log %s\nsystem=%s\ntask=%s", logPath, system, task)
	}
	if strings.Contains(system, "/tmp/thinkbot.log") || strings.Contains(task, "/tmp/thinkbot.log") {
		t.Fatal("diagnosis prompt still hardcodes /tmp/thinkbot.log")
	}
}

func TestDiagnosisOmitsLogPathWhenUnconfigured(t *testing.T) {
	if strings.Contains(diagnosisLogFile(""), "/tmp/") {
		t.Fatal("unconfigured log path invented a temporary file")
	}
	prompt := healSystemPrompt("")
	if strings.Contains(prompt, "/tmp/thinkbot.log") {
		t.Fatal("system prompt still mentions /tmp/thinkbot.log")
	}
	if !strings.Contains(prompt, "no configured application log file") {
		t.Fatal("unconfigured prompt should say that no log file is configured")
	}
}
