package dao

import "time"

// InteractionQuestionModel 持久化交互提问（user_choice / secret / workflow_input），
// 使待作答问题在进程重启后仍可自动恢复并继续路由作答。
//
// 安全铁律：Kind == "secret" 时 AnswerJSON 恒为空字符串，绝不落盘明文密钥。
type InteractionQuestionModel struct {
	ID           string    `gorm:"primaryKey;size:128;column:id" json:"id"`
	BotID        string    `gorm:"size:64;column:bot_id;index" json:"botId"`
	ChatID       string    `gorm:"size:256;column:chat_id;index" json:"chatId"`
	WorkflowID   string    `gorm:"size:128;column:workflow_id;index" json:"workflowId"`
	NodeID       string    `gorm:"size:128;column:node_id" json:"nodeId"`
	Kind         string    `gorm:"size:32;column:kind;not null" json:"kind"`
	QuestionJSON string    `gorm:"type:text;column:question_json;not null" json:"questionJson"`
	AnswerJSON   string    `gorm:"type:text;column:answer_json" json:"answerJson"`
	Status       string    `gorm:"size:32;column:status;not null" json:"status"`
	ExpiresAt    time.Time `gorm:"column:expires_at" json:"expiresAt"`
	CreatedAt    time.Time `gorm:"column:created_at" json:"createdAt"`
	UpdatedAt    time.Time `gorm:"column:updated_at" json:"updatedAt"`
}

// TableName 指定交互提问持久化表名。
func (InteractionQuestionModel) TableName() string { return "interaction_questions" }
