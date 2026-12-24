package workflow

import (
	"context"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/zap"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"

	"github.com/kasuganosora/thinkbot/agent/tools"
	"github.com/kasuganosora/thinkbot/dao"
	"github.com/kasuganosora/thinkbot/internal/interaction"
	"github.com/kasuganosora/thinkbot/llm"
	"github.com/kasuganosora/thinkbot/subagent"
)

// askUserMockProvider 首次执行节点 n1 时发出 ask_user_input 工具调用，
// 恢复重跑后断言上下文包含 USER_INPUT 围栏与用户答案并返回最终产物。
type askUserMockProvider struct {
	mu           sync.Mutex
	calls        int
	resumedInput string
}

func (p *askUserMockProvider) Name() string { return "mock" }

func (p *askUserMockProvider) DoGenerate(_ context.Context, _ llm.GenerateParams) (*llm.GenerateResult, error) {
	return &llm.GenerateResult{Text: "ok"}, nil
}

func (p *askUserMockProvider) DoStream(_ context.Context, params llm.GenerateParams) (*llm.StreamResult, error) {
	p.mu.Lock()
	p.calls++
	call := p.calls
	p.mu.Unlock()

	var allPrompt strings.Builder
	for _, m := range params.Messages {
		for _, part := range m.Content {
			switch tp := part.(type) {
			case llm.TextPart:
				allPrompt.WriteString(tp.Text)
			case *llm.TextPart:
				allPrompt.WriteString(tp.Text)
			}
		}
	}
	promptText := allPrompt.String()

	ch := make(chan llm.StreamPart, 4)
	if call == 1 {
		// Verify ask_user_input tool was actually exposed to the node SubAgent.
		hasTool := false
		for _, td := range params.Tools {
			if td.Name == AskUserInputToolName {
				hasTool = true
				break
			}
		}
		if !hasTool {
			ch <- &llm.TextDeltaPart{Text: "missing ask_user_input tool"}
			ch <- &llm.FinishPart{FinishReason: llm.FinishReasonStop}
			close(ch)
			return &llm.StreamResult{Stream: ch}, nil
		}
		ch <- &llm.StreamToolCallPart{
			ToolCallID: "call_ask_1",
			ToolName:   AskUserInputToolName,
			Input: map[string]any{
				"question":  "Which environment should we deploy to?",
				"options":   []any{"staging", "production"},
				"inputHint": "Optionally include target region",
			},
		}
		ch <- &llm.FinishPart{FinishReason: llm.FinishReasonToolCalls}
		close(ch)
		return &llm.StreamResult{Stream: ch}, nil
	}

	// Resumed execution (or downstream node n2).
	if strings.Contains(promptText, "USER_INPUT") {
		p.mu.Lock()
		p.resumedInput = promptText
		p.mu.Unlock()
	}
	ch <- &llm.TextDeltaPart{Text: "completed with user input"}
	ch <- &llm.FinishPart{FinishReason: llm.FinishReasonStop}
	close(ch)
	return &llm.StreamResult{Stream: ch}, nil
}

