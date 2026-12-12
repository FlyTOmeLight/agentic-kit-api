// Package client holds the outbound adapters for trusted peer services.
// Only this package references the artifact SDK; domain values, durable
// state and the public API never expose third-party types.
package client

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"time"

	artifactv1 "github.com/FlyTOmeLight/artifact-go/sdk/go/artifactv1"
	"github.com/FlyTOmeLight/prompt-studio/pkg/promptspec"
	serrors "github.com/FlyTOmeLight/server-go/errors"

	"github.com/FlyTOmeLight/agentic-kit-api/pkg/agent"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/memory"
)

const (
	memoryArtifactType  = "agent-memory"
	memoryVersionScheme = artifactv1.VersionSchemeInteger
)

// ArtifactConfig configures the Memory archive adapter.
type ArtifactConfig struct {
	// Endpoint is the base URL of the artifact service. Empty disables the
	// adapter; memory writes stay local without a remote archive.
	Endpoint string

	// StoreID identifies this artifact deployment inside stored bindings and
	// version references. It defaults to "artifact".
	StoreID string

	// TenantID is the storage tenant resolved for OwnerPrivate entries whose
	// scope carries no business tenant. Entries of other scopes use their
	// verified business tenant.
	TenantID string

	BearerToken string

	Timeout time.Duration

	// MaxPayloadBytes bounds the immutable document payload; it must satisfy
	// both the memory limit and the deployed artifact MaxPayloadBytes.
	MaxPayloadBytes int64
}

// MemoryArchive implements the memory archive port over artifact-go.
type MemoryArchive struct {
	sdk *artifactv1.Client
	cfg ArtifactConfig
}

// NewMemoryArchive builds the adapter. The caller owns Close.
func NewMemoryArchive(cfg ArtifactConfig) (*MemoryArchive, error) {
	if cfg.Endpoint == "" {
		return nil, errors.New("artifact endpoint is required")
	}
	if cfg.StoreID == "" {
		cfg.StoreID = "artifact"
	}
	if cfg.MaxPayloadBytes <= 0 {
		return nil, errors.New("artifact MaxPayloadBytes is required")
	}
	sdkClient, err := artifactv1.NewClient(artifactv1.ClientConfig{
		Endpoint: cfg.Endpoint,
		Timeout:  cfg.Timeout,
	})
	if err != nil {
		return nil, err
	}
	return &MemoryArchive{sdk: sdkClient, cfg: cfg}, nil
}

// Close releases the underlying transport.
func (s *MemoryArchive) Close() error { return s.sdk.Close() }

// ResolveBinding fixes the storage ownership of a new entry. OwnerPrivate
// entries without a business tenant use the configured mapping; a missing
// mapping rejects creation instead of falling back to a shared scope.
func (s *MemoryArchive) ResolveBinding(scope memory.Scope, actor string) (*memory.ArtifactBinding, error) {
	binding := &memory.ArtifactBinding{StoreID: s.cfg.StoreID}
	switch scope.Kind {
	case memory.ScopeOwnerPrivate:
		binding.TenantID = scope.Tenant
		binding.ProjectID = scope.Project
		if binding.TenantID == "" {
			if scope.Project != "" {
				return nil, fmt.Errorf(
					"%w: OwnerPrivate with a project requires a tenant",
					memory.ErrInvalid,
				)
			}
			binding.TenantID = s.cfg.TenantID
		}
		binding.UserID = scope.Owner
	case memory.ScopeActorPrivate:
		if scope.Project != "" {
			return nil, fmt.Errorf("%w: ActorPrivate cannot carry a project", memory.ErrInvalid)
		}
		binding.TenantID = scope.Tenant
		binding.UserID = actor
	case memory.ScopeActorProject:
		binding.TenantID = scope.Tenant
		binding.ProjectID = scope.Project
		binding.UserID = actor
		if binding.ProjectID == "" {
			return nil, fmt.Errorf("%w: ActorProject requires a project", memory.ErrInvalid)
		}
	case memory.ScopeProjectShared:
		binding.TenantID = scope.Tenant
		binding.ProjectID = scope.Project
		binding.UserID = actor
		if binding.ProjectID == "" {
			return nil, fmt.Errorf("%w: ProjectShared requires a project", memory.ErrInvalid)
		}
	default:
		return nil, fmt.Errorf("%w: unsupported scope kind %q", memory.ErrInvalid, scope.Kind)
	}
	if binding.TenantID == "" || binding.UserID == "" {
		return nil, fmt.Errorf("%w: no storage ownership mapping for %s", memory.ErrInvalid, scope.Kind)
	}
	return binding, nil
}

