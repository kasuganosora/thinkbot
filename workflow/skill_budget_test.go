package workflow

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/kasuganosora/thinkbot/llm"
	"github.com/kasuganosora/thinkbot/subagent"
)

type capturePromptProvider struct {
	mu       sync.Mutex
	userMsgs []string
	reply    string
}

func (p *capturePromptProvider) Name() string { return "capture" }

func (p *capturePromptProvider) record(params llm.GenerateParams) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, m := range params.Messages {
		if m.Role == "user" {
			var sb strings.Builder
			for _, part := range m.Content {
				switch tp := part.(type) {
				case llm.TextPart:
					sb.WriteString(tp.Text)
				case *llm.TextPart:
					sb.WriteString(tp.Text)
				}
			}
			p.userMsgs = append(p.userMsgs, sb.String())
		}
	}
}

func (p *capturePromptProvider) DoGenerate(_ context.Context, params llm.GenerateParams) (*llm.GenerateResult, error) {
	p.record(params)
	return &llm.GenerateResult{Text: p.reply, FinishReason: llm.FinishReasonStop}, nil
}

func (p *capturePromptProvider) DoStream(_ context.Context, params llm.GenerateParams) (*llm.StreamResult, error) {
	p.record(params)
	ch := make(chan llm.StreamPart, 2)
	ch <- &llm.TextDeltaPart{Text: p.reply}
	ch <- &llm.FinishPart{FinishReason: llm.FinishReasonStop}
	close(ch)
	return &llm.StreamResult{Stream: ch}, nil
}

func TestAnalyzer_SkillCatalogWhitelistAndHallucinationFilter(t *testing.T) {
	prov := &capturePromptProvider{
		reply: `<result>{"nodes":[{` +
			`"id":"n1","name":"impl","task":"build report","dependencies":[],` +
			`"skills":["go-dev","hallucinated-skill","PDF","go-dev","security","sql"]` +
			`}]}</result>`,
	}
	saMgr := subagent.NewSubAgentManager(prov, "mock-model")
	defer saMgr.CloseAll()

	a := NewAnalyzer(saMgr, nil, EngineConfig{
		SkillCatalog: func() []WorkflowSkillSummary {
			return []WorkflowSkillSummary{
				{Name: "go-dev", Description: "Go engineering practices", PlanningNotes: "Split by package"},
				{Name: "pdf", Description: "PDF generation"},
				{Name: "security", Description: "Security audit checks"},
				{Name: "sql", Description: "SQL migrations"},
			}
		},
	}, nil)

	nodes, err := a.Analyze(context.Background(), "implement feature", false)
	if err != nil {
		t.Fatalf("Analyze failed: %v", err)
	}
	if len(nodes) != 1 {
		t.Fatalf("len(nodes) = %d, want 1", len(nodes))
	}
	// Must keep canonical names from whitelist, deduplicate, drop hallucinated-skill, and cap at 3.
	want := []string{"go-dev", "pdf", "security"}
	if len(nodes[0].Skills) != len(want) {
		t.Fatalf("Skills = %v, want %v", nodes[0].Skills, want)
	}
	for i := range want {
		if nodes[0].Skills[i] != want[i] {
			t.Fatalf("Skills[%d] = %q, want %q", i, nodes[0].Skills[i], want[i])
		}
	}
	if len(prov.userMsgs) == 0 || !strings.Contains(prov.userMsgs[0], "## Available Skills") || !strings.Contains(prov.userMsgs[0], "go-dev") {
		t.Fatalf("expected Available Skills catalog in user prompt, got: %v", prov.userMsgs)
	}
}

func TestBuildReviewTaskWithSkills_FencedAndBounded(t *testing.T) {
	node := &DAGNode{ID: "n1", Name: "audit", Task: "audit code", Skills: []string{"go-dev"}}
	task := buildReviewTaskWithSkills(node, "all tests pass", map[string]string{
		"go-dev": "检查 -race 并发测试是否通过\n" + strings.Repeat("x", 1000),
	})

	delimRe := regexp.MustCompile(`<<<SKILL_VERIFICATION_[0-9a-f]{32}>>>`)
	matches := delimRe.FindAllString(task, -1)
	if len(matches) != 2 || matches[0] != matches[1] {
		t.Fatalf("expected matching pair of SKILL_VERIFICATION delimiters, got %v in:\n%s", matches, task)
	}
	if !strings.Contains(task, "### Skill: go-dev") {
		t.Errorf("expected skill header in review task:\n%s", task)
	}
	if !strings.Contains(task, "...") {
		t.Errorf("expected oversized verification checklist to be truncated:\n%s", task)
	}
	// Static system prompt stays pure English and unaffected by dynamic skill content.
	if strings.Contains(buildReviewSystemPrompt(""), "SKILL_VERIFICATION") {
		t.Error("buildReviewSystemPrompt must remain static without skill verification text")
	}
}

