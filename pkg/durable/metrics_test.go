package durable

import (
	"testing"

	"gorm.io/gorm"

	"github.com/FlyTOmeLight/agentic-kit-api/internal/table"
)

func TestQueueStatsBucketsAndOutbox(t *testing.T) {
	store := testStore(t)
	assertEmpty := func() {
		t.Helper()
		stats, err := store.QueueStats(t.Context())
		if err != nil || stats != (QueueStats{}) {
			t.Fatalf("empty queue stats: %+v, %v", stats, err)
		}
	}
	assertEmpty()
	past := gorm.Expr("clock_timestamp() - interval '1 hour'")
	future := gorm.Expr("clock_timestamp() + interval '1 hour'")
	for _, updates := range []map[string]any{
		{"status": Queued, "available_at": past},
		{"status": Queued, "available_at": future},
		{"status": Queued, "available_at": future, "deadline": past},
		{"status": Queued, "available_at": past, "deadline": past},
		{"status": Running, "lease_until": future},
		{"status": Running, "lease_until": future, "deadline": past},
		{"status": Running, "lease_until": past, "deadline": past},
		{"status": Running, "lease_until": nil},
		{"status": Running, "lease_until": past},
		{"status": WaitingClarification, "deadline": past},
		{"status": NeedsReview},
		{"status": WaitingExternal},
		{"status": Blocked},
		{"status": Completed},
	} {
		run := createRun(t, store)
		if err := store.db.Model(&table.Run{}).Where("id = ?", run.ID).Updates(updates).Error; err != nil {
			t.Fatal(err)
		}
		if err := store.db.Model(&table.Event{}).Where("run_id = ?", run.ID).Updates(map[string]any{
			"published": true, "created_at": past,
		}).Error; err != nil {
			t.Fatal(err)
		}
	}
	for _, age := range []int{10, 60} {
		run := createRun(t, store)
		if err := store.db.Model(&table.Run{}).
			Where("id = ?", run.ID).
			Update("status", Canceled).
			Error; err != nil {
			t.Fatal(err)
		}
		if err := store.db.Model(&table.Event{}).Where("run_id = ?", run.ID).
			Update("created_at", gorm.Expr("clock_timestamp() - ? * interval '1 second'", age)).
			Error; err != nil {
			t.Fatal(err)
		}
	}
	stats, err := store.QueueStats(t.Context())
	if err != nil || stats.OutboxOldestPendingAgeSeconds < 60 || stats.OutboxOldestPendingAgeSeconds > 70 {
		t.Fatalf("outbox age: %+v, %v", stats, err)
	}
	stats.OutboxOldestPendingAgeSeconds = 0
	want := QueueStats{
		Ready: 1, Delayed: 1, Running: 1, ExpiredLease: 2, WaitingClarification: 1,
		NeedsReview: 1, WaitingExternal: 1, Blocked: 1, OutboxPendingEvents: 2,
	}
	if stats != want {
		t.Fatalf("queue stats: %+v, want %+v", stats, want)
	}
}
