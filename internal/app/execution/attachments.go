package execution

import (
	"context"
	"errors"
	"fmt"
	"mime"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/FlyTOmeLight/agentic-kit-api/internal/client"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/access"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/agent"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/durable"
	execpkg "github.com/FlyTOmeLight/agentic-kit-api/pkg/execution"
)

// AccessAttachment exchanges the current worker lease for access to one
// immutable file using the Run's verified tenant, project and owner.
func (s *Service) AccessAttachment(
	ctx context.Context,
	runID, workerID string,
	epoch int64,
	artifactURI, mode string,
) (client.AttachmentAccessResult, execpkg.Attachment, error) {
	var result client.AttachmentAccessResult
	var attachment execpkg.Attachment
	if !s.attachments.ArtifactDirectEnabled {
		return result, attachment, durable.ErrNotFound
	}
	if mode != "" && mode != "auto" && mode != "inline" {
		return result, attachment, durable.ErrInvalid
	}
	checkedAt := time.Now()
	auth, err := s.store.AuthorizeAttachmentAccess(ctx, runID, workerID, epoch, artifactURI)
	if err != nil {
		return result, attachment, err
	}
	artifact, ok := s.artifact.(client.ArtifactStore)
	if !ok {
		return result, attachment, agent.ErrUnavailable
	}
	identity := client.Identity{TenantID: auth.TenantID, PropagatedUserID: auth.OwnerID}
	if auth.ProjectID != "" {
		identity.ProjectID = &auth.ProjectID
	}
	result, err = artifact.AccessAttachment(ctx, identity, client.AttachmentAccessRequest{
		Attachment: auth.Attachment, Mode: mode, CheckedAt: checkedAt, Now: auth.Now,
		LeaseUntil: auth.LeaseUntil, Deadline: auth.Deadline,
		PresignedPublicOrigins: s.attachments.PresignedPublicOrigins,
		PresignTTL:             time.Duration(s.attachments.PresignTTLSeconds) * time.Second,
	})
	if err != nil {
		result.Release()
		if !errors.Is(err, durable.ErrLeaseLost) {
			if _, leaseErr := s.store.AuthorizeAttachmentAccess(
				ctx, runID, workerID, epoch, artifactURI,
			); errors.Is(leaseErr, durable.ErrLeaseLost) {
				return client.AttachmentAccessResult{}, attachment, durable.ErrLeaseLost
			}
		}
		return client.AttachmentAccessResult{}, attachment, err
	}
	// The lease may have been revoked while Artifact or storage was responding.
	recheckStarted := time.Now()
	lease, err := s.store.AuthorizeAttachmentAccess(ctx, runID, workerID, epoch, artifactURI)
	if err != nil {
		result.Release()
		return client.AttachmentAccessResult{}, attachment, err
	}
	if result.Delivery == "url" {
		now := lease.Now.Add(time.Since(recheckStarted))
		if local := time.Now(); local.After(now) {
			now = local
		}
		if result.ExpiresAt.Sub(now) < 10*time.Second ||
			result.ExpiresAt.After(minTimeForAttachment(lease.LeaseUntil, lease.Deadline)) {
			result.Release()
			return client.AttachmentAccessResult{}, attachment, agent.ErrUnavailable
		}
	}
	return result, auth.Attachment, nil
}

func minTimeForAttachment(leaseUntil, deadline time.Time) time.Time {
	if leaseUntil.Before(deadline) {
		return leaseUntil
	}
	return deadline
}

func hasArtifactAttachments(attachments []execpkg.Attachment) bool {
	return slices.ContainsFunc(attachments, func(a execpkg.Attachment) bool {
		return a.ArtifactURI != "" || strings.HasPrefix(a.URI, "artifact://")
	})
}

func matchesArtifactIdentity(identity client.Identity, owner string, scope access.Scope) bool {
	project := ""
	if identity.ProjectID != nil {
		project = *identity.ProjectID
	}
	return identity.PropagatedUserID == owner && identity.TenantID == scope.TenantID && project == scope.ProjectID
}

func normalizeResolvedMediaType(raw string) (string, bool) {
	parsed, _, err := mime.ParseMediaType(raw)
	if err != nil {
		return "", false
	}
	parsed = strings.ToLower(strings.TrimSpace(parsed))
	if parsed == "" || !strings.Contains(parsed, "/") || strings.Contains(parsed, "*") {
		return "", false
	}
	return parsed, true
}

func (s *Service) resolveAttachments(
	ctx context.Context,
	identity client.Identity,
	input []execpkg.Attachment,
) ([]execpkg.Attachment, error) {
	attachments := slices.Clone(input)
	for i := range attachments {
		a := &attachments[i]
		if a.ArtifactURI == "" {
			continue
		}
		if s.artifact == nil {
			return nil, agent.ErrUnavailable
		}
		resolved, err := s.artifact.ResolveAttachment(ctx, identity, a.ArtifactURI)
		if err != nil {
			return nil, err
		}
		mediaType, ok := normalizeResolvedMediaType(resolved.MediaType)
		if resolved.FileURI == "" || resolved.FileID == "" || !ok ||
			(a.MediaType != "" && a.MediaType != mediaType) {
			return nil, fmt.Errorf("%w: attachment metadata does not match resolved file", agent.ErrInvalid)
		}
		if a.URI != "" && !strings.HasPrefix(a.URI, "artifact://") {
			return nil, fmt.Errorf(
				"%w: attachment URI cannot be bound to an artifact file",
				agent.ErrInvalid,
			)
		}
		if (a.SizeBytes != 0 && a.SizeBytes != resolved.SizeBytes) ||
			(a.ID != "" && a.ID != resolved.FileID) {
			return nil, fmt.Errorf(
				"%w: attachment metadata does not match resolved file",
				agent.ErrInvalid,
			)
		}
		a.URI = resolved.FileURI
		a.ArtifactURI = resolved.FileURI
		a.SizeBytes = resolved.SizeBytes
		a.ID = resolved.FileID
		a.MediaType = mediaType
		if a.Name == "" {
			name := ""
			if trimmed := strings.TrimSpace(resolved.Path); trimmed != "" {
				if base := path.Base(trimmed); base != "." && base != "/" {
					name = base
				}
			}
			if name == "" {
				name = resolved.FileID
			}
			a.Name = name
		}
	}
	if err := execpkg.ValidateAttachments(attachments); err != nil {
		return nil, err
	}
	return attachments, nil
}
