package service

import (
	"context"
	"encoding/json"
	"os"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/FlyTOmeLight/agentic-kit-api/internal/table"
	"github.com/FlyTOmeLight/agentic-kit-api/internal/testdb"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/durable"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/execution"
)

var sharedTestSchema testdb.SharedSchema[*durable.Store]

func TestMain(m *testing.M) {
	os.Exit(runWithSharedTestStore(m))
}

func runWithSharedTestStore(m *testing.M) int {
	defer sharedTestSchema.Cleanup()
	return m.Run()
}

func openSharedTestStore(ctx context.Context, dsn string) (*durable.Store, *gorm.DB, func(), error) {
	var admin, s *durable.Store
	var schema string
	cleanup := func() {
		if s != nil {
			s.Close()
		}
		if admin != nil {
			if schema != "" {
				_ = admin.DB().Exec(`DROP SCHEMA IF EXISTS ` + schema + ` CASCADE`).Error
			}
			admin.Close()
		}
	}
	adminDSN, err := testdb.FastTestDSN(dsn, "")
	if err != nil {
		return nil, nil, cleanup, err
	}
	admin, err = durable.Open(ctx, adminDSN)
	if err != nil {
		return nil, nil, cleanup, err
	}
	schema = "test_" + durable.NewID()
	if err = admin.DB().WithContext(ctx).Exec(`CREATE SCHEMA ` + schema).Error; err != nil {
		return nil, nil, cleanup, err
	}
	scopedDSN, err := testdb.FastTestDSN(dsn, schema)
	if err != nil {
		return nil, nil, cleanup, err
	}
	s, err = durable.Open(ctx, scopedDSN)
	if err != nil {
		return nil, nil, cleanup, err
	}
	if err = s.InitSchema(ctx); err != nil {
		return nil, nil, cleanup, err
	}
	return s, s.DB(), cleanup, nil
}

func durableTestStore(t *testing.T) *durable.Store {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL required for PostgreSQL integration tests")
	}
	return sharedTestSchema.Reset(t, dsn, openSharedTestStore)
}

func createDurableRun(t *testing.T, s *durable.Store) *durable.Run {
	t.Helper()
	cfg := durable.AgentConfig{
		Prompt:   &durable.PromptSpec{Inline: "System instructions."},
		Model:    durable.ModelSpec{Name: "test", BaseURL: "http://localhost:11434/v1"},
		MaxTurns: 5,
	}
	agentRow := table.Agent{
		ID:       durable.NewID(),
		TenantID: "tenant",
		OwnerID:  "owner",
		Name:     "test",
		Draft:    cfg,
		Revision: 1,
	}
	if err := s.DB().Create(&agentRow).Error; err != nil {
		t.Fatal(err)
	}
	version := table.AgentVersion{
		AgentID:            agentRow.ID,
		Number:             1,
		ArtifactVersionID:  "fixture-version-" + agentRow.ID,
		ArtifactVersionURI: "artifact://fixture/" + agentRow.ID,
	}
	if err := s.DB().Create(&version).Error; err != nil {
		t.Fatal(err)
	}
	if err := s.DB().Model(&agentRow).
		Updates(map[string]any{"published_revision": 1, "published_version": 1}).
		Error; err != nil {
		t.Fatal(err)
	}
	session, err := s.CreateSession(context.Background(), "owner", agentRow.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	input, _ := json.Marshal(struct{ Session, Query string }{Session: session.ID, Query: "question"})
	r, _, err := s.Accept(context.Background(), execution.SubmitCommand{
		Owner:       "owner",
		RequestKey:  durable.NewID(),
		RequestHash: durable.Hash(input),
		TTL:         time.Hour,
		MaxAttempts: 3,
		Kind:        execution.SubmitChat,
		SessionID:   session.ID,
		Query:       "question",
	}, durable.PrepareChatSubmission(cfg, agentRow.ID, 1, nil))
	if err != nil {
		t.Fatal(err)
	}
	return r
}
