package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"

	"github.com/kasuganosora/thinkbot/agent/core"
	"github.com/kasuganosora/thinkbot/agent/stages"
	"github.com/kasuganosora/thinkbot/dao"
	"github.com/kasuganosora/thinkbot/llm"
	"github.com/kasuganosora/thinkbot/secret"
)

func TestHITLApprovalsAPI_OwnershipVaultRedactionAndConcurrentResolve(t *testing.T) {
	gin.SetMode(gin.TestMode)

	// Isolated Vault with a registered secret to verify redaction in GET /pending.
	v, err := secret.New(filepath.Join(t.TempDir(), "vault.json"))
	if err != nil {
		t.Fatal(err)
	}
	const rawSecret = "sk-hitl-secret-99887766"
	if err := v.Register("", "prod_token", rawSecret, "test"); err != nil {
		t.Fatal(err)
	}
	prevVault := secret.Default()
	secret.SetDefault(v)
	t.Cleanup(func() { secret.SetDefault(prevVault) })

	dbPath := filepath.Join(t.TempDir(), "hitl_api.db")
	db, err := gorm.Open(sqlite.Open(dbPath+"?_busy_timeout=5000"), &gorm.Config{Logger: gormlogger.Discard})
	if err != nil {
		t.Fatal(err)
	}
	if err := dao.Migrate(db); err != nil {
		t.Fatal(err)
	}

	store, err := stages.NewDeferredApprovalStore(db)
	if err != nil {
		t.Fatal(err)
	}

	var (
		dispatchCalls atomic.Int32
		approvedMatch atomic.Bool
	)
	stage := stages.NewLLMStage("llm", nil, stages.LLMConfig{
		DeferredApprovalStore: store,
		ResumeDispatch: func(ctx context.Context, msg core.Message) (*core.Envelope, error) {
			dispatchCalls.Add(1)
			// Verify PR 8 canonical parameter hash binding carried into resume context.
			pre := llm.PreApprovalFromContext(ctx)
			if pre != nil {
				if dec, ok := pre.Consume("deploy_prod", map[string]any{"env": "prod", "token": rawSecret}); ok && dec.Decision == llm.ToolApprovalApproved {
					approvedMatch.Store(true)
				}
			}
			return core.NewEnvelope(msg), nil
		},
	}, nil, zap.NewNop().Sugar())

	msgJSON, _ := json.Marshal(core.Message{
		ID:      "msg-1",
		BotID:   "bot-hitl",
		Channel: "web:10",
		UserID:  "10",
		Text:    "deploy now",
	})
	// Record owned by user 10.
	if err := store.Persist(context.Background(), &stages.DeferredApproval{
		ApprovalID:  "apv-user10",
		BotID:       "bot-hitl",
		MessageID:   "msg-1",
		TraceID:     "tr-1",
		Channel:     "web:10",
		UserID:      "10",
		ToolName:    "deploy_prod",
		ToolCallID:  "tc-1",
		InputJSON:   `{"env":"prod","token":"` + rawSecret + `"}`,
		MessageJSON: string(msgJSON),
		Decision:    "deferred",
		Reason:      "requires approval for token " + rawSecret,
		Status:      "pending",
	}); err != nil {
		t.Fatal(err)
	}
	// Record owned by user 20 (must be hidden from user 10 and return 403 on resolve).
	if err := store.Persist(context.Background(), &stages.DeferredApproval{
		ApprovalID:  "apv-user20",
		BotID:       "bot-hitl",
		Channel:     "web:20",
		UserID:      "20",
		ToolName:    "delete_db",
		InputJSON:   `{"target":"all"}`,
		MessageJSON: string(msgJSON),
		Decision:    "deferred",
		Status:      "pending",
	}); err != nil {
		t.Fatal(err)
	}

	botSvc := &BotService{
		db:        db,
		hitlStore: store,
		llmStages: map[string]*stages.LLMStage{"bot-hitl": stage},
	}
	srv := &Server{botSvc: botSvc, logger: zap.NewNop().Sugar()}

	makeRouter := func(user *dao.User) *gin.Engine {
		r := gin.New()
		r.Use(func(c *gin.Context) {
			if user != nil {
				c.Set(ContextKeyUser, user)
			}
			c.Next()
		})
		r.GET("/api/approvals/pending", srv.handleListPendingApprovals)
		r.POST("/api/approvals/:approvalId/resolve", srv.handleResolveApproval)
		return r
	}

	user10Router := makeRouter(&dao.User{ID: 10, Username: "alice"})

	// 1. GET /api/approvals/pending returns ONLY user 10's approval with Vault-redacted fields.
	wList := httptest.NewRecorder()
	user10Router.ServeHTTP(wList, httptest.NewRequest(http.MethodGet, "/api/approvals/pending?botId=bot-hitl", nil))
	if wList.Code != http.StatusOK {
		t.Fatalf("GET /pending status=%d body=%s", wList.Code, wList.Body.String())
	}
	if strings.Contains(wList.Body.String(), rawSecret) {
		t.Fatalf("raw secret leaked in GET /api/approvals/pending response: %s", wList.Body.String())
	}
	var listResp struct {
		Data struct {
			Approvals []pendingApprovalItem `json:"approvals"`
			Total     int                   `json:"total"`
		} `json:"data"`
	}
	if err := json.Unmarshal(wList.Body.Bytes(), &listResp); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	if listResp.Data.Total != 1 || len(listResp.Data.Approvals) != 1 || listResp.Data.Approvals[0].ApprovalID != "apv-user10" {
		t.Fatalf("unexpected pending list: %+v", listResp.Data)
	}
	if !strings.Contains(listResp.Data.Approvals[0].Input, secret.Placeholder("prod_token")) {
		t.Fatalf("expected Vault placeholder in input, got %s", listResp.Data.Approvals[0].Input)
	}

	// 2. Cross-user POST /resolve must return 403 Forbidden.
	wForbid := httptest.NewRecorder()
	reqForbid := httptest.NewRequest(http.MethodPost, "/api/approvals/apv-user20/resolve",
		bytes.NewBufferString(`{"decision":"approved","reason":"steal"}`))
	reqForbid.Header.Set("Content-Type", "application/json")
	user10Router.ServeHTTP(wForbid, reqForbid)
	if wForbid.Code != http.StatusForbidden {
		t.Fatalf("cross-user resolve status=%d body=%s, want 403", wForbid.Code, wForbid.Body.String())
	}

	// 3. Concurrent resolve by rightful owner: exactly ONE succeeds (200) and dispatches once; others get 409.
	var (
		wg       sync.WaitGroup
		okCount  atomic.Int32
		c409     atomic.Int32
		badCodes atomic.Int32
	)
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			w := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "/api/approvals/apv-user10/resolve",
				bytes.NewBufferString(`{"decision":"approved","reason":"looks good"}`))
			req.Header.Set("Content-Type", "application/json")
			user10Router.ServeHTTP(w, req)
			switch w.Code {
			case http.StatusOK:
				okCount.Add(1)
			case http.StatusConflict:
				c409.Add(1)
			default:
				badCodes.Add(1)
			}
		}()
	}
	wg.Wait()

	if okCount.Load() != 1 || c409.Load() != 5 || badCodes.Load() != 0 {
		t.Fatalf("concurrent resolve: ok=%d conflict=%d other=%d, want 1/5/0",
			okCount.Load(), c409.Load(), badCodes.Load())
	}
	if dispatchCalls.Load() != 1 || !approvedMatch.Load() {
		t.Fatalf("expected exactly 1 ResumeDispatch with canonical param-hash match, got calls=%d matched=%v",
			dispatchCalls.Load(), approvedMatch.Load())
	}
}

