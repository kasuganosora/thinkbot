package stages

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"sync/atomic"
	"testing"

	"go.uber.org/zap"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"

	"github.com/kasuganosora/thinkbot/agent/core"
	"github.com/kasuganosora/thinkbot/llm"
)

func newTestHITLStore(t *testing.T) DeferredApprovalStore {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	store, err := NewDeferredApprovalStore(db)
	if err != nil {
		t.Fatal(err)
	}
	return store
}

func TestDeferredApprovalStore_PersistLoadResolve(t *testing.T) {
	store := newTestHITLStore(t)
	rec := &DeferredApproval{
		ApprovalID:  "apv-1",
		BotID:       "bot-1",
		ToolName:    "shell_exec",
		ToolCallID:  "call-1",
		MessageJSON: `{"id":"m1","botId":"bot-1","text":"run it","metadata":{"reply_target":"ch-1"}}`,
		Decision:    "deferred",
		Status:      "pending",
	}
	if err := store.Persist(context.Background(), rec); err != nil {
		t.Fatal(err)
	}
	got, err := store.Load(context.Background(), "apv-1")
	if err != nil || got == nil {
		t.Fatalf("load failed: err=%v got=%v", err, got)
	}
	if got.Status != "pending" || got.ToolName != "shell_exec" {
		t.Fatalf("unexpected record: %+v", got)
	}
	if err := store.MarkResolved(context.Background(), "apv-1", "approved", "ok"); err != nil {
		t.Fatal(err)
	}
	got, _ = store.Load(context.Background(), "apv-1")
	if got.Status != "resolved" || got.ResolvedDecision != "approved" {
		t.Fatalf("resolve not persisted: %+v", got)
	}
	// 不存在的 ID 返回 (nil, nil)
	none, err := store.Load(context.Background(), "nope")
	if err != nil || none != nil {
		t.Fatalf("expected (nil,nil) for missing id, got (%v,%v)", none, err)
	}
}

func TestBuildDeferredApproval(t *testing.T) {
	da := &llm.ToolApprovalResult{
		Decision:   llm.ToolApprovalDeferred,
		ApprovalID: "apv-2",
		ToolName:   "fs_write",
		ToolCallID: "call-2",
		Input:      map[string]any{"path": "/tmp/x", "content": "hi"},
	}
	msg := core.Message{ID: "m2", BotID: "bot-1", Text: "write file", Metadata: map[string]any{"reply_target": "ch-2"}}
	rec, err := BuildDeferredApproval(da, msg)
	if err != nil {
		t.Fatal(err)
	}
	if rec.ApprovalID != "apv-2" || rec.ToolName != "fs_write" || rec.MessageID != "m2" {
		t.Fatalf("unexpected rec: %+v", rec)
	}
	// MessageJSON 应可反序列化回原始消息
	var back core.Message
	if err := json.Unmarshal([]byte(rec.MessageJSON), &back); err != nil {
		t.Fatal(err)
	}
	if back.ID != "m2" || back.Metadata["reply_target"] != "ch-2" {
		t.Fatalf("message round-trip mismatch: %+v", back)
	}
}

