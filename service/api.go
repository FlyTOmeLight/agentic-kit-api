// Package service assembles the API and its server-go lifecycle.
package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"

	"github.com/FlyTOmeLight/server-go/host"
	"github.com/FlyTOmeLight/server-go/logger"
	core "github.com/FlyTOmeLight/server-go/pkg"
	frameworkredis "github.com/FlyTOmeLight/server-go/redis"
	"gorm.io/gorm"

	appmemory "github.com/FlyTOmeLight/agentic-kit-api/internal/app/memory"
	"github.com/FlyTOmeLight/agentic-kit-api/internal/client"
	"github.com/FlyTOmeLight/agentic-kit-api/internal/config"
	"github.com/FlyTOmeLight/agentic-kit-api/internal/sandboxcenter"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/access"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/durable"
)

var _ host.Service = (*API)(nil)

type Authentication struct {
	User         []core.HandlerFunc
	Service      []core.HandlerFunc
	Worker       []core.HandlerFunc
	Ops          []core.HandlerFunc
	Propagation  []core.HandlerFunc
	Callback     []core.HandlerFunc
	TenantRead   access.TenantReadCheck
	ProjectRead  access.ProjectReadCheck
	ProjectWrite access.ProjectWriteCheck
}

type API struct {
	routes             *routes
	log                *logger.Logger
	stopped            bool
	store              *durable.Store
	redis              frameworkredis.Redis
	sandboxProvider    *sandboxcenter.Provider
	reconciler         *sandboxcenter.Reconciler
	cancel             context.CancelFunc
	done               chan struct{}
	ownedArchive       io.Closer
	archiveClose       sync.Once
	archiveCloseErr    error
	metrics            *Metrics
	queueRefreshMu     sync.Mutex
	metricsMu          sync.Mutex
	metricsEnabled     bool
	metricsCtx         context.Context
	queueMetricsCancel context.CancelFunc
	queueMetricsDone   chan struct{}
}

// New constructs an API using caller-owned resources. Stop joins background
// tasks; the caller releases Store, Redis and the archiver after Stop
// succeeds. archive may be nil when Memory archiving is not configured.
func New(
	cfg Config,
	log *logger.Logger,
	store *durable.Store,
	cache frameworkredis.Redis,
	artifact client.ArtifactOperations,
	archive appmemory.Archiver,
	authentication Authentication,
) (*API, error) {
	if err := cfg.ValidateAPI(); err != nil {
		return nil, err
	}
	if log == nil || store == nil || cache == nil || artifact == nil {
		return nil, errors.New("API requires logger, store, Redis and artifact client")
	}
	attachments, err := cfg.ResolveAttachments()
	if err != nil {
		return nil, err
	}
	if _, ok := artifact.(client.ArtifactStore); attachments.ArtifactDirectEnabled && !ok {
		return nil, errors.New("API requires an attachment-capable Artifact client")
	}
	if len(authentication.User) == 0 {
		return nil, errors.New("API requires user authentication")
	}
	if len(cfg.Tenant.AllowedPropagationServices) > 0 && len(authentication.Propagation) == 0 {
		return nil, errors.New("API requires configured propagation authentication")
	}
	if len(cfg.Sandbox.AllowedServices) > 0 && len(authentication.Service) == 0 {
		return nil, errors.New("API requires configured sandbox service authentication")
	}
	if len(cfg.Worker.AllowedServices) > 0 && len(authentication.Worker) == 0 {
		return nil, errors.New("API requires configured worker service authentication")
	}
	if len(cfg.Ops.AllowedServices) > 0 && len(authentication.Ops) == 0 {
		return nil, errors.New("API requires configured ops service authentication")
	}
	if cfg.Callback.Enabled && len(authentication.Callback) == 0 {
		return nil, errors.New("API requires callback service authentication")
	}
	if len(cfg.Tenant.AllowedPropagationServices) == 0 {
		authentication.Propagation = nil
	}
	if len(cfg.Sandbox.AllowedServices) == 0 {
		authentication.Service = nil
	}
	if len(cfg.Worker.AllowedServices) == 0 {
		authentication.Worker = nil
	}
	if len(cfg.Ops.AllowedServices) == 0 {
		authentication.Ops = nil
	}
	policyVersion, err := cfg.ResolveContextPolicyVersion()
	if err != nil {
		return nil, err
	}
	store.WithContextPolicyVersion(policyVersion)
	a := &API{
		log: log, store: store, redis: cache,
		metrics: DefaultMetrics(), metricsEnabled: cfg.HTTPServer.MetricsEnable,
	}
	sandboxcenter.DefaultSaveMetrics()
	a.routes = newRoutes(
		store,
		cache,
		artifact,
		archive,
		nil,
		nil,
		cfg.Callback,
		authentication,
		cfg.Pricing,
		routeOptions{browserEnabled: cfg.Browser.Enabled, attachments: attachments},
	)
	return a, nil
}

