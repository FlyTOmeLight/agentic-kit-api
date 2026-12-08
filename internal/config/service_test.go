package config

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/FlyTOmeLight/server-go/conf"
	"github.com/FlyTOmeLight/server-go/host"
)

func clearEnv(t *testing.T, keys ...string) {
	t.Helper()
	for _, key := range keys {
		value, exists := os.LookupEnv(key)
		if err := os.Unsetenv(key); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if exists {
				_ = os.Setenv(key, value)
			} else {
				_ = os.Unsetenv(key)
			}
		})
	}
}

func writeConfig(t *testing.T, text string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(
		path,
		[]byte("AppName=\"agentic-kit-api\"\nAppCode=100\nRunMode=\"release\"\n"+text),
		0o600,
	); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestServiceFileAndEnv(t *testing.T) {
	clearEnv(t, "DATABASE_URL", "LISTEN_ADDR", "REDIS_ADDR")
	path := writeConfig(t, `[DB]
Driver = "PostgreSQL"
DSN = "${env:DATABASE_URL:postgres://file:password@localhost/db}"
[HTTPServer]
ReadTimeout = 10000
WriteTimeout = 60000
Listen = "${env:LISTEN_ADDR:127.0.0.1:9000}"
[Redis]
Addrs = ["localhost:6379"]
DB = 0
[AgentArtifact]
Endpoint = "http://127.0.0.1:18080"
[Tenant]
Endpoint = "https://tenant.example.test"
ServiceAPIKey = "test-service-key-at-least-32-characters"
`)
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.HTTPServer.Listen != "127.0.0.1:9000" {
		t.Fatalf("file settings not loaded")
	}
	if err := cfg.ValidateAPI(); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DATABASE_URL", "postgres://env:password@localhost/db")
	t.Setenv("LISTEN_ADDR", "127.0.0.1:9100")
	cfg, err = Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.DB.DSN != os.Getenv("DATABASE_URL") || cfg.HTTPServer.Listen != "127.0.0.1:9100" {
		t.Fatal("environment did not override file")
	}
}

func TestShippedConfigLoadsCheckpointPVC(t *testing.T) {
	t.Setenv("SANDBOX_CHECKPOINT_STORE_PVC", "checkpoint-store")
	t.Setenv("SANDBOX_WORKSPACE_ACCESS_MODE", "ReadWriteMany")
	cfg, err := Load(filepath.Join("..", "..", "conf", "server", "config.toml"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Sandbox.CheckpointStorePVC != "checkpoint-store" {
		t.Fatalf("checkpoint PVC = %q", cfg.Sandbox.CheckpointStorePVC)
	}
	if cfg.Sandbox.WorkspaceAccessMode != "ReadWriteMany" {
		t.Fatalf("workspace access mode = %q", cfg.Sandbox.WorkspaceAccessMode)
	}
}

func TestAttachmentAccessConfiguration(t *testing.T) {
	path := filepath.Join("..", "..", "conf", "server", "config.toml")
	t.Setenv("WORKER_ALLOWED_SERVICES", "")
	t.Setenv("ATTACHMENTS_ARTIFACT_DIRECT_ENABLED", "bad bool")
	t.Setenv("ATTACHMENTS_PRESIGN_TTL_SECONDS", "bad int")
	t.Setenv("ATTACHMENTS_PRESIGNED_PUBLIC_ORIGINS", "")
	t.Setenv("TENANT_ENDPOINT", "https://tenant.example.test")
	t.Setenv("TENANT_SERVICE_API_KEY", "test-service-key-at-least-32-characters")
	cfg, err := Load(path)
	if err != nil || cfg.ValidateAPI() != nil {
		t.Fatalf("disabled config with unused env values: load=%v, validate=%v", err, cfg.ValidateAPI())
	}
	got, err := cfg.ResolveAttachments()
	if err != nil || got.ArtifactDirectEnabled || got.PresignTTLSeconds != 0 ||
		len(got.PresignedPublicOrigins) != 0 {
		t.Fatalf("disabled attachments = %+v, %v", got, err)
	}
	t.Setenv("ATTACHMENTS_ARTIFACT_DIRECT_ENABLED", "true")
	cfg, err = Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if err = cfg.ValidateAPI(); err == nil || !strings.Contains(err.Error(), "Worker.AllowedServices") {
		t.Fatalf("expected worker allowlist error, got %v", err)
	}
	t.Setenv("WORKER_ALLOWED_SERVICES", "worker")
	t.Setenv("ATTACHMENTS_PRESIGN_TTL_SECONDS", "30")
	t.Setenv("ATTACHMENTS_PRESIGNED_PUBLIC_ORIGINS", "https://cdn.example.test,https://media.example.test:4430")
	cfg, err = Load(path)
	if err != nil {
		t.Fatal(err)
	}
	got, err = cfg.ResolveAttachments()
	if err != nil || !got.ArtifactDirectEnabled || got.PresignTTLSeconds != 30 ||
		len(got.PresignedPublicOrigins) != 2 {
		t.Fatalf("enabled attachments = %+v, %v", got, err)
	}
	for _, tc := range []struct {
		name    string
		origins []string
		ttl     int
	}{
		{name: "empty", origins: []string{""}},
		{name: "duplicate", origins: []string{"https://example.test", "https://EXAMPLE.test:443"}},
		{name: "private", origins: []string{"https://127.0.0.1"}},
		{name: "http", origins: []string{"http://example.test"}},
		{name: "path", origins: []string{"https://example.test/"}},
		{name: "userinfo", origins: []string{"https://user@example.test"}},
		{name: "query", origins: []string{"https://example.test?"}},
		{name: "fragment", origins: []string{"https://example.test#"}},
		{name: "bad port", origins: []string{"https://example.test:65536"}},
		{name: "ttl low", ttl: 29},
		{name: "ttl high", ttl: 301},
	} {
		t.Run(tc.name, func(t *testing.T) {
			candidate := cfg
			candidate.Attachments = AttachmentsConfig{
				ArtifactDirectEnabled:  true,
				PresignedPublicOrigins: tc.origins,
				PresignTTLSeconds:      tc.ttl,
			}
			if err := candidate.ValidateAPI(); err == nil {
				t.Fatal("invalid attachment configuration accepted")
			}
		})
	}
}

func TestOpsAllowlist(t *testing.T) {
	t.Setenv("TENANT_ENDPOINT", "https://tenant.example.test")
	t.Setenv("TENANT_SERVICE_API_KEY", "test-service-key-at-least-32-characters")
	cfg, err := Load(filepath.Join("..", "..", "conf", "server", "config.toml"))
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Ops.AllowedServices) != 0 {
		t.Fatalf("shipped Ops allowlist = %v, want empty", cfg.Ops.AllowedServices)
	}
	for _, tc := range []struct {
		name                     string
		ops, worker, propagation []string
		wantErr                  string
	}{
		{name: "disabled"},
		{name: "dedicated", ops: []string{"ops"}, worker: []string{"worker"}, propagation: []string{"app"}},
		{name: "empty service", ops: []string{""}, wantErr: "nonempty trimmed names"},
		{name: "untrimmed service", ops: []string{" ops"}, wantErr: "nonempty trimmed names"},
		{name: "worker overlap", ops: []string{"ops"}, worker: []string{"ops"}, wantErr: "must not overlap"},
		{name: "propagation overlap", ops: []string{"ops"}, propagation: []string{"ops"}, wantErr: "must not overlap"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := cfg
			cfg.Ops.AllowedServices = tc.ops
			cfg.Worker.AllowedServices = tc.worker
			cfg.Tenant.AllowedPropagationServices = tc.propagation
			err := cfg.ValidateAPI()
			if tc.wantErr == "" && err != nil ||
				tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
				t.Fatalf("ValidateAPI() = %v, want %q", err, tc.wantErr)
			}
		})
	}
}