// EnsureCollection creates or confirms the entry collection with the stable
// request key derived from the entry. The same key with the same
// parameters returns the original artifact; a different key with the same
// name never adopts an existing collection.
func (s *MemoryArchive) EnsureCollection(
	ctx context.Context,
	binding *memory.ArtifactBinding,
	entryID, requestKey string,
) (string, error) {
	if err := validateBinding(binding, s.cfg.StoreID); err != nil {
		return "", err
	}
	if entryID == "" || requestKey == "" {
		return "", fmt.Errorf("%w: entry ID and collection request key are required", memory.ErrInvalid)
	}
	resp, err := s.sdk.CreateArtifact(
		artifactv1.WithRequestIdentity(ctx, s.identityFor(binding, entryID)),
		&artifactv1.CreateArtifactRequest{
			RequestKey:    requestKey,
			Type:          memoryArtifactType,
			Name:          "memory-" + entryID,
			VersionScheme: memoryVersionScheme,
		},
	)
	if err != nil {
		return "", mapArtifactError(err, binding)
	}
	if resp == nil || resp.ID == "" {
		return "", fmt.Errorf("%w: artifact service returned no collection identity", memory.ErrUnavailable)
	}
	if binding.ArtifactID != "" && resp.ID != binding.ArtifactID {
		return "", fmt.Errorf("%w: collection key resolved to a different artifact", memory.ErrConflict)
	}
	return resp.ID, nil
}

// PublishVersion archives one immutable document as a protected version.
// The operation ID is the stable publish key; retries must reuse it.
func (s *MemoryArchive) PublishVersion(
	ctx context.Context,
	binding *memory.ArtifactBinding,
	entryID, requestKey string,
	doc *memory.Document,
) (*memory.VersionRef, error) {
	if err := validateBinding(binding, s.cfg.StoreID); err != nil {
		return nil, err
	}
	if binding.ArtifactID == "" {
		return nil, fmt.Errorf("%w: artifact ID is required to publish a version", memory.ErrInvalid)
	}
	if entryID == "" || requestKey == "" {
		return nil, fmt.Errorf("%w: entry ID and publish request key are required", memory.ErrInvalid)
	}
	if doc == nil {
		return nil, fmt.Errorf("%w: memory document is required", memory.ErrInvalid)
	}
	payload, err := json.Marshal(doc)
	if err != nil {
		return nil, fmt.Errorf("%w: encode memory document: %v", memory.ErrInvalid, err)
	}
	if int64(len(payload)) > s.cfg.MaxPayloadBytes {
		return nil, fmt.Errorf(
			"%w: document payload exceeds %d bytes",
			memory.ErrInvalid,
			s.cfg.MaxPayloadBytes,
		)
	}
	resp, err := s.sdk.CreateVersion(
		artifactv1.WithRequestIdentity(ctx, s.identityFor(binding, entryID)),
		&artifactv1.CreateVersionRequest{
			ArtifactPath: artifactv1.ArtifactPath{ArtifactID: binding.ArtifactID},
			RequestKey:   requestKey,
			Payload:      payload,
			Protected:    true,
		},
	)
	if err != nil {
		return nil, mapArtifactError(err, binding)
	}
	if resp == nil {
		return nil, fmt.Errorf("%w: artifact service returned no version identity", memory.ErrUnavailable)
	}
	if resp.ArtifactID != binding.ArtifactID {
		return nil, fmt.Errorf("%w: publish key resolved to a different artifact", memory.ErrConflict)
	}
	if resp.ID == "" || resp.VersionURI == "" || resp.Sequence <= 0 {
		return nil, fmt.Errorf(
			"%w: artifact service returned an incomplete version identity",
			memory.ErrUnavailable,
		)
	}
	if resp.State != artifactv1.VersionReady || !resp.Protected || !equalPayload(payload, resp.Payload) {
		return nil, fmt.Errorf(
			"%w: artifact service returned an unready, unprotected or mismatched document",
			memory.ErrUnavailable,
		)
	}
	return &memory.VersionRef{
		StoreID:    binding.StoreID,
		TenantID:   binding.TenantID,
		ProjectID:  binding.ProjectID,
		UserID:     binding.UserID,
		ArtifactID: resp.ArtifactID,
		VersionID:  resp.ID,
		Sequence:   resp.Sequence,
		VersionURI: resp.VersionURI,
	}, nil
}