// NewWithSandbox constructs the API with the sandbox control plane. When
// cfg.Sandbox.K8sContext is empty the provider is disabled and only
// metadata routes are served.
func NewWithSandbox(
	cfg Config,
	log *logger.Logger,
	store *durable.Store,
	cache frameworkredis.Redis,
	artifact client.ArtifactOperations,
	archive appmemory.Archiver,
	db *gorm.DB,
	authentication Authentication,
) (*API, error) {
	a, err := New(cfg, log, store, cache, artifact, archive, authentication)
	if err != nil {
		return nil, err
	}
	if err := cfg.ValidateBrowser(); err != nil {
		return nil, err
	}
	attachments, err := cfg.ResolveAttachments()
	if err != nil {
		return nil, err
	}
	sandboxStore := sandboxcenter.NewStore(db).WithBrowserEnabled(cfg.Browser.Enabled)
	var provider *sandboxcenter.Provider
	if cfg.Sandbox.K8sContext != "" {
		networkPolicy, err := sandboxNetworkPolicy(cfg.Sandbox.NetworkPolicy)
		if err != nil {
			return nil, err
		}
		provider, err = sandboxcenter.NewProvider(sandboxcenter.K8sConfig{
			Context:                        cfg.Sandbox.K8sContext,
			Namespace:                      cfg.Sandbox.K8sNamespace,
			GuardImage:                     cfg.Sandbox.GuardImage,
			BrowserImage:                   cfg.Sandbox.BrowserImage,
			BrowserCPULimit:                cfg.Sandbox.BrowserCPULimit,
			BrowserMemoryLimit:             cfg.Sandbox.BrowserMemoryLimit,
			BrowserTmpSizeLimit:            cfg.Sandbox.BrowserTmpSizeLimit,
			BrowserExternalProxyURL:        cfg.Sandbox.BrowserExternalProxyURL,
			BrowserExternalProxySecretName: cfg.Sandbox.BrowserExternalProxySecretName,
			BrowserExternalProxySecretKey:  cfg.Sandbox.BrowserExternalProxySecretKey,
			RuntimeClassName:               cfg.Sandbox.RuntimeClassName,
			WorkspaceStorageClass:          cfg.Sandbox.WorkspaceStorageClass,
			WorkspaceAccessMode:            cfg.Sandbox.WorkspaceAccessMode,
			NetworkPolicy:                  networkPolicy,
		})
		if err != nil {
			return nil, err
		}
		a.sandboxProvider = provider
		a.reconciler = sandboxcenter.NewReconciler(
			sandboxStore,
			provider,
			sandboxcenter.ReconcilerConfig{},
			log,
		)
	}
	a.routes = newRoutes(
		store,
		cache,
		artifact,
		archive,
		sandboxStore,
		provider,
		cfg.Callback,
		a.routes.authentication,
		cfg.Pricing,
		routeOptions{browserEnabled: cfg.Browser.Enabled, attachments: attachments},
	)
	if provider != nil && cfg.Sandbox.CheckpointImage != "" {
		checkpoints := sandboxcenter.NewService(sandboxStore, provider).
			WithCheckpoints(sandboxcenter.CheckpointConfig{
				Image:         cfg.Sandbox.CheckpointImage,
				StoreHostPath: cfg.Sandbox.CheckpointStoreHostPath,
				StorePVC:      cfg.Sandbox.CheckpointStorePVC,
			})
		a.routes.sandbox = sandboxcenter.NewController(checkpoints)
		a.reconciler.WithCheckpoints(checkpoints)
	}
	return a, nil
}

