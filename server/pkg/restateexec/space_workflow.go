package restateexec

import (
	"fmt"

	"github.com/restatedev/sdk-go"
	"guild.dev/server/pkg/spaces"
)

const (
	ServiceSpaceIngest  = "SpaceIngestWorkflow"
	ServiceSpaceReindex = "SpaceReindexWorkflow"
)

// SpaceIngestWorkflow orchestrates durable document conversion, chunking,
// embedding, and indexing for a single SpaceDocumentVersion.
type SpaceIngestWorkflow struct {
	deps Deps
	cfg  Config
}

// Run converts the uploaded document (unless SkipConvert is set) and embeds/indexes
// its Markdown chunks. Terminal failures mark the document failed and return a
// Restate terminal error so the workflow does not infinite-loop.
func (w *SpaceIngestWorkflow) Run(ctx restate.WorkflowContext, job spaces.IngestJob) error {
	if w.deps.Spaces == nil {
		return badRequest("spaces service is unavailable", 503)
	}

	markFailed := func(reason string) {
		if w.deps.Spaces.Store() == nil {
			return
		}
		if len(reason) > 1000 {
			reason = reason[:1000]
		}
		_ = restate.RunVoid(ctx, func(rc restate.RunContext) error {
			return w.deps.Spaces.Store().SetDocumentStatus(
				rc,
				job.OrgID,
				job.SpaceID,
				job.DocumentID,
				spaces.StatusFailed,
				reason,
				nil,
				nil,
				job.VersionID,
			)
		}, restate.WithName("mark-document-failed"), restate.WithMaxRetryAttempts(2))
	}

	var mdKey string
	var pageCount int

	if !job.SkipConvert {
		conv, err := restate.Run(ctx, func(rc restate.RunContext) (spaces.ConvertStepResult, error) {
			res, err := w.deps.Spaces.ConvertVersion(rc, job)
			if err != nil {
				return spaces.ConvertStepResult{}, err
			}
			if res == nil {
				return spaces.ConvertStepResult{}, nil
			}
			return *res, nil
		}, restate.WithName("convert-document"), restate.WithMaxRetryAttempts(3))
		if err != nil {
			markFailed(fmt.Sprintf("document conversion failed: %v", err))
			return restate.ToTerminalError(err)
		}
		mdKey = conv.MarkdownS3Key
		pageCount = conv.PageCount
	}

	_, err := restate.Run(ctx, func(rc restate.RunContext) (spaces.IndexStepResult, error) {
		res, err := w.deps.Spaces.EmbedAndIndexVersion(rc, job, mdKey, pageCount)
		if err != nil {
			return spaces.IndexStepResult{}, err
		}
		if res == nil {
			return spaces.IndexStepResult{}, nil
		}
		return *res, nil
	}, restate.WithName("embed-and-index"), restate.WithMaxRetryAttempts(3))
	if err != nil {
		markFailed(fmt.Sprintf("document indexing failed: %v", err))
		return restate.ToTerminalError(err)
	}

	return nil
}

// SpaceReindexWorkflow orchestrates durable organization-wide (or scoped) reindexing.
type SpaceReindexWorkflow struct {
	deps Deps
	cfg  Config
}

// Run executes RunOrgReindex inside a durable Restate step.
func (w *SpaceReindexWorkflow) Run(ctx restate.WorkflowContext, job spaces.ReindexJob) error {
	if w.deps.Spaces == nil {
		return badRequest("spaces service is unavailable", 503)
	}
	err := restate.RunVoid(ctx, func(rc restate.RunContext) error {
		return w.deps.Spaces.RunOrgReindex(rc, job)
	}, restate.WithName("run-org-reindex"), restate.WithMaxRetryAttempts(2))
	if err != nil {
		return restate.ToTerminalError(err)
	}
	return nil
}
