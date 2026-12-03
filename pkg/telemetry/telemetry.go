package telemetry

import (
	"context"
	"errors"
	"math"
	"net"
	"net/url"
	"strconv"
	"strings"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.40.0"
)

// Config controls the process-wide tracing provider and optional OTLP/HTTP export.
type Config struct {
	Enabled      bool
	ServiceName  string
	OTLPEndpoint string
	Insecure     bool
	SampleRatio  *float64
}

func (cfg Config) Validate() error {
	if !cfg.Enabled {
		return nil
	}
	_, err := cfg.validatedExporterOptions()
	return err
}

func (cfg Config) validatedExporterOptions() ([]otlptracehttp.Option, error) {
	if cfg.SampleRatio != nil {
		ratio := *cfg.SampleRatio
		if math.IsNaN(ratio) || math.IsInf(ratio, 0) || ratio < 0 || ratio > 1 {
			return nil, errors.New("Telemetry.SampleRatio must be finite and in [0, 1]")
		}
	}
	endpoint := cfg.OTLPEndpoint
	if endpoint == "" {
		return nil, nil
	}
	invalidEndpoint := errors.New("Telemetry.OTLPEndpoint must be an HTTP(S) URL or host:port")
	if !strings.Contains(endpoint, "://") {
		host, port, err := net.SplitHostPort(endpoint)
		if err != nil || host == "" || port == "" || strings.ContainsAny(host, " /?#@\t\r\n") {
			return nil, invalidEndpoint
		}
		// WithEndpointURL sets the transport explicitly and avoids a signal-specific
		// environment setting overriding the configured security mode.
		scheme := "https"
		if cfg.Insecure {
			scheme = "http"
		}
		endpoint = (&url.URL{Scheme: scheme, Host: endpoint}).String()
	}
	u, err := url.Parse(endpoint)
	if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") ||
		u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || strings.HasSuffix(u.Host, ":") {
		return nil, invalidEndpoint
	}
	if strings.Contains(u.Hostname(), ":") && !strings.HasPrefix(u.Host, "[") {
		return nil, invalidEndpoint
	}
	if port := u.Port(); port != "" {
		if _, err := strconv.ParseUint(port, 10, 16); err != nil {
			return nil, invalidEndpoint
		}
	}
	if u.Scheme == "https" && cfg.Insecure {
		return nil, errors.New("Telemetry.Insecure conflicts with an HTTPS OTLP endpoint")
	}
	options := []otlptracehttp.Option{otlptracehttp.WithEndpointURL(endpoint)}
	if u.Path == "" || u.Path == "/" {
		options = append(options, otlptracehttp.WithEndpoint(u.Host), otlptracehttp.WithURLPath("/v1/traces"))
	}
	return options, nil
}

// Init installs an SDK provider when enabled and returns its shutdown function.
func Init(ctx context.Context, cfg Config, defaultServiceName string) (func(context.Context) error, error) {
	if !cfg.Enabled {
		return func(context.Context) error { return nil }, nil
	}
	exporterOptions, err := cfg.validatedExporterOptions()
	if err != nil {
		return nil, err
	}
	ratio := 1.0
	if cfg.SampleRatio != nil {
		ratio = *cfg.SampleRatio
	}
	serviceName := cfg.ServiceName
	if serviceName == "" {
		serviceName = defaultServiceName
	}
	options := []sdktrace.TracerProviderOption{
		sdktrace.WithSampler(sdktrace.ParentBased(sdktrace.TraceIDRatioBased(ratio))),
		sdktrace.WithResource(resource.NewSchemaless(semconv.ServiceName(serviceName))),
	}
	if len(exporterOptions) != 0 {
		exporter, err := otlptracehttp.New(ctx, exporterOptions...)
		if err != nil {
			return nil, err
		}
		options = append(options, sdktrace.WithBatcher(exporter))
	}
	provider := sdktrace.NewTracerProvider(options...)
	otel.SetTracerProvider(provider)
	// Public baggage must not flow into internal SDK requests.
	otel.SetTextMapPropagator(propagation.TraceContext{})
	return provider.Shutdown, nil
}

// Module owns tracing for a server-go runtime. Register it before other modules.
type Module struct {
	config      Config
	serviceName string
	shutdown    func(context.Context) error
}

func NewModule(cfg Config, defaultServiceName string) *Module {
	return &Module{config: cfg, serviceName: defaultServiceName}
}

func (m *Module) Initialize(ctx context.Context) error {
	var err error
	m.shutdown, err = Init(ctx, m.config, m.serviceName)
	return err
}

func (m *Module) Close(ctx context.Context) error {
	if m.shutdown == nil {
		return nil
	}
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
	}
	return m.shutdown(ctx)
}