func equalPayload(expected, actual []byte) bool {
	var expectedValue, actualValue any
	expectedDecoder := json.NewDecoder(bytes.NewReader(expected))
	expectedDecoder.UseNumber()
	actualDecoder := json.NewDecoder(bytes.NewReader(actual))
	actualDecoder.UseNumber()
	if expectedDecoder.Decode(&expectedValue) != nil || actualDecoder.Decode(&actualValue) != nil {
		return false
	}
	return reflect.DeepEqual(expectedValue, actualValue)
}

func validateBinding(binding *memory.ArtifactBinding, storeID string) error {
	if binding == nil {
		return fmt.Errorf("%w: artifact binding is required", memory.ErrInvalid)
	}
	if binding.StoreID == "" || binding.TenantID == "" || binding.UserID == "" {
		return fmt.Errorf("%w: artifact binding must include store, tenant and user", memory.ErrInvalid)
	}
	if binding.StoreID != storeID {
		return fmt.Errorf("%w: artifact binding belongs to a different store", memory.ErrUnavailable)
	}
	return nil
}

const artifactType = "agent"

// Identity is the caller's verified request identity.
type Identity struct {
	TenantID         string
	ProjectID        *string
	PropagatedUserID string
	RequestID        string
}

// VersionRef is the fixed identity of a published version.
type VersionRef struct {
	ID  string
	URI string
}

// ResolvedAttachment is the fixed file identity and metadata returned by Artifact.
type ResolvedAttachment struct {
	FileURI   string
	FileID    string
	Path      string
	MediaType string
	SizeBytes int64
}

// ResolvedSkillFile is one immutable file entry inside a resolved skill version.
type ResolvedSkillFile struct {
	Path      string
	FileID    string
	FileURI   string
	MediaType string
	SizeBytes int64
}

// ResolvedSkill is the immutable version and file manifest returned by Artifact
// for a mounted skill package.
type ResolvedSkill struct {
	VersionURI  string
	Description string
	Files       []ResolvedSkillFile
}

// ResolvedPrompt carries the immutable version identity and published body.
type ResolvedPrompt struct {
	ArtifactID string
	VersionURI string
	Version    string
	Payload    promptspec.PromptVersionPayload
}

type PromptResolver interface {
	ResolvePrompt(ctx context.Context, identity Identity, uri string) (*ResolvedPrompt, error)
}

// ArtifactOperations serves published Agent configurations, submitted file references,
// and mounted skill packages.
type ArtifactOperations interface {
	PromptResolver

	// EnsureCollection idempotently creates the Agent's collection.
	EnsureCollection(ctx context.Context, identity Identity, agentID string) (string, error)

	// PublishVersion publishes with a stable request key; replays return the
	// original version.
	PublishVersion(
		ctx context.Context,
		identity Identity,
		artifactID, requestKey string,
		payload []byte,
	) (VersionRef, error)

	// GetPayload reads a ready version's body by fixed identity.
	GetPayload(ctx context.Context, identity Identity, artifactID, versionID string) ([]byte, error)

	// ResolveAttachment locates a file using the caller's verified scope.
	ResolveAttachment(ctx context.Context, identity Identity, artifactURI string) (ResolvedAttachment, error)

	// ResolveSkill locates an immutable agent-skill version and its file manifest.
	ResolveSkill(ctx context.Context, identity Identity, artifactURI string, shared bool) (ResolvedSkill, error)

	// ReadSkillFile obtains a short-lived download grant and reads one immutable
	// UTF-8 skill file up to maxBytes.
	ReadSkillFile(
		ctx context.Context,
		identity Identity,
		shared bool,
		fileID string,
		maxBytes int64,
	) ([]byte, error)

	// Close releases the underlying transport; called by the assembly layer.
	Close() error
}

// ArtifactStore also delivers attachments from a frozen Run under a worker lease.
type ArtifactStore interface {
	ArtifactOperations
	AccessAttachment(context.Context, Identity, AttachmentAccessRequest) (AttachmentAccessResult, error)
}

type artifactClient struct {
	sdk           *artifactv1.Client
	endpoint      string
	serviceAPIKey string
	httpClient    *http.Client
	skillCache    *skillFileCache
}

