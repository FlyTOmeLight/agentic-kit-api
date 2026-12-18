package config

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/FlyTOmeLight/server-go/conf"
	"github.com/FlyTOmeLight/server-go/db"
	frameworkredis "github.com/FlyTOmeLight/server-go/redis"
	"github.com/jackc/pgx/v5"

	"github.com/FlyTOmeLight/agentic-kit-api/internal/browserproxy"
	"github.com/FlyTOmeLight/agentic-kit-api/internal/mediaurl"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/contextbuilder"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/execution"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/telemetry"
)

type Service struct {
	AppName       string
	AppCode       int
	RunMode       string
	HTTPServer    conf.HTTPServerConfig
	DB            db.Config
	Redis         frameworkredis.Config
	Sandbox       SandboxConfig
	Browser       BrowserConfig
	Worker        WorkerConfig
	Attachments   AttachmentsConfig
	Ops           OpsConfig
	Callback      CallbackConfig
	Artifact      Artifact
	AgentArtifact ArtifactConfig
	Tenant        TenantConfig
	Context       ContextConfig
	Pricing       execution.PricingCatalog
	Telemetry     telemetry.Config
}

// Artifact configures the Memory archive adapter. An empty Endpoint disables
// remote archiving; memory writes then stay local without version references.
type Artifact struct {
	Endpoint        string
	StoreID         string
	TenantID        string
	BearerToken     string
	TimeoutSeconds  int
	MaxPayloadBytes int64
}

type TenantConfig struct {
	Endpoint                   string
	ServiceAPIKey              string
	Timeout                    int
	AllowedPropagationServices []string
}

// ArtifactConfig locates the artifact-go service that stores published Agent
// configuration. Timeout is in milliseconds; zero keeps the SDK default.
type ArtifactConfig struct {
	Endpoint string
	Timeout  int
}

// CallbackConfig wires service authentication and the external-callback HMAC gate.
type CallbackConfig struct {
	Enabled         bool
	SigningSecret   string
	AllowedSources  []string
	AllowedServices []string
}

// WorkerConfig wires service authentication for trusted worker control-plane callbacks
// (such as on-demand read of frozen skill files). Empty disables those routes.
type WorkerConfig struct {
	AllowedServices []string
}

// ContextConfig selects the policy frozen for new root runs.
type ContextConfig struct {
	PolicyVersion string
}

// ResolveContextPolicyVersion keeps existing deployments on v4 until explicitly enabled.
func (cfg Service) ResolveContextPolicyVersion() (string, error) {
	switch version := cfg.Context.PolicyVersion; version {
	case "", contextbuilder.PolicyVersionV4:
		return contextbuilder.PolicyVersionV4, nil
	case contextbuilder.PolicyVersionV5:
		return version, nil
	default:
		return "", errors.New("Context.PolicyVersion must be empty, context-v4 or context-v5")
	}
}

type AttachmentsConfig struct {
	ArtifactDirectEnabled  bool
	PresignedPublicOrigins []string
	PresignTTLSeconds      int

	// Decode environment placeholders as strings so unused settings cannot
	// make the framework fail to load the disabled feature.
	ArtifactDirectEnabledEnv string

	PresignedPublicOriginsEnv string
	PresignTTLSecondsEnv      string
}