func TestShippedConfigTelemetry(t *testing.T) {
	clearEnv(t, "TELEMETRY_ENABLED", "TELEMETRY_SERVICE_NAME", "TELEMETRY_OTLP_ENDPOINT",
		"TELEMETRY_OTLP_INSECURE", "TELEMETRY_SAMPLE_RATIO", "METRICS_ENABLE", "ADMIN_LISTEN_ADDR")
	path := filepath.Join("..", "..", "conf", "server", "config.toml")
	cfg, err := Load(path)
	if err != nil || cfg.Telemetry.Enabled || cfg.HTTPServer.MetricsEnable ||
		cfg.Telemetry.SampleRatio == nil || *cfg.Telemetry.SampleRatio != 1 {
		t.Fatalf("observability defaults: %+v %v", cfg.Telemetry, err)
	}
	t.Setenv("TELEMETRY_ENABLED", "true")
	t.Setenv("TELEMETRY_SERVICE_NAME", "api-test")
	t.Setenv("TELEMETRY_OTLP_ENDPOINT", "http://collector:4318")
	t.Setenv("TELEMETRY_OTLP_INSECURE", "true")
	t.Setenv("TELEMETRY_SAMPLE_RATIO", "0")
	t.Setenv("METRICS_ENABLE", "true")
	t.Setenv("ADMIN_LISTEN_ADDR", "127.0.0.1:9090")
	t.Setenv("TENANT_ENDPOINT", "https://tenant.example.test")
	t.Setenv("TENANT_SERVICE_API_KEY", "test-service-key-at-least-32-characters")
	cfg, err = Load(path)
	if err != nil || !cfg.Telemetry.Enabled || cfg.Telemetry.ServiceName != "api-test" ||
		cfg.Telemetry.OTLPEndpoint != "http://collector:4318" || !cfg.Telemetry.Insecure ||
		cfg.Telemetry.SampleRatio == nil || *cfg.Telemetry.SampleRatio != 0 || !cfg.HTTPServer.MetricsEnable ||
		cfg.HTTPServer.AdminListen != "127.0.0.1:9090" {
		t.Fatalf("observability overrides: %+v, %v", cfg.Telemetry, err)
	}
	if err := cfg.ValidateAPI(); err != nil {
		t.Fatal(err)
	}
	cfg.Telemetry.OTLPEndpoint = "https://collector:4318"
	if err := cfg.ValidateAPI(); err == nil {
		t.Fatal("accepted insecure HTTPS exporter")
	}
	t.Setenv("TELEMETRY_ENABLED", "false")
	t.Setenv("TELEMETRY_OTLP_ENDPOINT", "https://collector:4318")
	t.Setenv("OTEL_TRACES_SAMPLER_ARG", "always_on")
	cfg, err = Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Telemetry.Enabled || !cfg.Telemetry.Insecure || cfg.Telemetry.OTLPEndpoint != "https://collector:4318" {
		t.Fatalf("did not decode the disabled configuration: %+v", cfg.Telemetry)
	}
	if err := cfg.ValidateAPI(); err != nil {
		t.Fatalf("disabled tracing blocked API validation: %v", err)
	}
}

