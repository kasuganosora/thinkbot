package api

import (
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

func TestWorkflowService_ManagerForWorkflowRoutesExactBot(t *testing.T) {
	dsn := fmt.Sprintf("file:%s_%d?mode=memory&cache=shared", t.Name(), time.Now().UnixNano())
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{Logger: gormlogger.Discard})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if err := db.AutoMigrate(&dao.WorkflowModel{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	log := zap.NewNop().Sugar()
	repoA := workflow.NewRepository(db, log)
	repoB := workflow.NewRepository(db, log)
	mgrA := workflow.NewManager(repoA, nil, nil, nil, workflow.EngineConfig{}, log, nil)
	mgrB := workflow.NewManager(repoB, nil, nil, nil, workflow.EngineConfig{}, log, nil)

	wfA := workflow.NewWorkflow("wf-bot-a", "req A", []*workflow.DAGNode{{ID: "n1"}})
	wfA.BotID = "bot-a"
	wfA.Status = workflow.WorkflowRunning
	if err := repoA.Save(wfA); err != nil {
		t.Fatal(err)
	}

	wfB := workflow.NewWorkflow("wf-bot-b", "req B", []*workflow.DAGNode{{ID: "n1"}})
	wfB.BotID = "bot-b"
	wfB.Status = workflow.WorkflowRunning
	if err := repoB.Save(wfB); err != nil {
		t.Fatal(err)
	}

	botSvc := &BotService{
		wfEngines: map[string]*workflow.Manager{
			"bot-a": mgrA,
			"bot-b": mgrB,
		},
	}
	ws := NewWorkflowService(db, nil, nil, nil, log, botSvc)

	// Repeated lookups must deterministically hit the exact owning bot Manager
	// instead of randomly iterating wfEngines.
	for i := 0; i < 20; i++ {
		gotA, err := ws.ManagerForWorkflow("wf-bot-a")
		if err != nil {
			t.Fatalf("ManagerForWorkflow(wf-bot-a): %v", err)
		}
		if gotA != mgrA {
			t.Fatalf("iter %d: wf-bot-a routed to wrong manager", i)
		}

		gotB, err := ws.ManagerForWorkflow("wf-bot-b")
		if err != nil {
			t.Fatalf("ManagerForWorkflow(wf-bot-b): %v", err)
		}
		if gotB != mgrB {
			t.Fatalf("iter %d: wf-bot-b routed to wrong manager", i)
		}

		byBotB, err := ws.ManagerForBot("bot-b")
		if err != nil || byBotB != mgrB {
			t.Fatalf("iter %d: ManagerForBot(bot-b) failed: mgr=%v err=%v", i, byBotB, err)
		}
	}
}
