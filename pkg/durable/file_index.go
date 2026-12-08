package durable

import (
	"gorm.io/gorm"

	"github.com/FlyTOmeLight/agentic-kit-api/internal/mediaurl"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/access"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/contextbuilder"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/execution"
)

const maxFileIndexCandidateMessages = 200

func contextAttachments(attachments []execution.Attachment) []contextbuilder.Attachment {
	var converted []contextbuilder.Attachment
	for _, a := range attachments {
		converted = append(converted, contextbuilder.Attachment{
			ID:        a.ID,
			Kind:      string(a.Kind),
			Name:      a.Name,
			MediaType: a.MediaType,
			SizeBytes: a.SizeBytes,
			URI: mediaurl.RedactAttachmentCredentials(
				a.URI,
			),
			ArtifactURI: mediaurl.RedactAttachmentCredentials(a.ArtifactURI),
		})
	}
	return converted
}

// loadSessionFileIndex reads the latest occurrence of each file from completed
// runs, independently of the conversation compaction cursor. Sandbox files
// follow the current workspace and its restore ancestry.
func loadSessionFileIndex(
	tx *gorm.DB, owner, session string, filesystem *execution.FilesystemBinding, requireSave ...bool,
) ([]contextbuilder.FileIndexEntry, error) {
	var provider, endpoint, workspace, restore string
	profile := "coding"
	var requiredSave, reuseSession, sessionWorkspace bool
	isGoal := len(requireSave) > 0 && requireSave[0]
	if filesystem != nil {
		provider, endpoint, workspace = filesystem.Provider, filesystem.URL, filesystem.Workspace
		if provider == "Sandbox" {
			restore = filesystem.RestoreFromSandboxID
			reuseSession = filesystem.IdleTTLSeconds > 0
			sessionWorkspace = reuseSession || filesystem.PersistWorkspace
			requiredSave = isGoal || restore != "" || filesystem.PersistWorkspace
			if filesystem.ProfileID != "" {
				profile = filesystem.ProfileID
			}
		}
	}
	tenantFilter := ""
	if scope, scoped := access.FromContext(tx.Statement.Context); scoped {
		tenantFilter = scope.TenantID
	}
	const query = `
WITH RECURSIVE session_scope AS (
	SELECT id, tenant_id, project_id, owner_id FROM agent_session
	WHERE id = ? AND owner_id = ? AND (? = '' OR tenant_id = ?)
), session_runs AS (
	SELECT DISTINCT m.run_id
	FROM agent_message AS m
	JOIN session_scope AS s ON s.id = m.session_id
), completed AS (
	SELECT r.id, r.epoch, r.spec->'filesystem' AS filesystem
	FROM durable_run AS r
	JOIN session_runs AS sr ON sr.run_id = r.id
	WHERE r.owner_id = ? AND r.status = 'Completed'
	  AND (? = '' OR r.tenant_id = ?)
), continuation AS (
	SELECT sb.id
	FROM sandbox AS sb
	JOIN session_scope AS s ON (sb.session_id, sb.tenant_id, sb.project_id, sb.owner_id) =
		(s.id, s.tenant_id, s.project_id, s.owner_id)
	WHERE ? = 'Sandbox' AND ? = '' AND sb.profile_id = ?
	  AND (
		((
			(? AND sb.status = 'Idle' AND sb.reusable AND sb.required_save = ?
				AND sb.idle_expires_at > clock_timestamp()
				AND sb.max_expires_at > clock_timestamp() + interval '1 minute')
			OR (? AND sb.required_save AND sb.status IN ('Idle', 'Releasing', 'SaveBlocked'))
		) AND EXISTS (
			SELECT 1 FROM durable_run_environment AS e
			WHERE e.sandbox_id = sb.id AND e.generation = sb.generation AND e.status = 'Idle'
		))
		OR (? AND sb.status = 'Destroyed' AND sb.saved_checkpoint <> '' AND EXISTS (
			SELECT 1 FROM durable_run_environment AS e
			WHERE e.sandbox_id = sb.id AND e.generation = sb.generation AND e.status = 'Released'
			  AND e.saved_checkpoint = sb.saved_checkpoint
		))
	  )
	ORDER BY sb.destroyed_at DESC NULLS FIRST, sb.id DESC
	LIMIT 1
), workspace_root AS (
	SELECT DISTINCT e.sandbox_id AS id FROM durable_run_environment AS e
	WHERE e.sandbox_id <> '' AND e.sandbox_id = ? AND e.status = 'Released' AND e.saved_checkpoint <> ''
	UNION
	SELECT id FROM continuation
), restored(sandbox_id) AS (
	SELECT id FROM workspace_root
	UNION
	SELECT source.id
	FROM restored AS ancestry
	CROSS JOIN LATERAL (
		SELECT COALESCE(NULLIF(sb.auto_restore_from_sandbox_id, ''), sb.restore_from_sandbox_id) AS id
		FROM sandbox AS sb WHERE sb.id = ancestry.sandbox_id
		UNION
		SELECT r.filesystem->>'restoreFromSandboxId'
		FROM durable_run_environment AS e
		JOIN completed AS r ON r.id = e.run_id AND r.epoch = e.run_epoch
		WHERE e.sandbox_id = ancestry.sandbox_id AND e.status = 'Released' AND e.saved_checkpoint <> ''
		  AND NOT EXISTS (SELECT 1 FROM sandbox AS sb WHERE sb.id = ancestry.sandbox_id)
	) AS source
	WHERE source.id <> ''
), candidates AS (
	SELECT r.id, r.epoch, r.filesystem, m.seq, m.kind, m.message
	FROM completed AS r
	JOIN agent_message AS m ON m.run_id = r.id AND m.session_id = ?
	WHERE (m.kind = 'User' AND jsonb_typeof(m.message->'attachments') = 'array' AND jsonb_array_length(m.message->'attachments') > 0)
	   OR (m.kind = 'Tool' AND jsonb_typeof(m.message->'artifacts') = 'array' AND jsonb_array_length(m.message->'artifacts') > 0)
	ORDER BY m.seq DESC
	LIMIT ?
), indexed AS (
	SELECT c.id, c.epoch, c.filesystem, c.seq, entry.position, entry.value,
		CASE c.kind WHEN 'User' THEN 'attachment' ELSE 'workspace' END AS source,
		CASE c.kind WHEN 'User' THEN entry.value->>'uri' ELSE entry.value->>'path' END AS uri
	FROM candidates AS c
	CROSS JOIN LATERAL jsonb_array_elements(
		CASE c.kind WHEN 'User' THEN c.message->'attachments' ELSE c.message->'artifacts' END
	) WITH ORDINALITY AS entry(value, position)
), unique_files AS (
	SELECT DISTINCT ON (source, uri) *
	FROM indexed WHERE uri <> ''
	ORDER BY source, uri, seq DESC, position DESC
), recent AS (
	SELECT * FROM unique_files ORDER BY seq DESC, position DESC LIMIT ?
)
SELECT uri, value->>'name' AS name, value->>'mediaType' AS media_type,
	(value->>'sizeBytes')::bigint AS size_bytes, source,
	CASE source WHEN 'attachment' THEN 'uploaded' ELSE value->>'action' END AS action,
	COALESCE(CASE
			WHEN source = 'attachment' THEN false
			WHEN COALESCE(NULLIF(r.value->>'provider', ''), r.filesystem->>'provider') = 'AIO'
				THEN ? = 'AIO' AND r.filesystem->>'provider' = 'AIO'
					AND r.filesystem->>'url' = ? AND r.filesystem->>'workspace' = ?
			WHEN COALESCE(NULLIF(r.value->>'provider', ''), r.filesystem->>'provider') = 'Sandbox'
				THEN EXISTS (
					SELECT 1 FROM durable_run_environment AS e
					JOIN restored AS ancestry ON ancestry.sandbox_id = e.sandbox_id
					WHERE e.run_id = r.id AND e.run_epoch = r.epoch
						AND e.status IN ('Idle', 'Released')
				)
			ELSE false
		END, false) AS accessible
FROM recent AS r ORDER BY seq DESC, position DESC`
	var files []contextbuilder.FileIndexEntry
	err := tx.Raw(query, session, owner, tenantFilter, tenantFilter,
		owner, tenantFilter, tenantFilter, provider, restore, profile,
		reuseSession, requiredSave, sessionWorkspace && requiredSave, sessionWorkspace && requiredSave, restore,
		session, maxFileIndexCandidateMessages, contextbuilder.MaxFileIndexEntries,
		provider, endpoint, workspace).Scan(&files).Error
	if err != nil {
		return nil, err
	}
	for i := range files {
		if files[i].Source == "attachment" {
			files[i].URI = mediaurl.RedactAttachmentCredentials(files[i].URI)
		}
	}
	return files, nil
}