// ResolveAttachments applies environment overrides and validates attachment access settings.
func (cfg Service) ResolveAttachments() (AttachmentsConfig, error) {
	attachments := cfg.Attachments
	if attachments.ArtifactDirectEnabledEnv != "" {
		enabled, err := strconv.ParseBool(attachments.ArtifactDirectEnabledEnv)
		if err != nil && attachments.ArtifactDirectEnabled {
			return AttachmentsConfig{}, errors.New("Attachments.ArtifactDirectEnabled must be a boolean")
		}
		attachments.ArtifactDirectEnabled = enabled
	}
	if attachments.ArtifactDirectEnabled {
		if len(cfg.Worker.AllowedServices) == 0 {
			return AttachmentsConfig{}, errors.New(
				"Attachments.ArtifactDirectEnabled requires Worker.AllowedServices",
			)
		}
		if attachments.PresignTTLSecondsEnv != "" {
			ttl, err := strconv.Atoi(attachments.PresignTTLSecondsEnv)
			if err != nil {
				return AttachmentsConfig{}, errors.New(
					"Attachments.PresignTTLSeconds must be an integer",
				)
			}
			attachments.PresignTTLSeconds = ttl
		}
		if attachments.PresignedPublicOriginsEnv != "" {
			attachments.PresignedPublicOrigins = strings.Split(attachments.PresignedPublicOriginsEnv, ",")
		}
	}
	if ttl := attachments.PresignTTLSeconds; ttl != 0 && (ttl < 30 || ttl > 300) {
		return AttachmentsConfig{}, errors.New(
			"Attachments.PresignTTLSeconds must be zero or between 30 and 300",
		)
	}
	origins := make(map[string]bool, len(attachments.PresignedPublicOrigins))
	for _, origin := range attachments.PresignedPublicOrigins {
		u, err := url.Parse(origin)
		if err != nil || origin != "https://"+u.Host || u.User != nil || !mediaurl.IsPublicHTTPS(u) ||
			strings.HasSuffix(u.Host, ":") {
			return AttachmentsConfig{}, errors.New(
				"Attachments.PresignedPublicOrigins requires public HTTPS origins without path, query or fragment",
			)
		}
		if port := u.Port(); port != "" {
			number, err := strconv.Atoi(port)
			if err != nil || number < 1 || number > 65535 {
				return AttachmentsConfig{}, errors.New(
					"Attachments.PresignedPublicOrigins contains an invalid port",
				)
			}
		}
		key := AttachmentPublicOrigin(u)
		if origins[key] {
			return AttachmentsConfig{}, errors.New(
				"Attachments.PresignedPublicOrigins contains a duplicate origin",
			)
		}
		origins[key] = true
	}
	return attachments, nil
}

// AttachmentPublicOrigin is the canonical origin used for the presign allowlist.
func AttachmentPublicOrigin(u *url.URL) string {
	return "https://" + strings.TrimSuffix(strings.ToLower(u.Host), ":443")
}

// OpsConfig enables read-only cross-tenant inspection for dedicated services.
type OpsConfig struct {
	AllowedServices []string
}

// SandboxConfig wires the phase-2 sandbox control plane. An empty
// K8sContext disables the runtime provider: metadata routes stay available
// and provisioning reports NotReady.
type SandboxConfig struct {
	BrowserImage                   string
	BrowserCPULimit                string
	BrowserMemoryLimit             string
	BrowserTmpSizeLimit            string
	BrowserExternalProxyURL        string
	BrowserExternalProxySecretName string
	BrowserExternalProxySecretKey  string
	AllowedServices                []string
	K8sContext                     string
	K8sNamespace                   string
	GuardImage                     string
	RuntimeClassName               string
	CheckpointImage                string
	CheckpointStoreHostPath        string
	CheckpointStorePVC             string
	WorkspaceStorageClass          string
	WorkspaceAccessMode            string
	NetworkPolicy                  SandboxNetworkPolicyConfig
}

type SandboxNetworkPolicyConfig struct {
	Enabled         bool
	DNS             SandboxNetworkPolicyDNSConfig
	BrowserProxy    SandboxNetworkPolicyBrowserProxyConfig
	AllowedServices []SandboxNetworkPolicyAllowedService
	AllowedCIDRs    []SandboxNetworkPolicyAllowedCIDR
}

type SandboxNetworkPolicyDNSConfig struct {
	Enabled     bool
	Namespace   string
	PodLabels   []SandboxNetworkPolicyPodLabel
	ServerCIDRs []string
}

type SandboxNetworkPolicyBrowserProxyConfig struct {
	Namespace string
	PodLabels []SandboxNetworkPolicyPodLabel
	CIDRs     []string
	Port      int
}

type SandboxNetworkPolicyAllowedService struct {
	Namespace string
	PodLabels []SandboxNetworkPolicyPodLabel
	Port      int
	Protocol  string
}

// SandboxNetworkPolicyPodLabel stores the key as a value because the
// framework lowercases configuration map keys.
type SandboxNetworkPolicyPodLabel struct {
	Key   string
	Value string
}

type SandboxNetworkPolicyAllowedCIDR struct {
	CIDR     string
	Except   []string
	Ports    []SandboxNetworkPolicyPort
	Port     *int
	Protocol *string
}

type SandboxNetworkPolicyPort struct {
	Port     int
	Protocol string
}

type BrowserConfig struct {
	Enabled bool
}

// Load decodes the framework snapshot used by the server.
func Load(path string) (Service, error) {
	snapshot, err := conf.Load(path)
	if err != nil {
		return Service{}, err
	}
	var cfg Service
	if err := snapshot.Unmarshal(&cfg); err != nil {
		return cfg, err
	}
	if err := cfg.ValidateDatabase(); err != nil {
		return cfg, err
	}
	return cfg, cfg.ValidateSandboxNetworkPolicy()
}