func sandboxNetworkPolicy(cfg config.SandboxNetworkPolicyConfig) (sandboxcenter.NetworkPolicyConfig, error) {
	if !cfg.Enabled {
		return sandboxcenter.NetworkPolicyConfig{}, nil
	}
	dnsLabels, err := sandboxNetworkPolicyLabels(cfg.DNS.PodLabels)
	if err != nil {
		return sandboxcenter.NetworkPolicyConfig{}, fmt.Errorf("Sandbox.NetworkPolicy.DNS: %w", err)
	}
	proxyLabels, err := sandboxNetworkPolicyLabels(cfg.BrowserProxy.PodLabels)
	if err != nil {
		return sandboxcenter.NetworkPolicyConfig{}, fmt.Errorf("Sandbox.NetworkPolicy.BrowserProxy: %w", err)
	}
	policy := sandboxcenter.NetworkPolicyConfig{
		Enabled: true,
		DNS: sandboxcenter.NetworkPolicyDNSConfig{
			Enabled:     cfg.DNS.Enabled,
			Namespace:   cfg.DNS.Namespace,
			PodLabels:   dnsLabels,
			ServerCIDRs: cfg.DNS.ServerCIDRs,
		},
		BrowserProxy: sandboxcenter.NetworkPolicyBrowserProxyConfig{
			Namespace: cfg.BrowserProxy.Namespace, PodLabels: proxyLabels, CIDRs: cfg.BrowserProxy.CIDRs,
			Port: cfg.BrowserProxy.Port,
		},
	}
	for i, service := range cfg.AllowedServices {
		labels, err := sandboxNetworkPolicyLabels(service.PodLabels)
		if err != nil {
			return sandboxcenter.NetworkPolicyConfig{}, fmt.Errorf(
				"Sandbox.NetworkPolicy.AllowedServices[%d]: %w",
				i,
				err,
			)
		}
		policy.AllowedServices = append(policy.AllowedServices, sandboxcenter.NetworkPolicyAllowedService{
			Namespace: service.Namespace, PodLabels: labels, Port: service.Port, Protocol: service.Protocol,
		})
	}
	for i, cidr := range cfg.AllowedCIDRs {
		if cidr.Port != nil || cidr.Protocol != nil {
			return sandboxcenter.NetworkPolicyConfig{}, fmt.Errorf(
				"%w: Sandbox.NetworkPolicy.AllowedCIDRs[%d]: singular Port/Protocol is not supported; use Ports",
				sandboxcenter.ErrInvalidInput,
				i,
			)
		}
		block := sandboxcenter.NetworkPolicyAllowedCIDR{CIDR: cidr.CIDR, Except: cidr.Except}
		for _, port := range cidr.Ports {
			block.Ports = append(block.Ports, sandboxcenter.NetworkPolicyPort(port))
		}
		policy.AllowedCIDRs = append(policy.AllowedCIDRs, block)
	}
	return policy, nil
}

func sandboxNetworkPolicyLabels(entries []config.SandboxNetworkPolicyPodLabel) (map[string]string, error) {
	labels := make(map[string]string, len(entries))
	for _, entry := range entries {
		if _, exists := labels[entry.Key]; exists {
			return nil, fmt.Errorf(
				"%w: duplicate pod label key %q",
				sandboxcenter.ErrInvalidInput,
				entry.Key,
			)
		}
		labels[entry.Key] = entry.Value
	}
	return labels, nil
}

func (a *API) RegisterRoutes(router *core.RouterGroup) error {
	a.routes.register(router)
	return nil
}

func (a *API) Start(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if a.cancel != nil || a.stopped {
		return errors.New("API has already started")
	}
	// The reconciler can create checkpoint pods for existing sandboxes before the first Provision.
	if a.sandboxProvider != nil {
		if err := a.sandboxProvider.EnsureNetworkPolicies(ctx); err != nil {
			return err
		}
	}
	ctx, a.cancel = context.WithCancel(ctx)
	a.done = make(chan struct{})
	var tasks sync.WaitGroup
	tasks.Add(2)
	go func() {
		defer tasks.Done()
		relayOutbox(
			ctx,
			a.store,
			a.redis,
			a.metrics,
			func(err error) { a.log.Errorf(ctx, "outbox publish failed: %v", err) },
		)
	}()
	go func() {
		defer tasks.Done()
		resumePendingMemory(ctx, a.routes.memoryRecovery, func(err error) {
			a.log.Errorf(ctx, "memory pending recovery failed: %v", err)
		})
	}()
	if a.reconciler != nil {
		tasks.Add(1)
		go func() {
			defer tasks.Done()
			if err := a.reconciler.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
				a.log.Errorf(ctx, "sandbox reconciler stopped: %v", err)
			}
		}()
	}
	a.metricsMu.Lock()
	a.metricsCtx = ctx
	if a.metricsEnabled {
		a.startQueueMetrics()
	}
	a.metricsMu.Unlock()
	go func() {
		tasks.Wait()
		close(a.done)
	}()
	return nil
}

func (a *API) Stop(ctx context.Context) error {
	if a.cancel == nil {
		a.stopped = true
		return a.closeArchive()
	}
	a.cancel()
	a.metricsMu.Lock()
	a.metricsCtx = nil
	metricsDone := a.queueMetricsDone
	a.metricsMu.Unlock()
	if metricsDone != nil {
		select {
		case <-metricsDone:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	select {
	case <-a.done:
		a.stopped = true
		return a.closeArchive()
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (a *API) closeArchive() error {
	a.archiveClose.Do(func() {
		if a.ownedArchive != nil {
			a.archiveCloseErr = a.ownedArchive.Close()
		}
	})
	return a.archiveCloseErr
}