func TestAwaitingInput_RealExecutorTrapAndAutoResume(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "awaiting.db")
	db, err := gorm.Open(sqlite.Open(dbPath+"?_busy_timeout=5000"), &gorm.Config{Logger: gormlogger.Discard})
	if err != nil {
		t.Fatal(err)
	}
	if err := dao.Migrate(db); err != nil {
		t.Fatal(err)
	}

	log := zap.NewNop().Sugar()
	prov := &askUserMockProvider{}
	saMgr := subagent.NewSubAgentManager(prov, "mock-model")
	saMgr.SetToolResolver(tools.NewToolManager(nil, nil, nil), tools.ToolSessionContext{BotID: "bot-await"})
	exec := NewExecutor(saMgr, nil, log)
	repo := NewRepository(db, log)
	mgr := NewManager(repo, nil, exec, nil, EngineConfig{
		MaxParallel:      2,
		ScheduleInterval: 10 * time.Millisecond,
	}, log, nil)
	mgr.SetBotID("bot-await")
	defer mgr.Close()

	var deliveredCount atomic.Int32
	deliveredCh := make(chan *Workflow, 2)
	mgr.SetOnWorkflowCompleted(func(wf *Workflow) {
		deliveredCount.Add(1)
		deliveredCh <- wf
	})

	wf := NewWorkflow("wf-await-1", "Deploy release", []*DAGNode{
		{ID: "n1", Name: "Choose env & deploy", Task: "Deploy the app"},
		{ID: "n2", Name: "Verify deployment", Task: "Verify", Dependencies: []string{"n1"}},
	})
	wf.BotID = "bot-await"
	wf.Origin = &Origin{ChannelType: "web", UserID: "42", ChatID: "web:42"}
	wf.Status = WorkflowPaused
	if err := wf.Compile(); err != nil {
		t.Fatal(err)
	}
	if err := repo.Save(wf); err != nil {
		t.Fatal(err)
	}

	// Start workflow via Resume -> n1 invokes ask_user_input -> trap aborts DelegateStream -> awaiting_input.
	if err := mgr.Resume(wf.ID); err != nil {
		t.Fatalf("Resume: %v", err)
	}
	mgr.WaitDone(wf.ID)

	st, err := mgr.GetStatus(wf.ID)
	if err != nil {
		t.Fatal(err)
	}
	if st.Status != WorkflowAwaitingInput {
		t.Fatalf("status=%s, want awaiting_input", st.Status)
	}
	if st.PendingInput == nil || st.PendingInput.NodeID != "n1" || st.PendingInput.QuestionID == "" {
		t.Fatalf("unexpected PendingInput: %+v", st.PendingInput)
	}
	if len(st.PendingInput.Options) != 2 {
		t.Fatalf("expected 2 options, got %+v", st.PendingInput.Options)
	}
	if deliveredCount.Load() != 0 {
		t.Fatalf("must NOT fire onWorkflowCompleted while awaiting_input, got %d", deliveredCount.Load())
	}

	// Verify n1 is pending (not failed) and n2 was NOT cascade-skipped.
	persisted, err := repo.Get(wf.ID)
	if err != nil {
		t.Fatal(err)
	}
	n1, _ := persisted.GetNode("n1")
	n2, _ := persisted.GetNode("n2")
	if n1.Status != NodePending || n1.TotalAttempts != 0 {
		t.Fatalf("expected n1 pending with 0 penalized attempts, got status=%s attempts=%d", n1.Status, n1.TotalAttempts)
	}
	if n2.Status != NodePending {
		t.Fatalf("expected n2 still pending, got %s", n2.Status)
	}

	// Verify Recover does NOT auto-restart awaiting_input workflows.
	recRes, err := mgr.RecoverForBot(context.Background(), "bot-await")
	if err != nil {
		t.Fatal(err)
	}
	if recRes.Resumed != 0 {
		t.Fatalf("Recover must not auto-resume awaiting_input workflow, got resumed=%d", recRes.Resumed)
	}

	// Verify waitForTerminal exits immediately with hint and does NOT markDelivered.
	waitRes, err := waitForTerminal(context.Background(), mgr, wf.ID, 5*time.Second, nil)
	if err != nil {
		t.Fatalf("waitForTerminal: %v", err)
	}
	if waitRes.Status != WorkflowAwaitingInput || waitRes.Hint == "" {
		t.Fatalf("expected immediate awaiting_input hint, got %+v", waitRes)
	}

	// Verify user chat message in same session (InterruptBySession) does NOT kill the pending workflow_input question!
	qID := st.PendingInput.QuestionID
	if killed := interaction.Default().InterruptBySession("bot-await", "web:42"); killed != 0 {
		t.Fatalf("InterruptBySession killed=%d, want 0 for KindWorkflowInput", killed)
	}
	if q, err := interaction.Default().Lookup(qID); err != nil || q.Status != interaction.StatusPending {
		t.Fatalf("expected question %s still pending after InterruptBySession, got q=%+v err=%v", qID, q, err)
	}

	// Answer via interaction.Default().ResolveFrom (as /api/user-choice or Telegram callback does)
	// -> OnResolved hook automatically records answer and resumes workflow to completion!
	if err := interaction.Default().ResolveFrom(qID, "web:42", interaction.Answer{
		Selected:    []int{1}, // "production"
		CustomInput: "us-east-1",
		Via:         interaction.ViaWeb,
	}); err != nil {
		t.Fatalf("ResolveFrom: %v", err)
	}

	select {
	case doneWF := <-deliveredCh:
		if doneWF.Status != WorkflowCompleted {
			t.Fatalf("expected completed workflow delivery, got %s (err=%s)", doneWF.Status, doneWF.Error)
		}
		if doneWF.PendingInput != nil {
			t.Fatalf("expected PendingInput cleared after answer, got %+v", doneWF.PendingInput)
		}
		if len(doneWF.UserAnswers) != 1 || doneWF.UserAnswers[0].FreeText != "us-east-1" {
			t.Fatalf("unexpected UserAnswers: %+v", doneWF.UserAnswers)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for auto-resumed workflow completion")
	}

	prov.mu.Lock()
	resumedPrompt := prov.resumedInput
	prov.mu.Unlock()
	if !strings.Contains(resumedPrompt, "USER_INPUT") || !strings.Contains(resumedPrompt, "production") || !strings.Contains(resumedPrompt, "us-east-1") {
		t.Fatalf("expected resumed node prompt to contain fenced USER_INPUT answer, got:\n%s", resumedPrompt)
	}
}

