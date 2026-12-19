package restateexec

import (
	"fmt"

	"github.com/restatedev/sdk-go"
	"guild.dev/server/pkg/libraries"
)

const (
	ServiceLibraryIngest  = "LibraryIngestWorkflow"
	ServiceLibraryReindex = "LibraryReindexWorkflow"
)

// LibraryIngestWorkflow orchestrates durable document conversion, chunking,
// embedding, and indexing for a single LibraryDocumentVersion.
type LibraryIngestWorkflow struct {
	deps Deps
	cfg  Config
}

// Run converts the uploaded document (unless SkipConvert is set) and embeds/indexes
// its Markdown chunks. Terminal failures mark the document failed and return a
// Restate terminal error so the workflow does not infinite-loop.
func (w *LibraryIngestWorkflow) Run(ctx restate.WorkflowContext, job libraries.IngestJob) error {
	if w.deps.Libraries == nil {
		return badRequest("libraries service is unavailable", 503)
	}

	markFailed := func(reason string) {
		if w.deps.Libraries.Store() == nil {
			return
		}
		if len(reason) > 1000 {
			reason = reason[:1000]
		}
		_ = restate.RunVoid(ctx, func(rc restate.RunContext) error {
			return w.deps.Libraries.Store().SetDocumentStatus(
				rc,
				job.OrgID,
				job.LibraryID,
				job.DocumentID,
				libraries.StatusFailed,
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
		conv, err := restate.Run(ctx, func(rc restate.RunContext) (libraries.ConvertStepResult, error) {
			res, err := w.deps.Libraries.ConvertVersion(rc, job)
			if err != nil {
				return libraries.ConvertStepResult{}, err
			}
			if res == nil {
				return libraries.ConvertStepResult{}, nil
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

	_, err := restate.Run(ctx, func(rc restate.RunContext) (libraries.IndexStepResult, error) {
		res, err := w.deps.Libraries.EmbedAndIndexVersion(rc, job, mdKey, pageCount)
		if err != nil {
			return libraries.IndexStepResult{}, err
		}
		if res == nil {
			return libraries.IndexStepResult{}, nil
		}
		return *res, nil
	}, restate.WithName("embed-and-index"), restate.WithMaxRetryAttempts(3))
	if err != nil {
		markFailed(fmt.Sprintf("document indexing failed: %v", err))
		return restate.ToTerminalError(err)
	}

	return nil
}

// LibraryReindexWorkflow orchestrates durable organization-wide (or scoped) reindexing.
type LibraryReindexWorkflow struct {
	deps Deps
	cfg  Config
}

// Run executes RunOrgReindex inside a durable Restate step.
func (w *LibraryReindexWorkflow) Run(ctx restate.WorkflowContext, job libraries.ReindexJob) error {
	if w.deps.Libraries == nil {
		return badRequest("libraries service is unavailable", 503)
	}
	err := restate.RunVoid(ctx, func(rc restate.RunContext) error {
		return w.deps.Libraries.RunOrgReindex(rc, job)
	}, restate.WithName("run-org-reindex"), restate.WithMaxRetryAttempts(2))
	if err != nil {
		return restate.ToTerminalError(err)
	}
	return nil
}
