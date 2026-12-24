package dao

import "time"

// WorkflowEventModel 持久化工作流执行期间的状态与节点事件轨迹，
// 供刷新页面、服务重启后的时间线回放与 ?after=seq 增量游标查询使用。
type WorkflowEventModel struct {
	// Seq 由 SQLite AUTOINCREMENT 统一分配的全局单调递增游标，
	// 天然支持多 Bot 工作流引擎并发写入无序号冲突。
	Seq         int64     `gorm:"primaryKey;autoIncrement;column:seq" json:"seq"`
	WorkflowID  string    `gorm:"column:workflow_id;type:text;not null" json:"workflowId"`
	EventType   string    `gorm:"column:event_type;type:text;not null" json:"eventType"`
	PayloadJSON string    `gorm:"column:payload_json;type:text" json:"payloadJson"`
	CreatedAt   time.Time `gorm:"column:created_at;index" json:"createdAt"`
}

// TableName 指定持久化事件表名。
func (WorkflowEventModel) TableName() string { return "workflow_events" }