func (cfg Service) ValidateSandboxNetworkPolicy() error {
	for i, cidr := range cfg.Sandbox.NetworkPolicy.AllowedCIDRs {
		if cidr.Port != nil || cidr.Protocol != nil {
			return fmt.Errorf(
				"Sandbox.NetworkPolicy.AllowedCIDRs[%d]: singular Port/Protocol is not supported; use Ports",
				i,
			)
		}
	}
	return nil
}

func (cfg Service) ValidateDatabase() error {
	if cfg.DB.Driver != db.DriverPostgreSQL {
		return errors.New("DB.Driver must be PostgreSQL")
	}
	if cfg.DB.AutoMigrate {
		return errors.New(
			"DB.AutoMigrate must be false; schema initialization is managed by service.Build",
		)
	}
	if strings.TrimSpace(cfg.DB.DSN) == "" {
		return errors.New("DB.DSN is required")
	}
	if _, err := pgx.ParseConfig(cfg.DB.DSN); err != nil {
		return errors.New("invalid DB.DSN")
	}
	return nil
}

func validateAgentArtifact(cfg ArtifactConfig) error {
	uri, err := url.Parse(cfg.Endpoint)
	if err != nil || uri.Host == "" || (uri.Scheme != "http" && uri.Scheme != "https") ||
		uri.User != nil || uri.RawQuery != "" || uri.ForceQuery || uri.Fragment != "" {
		return errors.New(
			"AgentArtifact.Endpoint must be an absolute HTTP(S) URL without userinfo, query or fragment",
		)
	}
	if cfg.Timeout < 0 {
		return errors.New("AgentArtifact.Timeout must not be negative")
	}
	return nil
}

// ValidateAPI checks the standalone HTTP and notification settings.
func (cfg Service) ValidateAPI() error {
	if _, err := cfg.ResolveContextPolicyVersion(); err != nil {
		return err
	}
	if _, err := cfg.ResolveAttachments(); err != nil {
		return err
	}
	if err := cfg.Telemetry.Validate(); err != nil {
		return err
	}
	if err := cfg.Pricing.Validate(); err != nil {
		return err
	}
	if err := cfg.ValidateDatabase(); err != nil {
		return err
	}
	if err := validateAgentArtifact(cfg.AgentArtifact); err != nil {
		return err
	}
	if cfg.HTTPServer.APIBasePath != "" {
		return errors.New("HTTPServer.APIBasePath must be empty for the public API")
	}
	if cfg.HTTPServer.WriteTimeout < 0 {
		return errors.New("HTTPServer.WriteTimeout must be non-negative")
	}
	_, port, err := net.SplitHostPort(cfg.HTTPServer.Listen)
	number, portErr := strconv.Atoi(port)
	if err != nil || portErr != nil || number < 0 || number > 65535 {
		return errors.New("invalid HTTPServer.Listen")
	}
	if len(cfg.Redis.Addrs) == 0 {
		return errors.New("Redis.Addrs is required")
	}
	for _, addr := range cfg.Redis.Addrs {
		if strings.TrimSpace(addr) == "" {
			return errors.New("Redis.Addrs must not contain empty addresses")
		}
	}
	if err := cfg.ValidateTenant(); err != nil {
		return err
	}
	if cfg.Callback.Enabled && (strings.TrimSpace(cfg.Callback.SigningSecret) == "" ||
		len(cfg.Callback.AllowedSources) == 0 || len(cfg.Callback.AllowedServices) == 0) {
		return errors.New("enabled Callback requires SigningSecret, AllowedSources and AllowedServices")
	}
	if len(cfg.Callback.AllowedSources) > 0 && strings.TrimSpace(cfg.Callback.SigningSecret) == "" {
		return errors.New("Callback.SigningSecret is required with AllowedSources")
	}
	if err := cfg.ValidateBrowser(); err != nil {
		return err
	}
	if cfg.Sandbox.CheckpointImage != "" || cfg.Sandbox.CheckpointStoreHostPath != "" ||
		cfg.Sandbox.CheckpointStorePVC != "" {
		if cfg.Sandbox.K8sContext == "" || cfg.Sandbox.CheckpointImage == "" ||
			(cfg.Sandbox.CheckpointStoreHostPath == "" && cfg.Sandbox.CheckpointStorePVC == "") ||
			(cfg.Sandbox.CheckpointStoreHostPath != "" && cfg.Sandbox.CheckpointStorePVC != "") ||
			(cfg.Sandbox.CheckpointStoreHostPath != "" && !filepath.IsAbs(cfg.Sandbox.CheckpointStoreHostPath)) {
			return errors.New(
				"Sandbox checkpoints require K8sContext, CheckpointImage and one absolute CheckpointStoreHostPath or CheckpointStorePVC",
			)
		}
	}
	for _, list := range []struct {
		name   string
		values []string
	}{
		{name: "Callback.AllowedSources", values: cfg.Callback.AllowedSources},
		{name: "Callback.AllowedServices", values: cfg.Callback.AllowedServices},
		{name: "Sandbox.AllowedServices", values: cfg.Sandbox.AllowedServices},
		{name: "Worker.AllowedServices", values: cfg.Worker.AllowedServices},
		{name: "Ops.AllowedServices", values: cfg.Ops.AllowedServices},
		{name: "Tenant.AllowedPropagationServices", values: cfg.Tenant.AllowedPropagationServices},
	} {
		for _, value := range list.values {
			if value == "" || strings.TrimSpace(value) != value {
				return errors.New(list.name + " must contain nonempty trimmed names")
			}
		}
	}
	for _, service := range cfg.Ops.AllowedServices {
		if slices.Contains(cfg.Tenant.AllowedPropagationServices, service) ||
			slices.Contains(cfg.Worker.AllowedServices, service) {
			return errors.New(
				"Ops.AllowedServices must not overlap Tenant.AllowedPropagationServices or Worker.AllowedServices",
			)
		}
	}
	return cfg.Artifact.validate()
}

