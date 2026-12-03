package telemetry

import (
	"context"
	"math"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

const sampled = "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"

func TestTraceParent(t *testing.T) {
	unsampled := sampled[:len(sampled)-1] + "0"
	for _, raw := range []string{sampled, unsampled} {
		ctx := ContextWithTraceParent(t.Context(), raw)
		link, ok := LinkFromTraceParent(raw)
		sc := trace.SpanContextFromContext(ctx)
		if !ok || !sc.IsRemote() || !link.SpanContext.Equal(sc) || ValidateTraceParent(raw) != raw ||
			ExtractTraceParent(ctx) != raw {
			t.Fatalf("traceparent round trip failed: %q, %+v", raw, sc)
		}
		if sc.IsSampled() != (raw == sampled) {
			t.Fatalf("sampling changed for %s", raw)
		}
	}
	parent := ContextWithTraceParent(t.Context(), sampled)
	for _, raw := range []string{
		"", "bad", sampled + "-extra", " " + sampled,
		"ff" + sampled[2:], "00-00000000000000000000000000000000-00f067aa0ba902b7-01",
		"00-4bf92f3577b34da6a3ce929d0e0e4736-0000000000000000-01",
	} {
		if _, ok := LinkFromTraceParent(
			raw,
		); ok || ContextWithTraceParent(parent, raw) != parent ||
			ValidateTraceParent(raw) != "" {
			t.Fatalf("accepted invalid parent %q", raw)
		}
	}
	header := http.Header{}
	InjectTraceParentHeader(t.Context(), header)
	if len(header) != 0 {
		t.Fatalf("invalid context wrote header: %v", header)
	}
	ctx := propagation.TraceContext{}.Extract(
		t.Context(),
		propagation.MapCarrier{"traceparent": sampled, "tracestate": "vendor=internal"},
	)
	InjectTraceParentHeader(ctx, header)
	if len(header) != 1 || header.Get("traceparent") != sampled || header.Get("tracestate") != "" {
		t.Fatalf("unexpected trace headers: %v", header)
	}
}

func TestConfigValidation(t *testing.T) {
	for _, ratio := range []float64{math.NaN(), math.Inf(1), math.Inf(-1), -0.01, 1.01, 0, 1} {
		err := (Config{Enabled: true, SampleRatio: &ratio}).Validate()
		if (ratio == 0 || ratio == 1) != (err == nil) {
			t.Errorf("ratio %v: %v", ratio, err)
		}
	}
	for _, endpoint := range []string{"host", ":4318", "ftp://host:4318", "http://", "http://host:65536", "http://user@host", "http://host?foo=bar"} {
		if err := (Config{Enabled: true, OTLPEndpoint: endpoint}).Validate(); err == nil {
			t.Errorf("accepted invalid endpoint %q", endpoint)
		}
	}
	for _, endpoint := range []string{"", "host:4318", "[::1]:4318", "[fe80::1%eth0]:4318", "http://host", "http://host/collector", "https://host"} {
		if err := (Config{Enabled: true, OTLPEndpoint: endpoint}).Validate(); err != nil {
			t.Errorf("rejected endpoint %q: %v", endpoint, err)
		}
	}
	if err := (Config{Enabled: true, OTLPEndpoint: "https://host:4318", Insecure: true}).Validate(); err == nil {
		t.Fatal("accepted HTTPS endpoint with insecure transport")
	}
}

func preserveOTelGlobals(t *testing.T) {
	t.Helper()
	t.Setenv("OTEL_BSP_SCHEDULE_DELAY", "60000")
	provider, propagator := otel.GetTracerProvider(), otel.GetTextMapPropagator()
	t.Cleanup(func() {
		otel.SetTracerProvider(provider)
		otel.SetTextMapPropagator(propagator)
	})
}

func TestDisabledKeepsGlobals(t *testing.T) {
	preserveOTelGlobals(t)
	provider := sdktrace.NewTracerProvider()
	propagator := &propagation.TraceContext{}
	otel.SetTracerProvider(provider)
	otel.SetTextMapPropagator(propagator)
	ratio := math.NaN()
	cfg := Config{OTLPEndpoint: "https://host:4318", Insecure: true, SampleRatio: &ratio}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("disabled Validate: %v", err)
	}
	shutdown, err := Init(t.Context(), cfg, "disabled")
	if err != nil || shutdown(t.Context()) != nil {
		t.Fatalf("disabled Init: %v", err)
	}
	if otel.GetTracerProvider() != provider || otel.GetTextMapPropagator() != propagator {
		t.Fatal("disabled Init changed OpenTelemetry globals")
	}
}

func TestModuleFlushesOTLPOnClose(t *testing.T) {
	preserveOTelGlobals(t)
	for _, suffix := range []string{"", "/", "/collector/v1/traces"} {
		t.Run(suffix+"_endpoint", func(t *testing.T) {
			paths := make(chan string, 1)
			collector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				paths <- r.URL.Path
				w.Header().Set("Content-Type", "application/x-protobuf")
				w.WriteHeader(http.StatusOK)
			}))
			defer collector.Close()
			module := NewModule(Config{Enabled: true, OTLPEndpoint: collector.URL + suffix}, "test-service")
			if err := module.Initialize(t.Context()); err != nil {
				t.Fatal(err)
			}
			fields := otel.GetTextMapPropagator().Fields()
			if !slices.Equal(fields, []string{"traceparent", "tracestate"}) {
				t.Fatalf("bad propagator: %v", fields)
			}
			recorder := tracetest.NewSpanRecorder()
			otel.GetTracerProvider().(*sdktrace.TracerProvider).RegisterSpanProcessor(recorder)
			_, span := otel.Tracer("test").Start(t.Context(), "flush")
			span.End()
			if attrs := recorder.Ended()[0].Resource().
				Attributes(); len(attrs) != 1 ||
				attrs[0].Value.AsString() != "test-service" {
				t.Fatalf("unexpected resource: %v", attrs)
			}
			if err := module.Close(context.Background()); err != nil {
				t.Fatal(err)
			}
			wantPath := suffix
			if wantPath == "" || wantPath == "/" {
				wantPath = "/v1/traces"
			}
			select {
			case path := <-paths:
				if path != wantPath {
					t.Fatalf("export path = %q, want %q", path, wantPath)
				}
			case <-time.After(time.Second):
				t.Fatal("Shutdown did not flush the span")
			}
			_, span = otel.Tracer("test").Start(t.Context(), "after-close")
			if span.IsRecording() {
				t.Fatal("shutdown provider still recording")
			}
			span.End()
		})
	}
}

func TestZeroRatioKeepsParentSampling(t *testing.T) {
	preserveOTelGlobals(t)
	ratio := 0.0
	shutdown, err := Init(t.Context(), Config{Enabled: true, SampleRatio: &ratio}, "test")
	if err != nil {
		t.Fatal(err)
	}
	defer shutdown(t.Context())
	for _, tc := range []struct {
		parent string
		want   bool
	}{{parent: "", want: false}, {parent: sampled, want: true}, {parent: sampled[:len(sampled)-1] + "0", want: false}} {
		_, span := otel.Tracer("test").Start(ContextWithTraceParent(t.Context(), tc.parent), "sample")
		if span.IsRecording() != tc.want {
			t.Errorf("parent %q: recording=%v", tc.parent, span.IsRecording())
		}
		span.End()
	}
}
