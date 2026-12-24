package dao

import "time"

// DeferredApproval 被 defer 的工具审批待确认记录（HITL 续跑锚点）。
// 放在 dao 包中供 dao.Migrate 统一建表，agent/stages 通过类型别名直接复用，避免循环依赖与表结构漂移。
type DeferredApproval struct {
	ApprovalID string `gorm:"primaryKey;size:64" json:"approvalId"`
	BotID      string `gorm:"size:64;index" json:"botId"`
	MessageID  string `gorm:"size:128" json:"messageId"`
	TraceID    string `gorm:"size:128" json:"traceId"`
	Channel    string `gorm:"size:128" json:"channel"`
	UserID     string `gorm:"size:128" json:"userId"`
	ToolName   string `gorm:"size:128" json:"toolName"`
	ToolCallID string `gorm:"size:128" json:"toolCallId"`
	InputJSON  string `gorm:"type:text" json:"input"`
	// MessageJSON 原始入站 core.Message 的序列化，供续跑重建 Envelope（保留
	// Metadata / reply_target 等下游路由所需字段）。
	MessageJSON string `gorm:"type:text" json:"message"`
	// Decision 原始 defer 决策（恒为 "deferred"）。
	Decision string `gorm:"size:32" json:"decision"`
	Reason   string `gorm:"type:text" json:"reason"`
	// Status pending / resolved。
	Status string `gorm:"size:32;index" json:"status"`
	// ResolvedDecision / ResolvedReason 人类确认时的决策与理由。
	ResolvedDecision string    `gorm:"size:32" json:"resolvedDecision"`
	ResolvedReason   string    `gorm:"type:text" json:"resolvedReason"`
	CreatedAt        time.Time `json:"createdAt"`
	UpdatedAt        time.Time `json:"updatedAt"`
}

// TableName 指定 GORM 表名。
func (DeferredApproval) TableName() string { return "deferred_approvals" }
