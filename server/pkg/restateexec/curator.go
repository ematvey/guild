package restateexec

import (
	"context"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"guild.dev/server/pkg/agentloop"
	"guild.dev/server/pkg/spaces"
)

const curatorStateFilename = "STATE.md"

// SpacesAPECurators promotes durable, cross-team knowledge from completed APEC
// chunks into a linked Team Space's STATE.md document without nagging active
// workers or polluting Space documents with transient chatter.
type SpacesAPECurator struct {
	pool   *pgxpool.Pool
	spaces *spaces.Service
}

// NewSpacesAPECurator creates a compaction-driven Space Curator.
func NewSpacesAPECurator(pool *pgxpool.Pool, svc *spaces.Service) *SpacesAPECurator {
	return &SpacesAPECurator{pool: pool, spaces: svc}
}

// CurateChunk appends a deduplicated curated checkpoint entry into STATE.md in
// spaceID when the space is agent_writable (or owned by the org).
func (c *SpacesAPECurator) CurateChunk(ctx context.Context, orgID, spaceID, chatID string, chunk agentloop.APECChunk) error {
	if c == nil || c.spaces == nil || c.pool == nil || spaceID == "" || strings.TrimSpace(chunk.Summary) == "" {
		return nil
	}
	// Resolve an org admin viewer to perform system-level Space curation only on
	// agent_writable spaces.
	var agentWritable bool
	var actorUserID string
	err := c.pool.QueryRow(ctx, `
		SELECT s.agent_writable,
		       COALESCE(
		           (SELECT u.id::text FROM users u WHERE u.org_id = s.org_id AND u.role = 'admin' AND u.active = true ORDER BY u.created_at ASC LIMIT 1),
		           s.owner_user_id::text
		       )
		FROM spaces s
		WHERE s.id = $1::uuid AND s.org_id = $2::uuid AND s.deleted_at IS NULL`,
		spaceID, orgID,
	).Scan(&agentWritable, &actorUserID)
	if err != nil {
		if err == pgx.ErrNoRows {
			return nil
		}
		return err
	}
	if !agentWritable || actorUserID == "" {
		return nil
	}

	viewer := spaces.Viewer{
		OrgID:  orgID,
		UserID: actorUserID,
		Role:   "admin",
	}

	marker := fmt.Sprintf("<!-- apec:%s:%d -->", chatID, chunk.Index)
	entry := fmt.Sprintf("\n\n%s\n### Thread `%s` · Chunk #%d\n\n%s\n", marker, chatID, chunk.Index, strings.TrimSpace(chunk.Summary))

	// Look up existing STATE.md in the root of spaceID.
	var docID string
	err = c.pool.QueryRow(ctx, `
		SELECT id::text
		FROM space_documents
		WHERE space_id = $1::uuid AND folder_id IS NULL AND deleted_at IS NULL
		  AND lower(filename) = lower($2)
		LIMIT 1`,
		spaceID, curatorStateFilename,
	).Scan(&docID)
	if err != nil && err != pgx.ErrNoRows {
		return err
	}

	if docID == "" {
		initial := "# Team State (Curated Memory)\n\nAutomatically curated from completed APEC thread checkpoints." + entry
		_, err = c.spaces.CreateMarkdownDocument(ctx, viewer, spaceID, spaces.CreateMarkdownInput{
			Title:    "Team State",
			Filename: curatorStateFilename,
			Content:  initial,
			Note:     fmt.Sprintf("APEC curator: initial entry from thread %s chunk #%d", chatID, chunk.Index),
		})
		return err
	}

	existing, err := c.spaces.ReadDocumentMarkdown(ctx, orgID, actorUserID, true, docID, nil, nil, 0)
	if err != nil {
		return err
	}
	if strings.Contains(existing.Content, marker) {
		// Idempotent: already curated on an earlier retry.
		return nil
	}
	updated := strings.TrimRight(existing.Content, "\n") + entry
	_, err = c.spaces.SaveMarkdownContent(ctx, viewer, spaceID, docID, spaces.SaveMarkdownInput{
		Content:  updated,
		Note:     fmt.Sprintf("APEC curator: thread %s chunk #%d", chatID, chunk.Index),
		Coalesce: true,
	})
	return err
}
