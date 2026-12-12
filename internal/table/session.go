package table

import (
	"time"

	"github.com/FlyTOmeLight/agentic-kit-api/pkg/execution"
)

type Session struct {
	PinnedAgentVersion   int64     `gorm:"not null;default:0"`
	RoutingBucket        string    `gorm:"type:text;not null;default:'primary'"`
	ID                   string    `gorm:"type:text;primaryKey;not null"`
	TenantID             string    `gorm:"type:text;not null;index:session_owner,priority:1"`
	ProjectID            string    `gorm:"type:text;not null"`
	OwnerID              string    `gorm:"type:text;not null;index:session_owner,priority:2"`
	AgentID              string    `gorm:"type:text;not null;index"`
	Title                string    `gorm:"type:text;not null"`
	MessageSeq           int64     `gorm:"not null;default:0"`
	CompactedSummary     string    `gorm:"type:text;not null;default:''"`
	CompactedThroughSeq  int64     `gorm:"type:bigint;not null;default:0"`
	ParentSessionID      string    `gorm:"type:text;not null;default:''"`
	ForkedThroughSeq     int64     `gorm:"type:bigint;not null;default:0"`
	ForkCount            int64     `gorm:"not null;default:0"`
	RestoreFromSandboxID string    `gorm:"type:text;not null;default:''"`
	RestoreFromProfileID string    `gorm:"type:text;not null;default:''"`
	CreatedAt            time.Time `gorm:"not null"`
	UpdatedAt            time.Time `gorm:"not null"`
	Agent                *Agent    `gorm:"foreignKey:AgentID;references:ID"`
}

func (Session) TableName() string { return "agent_session" }

type Message struct {
	SessionID string            `gorm:"type:text;primaryKey;not null"`
	Seq       int64             `gorm:"primaryKey;autoIncrement:false;not null"`
	RunID     string            `gorm:"type:text;not null;index"`
	Kind      string            `gorm:"type:text;not null;check:agent_message_kind,kind IN ('User','Assistant','Final','Tool','ClarificationAnswer','ReviewResult')"`
	Message   execution.Message `gorm:"serializer:json;type:jsonb;not null"`
	CreatedAt time.Time         `gorm:"not null"`
	Session   *Session          `gorm:"foreignKey:SessionID;references:ID"`
	Run       *Run              `gorm:"foreignKey:RunID;references:ID"`
}

func (Message) TableName() string { return "agent_message" }
