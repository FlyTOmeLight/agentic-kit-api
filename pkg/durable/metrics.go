package durable

import "context"

// QueueStats is a point-in-time view of the execution queue and unpublished events.
type QueueStats struct {
	Ready                         int64
	Delayed                       int64
	Running                       int64
	ExpiredLease                  int64
	WaitingClarification          int64
	NeedsReview                   int64
	WaitingExternal               int64
	Blocked                       int64
	OutboxPendingEvents           int64
	OutboxOldestPendingAgeSeconds float64
}

// QueueStats uses one database timestamp for all buckets and takes no row locks.
func (s *Store) QueueStats(ctx context.Context) (QueueStats, error) {
	var stats QueueStats
	err := s.db.WithContext(ctx).Raw(`
WITH sample AS MATERIALIZED (SELECT clock_timestamp() AS now),
queue AS (
  SELECT
    COUNT(*) FILTER (WHERE status = 'Queued' AND available_at <= now AND deadline > now) AS ready,
    COUNT(*) FILTER (WHERE status = 'Queued' AND available_at > now AND deadline > now) AS delayed,
    COUNT(*) FILTER (WHERE status = 'Running' AND lease_until > now AND deadline > now) AS running,
    COUNT(*) FILTER (WHERE status = 'Running' AND (lease_until IS NULL OR lease_until <= now) AND deadline > now) AS expired_lease,
    COUNT(*) FILTER (WHERE status = 'WaitingClarification') AS waiting_clarification,
    COUNT(*) FILTER (WHERE status = 'NeedsReview') AS needs_review,
    COUNT(*) FILTER (WHERE status = 'WaitingExternal') AS waiting_external,
    COUNT(*) FILTER (WHERE status = 'Blocked') AS blocked
  FROM durable_run CROSS JOIN sample
  WHERE status IN ('Queued', 'Running', 'WaitingClarification', 'NeedsReview', 'WaitingExternal', 'Blocked')
), outbox AS (
  SELECT COUNT(*) AS outbox_pending_events,
    COALESCE(GREATEST(0, EXTRACT(EPOCH FROM (MAX(now) - MIN(created_at)))), 0) AS outbox_oldest_pending_age_seconds
  FROM durable_event CROSS JOIN sample WHERE NOT published
)
SELECT queue.*, outbox.* FROM queue CROSS JOIN outbox`).Scan(&stats).Error
	return stats, err
}

// RunBucketCount has a bounded label space even for unexpected historical data.
type RunBucketCount struct {
	Status, RoutingBucket, Mode string
	Count                       int64
}

func (s *Store) RunBucketCounts(ctx context.Context) ([]RunBucketCount, error) {
	var counts []RunBucketCount
	err := s.db.WithContext(ctx).Raw(`
 SELECT status,routing_bucket,CASE WHEN spec->'scope' IS NULL THEN 'chat' ELSE 'application' END AS mode,
 count(*) AS count FROM durable_run
 WHERE routing_bucket IN ('primary','canary','direct') AND status IN
 ('Queued','Running','WaitingClarification','NeedsReview','WaitingExternal','Blocked','Completed','Failed','Canceled')
 GROUP BY 1,2,3`).Scan(&counts).Error
	return counts, err
}
