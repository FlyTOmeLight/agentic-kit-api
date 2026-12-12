package service

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/FlyTOmeLight/server-go/app"
	"github.com/FlyTOmeLight/server-go/conf"
	"github.com/FlyTOmeLight/server-go/console"
	frameworkdb "github.com/FlyTOmeLight/server-go/db"
	"github.com/FlyTOmeLight/server-go/httpintegration"
	_ "github.com/FlyTOmeLight/server-go/metrics"
	"github.com/FlyTOmeLight/server-go/middleware"
	core "github.com/FlyTOmeLight/server-go/pkg"
	"github.com/FlyTOmeLight/server-go/swagger"

	_ "github.com/FlyTOmeLight/agentic-kit-api/doc/openapi"
	appmemory "github.com/FlyTOmeLight/agentic-kit-api/internal/app/memory"
	"github.com/FlyTOmeLight/agentic-kit-api/internal/client"
	"github.com/FlyTOmeLight/agentic-kit-api/internal/config"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/durable"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/telemetry"
)

const apiServiceName = "agentic-kit-api"

// Config describes the standalone application configuration.
type Config = config.Service

// artifactModule adapts the artifact client to the runtime lifecycle.
type artifactModule struct{ client client.ArtifactStore }

func (m *artifactModule) Initialize(context.Context) error { return nil }

func (m *artifactModule) Close(_ context.Context) error { return m.client.Close() }

type tenantModule struct{ client *client.Tenant }

func (m *tenantModule) Initialize(context.Context) error { return nil }

func (m *tenantModule) Close(context.Context) error { return m.client.Close() }

// Build owns standalone connections; combined applications inject their own
// shared connections through New instead.
func Build(ctx context.Context, runtime *app.Runtime, cfg *Config) error {
	if err := cfg.ValidateAPI(); err != nil {
		return err
	}
	if err := runtime.Initialize(ctx, telemetry.NewModule(cfg.Telemetry, apiServiceName)); err != nil {
		return err
	}
	tenant, err := client.NewTenant(cfg.Tenant.Endpoint, cfg.Tenant.ServiceAPIKey,
		time.Duration(cfg.Tenant.Timeout)*time.Millisecond)
	if err != nil {
		return err
	}
	if err = runtime.Initialize(ctx, &tenantModule{client: tenant}); err != nil {
		return err
	}
	authentication := Authentication{
		User: tenant.User(), TenantRead: tenant.CanReadTenant,
		ProjectRead: tenant.CanReadProject, ProjectWrite: tenant.CanWriteProject,
	}
	authentication.Propagation, err = tenant.Propagation(cfg.Tenant.AllowedPropagationServices)
	if err != nil {
		return err
	}
	authentication.Service, err = tenant.Service(cfg.Sandbox.AllowedServices)
	if err != nil {
		return err
	}
	authentication.Worker, err = tenant.Service(cfg.Worker.AllowedServices)
	if err != nil {
		return err
	}
	if len(cfg.Ops.AllowedServices) > 0 {
		authentication.Ops, err = tenant.Service(cfg.Ops.AllowedServices)
		if err != nil {
			return err
		}
	}
	if cfg.Callback.Enabled {
		authentication.Callback, err = tenant.Service(cfg.Callback.AllowedServices)
		if err != nil {
			return err
		}
	}
	runtime.Config.Subscribe(prepareHTTPConfig)
	database := &frameworkdb.Module{Config: &cfg.DB}
	redisConfig := cfg.Redis
	redisConfig.ContextTimeoutEnabled = true // Honor the relay's deadline during Redis socket I/O.
	cache := &notificationCache{config: &redisConfig}
	if err := runtime.Initialize(ctx, database, cache); err != nil {
		return err
	}
	store, err := durable.New(database.DB)
	if err != nil {
		return err
	}
	store.WithBrowserEnabled(cfg.Browser.Enabled)
	if err = store.InitSchema(ctx); err != nil {
		return err
	}
	artifact, err := client.NewArtifact(cfg.AgentArtifact.Endpoint, cfg.Tenant.ServiceAPIKey,
		time.Duration(cfg.AgentArtifact.Timeout)*time.Millisecond)
	if err != nil {
		return err
	}
	if err = runtime.Initialize(ctx, &artifactModule{client: artifact}); err != nil {
		artifact.Close()
		return err
	}
	archive, err := buildArchiver(cfg)
	if err != nil {
		return err
	}
	var archiver appmemory.Archiver
	if archive != nil {
		archiver = archive
	}
	api, err := NewWithSandbox(
		*cfg,
		runtime.Log,
		store,
		cache.client,
		artifact,
		archiver,
		database.DB,
		authentication,
	)
	if err != nil {
		if archive != nil {
			err = errors.Join(err, archive.Close())
		}
		return err
	}
	if archive != nil {
		api.ownedArchive = archive
	}
	runtime.Config.Subscribe(func(_, next *conf.Config, keys []string) (func(), error) {
		if !slices.Contains(keys, "httpserver") {
			return nil, nil
		}
		return func() { api.setQueueMetricsEnabled(next.HTTPServer.MetricsEnable) }, nil
	})
	swagger.DocPrefix = "Agentic"
	if err := runtime.AddService(api); err != nil {
		return errors.Join(err, api.closeArchive())
	}
	return nil
}

