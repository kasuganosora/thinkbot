package workflow

import (
	"encoding/json"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"go.uber.org/zap"
	"gorm.io/gorm"

	"github.com/kasuganosora/thinkbot/agent/outbound"
	"github.com/kasuganosora/thinkbot/dao"
	"github.com/kasuganosora/thinkbot/secret"
	"github.com/kasuganosora/thinkbot/util/errs"
)

const (
	// maxEventPayloadRunes 限制单条持久化事件 PayloadJSON 的最大长度（16 KiB rune）。
	maxEventPayloadRunes = 16384

	// maxEventsPerWorkflow 单条工作流最多保留的持久化事件条数，防止超长循环撑爆 SQLite。
	maxEventsPerWorkflow = 2000

	// maxMemEventWorkflows 限制纯内存事件存储最多保留的工作流键数，防止无界增长。
	maxMemEventWorkflows = 500

	// defaultEventRetention 历史事件默认保留 30 天（由 SweepStale 周期顺带清理）。
	defaultEventRetention = 30 * 24 * time.Hour

	// defaultEventQueryLimit / maxEventQueryLimit 控制游标查询单页大小。
	defaultEventQueryLimit = 100
	maxEventQueryLimit     = 500
)

// PersistedWorkflowEvent 是持久化工作流事件的对外只读视图。
type PersistedWorkflowEvent struct {
	Seq        int64          `json:"seq"`
	WorkflowID string         `json:"workflowId"`
	EventType  string         `json:"eventType"`
	Data       map[string]any `json:"data,omitempty"`
	CreatedAt  time.Time      `json:"createdAt"`
}

// EventListResult 是 GET /api/workflows/:wfId/events 游标查询的返回结构。
type EventListResult struct {
	WorkflowID string                   `json:"workflowId"`
	Events     []PersistedWorkflowEvent `json:"events"`
	NextSeq    int64                    `json:"nextSeq"`
	HasMore    bool                     `json:"hasMore"`
}

// EventStore 持久化工作流与节点级事件流，支持按单调游标增量回放与容量自动裁剪。
type EventStore interface {
	Append(wfID string, eventType outbound.EventType, data map[string]any) (int64, error)
	ListAfter(wfID string, afterSeq int64, limit int) (events []PersistedWorkflowEvent, hasMore bool, err error)
	PruneWorkflow(wfID string, maxKeep int) error
	PruneOlderThan(cutoff time.Time) error
}

// NewEventStore 创建工作流事件存储（db 非 nil 时落 SQLite，为 nil 时走纯内存实现）。
func NewEventStore(db *gorm.DB, logger *zap.SugaredLogger) EventStore {
	if logger == nil {
		logger = zap.NewNop().Sugar()
	}
	if db == nil {
		return newMemEventStore(maxEventsPerWorkflow)
	}
	return newGORMEventStore(db, logger, maxEventsPerWorkflow)
}

// encodeEventPayload 将事件数据序列化为 JSON，经 Vault 结构化脱敏（防止 JSON 转义字符如 \u0026 / \" / \\ 绕过字符串匹配）
// 并按 16 KiB rune 上限截断。截断后仍保证输出是合法 JSON 对象（{"truncated":true,"preview":"..."}）。
func encodeEventPayload(data map[string]any) string {
	if len(data) == 0 {
		return "{}"
	}
	rawBytes, err := json.Marshal(data)
	if err != nil {
		return "{}"
	}
	vault := secret.Default()
	redacted := string(rawBytes)
	if vault.HasValues() {
		var generic any
		if uerr := json.Unmarshal(rawBytes, &generic); uerr == nil {
			generic = vault.RedactValue(generic)
			if rbytes, merr := json.Marshal(generic); merr == nil {
				redacted = string(rbytes)
			} else {
				redacted = vault.Redact(redacted)
			}
		} else {
			redacted = vault.Redact(redacted)
		}
	}
	if utf8.RuneCountInString(redacted) <= maxEventPayloadRunes {
		return redacted
	}
	preview, _ := truncateRunesUTF8(redacted, maxEventPayloadRunes-128, "...")
	wrapped, err := json.Marshal(map[string]any{
		"truncated": true,
		"preview":   preview,
	})
	if err != nil {
		return `{"truncated":true}`
	}
	return string(wrapped)
}

func decodeEventPayload(raw string) map[string]any {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "{}" {
		return nil
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		return map[string]any{"raw": raw}
	}
	if len(m) == 0 {
		return nil
	}
	return m
}

func clampEventLimit(limit int) int {
	if limit <= 0 {
		return defaultEventQueryLimit
	}
	if limit > maxEventQueryLimit {
		return maxEventQueryLimit
	}
	return limit
}

// --- GORM / SQLite 实现 ---

type gormEventStore struct {
	db      *gorm.DB
	logger  *zap.SugaredLogger
	maxKeep int

	mu       sync.Mutex
	appends  map[string]int
	migrated bool
}

