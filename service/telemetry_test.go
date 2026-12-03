package service

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/FlyTOmeLight/server-go/conf"
	frameworksdk "github.com/FlyTOmeLight/server-go/sdk"
	"github.com/gin-gonic/gin"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	"github.com/FlyTOmeLight/agentic-kit-api/pkg/durable"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/telemetry"
	sdk "github.com/FlyTOmeLight/agentic-kit-api/sdk/go/agenticv1"
)

const (
	submitHeader = "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"
	sseHeader    = "00-12345678901234567890123456789012-1234567890123456-01"
)

func TestPublicBaggageDoesNotReachOutboundSDK(t *testing.T) {
	provider, propagator := otel.GetTracerProvider(), otel.GetTextMapPropagator()
	shutdown, err := telemetry.Init(t.Context(), telemetry.Config{Enabled: true}, "baggage-test")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = shutdown(context.Background())
		otel.SetTracerProvider(provider)
		otel.SetTextMapPropagator(propagator)
	})
	requests := make(chan http.Header, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests <- r.Header.Clone()
		w.WriteHeader(http.StatusNoContent)
	}))
	defer upstream.Close()
	client, err := frameworksdk.NewClientWithConfig(&frameworksdk.Config{Endpoint: upstream.URL})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	engine := gin.New()
	if err := SetupHTTP(engine, &conf.Config{RunMode: conf.RunModeRelease}); err != nil {
		t.Fatal(err)
	}
	engine.GET("/public", func(c *gin.Context) {
		response, err := client.R().SetContext(c.Request.Context()).Get("/")
		if err != nil {
			t.Error(err)
			c.Status(http.StatusBadGateway)
			return
		}
		c.Status(response.StatusCode())
	})
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/public", nil)
	req.Header.Set("traceparent", submitHeader)
	req.Header.Set("baggage", "tenant=evil,key=val")
	response := httptest.NewRecorder()
	engine.ServeHTTP(response, req)
	if response.Code != http.StatusNoContent {
		t.Fatalf("outbound request failed with HTTP %d", response.Code)
	}
	headers := <-requests
	if values := headers.Values("baggage"); len(values) != 0 {
		t.Fatalf("public baggage reached the SDK destination: %v", values)
	}
	incoming, _ := telemetry.LinkFromTraceParent(submitHeader)
	outgoing, ok := telemetry.LinkFromTraceParent(headers.Get("traceparent"))
	if !ok || outgoing.SpanContext.TraceID() != incoming.SpanContext.TraceID() ||
		outgoing.SpanContext.SpanID() == incoming.SpanContext.SpanID() {
		t.Fatalf("outbound request did not propagate the HTTP span: %v", outgoing.SpanContext)
	}
}

