package interaction

import (
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"

	"github.com/kasuganosora/thinkbot/dao"
)

func openInteractionTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "interaction.db")
	db, err := gorm.Open(sqlite.Open(dbPath), &gorm.Config{Logger: gormlogger.Discard})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if err := dao.Migrate(db); err != nil {
		t.Fatalf("dao.Migrate: %v", err)
	}
	return db
}

func TestRegistry_InterruptBySessionExemptsWorkflowInputAndSecret(t *testing.T) {
	reg := NewRegistry()

	if _, err := reg.RegisterQuestion(Question{
		ID:       "q-choice",
		BotID:    "bot-1",
		ChatID:   "web:42",
		Question: "pick one",
		Options:  []Option{{ID: "o0", Label: "A"}, {ID: "o1", Label: "B"}},
		Mode:     ModeSingle,
		Kind:     KindChoice,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := reg.RegisterQuestion(Question{
		ID:         "q-wf",
		BotID:      "bot-1",
		ChatID:     "web:42",
		WorkflowID: "wf-123",
		NodeID:     "n1",
		Question:   "deploy to staging or prod?",
		Kind:       KindWorkflowInput,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := reg.RegisterQuestion(Question{
		ID:         "q-sec",
		BotID:      "bot-1",
		ChatID:     "web:42",
		Question:   "provide api key",
		Kind:       KindSecret,
		SecretName: "my_token",
	}); err != nil {
		t.Fatal(err)
	}

	// User sends a normal chat message in the same session: only KindChoice is interrupted.
	if interrupted := reg.InterruptBySession("bot-1", "web:42"); interrupted != 1 {
		t.Fatalf("InterruptBySession interrupted=%d, want 1 (only KindChoice)", interrupted)
	}

	if _, err := reg.Lookup("q-choice"); err == nil {
		t.Fatalf("expected KindChoice q-choice to be interrupted and cleaned up")
	}
	wfQ, err := reg.Lookup("q-wf")
	if err != nil || wfQ.Status != StatusPending {
		t.Fatalf("expected KindWorkflowInput q-wf to remain pending, got q=%+v err=%v", wfQ, err)
	}
	secQ, err := reg.Lookup("q-sec")
	if err != nil || secQ.Status != StatusPending {
		t.Fatalf("expected KindSecret q-sec to remain pending, got q=%+v err=%v", secQ, err)
	}
}

func TestRegistry_SQLitePersistRestoreAndNoSecretPlaintext(t *testing.T) {
	db := openInteractionTestDB(t)
	store, err := NewGORMStore(db)
	if err != nil {
		t.Fatal(err)
	}

	reg1 := NewRegistry()
	if _, _, err := reg1.SetStore(store); err != nil {
		t.Fatal(err)
	}

	// 1. Register an unexpired workflow_input question (survives restart).
	if _, err := reg1.RegisterQuestion(Question{
		ID:          "q-wf-live",
		BotID:       "bot-a",
		ChatID:      "web:7",
		WorkflowID:  "wf-live",
		NodeID:      "n2",
		Question:    "Which database driver?",
		Options:     []Option{{ID: "o0", Label: "SQLite"}, {ID: "o1", Label: "Postgres"}},
		Mode:        ModeSingle,
		Kind:        KindWorkflowInput,
		TimeoutSecs: 3600,
	}); err != nil {
		t.Fatal(err)
	}

	// 2. Register an already-expired question directly in DB (must become timeout on restore).
	if err := db.Create(&dao.InteractionQuestionModel{
		ID:           "q-wf-expired",
		BotID:        "bot-a",
		ChatID:       "web:7",
		WorkflowID:   "wf-old",
		NodeID:       "n1",
		Kind:         string(KindWorkflowInput),
		QuestionJSON: `{"id":"q-wf-expired","question":"old?","kind":"workflow_input"}`,
		Status:       string(StatusPending),
		ExpiresAt:    time.Now().Add(-5 * time.Minute),
		CreatedAt:    time.Now().Add(-10 * time.Minute),
		UpdatedAt:    time.Now().Add(-10 * time.Minute),
	}).Error; err != nil {
		t.Fatal(err)
	}

	// 3. Register and consume a KindSecret question: plaintext must NEVER hit SQLite.
	const rawSecret = "super-secret-plaintext-token-xyz"
	if _, err := reg1.RegisterQuestion(Question{
		ID:          "q-secret-1",
		BotID:       "bot-a",
		ChatID:      "tg:999",
		Question:    "send token",
		Kind:        KindSecret,
		SecretName:  "github_pat",
		TimeoutSecs: 300,
	}); err != nil {
		t.Fatal(err)
	}
	name, ok := reg1.ConsumeSecret("bot-a", "tg:999", rawSecret)
	if !ok || name != "github_pat" {
		t.Fatalf("ConsumeSecret failed: name=%q ok=%v", name, ok)
	}
	var secRow dao.InteractionQuestionModel
	if err := db.First(&secRow, "id = ?", "q-secret-1").Error; err != nil {
		t.Fatal(err)
	}
	if secRow.Status != string(StatusAnswered) {
		t.Fatalf("secret row status=%s, want answered", secRow.Status)
	}
	if secRow.AnswerJSON != "" || strings.Contains(secRow.QuestionJSON, rawSecret) {
		t.Fatalf("secret plaintext or answer leaked into SQLite: answer=%q question=%q", secRow.AnswerJSON, secRow.QuestionJSON)
	}

	// 4. Simulate restart: fresh Registry attaches the same SQLite store.
	reg2 := NewRegistry()
	restored, expired, err := reg2.SetStore(store)
	if err != nil {
		t.Fatal(err)
	}
	if restored != 1 || expired != 1 {
		t.Fatalf("SetStore restored=%d expired=%d, want 1 and 1", restored, expired)
	}

	// Verify expired row was updated to timeout in SQLite.
	var expRow dao.InteractionQuestionModel
	if err := db.First(&expRow, "id = ?", "q-wf-expired").Error; err != nil {
		t.Fatal(err)
	}
	if expRow.Status != string(StatusTimeout) {
		t.Fatalf("expired row status=%s, want timeout", expRow.Status)
	}

	// 5. Subscribe OnResolved and resolve the restored question from reg2.
	var (
		mu       sync.Mutex
		gotHookQ Question
		gotHookA Answer
		hookHits int
	)
	unsub := reg2.OnResolved(func(q Question, a Answer) {
		mu.Lock()
		gotHookQ = q
		gotHookA = a
		hookHits++
		mu.Unlock()
	})
	defer unsub()

	if err := reg2.ResolveFrom("q-wf-live", "web:7", Answer{
		Selected:    []int{1},
		CustomInput: "use Postgres 16",
		Via:         ViaWeb,
	}); err != nil {
		t.Fatalf("ResolveFrom restored question: %v", err)
	}

	mu.Lock()
	if hookHits != 1 || gotHookQ.WorkflowID != "wf-live" || gotHookA.CustomInput != "use Postgres 16" {
		t.Fatalf("unexpected OnResolved callback: hits=%d q=%+v a=%+v", hookHits, gotHookQ, gotHookA)
	}
	mu.Unlock()

	// Concurrent second resolve must fail with ErrAlreadyResolved.
	if err := reg2.ResolveFrom("q-wf-live", "web:7", Answer{CustomInput: "dup", Via: ViaWeb}); err == nil {
		t.Fatalf("expected ErrAlreadyResolved on second resolve")
	}
}

func TestRegistry_SetStoreCancelsOrphanedNonWorkflowQuestionsAndPreservesRegisteredAt(t *testing.T) {
	db := openInteractionTestDB(t)
	store, err := NewGORMStore(db)
	if err != nil {
		t.Fatal(err)
	}

	now := time.Now()
	createdAt := now.Add(-2 * time.Minute)
	rows := []dao.InteractionQuestionModel{
		{
			ID:           "q-orphan-choice",
			BotID:        "bot-a",
			ChatID:       "web:9",
			Kind:         string(KindChoice),
			QuestionJSON: `{"id":"q-orphan-choice","botId":"bot-a","chatId":"web:9","question":"pick?","kind":"choice"}`,
			Status:       string(StatusPending),
			ExpiresAt:    now.Add(10 * time.Minute),
			CreatedAt:    createdAt,
			UpdatedAt:    createdAt,
		},
		{
			ID:           "q-orphan-secret",
			BotID:        "bot-a",
			ChatID:       "web:9",
			Kind:         string(KindSecret),
			QuestionJSON: `{"id":"q-orphan-secret","botId":"bot-a","chatId":"web:9","question":"key?","kind":"secret","secretName":"tok"}`,
			Status:       string(StatusPending),
			ExpiresAt:    now.Add(10 * time.Minute),
			CreatedAt:    createdAt,
			UpdatedAt:    createdAt,
		},
		{
			ID:           "q-wf-backfill",
			BotID:        "bot-a",
			ChatID:       "web:9",
			WorkflowID:   "wf-9",
			NodeID:       "n1",
			Kind:         string(KindWorkflowInput),
			QuestionJSON: `{"id":"q-wf-backfill","botId":"bot-a","chatId":"web:9","workflowId":"wf-9","nodeId":"n1","question":"env?","kind":"workflow_input"}`,
			Status:       string(StatusPending),
			ExpiresAt:    now.Add(10 * time.Minute),
			CreatedAt:    createdAt,
			UpdatedAt:    createdAt,
		},
	}
	for i := range rows {
		if err := db.Create(&rows[i]).Error; err != nil {
			t.Fatal(err)
		}
	}

	reg := NewRegistry()
	restored, expired, err := reg.SetStore(store)
	if err != nil {
		t.Fatalf("SetStore: %v", err)
	}
	if restored != 1 || expired != 0 {
		t.Fatalf("SetStore restored=%d expired=%d, want 1 and 0", restored, expired)
	}

	for _, id := range []string{"q-orphan-choice", "q-orphan-secret"} {
		if _, err := reg.Lookup(id); err == nil {
			t.Fatalf("expected orphaned question %s not to be restored in memory", id)
		}
		var row dao.InteractionQuestionModel
		if err := db.First(&row, "id = ?", id).Error; err != nil {
			t.Fatal(err)
		}
		if row.Status != string(StatusCancelled) {
			t.Fatalf("expected orphaned question %s status=%s, want cancelled", id, row.Status)
		}
	}

	wfQ, err := reg.Lookup("q-wf-backfill")
	if err != nil {
		t.Fatalf("Lookup restored workflow input: %v", err)
	}
	if wfQ.RegisteredAt != createdAt.Unix() {
		t.Fatalf("RegisteredAt=%d, want %d", wfQ.RegisteredAt, createdAt.Unix())
	}
}