func TestSandboxCheckpointStorageConfig(t *testing.T) {
	clearEnv(t,
		"SANDBOX_K8S_CONTEXT",
		"SANDBOX_GUARD_IMAGE",
		"SANDBOX_CHECKPOINT_IMAGE",
		"SANDBOX_CHECKPOINT_STORE_PVC",
		"SANDBOX_WORKSPACE_STORAGE_CLASS",
	)
	t.Setenv("SANDBOX_K8S_CONTEXT", "orbstack")
	t.Setenv("SANDBOX_GUARD_IMAGE", "agentic-guard-execd:saveblocked")
	t.Setenv("SANDBOX_CHECKPOINT_IMAGE", "agentic-sandbox-saver:v1")
	t.Setenv("SANDBOX_CHECKPOINT_STORE_PVC", "checkpoint-store")
	t.Setenv("SANDBOX_WORKSPACE_STORAGE_CLASS", "juicefs-csi")

	path := writeConfig(t, `
[DB]
Driver='PostgreSQL'
DSN = "postgres://file:password@localhost/db"
[HTTPServer]
Listen = "127.0.0.1:9000"
WriteTimeout = 60000
[Redis]
Addrs = ["localhost:6379"]
[AgentArtifact]
Endpoint = "http://127.0.0.1:18080"
[Tenant]
Endpoint = "https://tenant.example.test"
ServiceAPIKey = "test-service-key-at-least-32-characters"
[Sandbox]
AllowedServices = []
K8sContext = "${env:SANDBOX_K8S_CONTEXT:}"
K8sNamespace = "sandbox-center"
GuardImage = "${env:SANDBOX_GUARD_IMAGE:}"
CheckpointImage = "${env:SANDBOX_CHECKPOINT_IMAGE:}"
CheckpointStorePVC = "${env:SANDBOX_CHECKPOINT_STORE_PVC:}"
WorkspaceStorageClass = "${env:SANDBOX_WORKSPACE_STORAGE_CLASS:}"
`)
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.ValidateAPI(); err != nil {
		t.Fatal(err)
	}
	if cfg.Sandbox.WorkspaceStorageClass != "juicefs-csi" {
		t.Fatalf("workspace storage class not loaded: %+v", cfg.Sandbox)
	}
}