func newGORMEventStore(db *gorm.DB, logger *zap.SugaredLogger, maxKeep int) *gormEventStore {
	if maxKeep <= 0 {
		maxKeep = maxEventsPerWorkflow
	}
	return &gormEventStore{
		db:      db,
		logger:  logger.With("stage", "workflow_event_store"),
		maxKeep: maxKeep,
		appends: make(map[string]int),
	}
}

func (s *gormEventStore) ensureTable() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.migrated {
		return nil
	}
	if err := s.db.AutoMigrate(&dao.WorkflowEventModel{}); err != nil {
		return err
	}
	if err := s.db.Exec(`CREATE INDEX IF NOT EXISTS idx_workflow_events_wf_seq ON workflow_events (workflow_id, seq)`).Error; err != nil {
		return err
	}
	s.migrated = true
	return nil
}

func (s *gormEventStore) Append(wfID string, eventType outbound.EventType, data map[string]any) (int64, error) {
	if strings.TrimSpace(wfID) == "" || eventType == "" {
		return 0, nil
	}
	if err := s.ensureTable(); err != nil {
		return 0, errs.Wrap(err, "ensure workflow_events table failed")
	}

	row := dao.WorkflowEventModel{
		WorkflowID:  wfID,
		EventType:   string(eventType),
		PayloadJSON: encodeEventPayload(data),
		CreatedAt:   time.Now(),
	}
	if err := s.db.Create(&row).Error; err != nil {
		return 0, errs.Wrapf(err, "append workflow event %s for %s failed", eventType, wfID)
	}

	// 自动容量保护：低阈值测试场景每次检查，生产默认每累计 50 次写入检查一次单流上限。
	stride := 50
	if s.maxKeep < 100 {
		stride = 1
	}
	s.mu.Lock()
	s.appends[wfID]++
	needPrune := s.appends[wfID]%stride == 0
	s.mu.Unlock()
	if needPrune {
		if err := s.PruneWorkflow(wfID, s.maxKeep); err != nil {
			s.logger.Warnw("failed to prune workflow events", "workflow_id", wfID, "error", err)
		}
	}

	return row.Seq, nil
}

func (s *gormEventStore) ListAfter(wfID string, afterSeq int64, limit int) ([]PersistedWorkflowEvent, bool, error) {
	if err := s.ensureTable(); err != nil {
		return nil, false, errs.Wrap(err, "ensure workflow_events table failed")
	}
	limit = clampEventLimit(limit)
	var rows []dao.WorkflowEventModel
	if err := s.db.Where("workflow_id = ? AND seq > ?", wfID, afterSeq).
		Order("seq ASC").
		Limit(limit + 1).
		Find(&rows).Error; err != nil {
		return nil, false, errs.Wrapf(err, "list workflow events for %s failed", wfID)
	}
	hasMore := false
	if len(rows) > limit {
		hasMore = true
		rows = rows[:limit]
	}
	out := make([]PersistedWorkflowEvent, 0, len(rows))
	for _, r := range rows {
		out = append(out, PersistedWorkflowEvent{
			Seq:        r.Seq,
			WorkflowID: r.WorkflowID,
			EventType:  r.EventType,
			Data:       decodeEventPayload(r.PayloadJSON),
			CreatedAt:  r.CreatedAt,
		})
	}
	return out, hasMore, nil
}

func (s *gormEventStore) PruneWorkflow(wfID string, maxKeep int) error {
	if maxKeep <= 0 {
		return nil
	}
	if err := s.ensureTable(); err != nil {
		return err
	}
	err := s.db.Transaction(func(tx *gorm.DB) error {
		var total int64
		if err := tx.Model(&dao.WorkflowEventModel{}).Where("workflow_id = ?", wfID).Count(&total).Error; err != nil {
			return err
		}
		excess := int(total) - maxKeep
		if excess <= 0 {
			return nil
		}

		// 优先使用子查询裁剪最早的节点细粒度事件（workflow.node.%），避免大 IN 参数列表触碰 SQLite 变量上限。
		res := tx.Exec(
			`DELETE FROM workflow_events WHERE seq IN (SELECT seq FROM workflow_events WHERE workflow_id = ? AND event_type LIKE ? ORDER BY seq ASC LIMIT ?)`,
			wfID, "workflow.node.%", excess,
		)
		if res.Error != nil {
			return res.Error
		}
		excess -= int(res.RowsAffected)
		if excess <= 0 {
			return nil
		}

		return tx.Exec(
			`DELETE FROM workflow_events WHERE seq IN (SELECT seq FROM workflow_events WHERE workflow_id = ? ORDER BY seq ASC LIMIT ?)`,
			wfID, excess,
		).Error
	})
	s.mu.Lock()
	delete(s.appends, wfID)
	if len(s.appends) > maxMemEventWorkflows {
		s.appends = make(map[string]int)
	}
	s.mu.Unlock()
	return err
}