func TestBuildFinalAttemptNotice_AllThreeTriggersAndFreshSilent(t *testing.T) {
	freshWF := NewWorkflow("wf-fresh", "req", []*DAGNode{
		{ID: "n1", Review: true, MaxRetries: 2, MaxIterations: 3},
	})
	freshWF.GoalMode = true
	freshWF.GoalMaxIterations = 3
	n1, _ := freshWF.GetNode("n1")

	if got := buildFinalAttemptNotice(freshWF, n1, 3, 3); got != "" {
		t.Fatalf("fresh initial attempt must return empty notice, got: %q", got)
	}

	// 1. GoalMode final loop
	freshWF.GoalIteration = 3
	gotGoal := buildFinalAttemptNotice(freshWF, n1, 3, 3)
	if !strings.Contains(gotGoal, "[Final Attempt Notice]") || !strings.Contains(gotGoal, "final GoalMode loop") {
		t.Fatalf("expected GoalMode final notice, got: %q", gotGoal)
	}
	if utf8.RuneCountInString(gotGoal) > maxFinalAttemptNoticeRunes {
		t.Fatalf("notice exceeded %d runes: %d", maxFinalAttemptNoticeRunes, utf8.RuneCountInString(gotGoal))
	}

	// 2. Final review revision
	freshWF.GoalMode = false
	freshWF.GoalIteration = 0
	n1.IterationCount = 2
	gotRev := buildFinalAttemptNotice(freshWF, n1, 3, 0)
	if !strings.Contains(gotRev, "final review revision attempt") {
		t.Fatalf("expected review revision final notice, got: %q", gotRev)
	}

	// 3. Final retry attempt
	n1.IterationCount = 0
	n1.RetryCount = 2
	gotRetry := buildFinalAttemptNotice(freshWF, n1, 3, 0)
	if !strings.Contains(gotRetry, "final retry attempt") {
		t.Fatalf("expected retry final notice, got: %q", gotRetry)
	}
}

func TestScheduler_FinalRetryAttemptInjectsNoticeOnlyOnLastAttempt(t *testing.T) {
	wf := NewWorkflow("wf-retry-notice", "req", []*DAGNode{
		{ID: "n1", Name: "work", Task: "build feature", MaxRetries: 2},
	})
	if err := wf.Compile(); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var seenTasks []string
	exec := &concurrencyTrackingExecutor{
		onExecute: func(_ context.Context, node *DAGNode) (string, error) {
			mu.Lock()
			seenTasks = append(seenTasks, node.Task)
			attempt := len(seenTasks)
			mu.Unlock()
			if attempt < 3 {
				return "", errors.New("transient error")
			}
			return "done", nil
		},
	}

	s := NewScheduler(wf, exec, nil, SchedulerConfig{MaxParallel: 1},
		EngineConfig{ScheduleInterval: 5 * time.Millisecond, RetryInitial: time.Millisecond, RetryMax: 2 * time.Millisecond},
		nil, nil, nil, nil, nil)

	if status := s.Run(context.Background()); status != WorkflowCompleted {
		t.Fatalf("status = %s, want completed", status)
	}
	if len(seenTasks) != 3 {
		t.Fatalf("expected 3 execution attempts, got %d", len(seenTasks))
	}
	if seenTasks[0] != "build feature" {
		t.Errorf("attempt 1 must keep original task untouched, got: %q", seenTasks[0])
	}
	if strings.Contains(seenTasks[1], "[Final Attempt Notice]") {
		t.Errorf("attempt 2 (retry 1/2) must NOT inject final attempt notice, got: %q", seenTasks[1])
	}
	if !strings.Contains(seenTasks[2], "[Final Attempt Notice]") {
		t.Errorf("attempt 3 (retry 2/2) MUST inject final attempt notice, got: %q", seenTasks[2])
	}
}
