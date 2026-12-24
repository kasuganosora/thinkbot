package workflow

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"go.uber.org/zap"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"

	"github.com/kasuganosora/thinkbot/agent/outbound"
	"github.com/kasuganosora/thinkbot/dao"
	"github.com/kasuganosora/thinkbot/secret"
)

func openEventTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "events.db")
	db, err := gorm.Open(sqlite.Open(dbPath+"?_busy_timeout=5000&_journal_mode=WAL"), &gorm.Config{
		Logger: gormlogger.Discard,
	})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if err := dao.Migrate(db); err != nil {
		t.Fatalf("dao.Migrate: %v", err)
	}
	return db
}

func TestEventStore_MultiManagerConcurrentAndCursorReplay(t *testing.T) {
	db := openEventTestDB(t)
	log := zap.NewNop().Sugar()

	repoA := NewRepository(db, log)
	repoB := NewRepository(db, log)
	mgrA := NewManager(repoA, nil, nil, nil, EngineConfig{}, log, nil)
	mgrB := NewManager(repoB, nil, nil, nil, EngineConfig{}, log, nil)

	wfA := NewWorkflow("wf-events-a", "req A", []*DAGNode{{ID: "n1", Name: "step 1"}})
	wfA.BotID = "bot-a"
	wfB := NewWorkflow("wf-events-b", "req B", []*DAGNode{{ID: "n1", Name: "step 1"}})
	wfB.BotID = "bot-b"
	if err := repoA.Save(wfA); err != nil {
		t.Fatal(err)
	}
	if err := repoB.Save(wfB); err != nil {
		t.Fatal(err)
	}

	// Simulate two concurrent bot Managers writing interleaved events into the same SQLite DB.
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 15; i++ {
			mgrA.emitWorkflowEvent(context.Background(), wfA.ID, outbound.EventWorkflowNodeStarted, map[string]any{"idx": i, "bot": "a"})
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 15; i++ {
			mgrB.emitWorkflowEvent(context.Background(), wfB.ID, outbound.EventWorkflowNodeCompleted, map[string]any{"idx": i, "bot": "b"})
		}
	}()
	wg.Wait()

	// Fresh Manager simulating process restart should replay every event via ?after=seq pagination.
	freshRepo := NewRepository(db, log)
	freshMgr := NewManager(freshRepo, nil, nil, nil, EngineConfig{}, log, nil)

	for _, tc := range []struct {
		wfID string
		want int
	}{
		{wfID: wfA.ID, want: 15},
		{wfID: wfB.ID, want: 15},
	} {
		var after int64
		var collected []PersistedWorkflowEvent
		seenSeq := make(map[int64]bool)
		for {
			res, err := freshMgr.ListEvents(tc.wfID, after, 4)
			if err != nil {
				t.Fatalf("ListEvents(%s, after=%d): %v", tc.wfID, after, err)
			}
			for _, ev := range res.Events {
				if ev.Seq <= after {
					t.Fatalf("non-monotonic seq %d <= cursor %d", ev.Seq, after)
				}
				if seenSeq[ev.Seq] {
					t.Fatalf("duplicate seq %d", ev.Seq)
				}
				seenSeq[ev.Seq] = true
				collected = append(collected, ev)
			}
			after = res.NextSeq
			if !res.HasMore {
				break
			}
		}
		if len(collected) != tc.want {
			t.Fatalf("%s: got %d events, want %d", tc.wfID, len(collected), tc.want)
		}
	}

	// Verify Scheduler execution events are persisted too.
	exec := &mockExecutor{execResult: "done"}
	sched := NewScheduler(wfA, exec, repoA, SchedulerConfig{MaxParallel: 1}, EngineConfig{}, nil, log, nil, &mgrA.metrics, nil)
	sched.SetEventStore(mgrA.eventStore)
	if st := sched.Run(context.Background()); st != WorkflowCompleted {
		t.Fatalf("expected completed, got %s", st)
	}
	res, err := freshMgr.ListEvents(wfA.ID, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	types := make(map[string]bool)
	for _, ev := range res.Events {
		types[ev.EventType] = true
	}
	for _, required := range []outbound.EventType{
		outbound.EventWorkflowRunning,
		outbound.EventWorkflowNodeStarted,
		outbound.EventWorkflowNodeCompleted,
	} {
		if !types[string(required)] {
			t.Fatalf("missing persisted scheduler event %s (got %v)", required, types)
		}
	}
}

func TestEventStore_VaultRedactionAndPayloadCap(t *testing.T) {
	v, err := secret.New(filepath.Join(t.TempDir(), "vault.json"))
	if err != nil {
		t.Fatal(err)
	}
	const rawSecret = "sk-super-secret-token-987654321"
	const escapedSecret = `sk-esc&"secret\token<99>`
	if err := v.Register("", "test_api_key", rawSecret, "unit test secret"); err != nil {
		t.Fatal(err)
	}
	if err := v.Register("", "test_escaped_key", escapedSecret, "escaped secret"); err != nil {
		t.Fatal(err)
	}
	prev := secret.Default()
	secret.SetDefault(v)
	t.Cleanup(func() { secret.SetDefault(prev) })

	db := openEventTestDB(t)
	store := NewEventStore(db, zap.NewNop().Sugar())

	if _, err := store.Append("wf-sec", outbound.EventWorkflowFailed, map[string]any{
		"error": "upstream auth failed with token " + rawSecret + " and " + escapedSecret,
	}); err != nil {
		t.Fatal(err)
	}

	// Verify raw DB column never stores plaintext or JSON-escaped secret.
	var row dao.WorkflowEventModel
	if err := db.Where("workflow_id = ?", "wf-sec").First(&row).Error; err != nil {
		t.Fatal(err)
	}
	if strings.Contains(row.PayloadJSON, rawSecret) || strings.Contains(row.PayloadJSON, "sk-esc") {
		t.Fatalf("plaintext or escaped secret leaked into workflow_events.payload_json: %s", row.PayloadJSON)
	}
	if !strings.Contains(row.PayloadJSON, secret.Placeholder("test_api_key")) || !strings.Contains(row.PayloadJSON, secret.Placeholder("test_escaped_key")) {
		t.Fatalf("expected secret placeholders in payload_json, got: %s", row.PayloadJSON)
	}

	// Verify > 16 KiB payload is truncated cleanly into valid JSON.
	huge := strings.Repeat("测", maxEventPayloadRunes+4000)
	if _, err := store.Append("wf-huge", outbound.EventWorkflowNodeCompleted, map[string]any{
		"result": huge,
	}); err != nil {
		t.Fatal(err)
	}
	var hugeRow dao.WorkflowEventModel
	if err := db.Where("workflow_id = ?", "wf-huge").First(&hugeRow).Error; err != nil {
		t.Fatal(err)
	}
	if len([]rune(hugeRow.PayloadJSON)) > maxEventPayloadRunes {
		t.Fatalf("expected truncated payload <= %d runes, got %d", maxEventPayloadRunes, len([]rune(hugeRow.PayloadJSON)))
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(hugeRow.PayloadJSON), &parsed); err != nil {
		t.Fatalf("truncated payload is not valid JSON: %v", err)
	}
	if parsed["truncated"] != true {
		t.Fatalf("expected truncated=true marker, got %v", parsed)
	}
}

func TestEventStore_PrunePreservesWorkflowMilestonesAndRetention(t *testing.T) {
	db := openEventTestDB(t)
	store := newGORMEventStore(db, zap.NewNop().Sugar(), 10)

	// 1 milestone + 14 fine-grained node events + 1 final milestone = 16 events; maxKeep = 10.
	if _, err := store.Append("wf-prune", outbound.EventWorkflowSubmitted, map[string]any{"stage": "submit"}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 14; i++ {
		if _, err := store.Append("wf-prune", outbound.EventWorkflowNodeRetrying, map[string]any{"attempt": i}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.Append("wf-prune", outbound.EventWorkflowCompleted, map[string]any{"stage": "done"}); err != nil {
		t.Fatal(err)
	}

	events, hasMore, err := store.ListAfter("wf-prune", 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	if hasMore {
		t.Fatalf("unexpected hasMore=true")
	}
	if len(events) != 10 {
		t.Fatalf("expected 10 retained events after prune, got %d", len(events))
	}
	if events[0].EventType != string(outbound.EventWorkflowSubmitted) {
		t.Fatalf("expected earliest milestone workflow.submitted preserved, got %s", events[0].EventType)
	}
	if events[len(events)-1].EventType != string(outbound.EventWorkflowCompleted) {
		t.Fatalf("expected final milestone workflow.completed preserved, got %s", events[len(events)-1].EventType)
	}

	// Verify 30-day retention pruning via PruneOlderThan.
	oldTime := time.Now().Add(-31 * 24 * time.Hour)
	if err := db.Create(&dao.WorkflowEventModel{
		WorkflowID:  "wf-old",
		EventType:   string(outbound.EventWorkflowCompleted),
		PayloadJSON: fmt.Sprintf(`{"old":true}`),
		CreatedAt:   oldTime,
	}).Error; err != nil {
		t.Fatal(err)
	}
	if err := store.PruneOlderThan(time.Now().Add(-defaultEventRetention)); err != nil {
		t.Fatal(err)
	}
	oldEvents, _, err := store.ListAfter("wf-old", 0, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(oldEvents) != 0 {
		t.Fatalf("expected old events pruned, got %d", len(oldEvents))
	}
	// Recent workflow events must remain untouched.
	recentEvents, _, err := store.ListAfter("wf-prune", 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(recentEvents) != 10 {
		t.Fatalf("expected recent events intact, got %d", len(recentEvents))
	}
}