func TestServiceConfigFailures(t *testing.T) {
	for _, tc := range []struct{ name, content string }{
		{name: "malformed", content: "[database"},
		{name: "missing database", content: "[HTTPServer]\nListen='localhost:8000'"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clearEnv(t, "DATABASE_URL", "LISTEN_ADDR", "REDIS_ADDR")
			if _, err := Load(writeConfig(t, tc.content)); err == nil {
				t.Fatal("expected configuration error")
			}
		})
	}
}

func TestDatabaseConfigurationWithoutAPISettings(t *testing.T) {
	clearEnv(t, "DATABASE_URL", "LISTEN_ADDR", "REDIS_ADDR")
	t.Setenv("DATABASE_URL", "postgres://localhost/db")
	t.Setenv(
		"SERVER_CONFIG_PATH",
		writeConfig(
			t,
			"[DB]\nDriver='PostgreSQL'\nDSN=\"${env:DATABASE_URL}\"\n[HTTPServer]\nListen=\"127.0.0.1:8080\"\nWriteTimeout=60000",
		),
	)
	cfg, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.HTTPServer.Listen != "127.0.0.1:8080" {
		t.Fatal("missing default")
	}
	if cfg.ValidateAPI() == nil {
		t.Fatal("API settings should be required only for API")
	}
	if _, err := Load(filepath.Join(t.TempDir(), "missing.toml")); err == nil {
		t.Fatal("explicit missing file accepted")
	}
}