func TestRunTracingAndOutboxMetrics(t *testing.T) {
	cache := eventRedis(t)
	store := integrationStore(t)
	registry := prometheus.NewRegistry()
	metrics, err := NewMetrics(registry)
	if err != nil {
		t.Fatal(err)
	}
	oldProvider, oldPropagator := otel.GetTracerProvider(), otel.GetTextMapPropagator()
	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	otel.SetTracerProvider(provider)
	otel.SetTextMapPropagator(propagation.TraceContext{})
	t.Cleanup(func() {
		_ = provider.Shutdown(context.Background())
		otel.SetTracerProvider(oldProvider)
		otel.SetTextMapPropagator(oldPropagator)
	})
	router := NewRouter(t, store, cache, map[string]string{testToken: "owner"})
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	spansNamed := func(name string) []sdktrace.ReadOnlySpan {
		var found []sdktrace.ReadOnlySpan
		for _, span := range recorder.Ended() {
			if span.Name() == name {
				found = append(found, span)
			}
		}
		return found
	}
	checkPrivate := func(body string) {
		t.Helper()
		if strings.Contains(strings.ToLower(body), "traceparent") ||
			strings.Contains(body, "4bf92f3577b34da6a3ce929d0e0e4736") {
			t.Fatalf("trace data leaked: %s", body)
		}
	}
	if sent, err := publishOutbox(ctx, store, cache, metrics); sent || err != nil || len(recorder.Ended()) != 0 {
		t.Fatalf("empty outbox created work or spans: sent=%v, err=%v", sent, err)
	}
	session := createHTTPConversation(t, router)
	req := httptest.NewRequestWithContext(
		ctx,
		http.MethodPost,
		"/v1/sessions/"+session.ID+"/messages",
		strings.NewReader(`{"query":"trace this"}`),
	)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+testToken)
	req.Header.Set("Idempotency-Key", "traced-submit")
	req.Header.Set("traceparent", submitHeader)
	response := httptest.NewRecorder()
	router.ServeHTTP(response, req)
	if response.Code != http.StatusAccepted {
		t.Fatalf("submit: %d %s", response.Code, response.Body)
	}
	checkPrivate(response.Body.String())
	var run durable.Run
	if err := json.Unmarshal(response.Body.Bytes(), &run); err != nil {
		t.Fatal(err)
	}
	read := request(router, http.MethodGet, "/v1/runs/"+run.ID, "", testToken, "")
	if read.Code != http.StatusOK {
		t.Fatalf("get run: %d %s", read.Code, read.Body)
	}
	checkPrivate(read.Body.String())
	stored, err := store.Get(ctx, "owner", run.ID)
	if err != nil {
		t.Fatal(err)
	}
	submits, submitsHTTP := spansNamed("durable.submit"), spansNamed("POST /v1/sessions/:id/messages")
	if len(submits) != 1 || len(submitsHTTP) != 1 {
		t.Fatalf("expected one submit and one HTTP span, got %d, %d", len(submits), len(submitsHTTP))
	}
	submit, submitHTTP := submits[0], submitsHTTP[0]
	incoming, _ := telemetry.LinkFromTraceParent(submitHeader)
	storedParent, ok := telemetry.LinkFromTraceParent(stored.TraceParent)
	if !ok || submit.SpanKind() != trace.SpanKindProducer ||
		submitHTTP.Parent().SpanID() != incoming.SpanContext.SpanID() ||
		submit.Parent().SpanID() != submitHTTP.SpanContext().SpanID() ||
		submit.SpanContext().TraceID() != incoming.SpanContext.TraceID() ||
		storedParent.SpanContext.SpanID() != submit.SpanContext().SpanID() {
		t.Fatalf(
			"broken submit trace chain: incoming=%v, HTTP=%v, submit=%v, persisted=%s",
			incoming,
			submitHTTP.Parent(),
			submit.Parent(),
			stored.TraceParent,
		)
	}
	eventsKey, liveKey := durable.StreamKey(run.ID), durable.LiveStreamKey(run.ID)
	t.Cleanup(func() { cache.Del(context.Background(), eventsKey, liveKey) })
	if err := cache.Set(ctx, eventsKey, "wrong-type", time.Minute).Err(); err != nil {
		t.Fatal(err)
	}
	if sent, err := publishOutbox(ctx, store, cache, metrics); sent || err == nil {
		t.Fatalf("expected Redis publish error, got sent=%v err=%v", sent, err)
	}
	if err := cache.Del(ctx, eventsKey).Err(); err != nil {
		t.Fatal(err)
	}
	// A deferred trigger rejects commit after the real Redis write succeeds.
	db := store.DB().WithContext(ctx)
	if err := db.Exec(`CREATE FUNCTION reject_traced_publish() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN RAISE EXCEPTION 'forced outbox commit failure'; END $$`).Error; err != nil {
		t.Fatal(err)
	}
	dropTrigger := func() error {
		return store.DB().Exec("DROP FUNCTION IF EXISTS reject_traced_publish() CASCADE").Error
	}
	t.Cleanup(func() {
		if err := dropTrigger(); err != nil {
			t.Error(err)
		}
	})
	if err := db.Exec(`CREATE CONSTRAINT TRIGGER reject_traced_publish AFTER UPDATE ON durable_event
		DEFERRABLE INITIALLY DEFERRED FOR EACH ROW WHEN (NEW.published) EXECUTE FUNCTION reject_traced_publish()`).Error; err != nil {
		t.Fatal(err)
	}
	if sent, err := publishOutbox(
		ctx,
		store,
		cache,
		metrics,
	); sent || err == nil ||
		!strings.Contains(err.Error(), "forced outbox commit failure") {
		t.Fatalf("expected failed commit, got sent=%v err=%v", sent, err)
	}
	if err := dropTrigger(); err != nil {
		t.Fatal(err)
	}
	if testutil.ToFloat64(metrics.publishTotal.WithLabelValues("error")) != 2 ||
		testutil.ToFloat64(metrics.publishTotal.WithLabelValues("ok")) != 0 {
		t.Fatal("publish success was counted before commit or failures were lost")
	}
	if sent, err := publishOutbox(ctx, store, cache, metrics); !sent || err != nil {
		t.Fatalf("retry: sent=%v err=%v", sent, err)
	}
	if sent, err := publishOutbox(ctx, store, cache, metrics); sent || err != nil {
		t.Fatalf("outbox did not drain: sent=%v err=%v", sent, err)
	}
	if testutil.ToFloat64(metrics.publishTotal.WithLabelValues("ok")) != 1 {
		t.Fatal("successful publish or empty poll was counted incorrectly")
	}
	families, err := registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, family := range families {
		if family.GetName() == "agentic_outbox_publish_duration_seconds" &&
			family.Metric[0].GetHistogram().GetSampleCount() != 1 {
			t.Fatal("publish histogram included an uncommitted attempt")
		}
	}
	entries, err := cache.XRange(ctx, eventsKey, "-", "+").Result()
	if err != nil || len(entries) != 1 || entries[0].ID != "1-0" {
		t.Fatalf("republication was not idempotent: %v %v", entries, err)
	}
	checkPrivate(fmt.Sprint(entries[0].Values["event"]))
	publishes := spansNamed("durable.outbox.publish")
	if len(publishes) != 3 {
		t.Fatalf("publish spans = %d, want 3", len(publishes))
	}
	for i, span := range publishes {
		if span.SpanKind() != trace.SpanKindProducer || !span.Parent().Equal(storedParent.SpanContext) ||
			(span.Status().Code == codes.Error) != (i < 2) || (len(span.Events()) > 0) != (i < 2) {
			t.Fatalf(
				"incorrect publish span %d: parent=%v status=%v events=%v",
				i,
				span.Parent(),
				span.Status(),
				span.Events(),
			)
		}
	}

	claimed, err := store.Claim(ctx, "trace-worker", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	turn := int64(0)
	if err := store.CommitBoundary(ctx, claimed.Lease(), durable.Boundary{
		Kind: durable.BoundaryModelStarted, State: []byte(`{}`), Turn: &turn,
	}); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(router)
	defer server.Close()
	streamCtx, disconnect := context.WithCancel(ctx)
	defer disconnect()
	streamRequest := func(ctx context.Context, path string) *http.Request {
		r := httptest.NewRequestWithContext(ctx, http.MethodGet, path, nil)
		r.Header.Set("Authorization", "Bearer "+testToken)
		r.Header.Set("traceparent", sseHeader)
		return r
	}
	ssePath := "/v1/runs/" + run.ID + "/events"
	streamReq, err := http.NewRequestWithContext(streamCtx, http.MethodGet, server.URL+ssePath, nil)
	if err != nil {
		t.Fatal(err)
	}
	streamReq.Header = streamRequest(streamCtx, ssePath).Header
	stream, err := server.Client().Do(streamReq)
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Body.Close()
	if stream.StatusCode != http.StatusOK {
		t.Fatalf("SSE status=%d", stream.StatusCode)
	}
	active, err := store.Get(ctx, "owner", run.ID)
	if err != nil {
		t.Fatal(err)
	}
	frames := bufio.NewScanner(stream.Body)
	for i := int64(0); i < active.EventSeq; i++ {
		frame := nextLiveTestFrame(t, frames)
		if !frame.hasID {
			t.Fatalf("expected durable event, got %+v", frame)
		}
		checkPrivate(frame.data)
	}
	delta, err := durable.EncodeStreamDelta(durable.StreamDelta{
		RunID: run.ID, Kind: sdk.EventModelContentDelta, Epoch: claimed.Epoch, Turn: turn, Delta: "streamed",
		CreatedAt: time.Now().UTC(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := cache.Eval(ctx, durable.PublishLiveDeltaLua, []string{liveKey}, durable.LiveStreamMaxLen,
		string(delta), int64(durable.LiveStreamTTL/time.Second)).Err(); err != nil {
		t.Fatal(err)
	}
	live := nextLiveTestFrame(t, frames)
	if live.kind != sdk.EventModelContentDelta || live.hasID {
		t.Fatalf("expected live delta, got %+v", live)
	}
	checkPrivate(live.data)
	disconnect()
	stream.Body.Close()
	waitForObservation(t, func() bool { return len(spansNamed("run.sse.stream")) == 1 })
	checkStreamSpan := func(span sdktrace.ReadOnlySpan, status durable.Status, events, deltas int64) {
		t.Helper()
		parent, _ := telemetry.LinkFromTraceParent(sseHeader)
		if span.SpanContext().TraceID() != parent.SpanContext.TraceID() || len(span.Links()) != 1 ||
			!span.Links()[0].SpanContext.Equal(storedParent.SpanContext) {
			t.Fatalf("SSE trace or link mismatch: %v %v", span.SpanContext(), span.Links())
		}
		want := map[string]any{
			"run.id":           run.ID,
			"run.status":       string(status),
			"events.sent":      events,
			"live_deltas.sent": deltas,
		}
		for _, attr := range span.Attributes() {
			key := string(attr.Key)
			if expected, ok := want[key]; ok {
				if attr.Value.AsInterface() != expected {
					t.Errorf(
						"SSE span attribute %s=%v, want %v",
						key,
						attr.Value.AsInterface(),
						expected,
					)
				}
				delete(want, key)
			}
		}
		if len(want) != 0 {
			t.Fatalf("missing SSE span attributes: %v", want)
		}
	}
	checkStreamSpan(spansNamed("run.sse.stream")[0], durable.Running, active.EventSeq, 1)
	if err := store.Cancel(ctx, "owner", run.ID); err != nil {
		t.Fatal(err)
	}
	terminal, err := store.Get(ctx, "owner", run.ID)
	if err != nil {
		t.Fatal(err)
	}
	response = requestHTTP(t, router, streamRequest(ctx, ssePath+"?live=false"))
	if response.Code != http.StatusOK ||
		strings.Count(response.Body.String(), "\nevent:") != int(terminal.EventSeq) {
		t.Fatalf("terminal replay: %d %s", response.Code, response.Body)
	}
	checkPrivate(response.Body.String())
	streams := spansNamed("run.sse.stream")
	if len(streams) != 2 {
		t.Fatalf("SSE spans = %d, want 2", len(streams))
	}
	checkStreamSpan(streams[1], durable.Canceled, terminal.EventSeq, 0)
}
