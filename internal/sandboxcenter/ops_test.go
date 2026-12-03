package sandboxcenter

import (
	"testing"

	"gorm.io/gorm"

	"github.com/FlyTOmeLight/agentic-kit-api/internal/opsquery"
)

func TestSaveBlockedInspectionUsesStoppedAtAcrossCheckpointRetries(t *testing.T) {
	store := testStore(t)
	ctx := t.Context()
	db := store.db.WithContext(ctx)
	row := Sandbox{
		ID: "sandbox", TenantID: "tenant", OwnerID: "owner", RequestKey: "key",
		RequestHash: "hash", ProfileID: "profile", Status: SandboxStatusSaveBlocked,
		RequiredSave: true, CheckpointAttempt: "initial", PodUID: "pod", WorkspaceUID: "workspace",
	}
	if err := db.Create(&row).Error; err != nil {
		t.Fatal(err)
	}
	old := gorm.Expr("statement_timestamp() - interval '2 hours'")
	if err := db.Model(&row).Updates(map[string]any{"stopped_at": old, "updated_at": old}).Error; err != nil {
		t.Fatal(err)
	}
	for range 2 {
		current, err := store.GetSandbox(ctx, row.ID)
		if err != nil {
			t.Fatal(err)
		}
		if err := store.rotateCheckpointAttempt(ctx, *current); err != nil {
			t.Fatal(err)
		}
	}
	filter := opsquery.Filter{TenantID: "tenant", MinAgeSeconds: 3600, Limit: 50}
	page, err := store.ListSaveBlockedSandboxes(ctx, filter)
	if err != nil || len(page.Items) != 1 {
		t.Fatalf("checkpoint retry inspection = %+v, %v", page, err)
	}
	item := page.Items[0]
	if item.ID != row.ID || item.CheckpointRetryCount != 2 || item.StoppedAt == nil ||
		item.UpdatedAt.Sub(*item.StoppedAt).Hours() < 1 {
		t.Fatalf("checkpoint retry projection = %+v", item)
	}
}
