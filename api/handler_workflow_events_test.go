package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"

	"github.com/kasuganosora/thinkbot/agent/outbound"
	"github.com/kasuganosora/thinkbot/dao"
	"github.com/kasuganosora/thinkbot/workflow"
)

func TestHandleGetWorkflowEvents_CursorPaginationAnd404(t *testing.T) {
	gin.SetMode(gin.TestMode)

	dbPath := filepath.Join(t.TempDir(), "api_events.db")
	db, err := gorm.Open(sqlite.Open(dbPath), &gorm.Config{Logger: gormlogger.Discard})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if err := dao.Migrate(db); err != nil {
		t.Fatalf("dao.Migrate: %v", err)
	}

	log := zap.NewNop().Sugar()
	repo := workflow.NewRepository(db, log)
	mgr := workflow.NewManager(repo, nil, nil, nil, workflow.EngineConfig{}, log, nil)

	wf := workflow.NewWorkflow("wf-http-events", "req", []*workflow.DAGNode{{ID: "n1"}})
	wf.BotID = "bot-1"
	wf.Status = workflow.WorkflowRunning
	if err := repo.Save(wf); err != nil {
		t.Fatal(err)
	}

	es := workflow.NewEventStore(db, log)
	for i := 1; i <= 5; i++ {
		if _, err := es.Append(wf.ID, outbound.EventWorkflowNodeStarted, map[string]any{"step": i}); err != nil {
			t.Fatal(err)
		}
	}

	botSvc := &BotService{
		wfEngines: map[string]*workflow.Manager{"bot-1": mgr},
	}
	ws := NewWorkflowService(db, nil, nil, nil, log, botSvc)
	srv := &Server{workflowSvc: ws, logger: log}

	router := gin.New()
	router.GET("/api/workflows/:wfId/events", srv.handleGetWorkflowEvents)

	// 1. Unknown workflow ID must return 404.
	w404 := httptest.NewRecorder()
	req404 := httptest.NewRequest(http.MethodGet, "/api/workflows/wf-does-not-exist/events", nil)
	router.ServeHTTP(w404, req404)
	if w404.Code != http.StatusNotFound {
		t.Fatalf("unknown workflow: status=%d body=%s, want 404", w404.Code, w404.Body.String())
	}

	// 2. Paginate through all 5 events using ?after=seq&limit=2.
	var after int64
	var gotCount int
	for page := 0; page < 5; page++ {
		url := "/api/workflows/" + wf.ID + "/events?after=" + strconv.FormatInt(after, 10) + "&limit=2"
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, url, nil)
		router.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("page %d: status=%d body=%s", page, w.Code, w.Body.String())
		}
		var env struct {
			Data workflow.EventListResult `json:"data"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
			t.Fatalf("decode page %d: %v", page, err)
		}
		for _, ev := range env.Data.Events {
			if ev.Seq <= after {
				t.Fatalf("page %d: seq %d <= after %d", page, ev.Seq, after)
			}
			gotCount++
		}
		after = env.Data.NextSeq
		if !env.Data.HasMore {
			break
		}
	}
	if gotCount != 5 {
		t.Fatalf("paginated total=%d, want 5", gotCount)
	}
}
