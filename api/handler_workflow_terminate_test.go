package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	"github.com/kasuganosora/thinkbot/workflow"
)

func TestHandleTerminateWorkflowStatuses(t *testing.T) {
	gin.SetMode(gin.TestMode)
	repo := workflow.NewRepository(nil, nil)
	mgr := workflow.NewManager(repo, nil, nil, nil, workflow.EngineConfig{}, nil, nil)
	s := &Server{
		logger:      zap.NewNop().Sugar(),
		workflowSvc: &WorkflowService{mgr: mgr, logger: zap.NewNop().Sugar()},
	}

	running := workflow.NewWorkflow("wf-run", "work", []*workflow.DAGNode{{ID: "n1", Status: workflow.NodeRunning}})
	running.Status = workflow.WorkflowRunning
	if err := repo.Save(running); err != nil {
		t.Fatal(err)
	}
	done := workflow.NewWorkflow("wf-done", "work", []*workflow.DAGNode{{ID: "n1", Status: workflow.NodeCompleted}})
	done.Status = workflow.WorkflowCompleted
	if err := repo.Save(done); err != nil {
		t.Fatal(err)
	}

	call := func(id string) *httptest.ResponseRecorder {
		t.Helper()
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Params = gin.Params{{Key: "wfId", Value: id}}
		c.Request = httptest.NewRequest(http.MethodPost, "/api/workflows/"+id+"/terminate", nil)
		s.handleTerminateWorkflow(c)
		return w
	}

	if w := call("wf-run"); w.Code != http.StatusOK {
		t.Fatalf("running: status=%d body=%s", w.Code, w.Body.String())
	} else {
		var body struct {
			Data struct {
				Status string `json:"status"`
			} `json:"data"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		if body.Data.Status != "terminated" {
			t.Fatalf("body status=%s", body.Data.Status)
		}
	}
	got, err := repo.Get("wf-run")
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != workflow.WorkflowTerminated {
		t.Fatalf("persisted status=%s", got.Status)
	}

	if w := call("missing"); w.Code != http.StatusNotFound {
		t.Fatalf("missing: status=%d body=%s", w.Code, w.Body.String())
	}
	if w := call("wf-done"); w.Code != http.StatusConflict {
		t.Fatalf("finished: status=%d body=%s", w.Code, w.Body.String())
	}
	if w := call("wf-run"); w.Code != http.StatusOK {
		t.Fatalf("idempotent terminate: status=%d body=%s", w.Code, w.Body.String())
	}
}