// NewArtifact constructs the adapter. The caller closes it after requests stop.
func NewArtifact(endpoint, serviceAPIKey string, timeout time.Duration) (ArtifactStore, error) {
	if strings.TrimSpace(serviceAPIKey) == "" {
		return nil, errors.New("artifact service API key is required")
	}
	sdk, err := artifactv1.NewClient(artifactv1.ClientConfig{Endpoint: endpoint, Timeout: timeout})
	if err != nil {
		return nil, err
	}
	httpTimeout := timeout
	if httpTimeout <= 0 {
		httpTimeout = 15 * time.Second
	}
	return &artifactClient{
		sdk:           sdk,
		endpoint:      strings.TrimRight(endpoint, "/"),
		serviceAPIKey: serviceAPIKey,
		httpClient: &http.Client{
			Timeout: httpTimeout,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		skillCache: newSkillFileCache(64),
	}, nil
}

func (c *artifactClient) Close() error { return c.sdk.Close() }

func (c *artifactClient) EnsureCollection(
	ctx context.Context,
	identity Identity,
	agentID string,
) (string, error) {
	if err := validateIdentity(identity, agentID); err != nil {
		return "", err
	}
	// Generated IDs are hexadecimal, but Artifact collection names must
	// start with a letter. Keep the existing names for letter-prefixed IDs.
	name := agentID
	if name[0] >= '0' && name[0] <= '9' {
		name = "agent-" + name
	}
	created, err := c.sdk.CreateArtifact(c.withIdentity(ctx, identity), &artifactv1.CreateArtifactRequest{
		RequestKey:    collectionKey(agentID),
		Type:          artifactType,
		Name:          name,
		VersionScheme: artifactv1.VersionSchemeInteger,
	})
	if err != nil {
		return "", mapError(ctx, err)
	}
	return created.ID, nil
}

func (c *artifactClient) PublishVersion(
	ctx context.Context,
	identity Identity,
	artifactID, requestKey string,
	payload []byte,
) (VersionRef, error) {
	if err := validateIdentity(identity, artifactID); err != nil {
		return VersionRef{}, err
	}
	if requestKey == "" {
		return VersionRef{}, agent.ErrInvalid
	}
	// Published Agent versions back reproducible runs, so retention must not
	// evict them.
	published, err := c.sdk.CreateVersion(c.withIdentity(ctx, identity), &artifactv1.CreateVersionRequest{
		ArtifactPath: artifactv1.ArtifactPath{ArtifactID: artifactID},
		RequestKey:   requestKey,
		Payload:      payload,
		Protected:    true,
	})
	if err != nil {
		return VersionRef{}, mapError(ctx, err)
	}
	return VersionRef{ID: published.ID, URI: published.VersionURI}, nil
}

func (c *artifactClient) GetPayload(
	ctx context.Context,
	identity Identity,
	artifactID, versionID string,
) ([]byte, error) {
	if err := validateIdentity(identity, artifactID); err != nil {
		return nil, err
	}
	if versionID == "" {
		return nil, agent.ErrInvalid
	}
	version, err := c.sdk.GetVersion(c.withIdentity(ctx, identity), &artifactv1.GetVersionRequest{
		VersionPath: artifactv1.VersionPath{
			ArtifactPath: artifactv1.ArtifactPath{ArtifactID: artifactID},
			VersionID:    versionID,
		},
	})
	if err != nil {
		return nil, mapError(ctx, err)
	}
	return version.Payload, nil
}

func (c *artifactClient) ResolveAttachment(
	ctx context.Context,
	identity Identity,
	artifactURI string,
) (ResolvedAttachment, error) {
	if err := validateIdentity(identity, artifactURI); err != nil {
		return ResolvedAttachment{}, err
	}
	resolved, err := c.sdk.Resolve(c.withIdentity(ctx, identity), &artifactv1.ResolveRequest{URI: artifactURI})
	if err != nil {
		return ResolvedAttachment{}, mapError(ctx, err)
	}
	if resolved.Artifact.Type == artifactType || resolved.Artifact.Type == "agent-memory" {
		return ResolvedAttachment{}, memory.ErrForbidden
	}
	if resolved.Version == nil {
		return ResolvedAttachment{}, agent.ErrInvalid
	}
	if resolved.Version.State != artifactv1.VersionReady {
		return ResolvedAttachment{}, agent.ErrConflict
	}
	if resolved.File == nil || resolved.File.FileURI == "" || resolved.File.FileID == "" {
		return ResolvedAttachment{}, agent.ErrInvalid
	}
	file := resolved.File
	return ResolvedAttachment{
		FileURI: file.FileURI, FileID: file.FileID, Path: file.Path,
		MediaType: file.ContentType, SizeBytes: file.Size,
	}, nil
}

// PromptURIInScope validates the reference before a remote lookup or cache read.
func PromptURIInScope(identity Identity, uri string) (promptspec.ArtifactURI, error) {
	if err := promptspec.ValidateAgentPromptURI(uri); err != nil {
		return promptspec.ArtifactURI{}, fmt.Errorf("%w: %w", agent.ErrInvalid, err)
	}
	ref, err := promptspec.ParseArtifactURI(uri)
	if err != nil || ref.TenantID != identity.TenantID ||
		(ref.ProjectID != "" && (identity.ProjectID == nil || ref.ProjectID != *identity.ProjectID)) {
		return promptspec.ArtifactURI{}, fmt.Errorf(
			"%w: prompt is outside the current tenant or project",
			agent.ErrInvalid,
		)
	}
	return ref, nil
}

func (c *artifactClient) ResolvePrompt(ctx context.Context, identity Identity, uri string) (*ResolvedPrompt, error) {
	ref, err := PromptURIInScope(identity, uri)
	if err != nil {
		return nil, err
	}
	if err := validateIdentity(identity, uri); err != nil {
		return nil, err
	}
	resolveIdentity := identity
	if ref.ProjectID == "" {
		resolveIdentity.ProjectID = nil
	}
	resolved, err := c.sdk.Resolve(
		c.withScopeIdentity(ctx, resolveIdentity, true),
		&artifactv1.ResolveRequest{URI: uri},
	)
	if err != nil {
		return nil, mapError(ctx, err)
	}
	artifact, version := resolved.Artifact, resolved.Version
	if (ref.ProjectID == "" && artifact.ProjectID != nil) ||
		(ref.ProjectID != "" && (artifact.ProjectID == nil || *artifact.ProjectID != ref.ProjectID)) {
		return nil, fmt.Errorf("%w: prompt resolved to an unexpected project scope", agent.ErrInvalid)
	}
	if artifact.Type != "prompt" || artifact.TenantID != ref.TenantID ||
		artifact.UserID != nil ||
		artifact.ID != ref.ArtifactID || version == nil || version.State != artifactv1.VersionReady ||
		version.ArtifactID != artifact.ID || version.ID == "" || version.Version == "" {
		return nil, fmt.Errorf(
			"%w: expected a ready shared prompt version in the current scope",
			agent.ErrInvalid,
		)
	}
	fixed, err := PromptURIInScope(resolveIdentity, version.VersionURI)
	if err != nil || fixed.ProjectID != ref.ProjectID || fixed.ArtifactID != ref.ArtifactID ||
		fixed.VersionID != version.ID ||
		(ref.VersionID != "" && fixed.VersionID != ref.VersionID) {
		return nil, fmt.Errorf("%w: prompt resolved to an unexpected version", agent.ErrInvalid)
	}
	var payload promptspec.PromptVersionPayload
	if err = json.Unmarshal(version.Payload, &payload); err != nil ||
		payload.SchemaVersion != promptspec.PromptSchemaVersion || payload.PromptType != promptspec.TypeText ||
		payload.TemplateSyntax != promptspec.TemplateSyntax || payload.CompiledTemplate == "" {
		return nil, fmt.Errorf("%w: expected a compiled prompt/v1 text payload", agent.ErrInvalid)
	}
	return &ResolvedPrompt{
		ArtifactID: artifact.ID, VersionURI: version.VersionURI, Version: version.Version, Payload: payload,
	}, nil
}

func validateIdentity(identity Identity, agentID string) error {
	if agentID == "" {
		return agent.ErrInvalid
	}
	if strings.TrimSpace(identity.TenantID) == "" || identity.TenantID != strings.TrimSpace(identity.TenantID) {
		return fmt.Errorf("%w: verified tenant is required", agent.ErrUnavailable)
	}
	if strings.TrimSpace(identity.PropagatedUserID) == "" ||
		identity.PropagatedUserID != strings.TrimSpace(identity.PropagatedUserID) {
		return fmt.Errorf("%w: verified user is required", agent.ErrUnavailable)
	}
	return nil
}

func (s *MemoryArchive) identityFor(binding *memory.ArtifactBinding, requestID string) artifactv1.RequestIdentity {
	if binding == nil {
		return artifactv1.RequestIdentity{RequestID: requestID, BearerToken: s.cfg.BearerToken}
	}
	identity := artifactv1.RequestIdentity{
		TenantID:    binding.TenantID,
		RequestID:   requestID,
		BearerToken: s.cfg.BearerToken,
	}
	if binding.ProjectID != "" {
		project := binding.ProjectID
		identity.ProjectID = &project
	}
	if binding.UserID != "" {
		user := binding.UserID
		identity.PropagatedUserID = user
		identity.ResourceUserID = &user
	}
	return identity
}

// mapArtifactError preserves retry semantics: transport failures, unknown
// outcomes and dependency errors stay ErrUnavailable so the operation keeps
// Pending; conflicts and validation errors map to stable terminal errors.
func mapArtifactError(err error, binding *memory.ArtifactBinding) error {
	var deleted *artifactv1.VersionDeletedError
	if errors.As(err, &deleted) {
		if binding == nil {
			return fmt.Errorf("%w: version tombstone has no binding", memory.ErrUnavailable)
		}
		if deleted.Version.ArtifactID != binding.ArtifactID {
			return fmt.Errorf("%w: version tombstone resolved to a different artifact", memory.ErrConflict)
		}
		return &memory.VersionUnavailableError{
			Ref: memory.VersionRef{
				StoreID:    binding.StoreID,
				TenantID:   binding.TenantID,
				ProjectID:  binding.ProjectID,
				UserID:     binding.UserID,
				ArtifactID: binding.ArtifactID,
				VersionID:  deleted.Version.ID,
				Sequence:   deleted.Version.Sequence,
				VersionURI: deleted.Version.VersionURI,
			},
			Version: deleted.Version.Version,
			Cause:   err,
		}
	}
	var apiErr *serrors.Error
	if !errors.As(err, &apiErr) {
		return fmt.Errorf("%w: %v", memory.ErrUnavailable, err)
	}
	if apiErr.Status == http.StatusConflict {
		switch apiErr.Code {
		case artifactv1.CodeRequestInProgress, "RequestAttemptExpired":
			return fmt.Errorf("%w: %s", memory.ErrUnavailable, apiErr.Code)
		}
		return fmt.Errorf("%w: %s", memory.ErrConflict, apiErr.Code)
	}
	return fmt.Errorf("%w: %s", memory.ErrUnavailable, apiErr.Code)
}

func (c *artifactClient) withIdentity(ctx context.Context, identity Identity) context.Context {
	return c.withScopeIdentity(ctx, identity, false)
}

func (c *artifactClient) withScopeIdentity(ctx context.Context, identity Identity, shared bool) context.Context {
	reqIdentity := artifactv1.RequestIdentity{
		BearerToken:      c.serviceAPIKey,
		TenantID:         identity.TenantID,
		ProjectID:        identity.ProjectID,
		PropagatedUserID: identity.PropagatedUserID,
		RequestID:        identity.RequestID,
	}
	if !shared {
		user := identity.PropagatedUserID
		reqIdentity.ResourceUserID = &user
	}
	return artifactv1.WithRequestIdentity(ctx, reqIdentity)
}

// collectionKey is stable across retries because it derives from persisted
// identity only.
func collectionKey(agentID string) string {
	return digest(agentID + ":collection")
}

func digest(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}

func mapError(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	var serviceError *serrors.Error
	if !errors.As(err, &serviceError) {
		return fmt.Errorf("%w: %w", agent.ErrUnavailable, err)
	}
	switch serviceError.Status {
	case http.StatusBadRequest, http.StatusRequestEntityTooLarge, http.StatusUnprocessableEntity:
		return fmt.Errorf("%w: %w", agent.ErrInvalid, err)
	case http.StatusNotFound, http.StatusGone:
		return fmt.Errorf("%w: %w", agent.ErrNotFound, err)
	case http.StatusConflict:
		return fmt.Errorf("%w: %w", agent.ErrConflict, err)
	default:
		// Authentication, scope and dependency failures are deployment
		// conditions rather than caller errors.
		return fmt.Errorf("%w: %w", agent.ErrUnavailable, err)
	}
}
