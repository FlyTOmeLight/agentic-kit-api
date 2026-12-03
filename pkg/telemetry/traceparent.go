// Package telemetry shares trace propagation and initialization across the API and worker.
package telemetry

import (
	"context"
	"net/http"

	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
)

const traceParentHeader = "traceparent"

// ExtractTraceParent returns the canonical W3C traceparent for the active span.
func ExtractTraceParent(ctx context.Context) string {
	carrier := propagation.MapCarrier{}
	propagation.TraceContext{}.Inject(ctx, carrier)
	return carrier.Get(traceParentHeader)
}

func parseTraceParent(raw string) trace.SpanContext {
	ctx := propagation.TraceContext{}.Extract(context.Background(), propagation.MapCarrier{traceParentHeader: raw})
	return trace.SpanContextFromContext(ctx)
}

// ValidateTraceParent returns a canonical traceparent, or an empty string for invalid input.
func ValidateTraceParent(raw string) string {
	return ExtractTraceParent(ContextWithTraceParent(context.Background(), raw))
}

// ContextWithTraceParent attaches a valid remote parent while preserving other context values.
func ContextWithTraceParent(ctx context.Context, raw string) context.Context {
	sc := parseTraceParent(raw)
	if !sc.IsValid() {
		return ctx
	}
	return trace.ContextWithRemoteSpanContext(ctx, sc)
}

// LinkFromTraceParent returns a span link to a valid remote parent.
func LinkFromTraceParent(raw string) (trace.Link, bool) {
	sc := parseTraceParent(raw)
	return trace.Link{SpanContext: sc}, sc.IsValid()
}

// InjectTraceParentHeader propagates the span identity and trace flags over HTTP.
func InjectTraceParentHeader(ctx context.Context, header http.Header) {
	if parent := ExtractTraceParent(ctx); parent != "" {
		header.Set(traceParentHeader, parent)
	}
}
