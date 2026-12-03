package memory

import (
	"testing"

	"gorm.io/gorm"

	"github.com/FlyTOmeLight/agentic-kit-api/internal/opsquery"
	"github.com/FlyTOmeLight/agentic-kit-api/internal/table"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/memory"
)

func TestStalledMemoryOperationsKeepCreationAgeAfterRecoveryAndRejection(t *testing.T) {
	svc, store := testService(t)
	ctx := t.Context()
	db := store.DB().WithContext(ctx)
	row := table.MemoryOperation{
		ID: "pending", TenantID: "tenant", OwnerID: "owner", ActorID: "actor", RequestKey: "key",
		EntryID: "entry", IntentDigest: "digest", OpType: "Create", Status: "Pending",
	}
	if err := db.Create(&row).Error; err != nil {
		t.Fatal(err)
	}
	old := gorm.Expr("statement_timestamp() - interval '2 hours'")
	if err := db.Model(&row).Updates(map[string]any{"created_at": old, "updated_at": old}).Error; err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := svc.deferPendingOperation(ctx, row.ID); err != nil {
			t.Fatal(err)
		}
	}
	filter := opsquery.Filter{TenantID: "tenant", MinAgeSeconds: 3600, Limit: 50}
	pending, err := svc.ListStalledOperations(ctx, filter, "Pending", "")
	if err != nil || len(pending.Items) != 1 || pending.Items[0].ID != row.ID ||
		pending.Items[0].UpdatedAt.Sub(pending.Items[0].CreatedAt).Hours() < 1 {
		t.Fatalf("pending after recovery backoff = %+v, %v", pending, err)
	}
	if err := db.Model(&row).UpdateColumn("updated_at", old).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Transaction(func(tx *gorm.DB) error {
		return markRejected(tx, nil, &memory.Operation{ID: row.ID, TenantID: row.TenantID}, "RevisionConflict")
	}); err != nil {
		t.Fatal(err)
	}
	rejected, err := svc.ListStalledOperations(ctx, filter, "Rejected", "")
	if err != nil || len(rejected.Items) != 1 || rejected.Items[0].ErrorReason != "RevisionConflict" ||
		rejected.Items[0].UpdatedAt.Sub(rejected.Items[0].CreatedAt).Hours() < 1 {
		t.Fatalf("rejected after conflict = %+v, %v", rejected, err)
	}
}
