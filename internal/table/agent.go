package table

import (
	"hash/fnv"
	"time"

	"github.com/FlyTOmeLight/agentic-kit-api/pkg/agent"
)

type Agent struct {
	ID                string            `gorm:"type:text;primaryKey;not null"`
	TenantID          string            `gorm:"type:text;not null;index:agent_owner,priority:1"`
	ProjectID         string            `gorm:"type:text;not null"`
	OwnerID           string            `gorm:"type:text;not null;index:agent_owner,priority:2"`
	Name              string            `gorm:"type:text;not null"`
	Draft             agent.AgentConfig `gorm:"serializer:json;type:jsonb;not null"`
	Revision          int64             `gorm:"not null"`
	PublishedRevision int64             `gorm:"not null;default:0"`
	PublishedVersion  int64             `gorm:"not null;default:0"`
	LatestVersion     int64             `gorm:"not null;default:0"`
	CanaryVersion     *int64            `gorm:"type:bigint"`
	CanaryWeight      int               `gorm:"not null;default:0"`
	RolloutRevision   int64             `gorm:"not null;default:0"`
	CreatedAt         time.Time         `gorm:"not null"`
	UpdatedAt         time.Time         `gorm:"not null"`
}

func (Agent) TableName() string { return "agent" }

type AgentVersion struct {
	AgentID            string    `gorm:"type:text;primaryKey;not null"`
	Number             int64     `gorm:"primaryKey;autoIncrement:false;not null"`
	ArtifactVersionID  string    `gorm:"type:text;not null"`
	ArtifactVersionURI string    `gorm:"type:text;not null"`
	CreatedAt          time.Time `gorm:"not null"`
	Agent              *Agent    `gorm:"foreignKey:AgentID;references:ID"`
}

func (AgentVersion) TableName() string { return "agent_version" }

// RouteSession chooses a stable cohort for a new session.
func (row Agent) RouteSession(sessionID string) (int64, string) {
	if row.CanaryVersion != nil && *row.CanaryVersion > 0 && row.CanaryWeight > 0 {
		h := fnv.New64a()
		_, _ = h.Write([]byte(sessionID))
		if h.Sum64()%100 < uint64(row.CanaryWeight) {
			return *row.CanaryVersion, "canary"
		}
	}
	return row.PublishedVersion, "primary"
}

// AgentRolloutAudit is an append-only record of a committed forced rollback.
type AgentRolloutAudit struct {
	ID                 int64     `gorm:"primaryKey;autoIncrement"`
	TenantID           string    `gorm:"type:text;not null;<-:create"`
	ProjectID          string    `gorm:"type:text;not null;<-:create"`
	AgentID            string    `gorm:"type:text;not null;<-:create;uniqueIndex:agent_rollout_audit_revision,priority:1"`
	ActorID            string    `gorm:"type:text;not null;<-:create"`
	RolloutRevision    int64     `gorm:"not null;<-:create;uniqueIndex:agent_rollout_audit_revision,priority:2"`
	FromCanaryVersion  int64     `gorm:"not null;<-:create"`
	ToPublishedVersion int64     `gorm:"not null;<-:create"`
	MigratedSessions   int64     `gorm:"not null;<-:create"`
	CreatedAt          time.Time `gorm:"type:timestamptz;not null;default:clock_timestamp();autoCreateTime:false;<-:create"`
}

func (AgentRolloutAudit) TableName() string { return "agent_rollout_audit" }