func TestFrameworkSnapshot(t *testing.T) {
	clearEnv(
		t,
		"SERVER_CONFIG_PATH",
		"GIN_MODE",
		"DATABASE_URL",
		"LISTEN_ADDR",
		"REDIS_ADDR",
	)
	t.Setenv("LISTEN_ADDR", "127.0.0.1:9100")
	t.Setenv("DATABASE_URL", "postgres://localhost/db")
	path := writeConfig(t, `[HTTPServer]
ReadTimeout = 10000
WriteTimeout = 60000
Listen = "${env:LISTEN_ADDR:127.0.0.1:9000}"
[DB]
Driver = "PostgreSQL"
DSN = "${env:DATABASE_URL}"
[Redis]
Addrs = ["${env:TEST_CONFIG_REDIS_ADDR}"]
DB = 0
[AgentArtifact]
Endpoint = "${env:AGENT_ARTIFACT_ENDPOINT:http://127.0.0.1:18080}"
Timeout = 5000
[Tenant]
Endpoint = "https://tenant.example.test"
ServiceAPIKey = "test-service-key-at-least-32-characters"
`)
	t.Setenv("TEST_CONFIG_REDIS_ADDR", "localhost:6379")
	t.Setenv("SERVER_CONFIG_PATH", path)
	cfg, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	manager, err := conf.NewManager("")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = manager.Close(context.Background()) })
	snapshot := manager.Snapshot()
	var decoded Service
	if err := snapshot.Unmarshal(&decoded); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(cfg, decoded) {
		t.Fatalf("application and framework configurations differ")
	}
	if snapshot.HTTPServer.Listen != "127.0.0.1:9100" || snapshot.AppName != "agentic-kit-api" ||
		len(cfg.Redis.Addrs) != 1 || cfg.Redis.Addrs[0] != "localhost:6379" {
		t.Fatal("effective configuration was not preserved")
	}
	if err := cfg.ValidateAPI(); err != nil {
		t.Fatal(err)
	}
	server := host.NewHTTPServer(snapshot)
	if server.WriteTimeout != 60*time.Second || server.ReadTimeout != 10*time.Second ||
		server.ReadHeaderTimeout != 5*time.Second {
		t.Fatalf(
			"unexpected HTTP timeouts: read=%v readHeader=%v write=%v",
			server.ReadTimeout,
			server.ReadHeaderTimeout,
			server.WriteTimeout,
		)
	}
	for _, change := range []func(*Service){
		func(c *Service) { c.HTTPServer.APIBasePath = "/prefix" },
		func(c *Service) { c.HTTPServer.WriteTimeout = -1 },
		func(c *Service) { c.Sandbox.CheckpointImage = "saver:v1" },
		func(c *Service) {
			c.Sandbox = SandboxConfig{K8sContext: "local", CheckpointStoreHostPath: "/checkpoints"}
		},
		func(c *Service) {
			c.Sandbox = SandboxConfig{K8sContext: "local", CheckpointImage: "saver:v1", CheckpointStoreHostPath: "relative"}
		},
		func(c *Service) { c.Callback.AllowedSources = []string{"approval"} },
		func(c *Service) { c.Callback = CallbackConfig{SigningSecret: "test", AllowedSources: []string{""}} },
		func(c *Service) {
			c.Callback = CallbackConfig{SigningSecret: "test", AllowedSources: []string{" approval "}}
		},
		func(c *Service) { c.AgentArtifact.Endpoint = "127.0.0.1:18080" },
		func(c *Service) { c.AgentArtifact.Endpoint = "ftp://127.0.0.1" },
		func(c *Service) { c.AgentArtifact.Endpoint = "http://user:pass@127.0.0.1" },
		func(c *Service) { c.AgentArtifact.Endpoint = "http://127.0.0.1/?q=1" },
		func(c *Service) { c.AgentArtifact.Endpoint = "http://127.0.0.1/#fragment" },
		func(c *Service) { c.AgentArtifact.Timeout = -1 },
		func(c *Service) { c.Tenant = TenantConfig{} },
		func(c *Service) { c.Tenant.Endpoint = "http://tenant.example.test" },
		func(c *Service) { c.Tenant.Endpoint = "https://user:pass@tenant.example.test" },
		func(c *Service) { c.Tenant.Endpoint = "https://tenant.example.test/?q=1" },
		func(c *Service) { c.Tenant.Endpoint = "https://tenant.example.test/#fragment" },
		func(c *Service) { c.Tenant.ServiceAPIKey = "short" },
		func(c *Service) { c.Tenant.ServiceAPIKey += "\n" },
		func(c *Service) { c.Tenant.Timeout = -1 },
		func(c *Service) { c.Tenant.AllowedPropagationServices = []string{" "} },
		func(c *Service) { c.Sandbox.AllowedServices = []string{""} },
		func(c *Service) { c.Callback.AllowedServices = []string{" service "} },
		func(c *Service) { c.Callback.Enabled = true },
		func(c *Service) {
			c.Callback = CallbackConfig{Enabled: true, SigningSecret: "test", AllowedSources: []string{"approval"}}
		},
		func(c *Service) {
			c.Callback = CallbackConfig{Enabled: true, SigningSecret: "test", AllowedServices: []string{"approval"}}
		},
		func(c *Service) {
			c.Callback = CallbackConfig{Enabled: true, AllowedSources: []string{"approval"}, AllowedServices: []string{"approval"}}
		},
	} {
		bad := cfg
		change(&bad)
		if bad.ValidateAPI() == nil {
			t.Fatal("configuration breaking the HTTP contract accepted")
		}
	}
	cfg.Sandbox = SandboxConfig{
		K8sContext:              "local",
		CheckpointImage:         "saver:v1",
		CheckpointStoreHostPath: "/checkpoints",
	}
	pvcCfg := cfg
	pvcCfg.Sandbox.CheckpointStoreHostPath = ""
	pvcCfg.Sandbox.CheckpointStorePVC = "checkpoint-store"
	if err := pvcCfg.ValidateAPI(); err != nil {
		t.Fatal(err)
	}
	bothCfg := cfg
	bothCfg.Sandbox.CheckpointStorePVC = "checkpoint-store"
	if err := bothCfg.ValidateAPI(); err == nil {
		t.Fatal("checkpoint host path and PVC are mutually exclusive")
	}
	cfg.Callback = CallbackConfig{
		Enabled:         true,
		SigningSecret:   "test",
		AllowedSources:  []string{"approval"},
		AllowedServices: []string{"approval"},
	}
	cfg.Tenant.Endpoint = "http://127.0.0.1:8080"
	if err := cfg.ValidateAPI(); err != nil {
		t.Fatal(err)
	}
}

