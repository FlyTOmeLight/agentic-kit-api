package durable

import (
	"errors"
	"testing"

	"github.com/FlyTOmeLight/agentic-kit-api/internal/table"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/access"
)

func TestSessionRouteFNVBoundary(t *testing.T) {
	// FNV-1a-64("abc") % 100 = 31.
	for _, tc := range []struct {
		weight    int
		candidate *int64
		version   int64
		bucket    string
	}{
		{weight: 0, candidate: new(int64(2)), version: 1, bucket: "primary"},
		{weight: 31, candidate: new(int64(2)), version: 1, bucket: "primary"},
		{weight: 32, candidate: new(int64(2)), version: 2, bucket: "canary"},
		{weight: 100, candidate: new(int64(2)), version: 2, bucket: "canary"},
		{weight: 100, candidate: nil, version: 1, bucket: "primary"},
		{weight: 100, candidate: new(int64), version: 1, bucket: "primary"},
	} {
		row := table.Agent{PublishedVersion: 1, CanaryVersion: tc.candidate, CanaryWeight: tc.weight}
		version, bucket := row.RouteSession("abc")
		if version != tc.version || bucket != tc.bucket {
			t.Fatalf("weight %d: %d/%s", tc.weight, version, bucket)
		}
	}
}

func TestAgentVersionBackfill(t *testing.T) {
	s := testStore(t)
	rows := []table.Agent{{ID: "old", PublishedVersion: 5}, {ID: "promoted", PublishedVersion: 3, LatestVersion: 7}}
	if err := s.DB().Create(&rows).Error; err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := s.InitSchema(t.Context()); err != nil {
			t.Fatal(err)
		}
		for id, want := range map[string]int64{"old": 5, "promoted": 7} {
			var row table.Agent
			if err := s.DB().Where("id = ?", id).Take(&row).Error; err != nil || row.LatestVersion != want {
				t.Fatalf("backfill %s: %+v %v", id, row, err)
			}
		}
	}
}

func TestCreateSessionRequiresExactAgentProject(t *testing.T) {
	store := testStore(t)
	for _, project := range []string{"a", ""} {
		row := table.Agent{
			ID:               NewID(),
			OwnerID:          "owner",
			TenantID:         "tenant",
			ProjectID:        project,
			PublishedVersion: 1,
		}
		if err := store.DB().Create(&row).Error; err != nil {
			t.Fatal(err)
		}
		for _, requested := range []string{"a", "b", ""} {
			if requested == project {
				continue
			}
			ctx := access.WithScope(t.Context(), access.Scope{TenantID: row.TenantID, ProjectID: requested})
			if got, err := store.CreateSession(
				ctx,
				row.OwnerID,
				row.ID,
				"",
			); !errors.Is(err, ErrNotFound) ||
				got != nil {
				t.Fatalf("project %q creating session for %q: %+v %v", requested, project, got, err)
			}
		}
		var count int64
		if err := store.DB().
			Model(&table.Session{}).
			Where("agent_id = ?", row.ID).
			Count(&count).
			Error; err != nil ||
			count != 0 {
			t.Fatalf("cross-project sessions: %d %v", count, err)
		}
		ctx := access.WithScope(t.Context(), access.Scope{TenantID: row.TenantID, ProjectID: project})
		if _, err := store.CreateSession(ctx, row.OwnerID, row.ID, ""); err != nil {
			t.Fatal(err)
		}
	}
}