func (cfg Artifact) validate() error {
	if cfg.Endpoint == "" {
		return nil
	}
	endpoint, err := url.Parse(cfg.Endpoint)
	if err != nil || !endpoint.IsAbs() ||
		(endpoint.Scheme != "http" && endpoint.Scheme != "https") || endpoint.Hostname() == "" {
		return errors.New("Artifact.Endpoint must be an absolute http(s) URL")
	}
	if strings.TrimSpace(cfg.StoreID) == "" {
		return errors.New("Artifact.StoreID is required")
	}
	if strings.TrimSpace(cfg.TenantID) == "" {
		return errors.New("Artifact.TenantID is required")
	}
	if strings.TrimSpace(cfg.BearerToken) == "" {
		return errors.New("Artifact.BearerToken is required when Endpoint is set")
	}
	if cfg.TimeoutSeconds <= 0 || cfg.TimeoutSeconds > 60 {
		return errors.New("Artifact.TimeoutSeconds must be between 1 and 60")
	}
	if cfg.MaxPayloadBytes <= 0 || cfg.MaxPayloadBytes > 256*1024 {
		return errors.New("Artifact.MaxPayloadBytes must be between 1 and 262144")
	}
	return nil
}

func (cfg Service) ValidateTenant() error {
	uri, err := url.Parse(cfg.Tenant.Endpoint)
	if err != nil || uri.Host == "" || uri.User != nil || uri.RawQuery != "" ||
		uri.ForceQuery || uri.Fragment != "" ||
		(uri.Scheme != "https" && (uri.Scheme != "http" ||
			(uri.Hostname() != "localhost" && !net.ParseIP(uri.Hostname()).IsLoopback()))) {
		return errors.New(
			"Tenant.Endpoint must be HTTPS, or HTTP on loopback, without userinfo, query or fragment",
		)
	}
	if len(cfg.Tenant.ServiceAPIKey) < 32 || strings.ContainsAny(cfg.Tenant.ServiceAPIKey, "\r\n") {
		return errors.New("Tenant.ServiceAPIKey must contain at least 32 characters and no line breaks")
	}
	if cfg.Tenant.Timeout < 0 {
		return errors.New("Tenant.Timeout must not be negative")
	}
	return nil
}

// ValidateBrowser validates the optional runtime and its trusted proxy endpoint.
func (cfg Service) ValidateBrowser() error {
	if cfg.Browser.Enabled && cfg.Sandbox.K8sContext != "" && strings.TrimSpace(cfg.Sandbox.BrowserImage) == "" {
		return errors.New("Sandbox.BrowserImage is required when Browser.Enabled and K8sContext are set")
	}
	return browserproxy.ValidateUpstreamConfig(
		cfg.Sandbox.BrowserExternalProxyURL,
		cfg.Sandbox.BrowserExternalProxySecretName,
		cfg.Sandbox.BrowserExternalProxySecretKey,
	)
}