func TestHITLApprovalsAPI_BlocksCrossChannelUserIDCollision(t *testing.T) {
	gin.SetMode(gin.TestMode)

	dbPath := filepath.Join(t.TempDir(), "hitl_collision.db")
	db, err := gorm.Open(sqlite.Open(dbPath+"?_busy_timeout=5000"), &gorm.Config{Logger: gormlogger.Discard})
	if err != nil {
		t.Fatal(err)
	}
	if err := dao.Migrate(db); err != nil {
		t.Fatal(err)
	}

	store, err := stages.NewDeferredApprovalStore(db)
	if err != nil {
		t.Fatal(err)
	}

	tgMsgJSON, _ := json.Marshal(core.Message{
		ID:      "msg-tg-1",
		BotID:   "bot-hitl",
		Source:  "telegram",
		Channel: "tg:-10099",
		UserID:  "10",
		Text:    "run dangerous tool",
	})
	if err := store.Persist(context.Background(), &stages.DeferredApproval{
		ApprovalID:  "apv-tg-collision",
		BotID:       "bot-hitl",
		MessageID:   "msg-tg-1",
		Channel:     "tg:-10099",
		UserID:      "10",
		ToolName:    "exec_shell",
		InputJSON:   `{"cmd":"rm -rf /tmp/x"}`,
		MessageJSON: string(tgMsgJSON),
		Decision:    "deferred",
		Status:      "pending",
	}); err != nil {
		t.Fatal(err)
	}

	srv := &Server{
		botSvc: &BotService{db: db, hitlStore: store},
		logger: zap.NewNop().Sugar(),
	}
	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set(ContextKeyUser, &dao.User{ID: 10, Username: "alice"})
		c.Next()
	})
	r.GET("/api/approvals/pending", srv.handleListPendingApprovals)
	r.POST("/api/approvals/:approvalId/resolve", srv.handleResolveApproval)

	wList := httptest.NewRecorder()
	r.ServeHTTP(wList, httptest.NewRequest(http.MethodGet, "/api/approvals/pending?botId=bot-hitl", nil))
	if wList.Code != http.StatusOK || !strings.Contains(wList.Body.String(), `"total":0`) {
		t.Fatalf("expected unbound Web user 10 to see 0 approvals, got status=%d body=%s", wList.Code, wList.Body.String())
	}

	wResolve := httptest.NewRecorder()
	reqResolve := httptest.NewRequest(http.MethodPost, "/api/approvals/apv-tg-collision/resolve",
		bytes.NewBufferString(`{"decision":"approved"}`))
	reqResolve.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(wResolve, reqResolve)
	if wResolve.Code != http.StatusForbidden {
		t.Fatalf("expected 403 Forbidden on cross-channel UserID collision, got status=%d body=%s",
			wResolve.Code, wResolve.Body.String())
	}
}