// TestResumeDeferredApproval 验证续跑入口：加载记录→标记 resolved→按工具名注入预批准→
// 通过 ResumeDispatch 重跑，且重跑 ctx 中携带的预批准可被编排层识别。
func TestResumeDeferredApproval(t *testing.T) {
	store := newTestHITLStore(t)
	rec := &DeferredApproval{
		ApprovalID:  "apv-3",
		BotID:       "bot-1",
		ToolName:    "dangerous_tool",
		ToolCallID:  "call-3",
		MessageJSON: `{"id":"m3","botId":"bot-1","text":"do it"}`,
		Decision:    "deferred",
		Status:      "pending",
	}
	if err := store.Persist(context.Background(), rec); err != nil {
		t.Fatal(err)
	}

	var capturedCtx context.Context
	var dispatchedMsg core.Message
	stage := NewLLMStage("llm", nil, LLMConfig{
		DeferredApprovalStore: store,
		ResumeDispatch: func(ctx context.Context, msg core.Message) (*core.Envelope, error) {
			capturedCtx = ctx
			dispatchedMsg = msg
			return &core.Envelope{Message: msg}, nil
		},
	}, nil, zap.NewNop().Sugar())

	if err := stage.ResumeDeferredApproval(context.Background(), "apv-3", "approved", "go ahead"); err != nil {
		t.Fatal(err)
	}

	// 1) resolved 已落库
	got, _ := store.Load(context.Background(), "apv-3")
	if got.Status != "resolved" || got.ResolvedDecision != "approved" {
		t.Fatalf("resume did not resolve record: %+v", got)
	}
	// 2) 重跑消息即原始消息
	if dispatchedMsg.ID != "m3" {
		t.Fatalf("dispatched wrong message: %+v", dispatchedMsg)
	}
	// 3) 预批准按「工具名 + 规范化入参哈希」注入 ctx，且仅匹配相同参数单次消费
	pre := llm.PreApprovalFromContext(capturedCtx)
	if pre == nil {
		t.Fatal("pre-approval not injected into resume ctx")
	}
	pa, ok := pre["dangerous_tool"]
	if !ok || pa.Decision != llm.ToolApprovalApproved || pa.InputHash == "" {
		t.Fatalf("pre-approval for dangerous_tool missing/wrong: %+v", pa)
	}
	wantEmptyHash, err := llm.CanonicalInputJSONHash("")
	if err != nil || pa.InputHash != wantEmptyHash {
		t.Fatalf("expected canonical empty hash %q, got %q (err=%v)", wantEmptyHash, pa.InputHash, err)
	}

	// 重复续跑应报错（已 resolved）
	if err := stage.ResumeDeferredApproval(context.Background(), "apv-3", "approved", ""); err == nil {
		t.Fatal("expected error on double resume, got nil")
	}
	// 不存在的 ID 应报错
	if err := stage.ResumeDeferredApproval(context.Background(), "ghost", "approved", ""); err == nil {
		t.Fatal("expected error on unknown approval id, got nil")
	}
}

func TestResumeDeferredApproval_StrictDecisionAndParamBinding(t *testing.T) {
	store := newTestHITLStore(t)
	rec := &DeferredApproval{
		ApprovalID:  "apv-strict",
		BotID:       "bot-1",
		ToolName:    "shell_exec",
		ToolCallID:  "call-s",
		InputJSON:   `{"cmd":"echo hi","dir":"/tmp"}`,
		MessageJSON: `{"id":"m-s","botId":"bot-1","text":"run"}`,
		Decision:    "deferred",
		Status:      "pending",
	}
	if err := store.Persist(context.Background(), rec); err != nil {
		t.Fatal(err)
	}

	var capturedCtx context.Context
	stage := NewLLMStage("llm", nil, LLMConfig{
		DeferredApprovalStore: store,
		ResumeDispatch: func(ctx context.Context, msg core.Message) (*core.Envelope, error) {
			capturedCtx = ctx
			return &core.Envelope{Message: msg}, nil
		},
	}, nil, zap.NewNop().Sugar())

	// Unknown/malformed decisions must be rejected WITHOUT mutating DB row status.
	for _, bad := range []string{"", "allow", "APPROVED", "maybe", "deferred"} {
		if err := stage.ResumeDeferredApproval(context.Background(), "apv-strict", bad, ""); err == nil {
			t.Fatalf("expected error for invalid decision %q", bad)
		}
	}
	stillPending, err := store.Load(context.Background(), "apv-strict")
	if err != nil || stillPending.Status != "pending" {
		t.Fatalf("invalid decision mutated record status: %+v (err=%v)", stillPending, err)
	}

	// Valid decision resolves record and binds pre-approval to InputJSON hash.
	if err := stage.ResumeDeferredApproval(context.Background(), "apv-strict", "approved", "ok"); err != nil {
		t.Fatalf("valid resume failed: %v", err)
	}
	pre := llm.PreApprovalFromContext(capturedCtx)
	if pre == nil {
		t.Fatal("expected pre-approval map in context")
	}
	if _, ok := pre.Consume("shell_exec", map[string]any{"cmd": "rm -rf /", "dir": "/tmp"}); ok {
		t.Fatal("pre-approval must reject mismatched params")
	}
	res, ok := pre.Consume("shell_exec", map[string]any{"dir": "/tmp", "cmd": "echo hi"})
	if !ok || res.Decision != llm.ToolApprovalApproved {
		t.Fatalf("expected matching params to consume approval, got ok=%v res=%+v", ok, res)
	}
	if _, ok := pre.Consume("shell_exec", map[string]any{"cmd": "echo hi", "dir": "/tmp"}); ok {
		t.Fatal("second consumption of same pre-approval must fail")
	}

	// Corrupted stored InputJSON fails closed and leaves row pending.
	corrupt := &DeferredApproval{
		ApprovalID:  "apv-corrupt",
		BotID:       "bot-1",
		ToolName:    "shell_exec",
		InputJSON:   `{"cmd":`,
		MessageJSON: `{"id":"m-c","botId":"bot-1","text":"run"}`,
		Decision:    "deferred",
		Status:      "pending",
	}
	if err := store.Persist(context.Background(), corrupt); err != nil {
		t.Fatal(err)
	}
	if err := stage.ResumeDeferredApproval(context.Background(), "apv-corrupt", "approved", ""); err == nil {
		t.Fatal("expected error for malformed stored InputJSON")
	}
	afterCorrupt, _ := store.Load(context.Background(), "apv-corrupt")
	if afterCorrupt.Status != "pending" {
		t.Fatalf("corrupted InputJSON must not mark row resolved, got status=%s", afterCorrupt.Status)
	}
}

