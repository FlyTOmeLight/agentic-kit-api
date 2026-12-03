package service

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"time"

	frameworkredis "github.com/FlyTOmeLight/server-go/redis"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/FlyTOmeLight/agentic-kit-api/pkg/durable"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/telemetry"
)

// Explicit stream IDs make a retry after Redis success and database commit failure idempotent.
// The database remains the replay source, so Redis eviction never loses committed run events.
const publishLua = `
local existing=redis.call('XRANGE',KEYS[1],ARGV[1],ARGV[1])
if #existing==0 then redis.call('XADD',KEYS[1],ARGV[1],'event',ARGV[2]) end
redis.call('EXPIRE',KEYS[1],86400)
return 1`

// publishOutbox claims the next unpublished event, delivers it to Redis and marks
// it published in the same database transaction. A false result means the outbox is empty.
func publishOutbox(
	ctx context.Context,
	store *durable.Store,
	rdb frameworkredis.Redis,
	metrics *Metrics,
) (_ bool, err error) {
	publishCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	tx, claim, ok, err := store.ClaimOutboxWithTrace(publishCtx)
	if err != nil || !ok {
		return false, err
	}
	defer tx.Rollback()
	event := claim.Event
	started := time.Now()
	parent := telemetry.ContextWithTraceParent(publishCtx, claim.TraceParent)
	publishCtx, span := otel.Tracer("github.com/FlyTOmeLight/agentic-kit-api/service").Start(
		parent, "durable.outbox.publish", trace.WithSpanKind(trace.SpanKindProducer), trace.WithAttributes(
			attribute.String(
				"run.id",
				event.RunID,
			),
			attribute.Int64("event.seq", event.Seq),
			attribute.String("event.kind", event.Kind),
		),
	)
	defer span.End()
	defer func() {
		if err != nil {
			span.RecordError(err)
			span.SetStatus(codes.Error, "outbox publish failed")
			metrics.publishTotal.WithLabelValues("error").Inc()
			return
		}
		metrics.publishTotal.WithLabelValues("ok").Inc()
		metrics.publishDuration.Observe(time.Since(started).Seconds())
	}()
	tx = tx.WithContext(publishCtx)
	body, err := json.Marshal(event)
	if err != nil {
		return false, err
	}
	if err = rdb.Eval(publishCtx, publishLua, []string{durable.StreamKey(event.RunID)}, strconv.FormatInt(event.Seq, 10)+"-0", string(body)).
		Err(); err != nil {
		return false, fmt.Errorf("publish outbox: %w", err)
	}
	if err = durable.MarkPublished(tx, event); err != nil {
		return false, err
	}
	if err = tx.Commit().Error; err != nil {
		return false, err
	}
	return true, nil
}

// relayOutbox drains the outbox until the context is canceled.
func relayOutbox(
	ctx context.Context,
	store *durable.Store,
	rdb frameworkredis.Redis,
	metrics *Metrics,
	onError func(error),
) {
	for ctx.Err() == nil {
		sent, err := publishOutbox(ctx, store, rdb, metrics)
		if err != nil && ctx.Err() == nil && onError != nil {
			onError(err)
		}
		if sent && err == nil {
			continue
		}
		timer := time.NewTimer(time.Second)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}
