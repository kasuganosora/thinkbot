package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	"github.com/kasuganosora/thinkbot/workflow"
)

func TestHandleResumeWorkflowStatuses(t *testing.T) {
	gin.SetMode(gin.TestMode)
	repo := workflow.NewRepository(nil, nil)
	mgr := workflow.NewManager(repo, nil, nil, nil, workflow.EngineConfig{ScheduleInterval: 5 * time.Millisecond}, nil, nil)
	s := &Server{
		logger:      zap.NewNop().Sugar(),
		workflowSvc: &WorkflowService{mgr: mgr, logger: zap.NewNop().Sugar()},
	}

	terminated := workflow.NewWorkflow("wf-term", "work", []*workflow.DAGNode{{
		ID: "n1", Name: "done", Result: "kept",
	}})
	terminated.Nodes[0].Status = workflow.NodeCompleted
	terminated.Status = workflow.WorkflowTerminated
	if err := repo.Save(terminated); err != nil {
		t.Fatal(err)
	}
	running := workflow.NewWorkflow("wf-run", "work", []*workflow.DAGNode{{ID: "n1", Name: "n"}})
	running.Nodes[0].Status = workflow.NodeRunning
	running.Status = workflow.WorkflowRunning
	if err := repo.Save(running); err != nil {
		t.Fatal(err)
	}
	done := workflow.NewWorkflow("wf-done", "work", []*workflow.DAGNode{{ID: "n1", Name: "n"}})
	done.Nodes[0].Status = workflow.NodeCompleted
	done.Status = workflow.WorkflowCompleted
	if err := repo.Save(done); err != nil {
		t.Fatal(err)
	}

	call := func(id string) *httptest.ResponseRecorder {
		t.Helper()
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Params = gin.Params{{Key: "wfId", Value: id}}
		c.Request = httptest.NewRequest(http.MethodPost, "/api/workflows/"+id+"/resume", nil)
		s.handleResumeWorkflow(c)
		return w
	}

	w := call("wf-term")
	if w.Code != http.StatusOK {
		t.Fatalf("terminated: status=%d body=%s", w.Code, w.Body.String())
	}
	var body struct {
		Data struct {
			Status string `json:"status"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Data.Status != "running" {
		t.Fatalf("body status=%s", body.Data.Status)
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		got, err := repo.Get("wf-term")
		if err != nil {
			t.Fatal(err)
		}
		node := got.Nodes[0]
		if node.Result != "kept" || node.Status != workflow.NodeCompleted {
			t.Fatalf("completed node changed: status=%s result=%q", node.Status, node.Result)
		}
		if got.Status == workflow.WorkflowRunning || got.Status == workflow.WorkflowCompleted {
			if got.Status == workflow.WorkflowCompleted {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("workflow did not stay resumable, status=%s", got.Status)
		}
		if got.Status == workflow.WorkflowRunning {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	if w := call("missing"); w.Code != http.StatusNotFound {
		t.Fatalf("missing: status=%d body=%s", w.Code, w.Body.String())
	}
	if w := call("wf-run"); w.Code != http.StatusConflict {
		t.Fatalf("running: status=%d body=%s", w.Code, w.Body.String())
	}
	if w := call("wf-done"); w.Code != http.StatusConflict {
		t.Fatalf("finished: status=%d body=%s", w.Code, w.Body.String())
	}
}

func TestResumeRouteRequiresLogin(t *testing.T) {
	gin.SetMode(gin.TestMode)
	s := &Server{
		engine: gin.New(),
		logger: zap.NewNop().Sugar(),
	}
	s.registerRoutes()

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/workflows/wf-1/resume", nil)
	s.engine.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous resume status=%d body=%s", w.Code, w.Body.String())
	}
}