func TestArtifactConfigurationValidation(t *testing.T) {
	cfg, err := Load(writeConfig(t, `[DB]
Driver = "PostgreSQL"
DSN = "postgres://localhost/db"
[HTTPServer]
Listen = "127.0.0.1:8080"
WriteTimeout = 60000
[Redis]
Addrs = ["localhost:6379"]
[AgentArtifact]
Endpoint = "http://127.0.0.1:18080"
[Tenant]
Endpoint = "https://tenant.example.test"
ServiceAPIKey = "test-service-key-at-least-32-characters"
`))
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name    string
		change  func(*Artifact)
		wantErr string
	}{
		{name: "https"},
		{name: "http", change: func(artifact *Artifact) { artifact.Endpoint = "http://localhost:8081" }},
		{name: "local empty", change: func(artifact *Artifact) { *artifact = Artifact{} }},
		{name: "local ignores archive settings", change: func(artifact *Artifact) {
			*artifact = Artifact{TimeoutSeconds: -1, MaxPayloadBytes: -1}
		}},
		{name: "relative URL", change: func(artifact *Artifact) { artifact.Endpoint = "/artifact" }, wantErr: "Artifact.Endpoint"},
		{name: "scheme relative URL", change: func(artifact *Artifact) { artifact.Endpoint = "//localhost" }, wantErr: "Artifact.Endpoint"},
		{name: "unsupported scheme", change: func(artifact *Artifact) { artifact.Endpoint = "ftp://localhost" }, wantErr: "Artifact.Endpoint"},
		{name: "missing host", change: func(artifact *Artifact) { artifact.Endpoint = "https:///artifact" }, wantErr: "Artifact.Endpoint"},
		{name: "empty hostname", change: func(artifact *Artifact) { artifact.Endpoint = "http://:8081" }, wantErr: "Artifact.Endpoint"},
		{name: "opaque URL", change: func(artifact *Artifact) { artifact.Endpoint = "http:artifact" }, wantErr: "Artifact.Endpoint"},
		{name: "malformed URL", change: func(artifact *Artifact) { artifact.Endpoint = "https://%zz" }, wantErr: "Artifact.Endpoint"},
		{name: "blank URL", change: func(artifact *Artifact) { artifact.Endpoint = " " }, wantErr: "Artifact.Endpoint"},
		{name: "missing store", change: func(artifact *Artifact) { artifact.StoreID = "" }, wantErr: "Artifact.StoreID"},
		{name: "blank store", change: func(artifact *Artifact) { artifact.StoreID = " \t" }, wantErr: "Artifact.StoreID"},
		{name: "missing tenant", change: func(artifact *Artifact) { artifact.TenantID = "" }, wantErr: "Artifact.TenantID"},
		{name: "blank tenant", change: func(artifact *Artifact) { artifact.TenantID = " \t" }, wantErr: "Artifact.TenantID"},
		{name: "missing bearer token", change: func(artifact *Artifact) { artifact.BearerToken = "" }, wantErr: "Artifact.BearerToken"},
		{name: "blank bearer token", change: func(artifact *Artifact) { artifact.BearerToken = " \t" }, wantErr: "Artifact.BearerToken"},
		{name: "zero timeout", change: func(artifact *Artifact) { artifact.TimeoutSeconds = 0 }, wantErr: "Artifact.TimeoutSeconds"},
		{name: "negative timeout", change: func(artifact *Artifact) { artifact.TimeoutSeconds = -1 }, wantErr: "Artifact.TimeoutSeconds"},
		{name: "excessive timeout", change: func(artifact *Artifact) { artifact.TimeoutSeconds = 61 }, wantErr: "Artifact.TimeoutSeconds"},
		{name: "minimum timeout", change: func(artifact *Artifact) { artifact.TimeoutSeconds = 1 }},
		{name: "maximum timeout", change: func(artifact *Artifact) { artifact.TimeoutSeconds = 60 }},
		{name: "zero payload", change: func(artifact *Artifact) { artifact.MaxPayloadBytes = 0 }, wantErr: "Artifact.MaxPayloadBytes"},
		{name: "negative payload", change: func(artifact *Artifact) { artifact.MaxPayloadBytes = -1 }, wantErr: "Artifact.MaxPayloadBytes"},
		{name: "excessive payload", change: func(artifact *Artifact) { artifact.MaxPayloadBytes = 262145 }, wantErr: "Artifact.MaxPayloadBytes"},
		{name: "minimum payload", change: func(artifact *Artifact) { artifact.MaxPayloadBytes = 1 }},
	} {
		t.Run(test.name, func(t *testing.T) {
			candidate := cfg
			candidate.Artifact = Artifact{
				Endpoint:        "https://artifact.example.com/api",
				StoreID:         "artifact",
				TenantID:        "tenant-owner",
				BearerToken:     "service-token",
				TimeoutSeconds:  30,
				MaxPayloadBytes: 262144,
			}
			if test.change != nil {
				test.change(&candidate.Artifact)
			}
			err := candidate.ValidateAPI()
			if test.wantErr == "" {
				if err != nil {
					t.Fatal(err)
				}
			} else if err == nil || !strings.Contains(err.Error(), test.wantErr) {
				t.Fatalf("ValidateAPI() = %v, want %s error", err, test.wantErr)
			}
		})
	}
}

