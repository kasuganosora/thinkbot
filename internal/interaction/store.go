package interaction

import (
	"encoding/json"
	"fmt"
	"time"

	"gorm.io/gorm"

	"github.com/kasuganosora/thinkbot/dao"
)

// Store 是交互问题的可选持久化存储接口。
// 启用后：注册时落盘，作答/取消/超时原子更新，服务重启时可恢复未过期的 pending 问题。
type Store interface {
	// SaveQuestion 持久化新注册的 pending 问题。
	SaveQuestion(q Question) error
	// ResolveQuestion 原子地将 status == "pending" 的问题更新为终态。
	// 安全铁律：Kind == KindSecret 时绝不持久化 AnswerJSON（恒为空串）。
	// 返回值 updated 表示本次调用是否命中并完成了状态跃迁。
	ResolveQuestion(id string, kind Kind, status Status, ans *Answer) (updated bool, err error)
	// LoadPending 先把所有已过期的 pending 行标记为 timeout，再返回剩余未过期的 pending 问题。
	LoadPending(now time.Time) (pending []Question, expiredCount int, err error)
}

type gormStore struct {
	db *gorm.DB
}

// NewGORMStore 创建基于 SQLite/GORM 的交互问题持久化存储并自动迁移表与索引。
func NewGORMStore(db *gorm.DB) (Store, error) {
	if db == nil {
		return nil, fmt.Errorf("interaction: nil db")
	}
	if err := db.AutoMigrate(&dao.InteractionQuestionModel{}); err != nil {
		return nil, err
	}
	if err := db.Exec(`CREATE INDEX IF NOT EXISTS idx_interaction_questions_status_expires ON interaction_questions (status, expires_at)`).Error; err != nil {
		return nil, err
	}
	return &gormStore{db: db}, nil
}

func (s *gormStore) SaveQuestion(q Question) error {
	rawQ, err := json.Marshal(q)
	if err != nil {
		return fmt.Errorf("interaction: marshal question %s: %w", q.ID, err)
	}
	now := time.Now()
	regAt := now
	if q.RegisteredAt > 0 {
		regAt = time.Unix(q.RegisteredAt, 0)
	}
	timeout := q.TimeoutSecs
	if timeout <= 0 {
		timeout = DefaultTimeoutSecs
	}
	kind := q.Kind
	if kind == "" {
		kind = KindChoice
	}
	row := dao.InteractionQuestionModel{
		ID:           q.ID,
		BotID:        q.BotID,
		ChatID:       q.ChatID,
		WorkflowID:   q.WorkflowID,
		NodeID:       q.NodeID,
		Kind:         string(kind),
		QuestionJSON: string(rawQ),
		AnswerJSON:   "",
		Status:       string(StatusPending),
		ExpiresAt:    regAt.Add(time.Duration(timeout) * time.Second),
		CreatedAt:    regAt,
		UpdatedAt:    now,
	}
	return s.db.Save(&row).Error
}

func (s *gormStore) ResolveQuestion(id string, kind Kind, status Status, ans *Answer) (bool, error) {
	answerJSON := ""
	// 安全铁律：KindSecret 绝不持久化任何密钥明文或答案。
	if kind != KindSecret && status == StatusAnswered && ans != nil {
		raw, err := json.Marshal(ans)
		if err != nil {
			return false, fmt.Errorf("interaction: marshal answer %s: %w", id, err)
		}
		answerJSON = string(raw)
	}
	res := s.db.Model(&dao.InteractionQuestionModel{}).
		Where("id = ? AND status = ?", id, string(StatusPending)).
		Updates(map[string]any{
			"status":      string(status),
			"answer_json": answerJSON,
			"updated_at":  time.Now(),
		})
	if res.Error != nil {
		return false, res.Error
	}
	return res.RowsAffected > 0, nil
}

func (s *gormStore) LoadPending(now time.Time) ([]Question, int, error) {
	if now.IsZero() {
		now = time.Now()
	}
	// 1. 将重启期间已过期的 pending 问题原子置为 timeout。
	expRes := s.db.Model(&dao.InteractionQuestionModel{}).
		Where("status = ? AND expires_at <= ?", string(StatusPending), now).
		Updates(map[string]any{
			"status":     string(StatusTimeout),
			"updated_at": now,
		})
	if expRes.Error != nil {
		return nil, 0, expRes.Error
	}
	expiredCount := int(expRes.RowsAffected)

	// 2. 将上一进程遗留的回合内同步交互（KindChoice / KindSecret）置为 cancelled：
	//    - KindChoice (user_choice) 的同步 Wait 协程已随旧进程消亡；
	//    - KindSecret (secret_input) 严禁跨重启恢复，防止重启后用户的首条普通聊天消息被当作密钥静默吞入 Vault。
	cancelRes := s.db.Model(&dao.InteractionQuestionModel{}).
		Where("status = ? AND kind <> ?", string(StatusPending), string(KindWorkflowInput)).
		Updates(map[string]any{
			"status":     string(StatusCancelled),
			"updated_at": now,
		})
	if cancelRes.Error != nil {
		return nil, expiredCount, cancelRes.Error
	}

	// 3. 仅加载仍未过期的 KindWorkflowInput 问题，恢复到内存注册表。
	var rows []dao.InteractionQuestionModel
	if err := s.db.Where("status = ? AND kind = ? AND expires_at > ?", string(StatusPending), string(KindWorkflowInput), now).
		Order("created_at ASC").
		Find(&rows).Error; err != nil {
		return nil, expiredCount, err
	}

	out := make([]Question, 0, len(rows))
	for _, row := range rows {
		var q Question
		if err := json.Unmarshal([]byte(row.QuestionJSON), &q); err != nil {
			continue
		}
		q.ID = row.ID
		q.BotID = row.BotID
		q.ChatID = row.ChatID
		q.WorkflowID = row.WorkflowID
		q.NodeID = row.NodeID
		q.Kind = KindWorkflowInput
		if q.RegisteredAt <= 0 && !row.CreatedAt.IsZero() {
			q.RegisteredAt = row.CreatedAt.Unix()
		}
		q.Status = StatusPending
		out = append(out, q)
	}
	return out, expiredCount, nil
}

var _ Store = (*gormStore)(nil)