// buildArchiver constructs the Memory archive adapter when an artifact
// endpoint is configured. Without one the deployment keeps Memory writes
// local; recall and Off continue to work.
func buildArchiver(cfg *Config) (*client.MemoryArchive, error) {
	if cfg.Artifact.Endpoint == "" {
		return nil, nil
	}
	store, err := client.NewMemoryArchive(client.ArtifactConfig{
		Endpoint:        cfg.Artifact.Endpoint,
		StoreID:         cfg.Artifact.StoreID,
		TenantID:        cfg.Artifact.TenantID,
		BearerToken:     cfg.Artifact.BearerToken,
		Timeout:         time.Duration(cfg.Artifact.TimeoutSeconds) * time.Second,
		MaxPayloadBytes: cfg.Artifact.MaxPayloadBytes,
	})
	if err != nil {
		return nil, err
	}
	return store, nil
}

// SetupHTTP installs optional server-go HTTP features for the standalone API.
// Business routes enforce Forge authentication per route group, so global
// FakeAuth is never installed and authenticated static assets are rejected.
func SetupHTTP(engine *core.Engine, cfg *conf.Config) error {
	if engine == nil || cfg == nil {
		return errors.New("HTTP integrations require an engine and config")
	}
	switch cfg.HTTPServer.AuthType {
	case "":
	case conf.AuthTypeFake:
		if cfg.RunMode == conf.RunModeRelease {
			return errors.New("fake authentication is not allowed in release mode")
		}
	default:
		return fmt.Errorf("unsupported HTTP authentication mode: %q", cfg.HTTPServer.AuthType)
	}
	for _, asset := range cfg.HTTPServer.Assets {
		if asset.AuthEnable {
			return errors.New(
				"authenticated static assets are unsupported; route groups enforce Forge authentication",
			)
		}
	}
	var settings struct{ Telemetry telemetry.Config }
	if err := cfg.Unmarshal(&settings); err != nil {
		return err
	}
	serviceName := settings.Telemetry.ServiceName
	if serviceName == "" {
		serviceName = apiServiceName
	}
	engine.Use(
		middleware.Tracing(
			serviceName,
			middleware.WithSkipPaths("/ping", "/healthz", "/livez", "/readyz", "/metrics"),
		),
	)
	switch cfg.RunMode {
	case conf.RunModeDebug, conf.RunModeTest:
		// Attachment access can return a bearer URL or private file bytes.
		suffixFilters := append(slices.Clone(cfg.HTTPServer.Trace.SuffixFilters), "/attachments/access")
		engine.Use(
			middleware.Debug(cfg.HTTPServer.Trace.PrefixFilters, suffixFilters),
		)
	}
	if cfg.HTTPServer.AdminListen == "" {
		httpCfg := cfg.HTTPServer
		if httpCfg.SwaggerDocPrefix == "" {
			httpCfg.SwaggerDocPrefix = "Agentic"
		}
		httpintegration.InstallDiagnostics(engine, httpCfg)
	}
	engine.GET("/feature", middleware.Feature(cfg.Feature))
	middleware.Asset(cfg.HTTPServer.Assets, false, engine)
	if cfg.HTTPServer.ConsoleEnable {
		console.RegisterConsoleAPI(engine, cfg)
	}
	return nil
}

// Keep the public route contract when the framework rebuilds handlers on reload.
func prepareHTTPConfig(_, next *conf.Config, keys []string) (func(), error) {
	if slices.Contains(keys, "telemetry") {
		return nil, errors.New("Telemetry changes require a restart")
	}
	if next.HTTPServer.APIBasePath != "" {
		return nil, errors.New("HTTPServer.APIBasePath must remain empty for the public API")
	}
	return nil, nil
}