func TestAwaitingInput_TerminateCancelsPendingInteraction(t *testing.T) {
	log := zap.NewNop().Sugar()
	repo := NewRepository(nil, log)
	mgr := NewManager(repo, nil, nil, nil, EngineConfig{}, log, nil)
	defer mgr.Close()

	qID := "wfi_terminate_test_q1"
	wf := NewWorkflow("wf-await-term", "req", []*DAGNode{{ID: "n1", Name: "step"}})
	wf.Status = WorkflowAwaitingInput
	wf.PendingInput = &WorkflowInputRequest{
		QuestionID: qID,
		NodeID:     "n1",
		Question:   "continue?",
	}
	if err := repo.Save(wf); err != nil {
		t.Fatal(err)
	}
	mgr.registerPendingInput(context.Background(), wf)

	if err := mgr.Terminate(wf.ID); err != nil {
		t.Fatalf("Terminate: %v", err)
	}
	if _, err := interaction.Default().Lookup(qID); err == nil {
		t.Fatalf("expected pending interaction %s canceled and cleaned up after Terminate", qID)
	}
}

func TestAwaitingInput_TaskControlAnswerAndQueue(t *testing.T) {
	log := zap.NewNop().Sugar()
	repo := NewRepository(nil, log)
	exec := &mockExecutor{execResult: "done"}
	mgr := NewManager(repo, nil, nil, nil, EngineConfig{ScheduleInterval: 5 * time.Millisecond}, log, nil)
	mgr.executor = exec
	defer mgr.Close()

	wf := NewWorkflow("wf-await-ctrl", "Deploy & notify", []*DAGNode{
		{ID: "n1", Name: "Step 1"},
		{ID: "n2", Name: "Step 2"},
	})
	wf.Status = WorkflowAwaitingInput
	wf.PendingInput = &WorkflowInputRequest{
		QuestionID: "wfi_ctrl_q1",
		NodeID:     "n1",
		Question:   "Which region?",
		Options:    []WorkflowInputOption{{ID: "o0", Label: "us-west"}, {ID: "o1", Label: "eu-central"}},
	}
	wf.PendingInputQueue = []*WorkflowInputRequest{{
		QuestionID: "wfi_ctrl_q2",
		NodeID:     "n2",
		Question:   "Notify channel?",
	}}
	if err := wf.Compile(); err != nil {
		t.Fatal(err)
	}
	if err := repo.Save(wf); err != nil {
		t.Fatal(err)
	}
	mgr.registerPendingInput(context.Background(), wf)

	ctrlTool := controlToolDef(mgr)

	// Answer first queued question via task_control(action="answer") -> pops second question, stays awaiting_input.
	_, err := ctrlTool.Tool.Execute(nil, map[string]any{
		"taskId":      wf.ID,
		"action":      "answer",
		"selectedIds": []any{"o1"},
		"message":     "prefer Frankfurt",
	})
	if err != nil {
		t.Fatalf("task_control answer #1 failed: %v", err)
	}
	st1, err := mgr.GetStatus(wf.ID)
	if err != nil {
		t.Fatal(err)
	}
	if st1.Status != WorkflowAwaitingInput || st1.PendingInput == nil || st1.PendingInput.QuestionID != "wfi_ctrl_q2" {
		t.Fatalf("expected queued question wfi_ctrl_q2 promoted to PendingInput, got status=%s pending=%+v", st1.Status, st1.PendingInput)
	}

	// Answer second question via task_control(action="answer") -> resumes and completes workflow!
	_, err = ctrlTool.Tool.Execute(nil, map[string]any{
		"taskId":  wf.ID,
		"action":  "answer",
		"message": "#releases",
	})
	if err != nil {
		t.Fatalf("task_control answer #2 failed: %v", err)
	}
	mgr.WaitDone(wf.ID)

	finalWF, err := repo.Get(wf.ID)
	if err != nil {
		t.Fatal(err)
	}
	if finalWF.Status != WorkflowCompleted {
		t.Fatalf("expected completed workflow after answering all queued inputs, got %s (err=%s)", finalWF.Status, finalWF.Error)
	}
	if len(finalWF.UserAnswers) != 2 {
		t.Fatalf("expected 2 recorded UserAnswers, got %d", len(finalWF.UserAnswers))
	}
}

