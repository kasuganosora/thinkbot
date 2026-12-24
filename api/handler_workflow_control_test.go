package api

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"

	"github.com/kasuganosora/thinkbot/auth"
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

func TestWorkflowHandlers_OwnershipAndAdminRBAC(t *testing.T) {
	gin.SetMode(gin.TestMode)

	dsn := fmt.Sprintf("file:%s_%d?mode=memory&cache=shared", t.Name(), time.Now().UnixNano())
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{Logger: gormlogger.Discard})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if err := db.AutoMigrate(&dao.WorkflowModel{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	log := zap.NewNop().Sugar()
	repo := workflow.NewRepository(db, log)
	mgr := workflow.NewManager(repo, nil, nil, nil, workflow.EngineConfig{}, log, nil)
	t.Cleanup(mgr.Close)

	wfUser10 := workflow.NewWorkflow("wf-user10", "user 10 task", []*workflow.DAGNode{{ID: "n1", Status: workflow.NodePending}})
	wfUser10.BotID = "bot-a"
	wfUser10.SessionID = "web:10"
	wfUser10.Status = workflow.WorkflowRunning
	wfUser10.Origin = &workflow.Origin{ChannelType: "web", UserID: "10"}
	if err := repo.Save(wfUser10); err != nil {
		t.Fatal(err)
	}

	wfNoOrigin := workflow.NewWorkflow("wf-no-origin", "system task", []*workflow.DAGNode{{ID: "n1", Status: workflow.NodePending}})
	wfNoOrigin.BotID = "bot-a"
	wfNoOrigin.Status = workflow.WorkflowRunning
	if err := repo.Save(wfNoOrigin); err != nil {
		t.Fatal(err)
	}

	botSvc := &BotService{
		wfEngines: map[string]*workflow.Manager{"bot-a": mgr},
	}
	ws := NewWorkflowService(db, nil, nil, nil, log, botSvc)
	t.Cleanup(ws.Close)

	srv := &Server{
		workflowSvc: ws,
		botSvc:      botSvc,
		logger:      log,
	}

	makeRouter := func(user *dao.User) *gin.Engine {
		r := gin.New()
		r.Use(func(c *gin.Context) {
			if user != nil {
				c.Set(ContextKeyUser, user)
			}
			c.Next()
		})
		r.GET("/api/session-workflow", srv.handleGetSessionWorkflow)
		r.GET("/api/workflows/:wfId", srv.handleGetWorkflowStatus)
		r.POST("/api/workflows/:wfId/pause", srv.handlePauseWorkflow)
		return r
	}

	user20 := makeRouter(&dao.User{ID: 20, Username: "bob", Role: auth.RoleMember})
	user10 := makeRouter(&dao.User{ID: 10, Username: "alice", Role: auth.RoleMember})
	admin := makeRouter(&dao.User{ID: 99, Username: "root", Role: auth.RoleAdmin})

	// 1. Non-owner member gets 403 on status and pause, and null on session-workflow.
	w := httptest.NewRecorder()
	user20.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/workflows/wf-user10", nil))
	if w.Code != http.StatusForbidden {
		t.Fatalf("non-owner GET status=%d body=%s, want 403", w.Code, w.Body.String())
	}
	w = httptest.NewRecorder()
	user20.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/workflows/wf-user10/pause", nil))
	if w.Code != http.StatusForbidden {
		t.Fatalf("non-owner POST pause status=%d body=%s, want 403", w.Code, w.Body.String())
	}
	w = httptest.NewRecorder()
	user20.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/session-workflow?botId=bot-a&sessionId=web:10", nil))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"workflow":null`) {
		t.Fatalf("non-owner session-workflow leaked workflow: status=%d body=%s", w.Code, w.Body.String())
	}

	// 2. Missing-Origin workflow fails closed (403) for regular member.
	w = httptest.NewRecorder()
	user10.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/workflows/wf-no-origin", nil))
	if w.Code != http.StatusForbidden {
		t.Fatalf("missing-origin GET status=%d body=%s, want 403", w.Code, w.Body.String())
	}

	// 3. Rightful owner member gets 200 OK on status and pause.
	w = httptest.NewRecorder()
	user10.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/workflows/wf-user10", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("owner GET status=%d body=%s, want 200", w.Code, w.Body.String())
	}
	w = httptest.NewRecorder()
	user10.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/workflows/wf-user10/pause", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("owner POST pause status=%d body=%s, want 200", w.Code, w.Body.String())
	}

	// 4. Admin with PermBotManage can access missing-origin and other users' workflows.
	w = httptest.NewRecorder()
	admin.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/workflows/wf-no-origin", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("admin GET missing-origin status=%d body=%s, want 200", w.Code, w.Body.String())
	}
	w = httptest.NewRecorder()
	admin.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/workflows/wf-user10", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("admin GET wf-user10 status=%d body=%s, want 200", w.Code, w.Body.String())
	}
}