func TestHITLApprovalsAPI_RedactsJSONEscapedSecrets(t *testing.T) {
	gin.SetMode(gin.TestMode)

	v, err := secret.New(filepath.Join(t.TempDir(), "vault.json"))
	if err != nil {
		t.Fatal(err)
	}
	// Characters that encoding/json escapes: quote, ampersand, angle brackets.
	const rawSecret = "tok\"en&val<>"
	if err := v.Register("", "escaped_token", rawSecret, "test"); err != nil {
		t.Fatal(err)
	}
	prevVault := secret.Default()
	secret.SetDefault(v)
	t.Cleanup(func() { secret.SetDefault(prevVault) })

	dbPath := filepath.Join(t.TempDir(), "hitl_escape.db")
	db, err := gorm.Open(sqlite.Open(dbPath+"?_busy_timeout=5000"), &gorm.Config{Logger: gormlogger.Discard})
	if err != nil {
		t.Fatal(err)
	}
	if err := dao.Migrate(db); err != nil {
		t.Fatal(err)
	}
	store, err := stages.NewDeferredApprovalStore(db)
	if err != nil {
		t.Fatal(err)
	}

	inputBytes, err := json.Marshal(map[string]any{"token": rawSecret, "note": "ok"})
	if err != nil {
		t.Fatal(err)
	}
	inputJSON := string(inputBytes)
	if strings.Contains(inputJSON, rawSecret) {
		t.Fatalf("fixture must store a JSON-escaped secret, got %s", inputJSON)
	}
	if v.Redact(inputJSON) != inputJSON {
		t.Fatal("precondition: string Redact should miss the JSON-escaped secret")
	}

	msgJSON, _ := json.Marshal(core.Message{
		ID: "msg-esc", BotID: "bot-hitl", Channel: "web:10", UserID: "10", Text: "run",
	})
	if err := store.Persist(context.Background(), &stages.DeferredApproval{
		ApprovalID:  "apv-escaped",
		BotID:       "bot-hitl",
		MessageID:   "msg-esc",
		Channel:     "web:10",
		UserID:      "10",
		ToolName:    "deploy_prod",
		ToolCallID:  "tc-esc",
		InputJSON:   inputJSON,
		MessageJSON: string(msgJSON),
		Decision:    "deferred",
		Reason:      "needs review",
		Status:      "pending",
	}); err != nil {
		t.Fatal(err)
	}

	srv := &Server{
		botSvc: &BotService{db: db, hitlStore: store},
		logger: zap.NewNop().Sugar(),
	}
	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set(ContextKeyUser, &dao.User{ID: 10, Username: "alice"})
		c.Next()
	})
	r.GET("/api/approvals/pending", srv.handleListPendingApprovals)

	wList := httptest.NewRecorder()
	r.ServeHTTP(wList, httptest.NewRequest(http.MethodGet, "/api/approvals/pending?botId=bot-hitl", nil))
	if wList.Code != http.StatusOK {
		t.Fatalf("GET /pending status=%d body=%s", wList.Code, wList.Body.String())
	}
	body := wList.Body.String()
	if strings.Contains(body, rawSecret) || strings.Contains(body, `tok\"en`) || strings.Contains(body, `\u0026`) {
		t.Fatalf("JSON-escaped secret leaked in pending list: %s", body)
	}
	if !strings.Contains(body, secret.Placeholder("escaped_token")) {
		t.Fatalf("expected structured vault placeholder in pending list: %s", body)
	}
}