func TestMarkResolvedAndResume_ConcurrentOnlyOneWins(t *testing.T) {
	// Shared in-memory SQLite with single-writer serialization mirrors production DB atomicity.
	db, err := gorm.Open(sqlite.Open("file:"+t.Name()+"?mode=memory&cache=shared"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	sqlDB.SetMaxOpenConns(1)

	store, err := NewDeferredApprovalStore(db)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Concurrent MarkResolved: only 1 succeeds, others get ErrApprovalNotPending.
	if err := store.Persist(context.Background(), &DeferredApproval{
		ApprovalID:  "apv-race-store",
		ToolName:    "shell_exec",
		MessageJSON: `{"id":"m1"}`,
		Decision:    "deferred",
		Status:      "pending",
	}); err != nil {
		t.Fatal(err)
	}

	const workers = 10
	var storeWins, notPendingCount int32
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			err := store.MarkResolved(context.Background(), "apv-race-store", "approved", "race")
			if err == nil {
				atomic.AddInt32(&storeWins, 1)
			} else if errors.Is(err, ErrApprovalNotPending) {
				atomic.AddInt32(&notPendingCount, 1)
			} else {
				t.Errorf("unexpected MarkResolved error: %v", err)
			}
		}()
	}
	close(start)
	wg.Wait()
	if storeWins != 1 || notPendingCount != workers-1 {
		t.Fatalf("concurrent MarkResolved: wins=%d notPending=%d, want 1 and %d", storeWins, notPendingCount, workers-1)
	}

	// 2. Concurrent ResumeDeferredApproval: only 1 dispatches ResumeDispatch.
	if err := store.Persist(context.Background(), &DeferredApproval{
		ApprovalID:  "apv-race-resume",
		ToolName:    "shell_exec",
		InputJSON:   `{"cmd":"pwd"}`,
		MessageJSON: `{"id":"m2","botId":"bot-1","text":"pwd"}`,
		Decision:    "deferred",
		Status:      "pending",
	}); err != nil {
		t.Fatal(err)
	}
	var dispatchCount int32
	stage := NewLLMStage("llm", nil, LLMConfig{
		DeferredApprovalStore: store,
		ResumeDispatch: func(ctx context.Context, msg core.Message) (*core.Envelope, error) {
			atomic.AddInt32(&dispatchCount, 1)
			return &core.Envelope{Message: msg}, nil
		},
	}, nil, zap.NewNop().Sugar())

	var resumeWins int32
	start2 := make(chan struct{})
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start2
			if err := stage.ResumeDeferredApproval(context.Background(), "apv-race-resume", "approved", "go"); err == nil {
				atomic.AddInt32(&resumeWins, 1)
			}
		}()
	}
	close(start2)
	wg.Wait()

	if resumeWins != 1 || dispatchCount != 1 {
		t.Fatalf("concurrent ResumeDeferredApproval: wins=%d dispatches=%d, want 1 and 1", resumeWins, dispatchCount)
	}
}
