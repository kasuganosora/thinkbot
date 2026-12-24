package workflow

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"

	"github.com/kasuganosora/thinkbot/dao"
)

func newSharedRevisionDB(t *testing.T) *gorm.DB {
	t.Helper()
	dsn := fmt.Sprintf("file:%s_%d?mode=memory&cache=shared", t.Name(), time.Now().UnixNano())
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{
		Logger: gormlogger.Discard,
	})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("sql.DB: %v", err)
	}
	sqlDB.SetMaxOpenConns(1)
	if err := db.AutoMigrate(&dao.WorkflowModel{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return db
}

func TestRepository_CrossInstanceTerminalOverwriteBlocked(t *testing.T) {
	db := newSharedRevisionDB(t)
	log := zap.NewNop().Sugar()
	repoA := NewRepository(db, log)
	repoB := NewRepository(db, log)

	wf := NewWorkflow("wf-cas-1", "req", []*DAGNode{{ID: "n1", Name: "work"}})
	wf.Status = WorkflowRunning
	if err := repoA.Save(wf); err != nil {
		t.Fatalf("initial save: %v", err)
	}
	if wf.Revision != 1 {
		t.Fatalf("initial revision = %d, want 1", wf.Revision)
	}

	// Instance A holds a stale running snapshot; Instance B terminates the workflow in DB.
	staleRunning := cloneWorkflow(wf)
	termSnap, err := repoB.Get(wf.ID)
	if err != nil {
		t.Fatalf("repoB.Get: %v", err)
	}
	termSnap.Status = WorkflowTerminated
	termSnap.Error = "user terminated"
	if err := repoB.Save(termSnap); err != nil {
		t.Fatalf("repoB terminate save: %v", err)
	}
	if termSnap.Revision != 2 {
		t.Fatalf("terminated revision = %d, want 2", termSnap.Revision)
	}

	// 1. Instance A's delayed running persist must be rejected with ErrTerminalOverwrite.
	if err := repoA.Save(staleRunning); !errors.Is(err, ErrTerminalOverwrite) {
		t.Fatalf("stale running save err = %v, want ErrTerminalOverwrite", err)
	}

	// 2. Instance A's delayed completed overwrite of terminated must ALSO be rejected.
	staleCompleted := cloneWorkflow(wf)
	staleCompleted.Status = WorkflowCompleted
	if err := repoA.Save(staleCompleted); !errors.Is(err, ErrTerminalOverwrite) {
		t.Fatalf("stale completed overwrite err = %v, want ErrTerminalOverwrite", err)
	}

	// DB state remains terminated at revision 2.
	final, err := repoB.Get(wf.ID)
	if err != nil {
		t.Fatal(err)
	}
	if final.Status != WorkflowTerminated || final.Revision != 2 {
		t.Fatalf("DB state corrupted: status=%s rev=%d, want terminated rev=2", final.Status, final.Revision)
	}
}

func TestRepository_TerminalMetadataSavesAllowedAndAllowReopenWorks(t *testing.T) {
	db := newSharedRevisionDB(t)
	repo := NewRepository(db, nil)

	wf := NewWorkflow("wf-meta", "req", []*DAGNode{{ID: "n1", Name: "work"}})
	wf.Status = WorkflowCompleted
	wf.BotID = "bot-1"
	wf.SessionID = "sess-1"
	if err := repo.Save(wf); err != nil {
		t.Fatalf("save completed: %v", err)
	}
	rev1 := wf.Revision

	m := NewManager(repo, nil, nil, nil, EngineConfig{}, nil, nil)

	// Legitimate same-terminal metadata updates must succeed and bump Revision.
	m.SetNeedsContinuation(wf.ID, true)
	afterSet, _ := repo.Get(wf.ID)
	if !afterSet.NeedsContinuation || afterSet.Revision <= rev1 {
		t.Fatalf("SetNeedsContinuation failed: needs=%v rev=%d (was %d)", afterSet.NeedsContinuation, afterSet.Revision, rev1)
	}

	m.ConfirmContinuation(wf.ID)
	afterConfirm, _ := repo.Get(wf.ID)
	if afterConfirm.NeedsContinuation || afterConfirm.Revision <= afterSet.Revision {
		t.Fatalf("ConfirmContinuation failed: needs=%v rev=%d", afterConfirm.NeedsContinuation, afterConfirm.Revision)
	}

	m.DissociateSessionWorkflows("bot-1", "sess-1")
	afterClear, _ := repo.Get(wf.ID)
	if afterClear.SessionID != "" || afterClear.Revision <= afterConfirm.Revision {
		t.Fatalf("DissociateSessionWorkflows failed: session=%q rev=%d", afterClear.SessionID, afterClear.Revision)
	}

	// ExpectedRevision CAS check: stale revision rejected, exact revision accepted.
	stale := cloneWorkflow(afterClear)
	if err := repo.SaveWithOptions(stale, SaveOptions{ExpectedRevision: rev1}); !errors.Is(err, ErrStaleRevision) {
		t.Fatalf("expected ErrStaleRevision, got %v", err)
	}
	reopen := cloneWorkflow(afterClear)
	reopen.Status = WorkflowRunning
	if err := repo.SaveWithOptions(reopen, SaveOptions{ExpectedRevision: afterClear.Revision, AllowReopen: true}); err != nil {
		t.Fatalf("AllowReopen with exact revision failed: %v", err)
	}
	if reopen.Revision != afterClear.Revision+1 {
		t.Fatalf("reopen revision = %d, want %d", reopen.Revision, afterClear.Revision+1)
	}
}

func TestConfigDriftDetectedOnResumeAndSurfacedInCaveats(t *testing.T) {
	db := newSharedRevisionDB(t)
	repo := NewRepository(db, nil)

	m1 := NewManager(repo, nil, nil, nil, EngineConfig{
		AnalyzerModel:      "model-alpha",
		DefaultToolProfile: "edit",
		ScheduleInterval:   5 * time.Millisecond,
	}, nil, nil)

	wf := NewWorkflow("wf-drift", "req", []*DAGNode{{ID: "n1", Name: "work"}})
	wf.Status = WorkflowFailed
	wf.ConfigFingerprint = m1.configFingerprint(false)
	n1, _ := wf.GetNode("n1")
	n1.Status = NodeFailed
	if err := repo.Save(wf); err != nil {
		t.Fatal(err)
	}

	// Resume on an engine running a different model -> ConfigChangedOnResume + caveat.
	exec := &concurrencyTrackingExecutor{}
	m2 := NewManager(repo, nil, nil, nil, EngineConfig{
		AnalyzerModel:      "model-beta",
		DefaultToolProfile: "edit",
		ScheduleInterval:   5 * time.Millisecond,
	}, nil, nil)
	m2.executor = exec

	if err := m2.Resume(wf.ID); err != nil {
		t.Fatalf("Resume: %v", err)
	}
	waitWorkflowStatus(t, repo, wf.ID, WorkflowCompleted)

	final, err := repo.Get(wf.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !final.ConfigChangedOnResume {
		t.Fatal("expected ConfigChangedOnResume=true after resuming with different model")
	}
	if final.ConfigFingerprint != m2.configFingerprint(false) {
		t.Errorf("ConfigFingerprint = %q, want %q", final.ConfigFingerprint, m2.configFingerprint(false))
	}
	foundCaveat := false
	for _, c := range final.Caveats {
		if strings.Contains(c, "config_changed_on_resume") {
			foundCaveat = true
			break
		}
	}
	if !foundCaveat {
		t.Fatalf("expected config_changed_on_resume caveat, got %v", final.Caveats)
	}
}

func TestSchedulerPersist_IgnoresErrTerminalOverwriteWithoutIncrementingMetric(t *testing.T) {
	repo := NewRepository(nil, nil)
	wf := NewWorkflow("wf-persist-term", "req", []*DAGNode{{ID: "n1"}})
	wf.Status = WorkflowTerminated
	if err := repo.Save(wf); err != nil {
		t.Fatal(err)
	}

	stale := cloneWorkflow(wf)
	stale.Status = WorkflowRunning
	metrics := &ManagerMetrics{}
	s := NewScheduler(stale, nil, repo, SchedulerConfig{MaxParallel: 1}, EngineConfig{}, nil, nil, nil, metrics, nil)
	s.persist()

	if metrics.PersistErrors.Load() != 0 {
		t.Fatalf("PersistErrors = %d, want 0 when stale snapshot hits ErrTerminalOverwrite", metrics.PersistErrors.Load())
	}
	got, _ := repo.Get(wf.ID)
	if got.Status != WorkflowTerminated {
		t.Fatalf("status = %s, want terminated", got.Status)
	}
}