func TestArtifactConfigurationDefaultsAndEnv(t *testing.T) {
	clearEnv(t, "ARTIFACT_ENDPOINT", "ARTIFACT_STORE_ID", "ARTIFACT_TENANT_ID",
		"ARTIFACT_BEARER_TOKEN", "ARTIFACT_TIMEOUT_SECONDS", "ARTIFACT_MAX_PAYLOAD_BYTES")
	path := filepath.Join("..", "..", "conf", "server", "config.toml")
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	want := Artifact{StoreID: "artifact", TimeoutSeconds: 30, MaxPayloadBytes: 262144}
	if cfg.Artifact != want {
		t.Fatalf("default Artifact = %+v, want %+v", cfg.Artifact, want)
	}
	t.Setenv("ARTIFACT_ENDPOINT", "https://artifact.example.com")
	t.Setenv("ARTIFACT_STORE_ID", "archive-store")
	t.Setenv("ARTIFACT_TENANT_ID", "owner-tenant")
	t.Setenv("ARTIFACT_BEARER_TOKEN", "service-token")
	t.Setenv("ARTIFACT_TIMEOUT_SECONDS", "45")
	t.Setenv("ARTIFACT_MAX_PAYLOAD_BYTES", "65536")
	cfg, err = Load(path)
	if err != nil {
		t.Fatal(err)
	}
	want = Artifact{
		Endpoint:        "https://artifact.example.com",
		StoreID:         "archive-store",
		TenantID:        "owner-tenant",
		BearerToken:     "service-token",
		TimeoutSeconds:  45,
		MaxPayloadBytes: 65536,
	}
	if cfg.Artifact != want {
		t.Fatalf("environment Artifact = %+v, want %+v", cfg.Artifact, want)
	}
}

func TestBrowserConfigDefaultsAndValidation(t *testing.T) {
	cfg, err := Load(writeConfig(t, "[DB]\nDriver = \"PostgreSQL\"\nDSN = \"postgres://localhost/test\"\n"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Browser.Enabled || cfg.Sandbox.BrowserCPULimit != "" || cfg.Sandbox.BrowserMemoryLimit != "" ||
		cfg.Sandbox.BrowserTmpSizeLimit != "" {
		t.Fatalf("unexpected browser defaults: %+v %+v", cfg.Browser, cfg.Sandbox)
	}
	cfg.Browser.Enabled, cfg.Sandbox.K8sContext = true, "kubernetes"
	if err := cfg.ValidateBrowser(); err == nil || !strings.Contains(err.Error(), "BrowserImage") {
		t.Fatalf("missing browser image: %v", err)
	}
	cfg.Sandbox.BrowserImage = "registry.test/browser:v1"
	cfg.Sandbox.BrowserExternalProxyURL = "socks://proxy.test"
	if err := cfg.ValidateBrowser(); err == nil {
		t.Fatal("invalid external proxy accepted")
	}
	cfg.Sandbox.BrowserExternalProxyURL = "https://proxy.test:8443"
	if err := cfg.ValidateBrowser(); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name, url, secret, key string
		valid                  bool
	}{
		{name: "userinfo", url: "https://user:test-password@proxy.test:8443"},
		{name: "key without Secret", url: "https://proxy.test:8443", key: "credentials"},
		{name: "Secret without URL", secret: "browser-proxy"},
		{name: "Secret with default key", url: "https://proxy.test:8443", secret: "browser-proxy", valid: true},
		{name: "Secret with explicit key", url: "https://proxy.test:8443", secret: "browser-proxy", key: "credentials", valid: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			cfg.Sandbox.BrowserExternalProxyURL = test.url
			cfg.Sandbox.BrowserExternalProxySecretName = test.secret
			cfg.Sandbox.BrowserExternalProxySecretKey = test.key
			err := cfg.ValidateBrowser()
			if (err == nil) != test.valid ||
				(err != nil && strings.Contains(err.Error(), "test-password")) {
				t.Fatalf("ValidateBrowser: %v", err)
			}
		})
	}
}