func (s *gormEventStore) PruneOlderThan(cutoff time.Time) error {
	if err := s.ensureTable(); err != nil {
		return err
	}
	s.mu.Lock()
	if len(s.appends) > maxMemEventWorkflows {
		s.appends = make(map[string]int)
	}
	s.mu.Unlock()
	return s.db.Where("created_at < ?", cutoff).Delete(&dao.WorkflowEventModel{}).Error
}

// --- 纯内存实现（用于 db == nil 单元测试） ---

type memEventStore struct {
	mu      sync.Mutex
	nextSeq atomic.Int64
	maxKeep int
	byWF    map[string][]dao.WorkflowEventModel
}

func newMemEventStore(maxKeep int) *memEventStore {
	if maxKeep <= 0 {
		maxKeep = maxEventsPerWorkflow
	}
	return &memEventStore{
		maxKeep: maxKeep,
		byWF:    make(map[string][]dao.WorkflowEventModel),
	}
}

func (s *memEventStore) Append(wfID string, eventType outbound.EventType, data map[string]any) (int64, error) {
	if strings.TrimSpace(wfID) == "" || eventType == "" {
		return 0, nil
	}
	payload := encodeEventPayload(data)
	now := time.Now()
	s.mu.Lock()
	seq := s.nextSeq.Add(1)
	row := dao.WorkflowEventModel{
		Seq:         seq,
		WorkflowID:  wfID,
		EventType:   string(eventType),
		PayloadJSON: payload,
		CreatedAt:   now,
	}
	s.byWF[wfID] = append(s.byWF[wfID], row)
	if len(s.byWF[wfID]) > s.maxKeep {
		s.pruneWorkflowLocked(wfID, s.maxKeep)
	}
	if len(s.byWF) > maxMemEventWorkflows {
		s.evictOldestWorkflowLocked(wfID)
	}
	s.mu.Unlock()
	return seq, nil
}

func (s *memEventStore) evictOldestWorkflowLocked(protectWFID string) {
	var oldestWF string
	var oldestSeq int64
	for id, rows := range s.byWF {
		if id == protectWFID {
			continue
		}
		var lastSeq int64
		if len(rows) > 0 {
			lastSeq = rows[len(rows)-1].Seq
		}
		if oldestWF == "" || lastSeq < oldestSeq {
			oldestWF = id
			oldestSeq = lastSeq
		}
	}
	if oldestWF != "" {
		delete(s.byWF, oldestWF)
	}
}

func (s *memEventStore) ListAfter(wfID string, afterSeq int64, limit int) ([]PersistedWorkflowEvent, bool, error) {
	limit = clampEventLimit(limit)
	s.mu.Lock()
	rows := s.byWF[wfID]
	var matched []dao.WorkflowEventModel
	for _, r := range rows {
		if r.Seq > afterSeq {
			matched = append(matched, r)
			if len(matched) > limit {
				break
			}
		}
	}
	s.mu.Unlock()

	hasMore := false
	if len(matched) > limit {
		hasMore = true
		matched = matched[:limit]
	}
	out := make([]PersistedWorkflowEvent, 0, len(matched))
	for _, r := range matched {
		out = append(out, PersistedWorkflowEvent{
			Seq:        r.Seq,
			WorkflowID: r.WorkflowID,
			EventType:  r.EventType,
			Data:       decodeEventPayload(r.PayloadJSON),
			CreatedAt:  r.CreatedAt,
		})
	}
	return out, hasMore, nil
}

func (s *memEventStore) PruneWorkflow(wfID string, maxKeep int) error {
	if maxKeep <= 0 {
		return nil
	}
	s.mu.Lock()
	s.pruneWorkflowLocked(wfID, maxKeep)
	s.mu.Unlock()
	return nil
}

func (s *memEventStore) pruneWorkflowLocked(wfID string, maxKeep int) {
	rows := s.byWF[wfID]
	excess := len(rows) - maxKeep
	if excess <= 0 {
		return
	}
	// 先删最早的 workflow.node.% 事件
	kept := make([]dao.WorkflowEventModel, 0, len(rows))
	for _, r := range rows {
		if excess > 0 && strings.HasPrefix(r.EventType, "workflow.node.") {
			excess--
			continue
		}
		kept = append(kept, r)
	}
	if excess > 0 && excess < len(kept) {
		kept = kept[excess:]
	} else if excess >= len(kept) {
		kept = nil
	}
	s.byWF[wfID] = kept
}

func (s *memEventStore) PruneOlderThan(cutoff time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for wfID, rows := range s.byWF {
		kept := rows[:0]
		for _, r := range rows {
			if !r.CreatedAt.Before(cutoff) {
				kept = append(kept, r)
			}
		}
		if len(kept) == 0 {
			delete(s.byWF, wfID)
		} else {
			s.byWF[wfID] = kept
		}
	}
	return nil
}
