package api

import (
	"context"
	"fmt"
	"testing"
	"time"

	"go.uber.org/zap"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"

	"github.com/kasuganosora/thinkbot/dao"
	"github.com/kasuganosora/thinkbot/workflow"
)

type watchdogFixture struct {
	db         *gorm.DB
	repo       *workflow.Repository
	onlineMgr  *workflow.Manager
	fallback   *workflow.Manager
	svc        *WorkflowService
	onlineBot  string
	stoppedBot string
}

func newWatchdogFixture(t *testing.T) *watchdogFixture {
	t.Helper()
	dsn := fmt.Sprintf("file:%s_%d?mode=memory&cache=shared", t.Name(), time.Now().UnixNano())
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{Logger: gormlogger.Discard})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if err := dao.Migrate(db); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	log := zap.NewNop().Sugar()
	repoOnline := workflow.NewRepository(db, log)
	repoFallback := workflow.NewRepository(db, log)
	onlineMgr := workflow.NewManager(repoOnline, nil, nil, nil, workflow.EngineConfig{ScheduleInterval: 5 * time.Millisecond}, log, nil)
	fallback := workflow.NewManager(repoFallback, nil, nil, nil, workflow.EngineConfig{ScheduleInterval: 5 * time.Millisecond}, log, nil)
	onlineMgr.SetBotID("bot-online")
	botSvc := &BotService{
		wfEngines: map[string]*workflow.Manager{"bot-online": onlineMgr},
	}
	svc := NewWorkflowService(db, nil, nil, nil, log, botSvc)
	svc.mgr = fallback
	return &watchdogFixture{
		db:         db,
		repo:       repoOnline,
		onlineMgr:  onlineMgr,
		fallback:   fallback,
		svc:        svc,
		onlineBot:  "bot-online",
		stoppedBot: "bot-stopped",
	}
}

func (f *watchdogFixture) saveWorkflow(t *testing.T, id, botID string, status workflow.WorkflowStatus, staleAge time.Duration) {
	t.Helper()
	wf := workflow.NewWorkflow(id, "req", []*workflow.DAGNode{{ID: "n1", Name: "step"}})
	wf.BotID = botID
	wf.Status = status
	if err := f.repo.Save(wf); err != nil {
		t.Fatalf("save %s: %v", id, err)
	}
	if staleAge > 0 {
		staleAt := time.Now().Add(-staleAge)
		if err := f.db.Model(&dao.WorkflowModel{}).Where("id = ?", id).Update("updated_at", staleAt).Error; err != nil {
			t.Fatalf("backdate %s: %v", id, err)
		}
	}
}

func (f *watchdogFixture) saveQuotaWorkflow(t *testing.T, id, botID string, resumeAt time.Time, staleAge time.Duration) {
	t.Helper()
	wf := workflow.NewWorkflow(id, "req", []*workflow.DAGNode{{ID: "n1", Name: "step"}})
	wf.BotID = botID
	wf.Status = workflow.WorkflowInterrupted
	wf.QuotaResumeAt = &resumeAt
	n1, _ := wf.GetNode("n1")
	n1.Status = workflow.NodePending
	if err := f.repo.Save(wf); err != nil {
		t.Fatalf("save quota %s: %v", id, err)
	}
	if staleAge > 0 {
		staleAt := time.Now().Add(-staleAge)
		if err := f.db.Model(&dao.WorkflowModel{}).Where("id = ?", id).Update("updated_at", staleAt).Error; err != nil {
			t.Fatalf("backdate quota %s: %v", id, err)
		}
	}
}

func (f *watchdogFixture) status(t *testing.T, id string) workflow.WorkflowStatus {
	t.Helper()
	wf, err := f.repo.Get(id)
	if err != nil {
		t.Fatalf("get %s: %v", id, err)
	}
	return wf.Status
}

func TestStartSweeper_SweepsOnlineStoppedAndEmptyBotID(t *testing.T) {
	f := newWatchdogFixture(t)
	f.saveWorkflow(t, "wf-online-stale", f.onlineBot, workflow.WorkflowAnalyzing, 30*time.Minute)
	f.saveWorkflow(t, "wf-stopped-stale", f.stoppedBot, workflow.WorkflowAnalyzing, 30*time.Minute)
	f.saveWorkflow(t, "wf-empty-stale", "", workflow.WorkflowAnalyzing, 30*time.Minute)
	f.saveWorkflow(t, "wf-online-fresh", f.onlineBot, workflow.WorkflowAnalyzing, 0)

	f.svc.sweepOnce(context.Background())

	if got := f.status(t, "wf-online-stale"); got != workflow.WorkflowFailed {
		t.Errorf("online stale workflow status=%s, want failed", got)
	}
	if got := f.status(t, "wf-stopped-stale"); got != workflow.WorkflowFailed {
		t.Errorf("stopped-bot stale workflow status=%s, want failed", got)
	}
	if got := f.status(t, "wf-empty-stale"); got != workflow.WorkflowFailed {
		t.Errorf("empty BotID stale workflow status=%s, want failed", got)
	}
	if got := f.status(t, "wf-online-fresh"); got != workflow.WorkflowAnalyzing {
		t.Errorf("fresh online workflow status=%s, want analyzing", got)
	}
}

func TestStartQuotaWatch_ResumesOnlineAndEmptyBotIDWithoutHijackingStoppedBot(t *testing.T) {
	f := newWatchdogFixture(t)
	due := time.Now().Add(-time.Minute)
	f.saveQuotaWorkflow(t, "wf-online-quota", f.onlineBot, due, 0)
	f.saveQuotaWorkflow(t, "wf-stopped-quota", f.stoppedBot, due, 0)
	f.saveQuotaWorkflow(t, "wf-empty-quota", "", due, 0)

	f.svc.quotaWatchOnce(context.Background())

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		online := f.status(t, "wf-online-quota")
		empty := f.status(t, "wf-empty-quota")
		if online != workflow.WorkflowInterrupted && empty != workflow.WorkflowInterrupted {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	if got := f.status(t, "wf-online-quota"); got == workflow.WorkflowInterrupted {
		t.Errorf("online quota workflow stayed interrupted; owning bot engine should resume it")
	}
	if got := f.status(t, "wf-empty-quota"); got == workflow.WorkflowInterrupted {
		t.Errorf("empty BotID quota workflow stayed interrupted; fallback manager should resume it")
	}
	if got := f.status(t, "wf-stopped-quota"); got != workflow.WorkflowInterrupted {
		t.Errorf("stopped-bot quota workflow status=%s, want interrupted (must not resume on another bot engine)", got)
	}
}
