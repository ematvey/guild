package spaces

import (
	"context"
	"errors"
	"net/http"
	"time"
)

// ErrStaleVersion is returned when an ingestion or status update targets a document version
// that is no longer the document's current_version_id (or when the document was deleted).
var ErrStaleVersion = errors.New("stale document version")

// ErrConflict is returned when an optimistic concurrency guard fails (HTTP 409 Conflict).
var ErrConflict = errors.New("conflict")

// Space kind values distinguishing standalone Spaces from Project-owned workspace Spaces.
const (
	KindStandalone = "standalone"
	KindProject    = "project"
)

// Visibility is a Space's base visibility ("private" or "org").
type Visibility string

const (
	VisibilityPrivate Visibility = "private"
	VisibilityOrg     Visibility = "org"
)

// DocumentStatus tracks the ingestion lifecycle of a SpaceDocument.
type DocumentStatus string

const (
	StatusPending    DocumentStatus = "pending"
	StatusConverting DocumentStatus = "converting"
	StatusEmbedding  DocumentStatus = "embedding"
	StatusReady      DocumentStatus = "ready"
	StatusFailed     DocumentStatus = "failed"
)

// ReindexStatus tracks an organization-wide reindex operation.
type ReindexStatus string

const (
	ReindexIdle    ReindexStatus = "idle"
	ReindexRunning ReindexStatus = "running"
	ReindexFailed  ReindexStatus = "failed"
)

// Organization Space creation policy values.
const (
	CreationPolicyAdmins  = "admins"
	CreationPolicyMembers = "members"
)

// PDF OCR modes for Docling document conversion.
const (
	OCRModeAuto   = "auto"
	OCRModeAlways = "always"
	OCRModeOff    = "off"
)

const (
	// NotifyChannelSpaces is the Core NATS / PG notification channel for Space events.
	NotifyChannelSpaces = "guild_spaces"

	// NotifyChannel is an alias for NotifyChannelSpaces.
	NotifyChannel = NotifyChannelSpaces

	// DefaultMaxFileSizeBytes is the default per-file upload limit (50 MiB).
	DefaultMaxFileSizeBytes int64 = 50 * 1024 * 1024

	// MaxAssetSizeBytes is the maximum size of an inline image asset uploaded to a Space (15 MiB).
	MaxAssetSizeBytes int64 = 15 * 1024 * 1024

	// PreviewTokenTTLSeconds is the lifetime of a signed document preview token.
	PreviewTokenTTLSeconds = 600

	// Validation limits.
	MaxSpaceName     = 120
	MaxSpaceDesc     = 1000
	MaxFolderName    = 160
	MaxDocumentTitle = 240

	// Search limits.
	DefaultSearchLimit = 10
	MaxSearchLimit     = 30

	// DefaultReadMaxChars caps the default character count returned by ReadDocumentMarkdown.
	DefaultReadMaxChars = 24000
)

// Viewer identifies the Member inspecting, authoring, or searching Spaces.
type Viewer struct {
	OrgID  string
	UserID string
	Email  string
	Role   string
}

// IsAdmin reports whether Viewer holds the organization admin role.
func (v Viewer) IsAdmin() bool { return v.Role == "admin" }

// Embedder computes dense vector embeddings for text chunks or queries.
// Satisfied by Guild Gateway's embedding client without introducing circular imports.
type Embedder interface {
	Embed(ctx context.Context, orgID, userID, model string, inputs []string, dimensions int) ([][]float32, error)
}

// RerankResult holds one reranked candidate index and its relevance score.
type RerankResult struct {
	Index          int     `json:"index"`
	RelevanceScore float64 `json:"relevance_score"`
}

// Reranker scores candidate passages against a search query (e.g. cross-encoder /v1/rerank).
type Reranker interface {
	Rerank(ctx context.Context, orgID, userID, model, query string, documents []string, topN int) ([]RerankResult, error)
}

// TextCompleter runs short text completions for contextual chunk situating and listwise reranking.
type TextCompleter interface {
	CompleteText(ctx context.Context, orgID, userID, model, systemPrompt, userPrompt string, maxTokens int) (string, error)
}

// IngestDispatcher schedules durable document ingestion and reindex jobs.
// Satisfied by Restate's ingress client in production; nil falls back to in-process goroutines.
type IngestDispatcher interface {
	DispatchIngest(ctx context.Context, job IngestJob) error
	DispatchReindex(ctx context.Context, job ReindexJob) error
}

// VisionCaptioner produces a Markdown visual description for an uploaded image using a configured VLM route.
type VisionCaptioner func(ctx context.Context, orgID, userID, route, contentType string, data []byte) (string, error)

// IngestJob identifies a single document version to convert, chunk, embed, and index.
type IngestJob struct {
	OrgID       string `json:"org_id"`
	SpaceID     string `json:"space_id"`
	DocumentID  string `json:"document_id"`
	VersionID   string `json:"version_id"`
	VersionNum  int    `json:"version_num"`
	UserID      string `json:"user_id"`
	SkipConvert bool   `json:"skip_convert,omitempty"`
}

// ReindexJob identifies an org-wide, space-wide, or single-document reindex operation.
type ReindexJob struct {
	OrgID      string `json:"org_id"`
	UserID     string `json:"user_id"`
	SpaceID    string `json:"space_id,omitempty"`
	DocumentID string `json:"document_id,omitempty"`
}

// SpaceNotifyEvent is published on NotifyChannelSpaces ("guild_spaces") after mutations.
type SpaceNotifyEvent struct {
	OrgID      string `json:"org_id"`
	SpaceID    string `json:"space_id,omitempty"`
	DocumentID string `json:"document_id,omitempty"`
	Action     string `json:"action,omitempty"`
	Status     string `json:"status,omitempty"`
}

// Space represents a row in the spaces table.
type Space struct {
	ID                   string     `json:"id"`
	OrgID                string     `json:"org_id"`
	OwnerUserID          string     `json:"owner_user_id"`
	OwnerLabel           string     `json:"owner_label,omitempty"`
	Name                 string     `json:"name"`
	Description          string     `json:"description"`
	Kind                 string     `json:"kind"` // "standalone" | "project"
	Visibility           Visibility `json:"visibility"`
	AccessLevel          string     `json:"access_level,omitempty"` // "owner" | "admin" | "edit" | "read"
	CanEdit              bool       `json:"can_edit"`
	CanDelete            bool       `json:"can_delete"`
	CanPermanentlyDelete bool       `json:"can_permanently_delete,omitempty"`
	DeletedDocumentCount int        `json:"deleted_document_count,omitempty"`
	DeletedAt            *time.Time `json:"deleted_at,omitempty"`
	DeletedBy            *string    `json:"deleted_by,omitempty"`
	DeletedByName        string     `json:"deleted_by_name,omitempty"`
	CreatedAt            string     `json:"created_at"`
	UpdatedAt            string     `json:"updated_at"`
}

// SpaceSummary is the wire representation for space_list WS frames and list/detail APIs.
type SpaceSummary struct {
	ID                   string     `json:"id"`
	OrgID                string     `json:"org_id"`
	OwnerUserID          string     `json:"owner_user_id"`
	OwnerLabel           string     `json:"owner_label"`
	Name                 string     `json:"name"`
	Description          string     `json:"description"`
	Kind                 string     `json:"kind"` // "standalone" | "project"
	Visibility           Visibility `json:"visibility"`
	AccessLevel          string     `json:"access_level"` // "owner" | "admin" | "edit" | "read"
	CanEdit              bool       `json:"can_edit"`
	CanDelete            bool       `json:"can_delete"`
	CanPermanentlyDelete bool       `json:"can_permanently_delete,omitempty"`
	CanManage            bool       `json:"can_manage"`
	AutoSearch           bool       `json:"auto_search"`
	AgentWritable        bool       `json:"agent_writable"`
	AccessSummary        string     `json:"access_summary"`
	DocumentCount        int        `json:"document_count"`
	IndexingCount        int        `json:"indexing_count"`
	FailedCount          int        `json:"failed_count"`
	DeletedDocumentCount int        `json:"deleted_document_count,omitempty"`
	TotalSizeBytes       int64      `json:"total_size_bytes"`
	DeletedAt            *time.Time `json:"deleted_at,omitempty"`
	DeletedBy            *string    `json:"deleted_by,omitempty"`
	DeletedByName        string     `json:"deleted_by_name,omitempty"`
	CreatedAt            string     `json:"created_at"`
	UpdatedAt            string     `json:"updated_at"`
}

// SpaceAsset represents an inline image asset uploaded to a Space.
type SpaceAsset struct {
	ID          string  `json:"id"`
	OrgID       string  `json:"org_id"`
	SpaceID     string  `json:"space_id"`
	DocumentID  *string `json:"document_id"`
	Filename    string  `json:"filename"`
	ContentType string  `json:"content_type"`
	SizeBytes   int64   `json:"size_bytes"`
	SHA256      string  `json:"sha256"`
	S3Key       string  `json:"-"`
	URL         string  `json:"url"`
	CreatedAt   string  `json:"created_at"`
}

// DocumentBacklink represents an inbound document link from another document in the same Space.
type DocumentBacklink struct {
	ID        string  `json:"id"`
	Title     string  `json:"title"`
	Filename  string  `json:"filename"`
	FolderID  *string `json:"folder_id"`
	UpdatedAt string  `json:"updated_at"`
}

// SpaceFolder represents a hierarchical folder inside a Space.
type SpaceFolder struct {
	ID        string  `json:"id"`
	OrgID     string  `json:"org_id"`
	SpaceID   string  `json:"space_id"`
	ParentID  *string `json:"parent_id"`
	Name      string  `json:"name"`
	SortOrder int     `json:"sort_order"`
	CreatedBy string  `json:"created_by"`
	CreatedAt string  `json:"created_at"`
	UpdatedAt string  `json:"updated_at"`
}

// SpaceDocument represents a versioned document inside a Space.
type SpaceDocument struct {
	ID                string         `json:"id"`
	OrgID             string         `json:"org_id"`
	SpaceID           string         `json:"space_id"`
	FolderID          *string        `json:"folder_id"`
	Title             string         `json:"title"`
	Filename          string         `json:"filename"`
	ContentType       string         `json:"content_type"`
	FileExt           string         `json:"file_ext"`
	IsMarkdown        bool           `json:"is_markdown"`
	CurrentVersionID  *string        `json:"current_version_id"`
	CurrentVersionNum int            `json:"current_version_num"`
	SizeBytes         int64          `json:"size_bytes"`
	SHA256            string         `json:"sha256"`
	Status            DocumentStatus `json:"status"`
	StatusMessage     string         `json:"status_message"`
	ChunkCount        int            `json:"chunk_count"`
	PageCount         int            `json:"page_count"`
	EmbeddingModel    string         `json:"embedding_model"`
	EmbeddingDims     int            `json:"embedding_dims"`
	SortOrder         int            `json:"sort_order"`
	CreatedBy         string         `json:"created_by"`
	CreatedByName     string         `json:"created_by_name,omitempty"`
	UpdatedBy         string         `json:"updated_by"`
	UpdatedByName     string         `json:"updated_by_name,omitempty"`
	DeletedAt         *time.Time     `json:"deleted_at,omitempty"`
	DeletedBy         *string        `json:"deleted_by,omitempty"`
	DeletedByName     string         `json:"deleted_by_name,omitempty"`
	CreatedAt         string         `json:"created_at"`
	UpdatedAt         string         `json:"updated_at"`
}

// SpaceDocumentVersion represents one immutable version of a SpaceDocument.
type SpaceDocumentVersion struct {
	ID            string `json:"id"`
	OrgID         string `json:"org_id"`
	SpaceID       string `json:"space_id"`
	DocumentID    string `json:"document_id"`
	VersionNum    int    `json:"version_num"`
	Filename      string `json:"filename"`
	ContentType   string `json:"content_type"`
	SizeBytes     int64  `json:"size_bytes"`
	SHA256        string `json:"sha256"`
	OriginalS3Key string `json:"original_s3_key"`
	MarkdownS3Key string `json:"markdown_s3_key"`
	Note          string `json:"note"`
	CreatedBy     string `json:"created_by"`
	CreatedByName string `json:"created_by_name,omitempty"`
	CreatedAt     string `json:"created_at"`
}

// ChunkBBox represents a normalized [0..1] bounding box in top-left PDF page space.
type ChunkBBox struct {
	Page int     `json:"page"`
	L    float64 `json:"l"`
	T    float64 `json:"t"`
	R    float64 `json:"r"`
	B    float64 `json:"b"`
}

// TextSpanBBox pairs an extracted element's text with its normalized page bounding box.
type TextSpanBBox struct {
	Text string    `json:"text"`
	Page int       `json:"page"`
	BBox ChunkBBox `json:"bbox"`
}

// SpaceChunk represents one indexed chunk stored in space_chunks.
type SpaceChunk struct {
	ID             string      `json:"id"`
	OrgID          string      `json:"org_id"`
	SpaceID        string      `json:"space_id"`
	DocumentID     string      `json:"document_id"`
	VersionID      string      `json:"version_id"`
	ChunkIndex     int         `json:"chunk_index"`
	ParentIndex    int         `json:"parent_index"`
	ParentContent  string      `json:"parent_content,omitempty"`
	ContextPrefix  string      `json:"context_prefix,omitempty"`
	BBoxes         []ChunkBBox `json:"bboxes,omitempty"`
	HeadingPath    string      `json:"heading_path"`
	PageNumber     *int        `json:"page_number"`
	CharStart      int         `json:"char_start"`
	CharEnd        int         `json:"char_end"`
	TokenCount     int         `json:"token_count"`
	Content        string      `json:"content"`
	EmbeddingModel string      `json:"embedding_model"`
	EmbeddingDims  int         `json:"embedding_dims"`
	CreatedAt      string      `json:"created_at"`
}

// ChunkDraft is an in-memory chunk produced by ChunkMarkdown before persistence.
type ChunkDraft struct {
	ChunkIndex    int         `json:"chunk_index"`
	ParentIndex   int         `json:"parent_index"`
	ParentContent string      `json:"parent_content,omitempty"`
	ContextPrefix string      `json:"context_prefix,omitempty"`
	BBoxes        []ChunkBBox `json:"bboxes,omitempty"`
	HeadingPath   string      `json:"heading_path"`
	PageNumber    *int        `json:"page_number"`
	CharStart     int         `json:"char_start"`
	CharEnd       int         `json:"char_end"`
	TokenCount    int         `json:"token_count"`
	Content       string      `json:"content"`
	Embedding     []float32   `json:"-"`
}

// ChunksPageResponse is returned by paginated document chunk endpoints.
type ChunksPageResponse struct {
	Chunks []SpaceChunk `json:"chunks"`
	Total  int          `json:"total"`
	Offset int          `json:"offset"`
	Limit  int          `json:"limit"`
}

// SpaceDetail is returned by GET /api/v1/spaces/{id}.
type SpaceDetail struct {
	Space     SpaceSummary    `json:"space"`
	Folders   []SpaceFolder   `json:"folders"`
	Documents []SpaceDocument `json:"documents"`
}

// SpaceDocumentDraft holds an author's unpublished autosaved edits for a SpaceDocument.
type SpaceDocumentDraft struct {
	DocumentID     string `json:"document_id"`
	UserID         string `json:"user_id"`
	Title          string `json:"title"`
	Content        string `json:"content"`
	BaseVersionNum int    `json:"base_version_num"`
	BaseUpdatedAt  string `json:"base_updated_at,omitempty"`
	UpdatedAt      string `json:"updated_at"`
}

// DocumentDraft is an alias for SpaceDocumentDraft.
type DocumentDraft = SpaceDocumentDraft

// ReorderTreeItemInput moves a folder or document to target_parent_id (nil = space root)
// and persists explicit sibling sort_order values in a single transaction.
type ReorderTreeItemInput struct {
	Kind           string   `json:"kind"` // "folder" | "document"
	ID             string   `json:"id"`
	TargetParentID *string  `json:"target_parent_id"`
	OrderedIDs     []string `json:"ordered_ids"`
}

// SaveDraftInput updates a viewer's unpublished draft for a SpaceDocument.
type SaveDraftInput struct {
	Title          string `json:"title"`
	Content        string `json:"content"`
	BaseVersionNum int    `json:"base_version_num,omitempty"`
	BaseUpdatedAt  string `json:"base_updated_at,omitempty"`
}

// DocumentDetail is returned by GET /api/v1/spaces/{id}/documents/{docId} and GET /api/v1/spaces/documents/{docId}.
type DocumentDetail struct {
	Document             SpaceDocument          `json:"document"`
	SpaceName            string                 `json:"space_name"`
	CanEdit              bool                   `json:"can_edit"`
	CanDelete            bool                   `json:"can_delete"`
	CanPermanentlyDelete bool                   `json:"can_permanently_delete,omitempty"`
	Versions             []SpaceDocumentVersion `json:"versions"`
	MarkdownContent      string                 `json:"markdown_content"`
	ChunksPreview        []SpaceChunk           `json:"chunks_preview"`
	Backlinks            []DocumentBacklink     `json:"backlinks"`
	Draft                *SpaceDocumentDraft    `json:"draft,omitempty"`
}

// DocumentReadResult is returned by Service.ReadDocumentMarkdown for agent tools and viewers.
type DocumentReadResult struct {
	DocumentID string `json:"document_id"`
	SpaceID    string `json:"space_id"`
	SpaceName  string `json:"space_name"`
	Title      string `json:"title"`
	Filename   string `json:"filename"`
	VersionNum int    `json:"version_num"`
	ChunkCount int    `json:"chunk_count"`
	PageCount  int    `json:"page_count"`
	StartChunk int    `json:"start_chunk"`
	EndChunk   int    `json:"end_chunk"`
	Content    string `json:"content"`
	Truncated  bool   `json:"truncated"`
}

// SearchRequest specifies filters and query parameters for hybrid Space search.
type SearchRequest struct {
	Query           string   `json:"query"`
	SpaceIDs        []string `json:"space_ids,omitempty"`
	IncludeSpaceIDs []string `json:"include_space_ids,omitempty"`
	ProjectSpaceID  string   `json:"project_space_id,omitempty"`
	FolderIDs       []string `json:"folder_ids,omitempty"`
	DocumentIDs     []string `json:"document_ids,omitempty"`
	Limit           int      `json:"limit,omitempty"`
	Mode            string   `json:"mode,omitempty"` // "" | "hybrid" | "fts" | "vector"
	AutoSearchOnly  bool     `json:"auto_search_only,omitempty"`
}

// SearchHit is one ranked chunk returned by hybrid Space search.
type SearchHit struct {
	ChunkID       string      `json:"chunk_id"`
	DocumentID    string      `json:"document_id"`
	SpaceID       string      `json:"space_id"`
	SpaceName     string      `json:"space_name"`
	Title         string      `json:"title"`
	Filename      string      `json:"filename"`
	HeadingPath   string      `json:"heading_path"`
	PageNumber    *int        `json:"page_number"`
	ChunkIndex    int         `json:"chunk_index"`
	ParentIndex   int         `json:"parent_index"`
	ParentContent string      `json:"parent_content,omitempty"`
	ContextPrefix string      `json:"context_prefix,omitempty"`
	BBoxes        []ChunkBBox `json:"bboxes,omitempty"`
	Content       string      `json:"content"`
	Snippet       string      `json:"snippet"`
	Score         float64     `json:"score"`
	RerankScore   *float64    `json:"rerank_score,omitempty"`
	MatchMode     string      `json:"match_mode"` // "hybrid" | "fts" | "vector"
}

// SearchResponse is returned by POST /api/v1/spaces/search.
type SearchResponse struct {
	Query string      `json:"query"`
	Mode  string      `json:"mode"`
	Hits  []SearchHit `json:"hits"`
	Total int         `json:"total"`
}

// OrgSpaceSettings holds per-organization RAG Spaces configuration and reindex status.
type OrgSpaceSettings struct {
	OrgID                 string        `json:"org_id"`
	EmbeddingModelRoute   string        `json:"embedding_model_route"`
	EmbeddingDimensions   int           `json:"embedding_dimensions"`
	VisionModelRoute      string        `json:"vision_model_route"`
	RerankModelRoute      string        `json:"rerank_model_route"`
	ContextModelRoute     string        `json:"context_model_route"`
	MinRelevanceScore     float64       `json:"min_relevance_score"`
	OCRMode               string        `json:"ocr_mode"`
	CaptionEmbeddedImages bool          `json:"caption_embedded_images"`
	MaxFileSizeBytes      int64         `json:"max_file_size_bytes"`
	StorageQuotaBytes     int64         `json:"storage_quota_bytes"`
	CreationPolicy        string        `json:"creation_policy"`
	ReindexStatus         ReindexStatus `json:"reindex_status"`
	ReindexTotal          int           `json:"reindex_total"`
	ReindexCompleted      int           `json:"reindex_completed"`
	ReindexError          string        `json:"reindex_error"`
	UpdatedAt             string        `json:"updated_at"`
}

// UpdateOrgSettingsInput updates mutable fields on org_space_settings.
type UpdateOrgSettingsInput struct {
	EmbeddingModelRoute   *string  `json:"embedding_model_route,omitempty"`
	EmbeddingDimensions   *int     `json:"embedding_dimensions,omitempty"`
	VisionModelRoute      *string  `json:"vision_model_route,omitempty"`
	RerankModelRoute      *string  `json:"rerank_model_route,omitempty"`
	ContextModelRoute     *string  `json:"context_model_route,omitempty"`
	MinRelevanceScore     *float64 `json:"min_relevance_score,omitempty"`
	OCRMode               *string  `json:"ocr_mode,omitempty"`
	CaptionEmbeddedImages *bool    `json:"caption_embedded_images,omitempty"`
	MaxFileSizeBytes      *int64   `json:"max_file_size_bytes,omitempty"`
	StorageQuotaBytes     *int64   `json:"storage_quota_bytes,omitempty"`
	CreationPolicy        *string  `json:"creation_policy,omitempty"`
}

// SpacePolicy describes whether the current Member may create Spaces under the organization's policy.
type SpacePolicy struct {
	CanCreate      bool   `json:"can_create"`
	CreationPolicy string `json:"creation_policy"`
}

// UploadDocumentInput holds inputs for uploading a file into a Space.
type UploadDocumentInput struct {
	FolderID     *string
	RelativePath string // Optional nested relative path for folder drag-and-drop (e.g. "specs/2026/rfc.pdf")
	Filename     string
	Title        string
	ContentType  string
	Data         []byte
	OnConflict   string // "version" (default) | "rename"
	Note         string
}

// UpdateSpaceInput holds mutable metadata and governance fields for PATCH /api/v1/spaces/{id}.
type UpdateSpaceInput struct {
	Name          *string     `json:"name,omitempty"`
	Description   *string     `json:"description,omitempty"`
	Visibility    *Visibility `json:"visibility,omitempty"`
	AutoSearch    *bool       `json:"auto_search,omitempty"`
	AgentWritable *bool       `json:"agent_writable,omitempty"`
	OwnerUserID   *string     `json:"owner_user_id,omitempty"`
}

// SaveMarkdownInput holds inputs for PUT /api/v1/spaces/{id}/documents/{docId}/content (and /markdown).
type SaveMarkdownInput struct {
	Content            string  `json:"content"`
	Note               string  `json:"note,omitempty"`
	Coalesce           bool    `json:"coalesce,omitempty"`
	ExpectedUpdatedAt  *string `json:"expected_updated_at,omitempty"`
	ExpectedVersionNum *int    `json:"expected_version_num,omitempty"`
}

// CreateMarkdownInput holds inputs for creating an inline Markdown document.
type CreateMarkdownInput struct {
	FolderID *string `json:"folder_id"`
	Title    string  `json:"title"`
	Filename string  `json:"filename"`
	Content  string  `json:"content"`
	Note     string  `json:"note"`
}

// UpdateDocumentMetaInput holds inputs for renaming or moving a document.
type UpdateDocumentMetaInput struct {
	Title     *string
	FolderID  *string
	SetFolder bool
}

// ConvertStepResult is returned by Service.ConvertVersion for durable workflow orchestration.
type ConvertStepResult struct {
	MarkdownS3Key string `json:"markdown_s3_key"`
	PageCount     int    `json:"page_count"`
	Engine        string `json:"engine"`
}

// IndexStepResult is returned by Service.EmbedAndIndexVersion for durable workflow orchestration.
type IndexStepResult struct {
	ChunkCount     int    `json:"chunk_count"`
	PageCount      int    `json:"page_count"`
	EmbeddingModel string `json:"embedding_model"`
	EmbeddingDims  int    `json:"embedding_dims"`
}

// APIError is a structured HTTP error for Spaces routes and services.
type APIError struct {
	Status  int
	Code    string
	Message string
	Details map[string]any
	Err     error
}

func (e *APIError) Error() string     { return e.Message }
func (e *APIError) HTTPStatus() int   { return e.Status }
func (e *APIError) ErrorCode() string { return e.Code }
func (e *APIError) Unwrap() error     { return e.Err }

func errBadRequest(msg string) *APIError {
	return &APIError{Status: http.StatusBadRequest, Code: "bad_request", Message: msg}
}

func errUnauthorized(msg string) *APIError {
	return &APIError{Status: http.StatusUnauthorized, Code: "unauthorized", Message: msg}
}

func errForbidden(msg string) *APIError {
	return &APIError{Status: http.StatusForbidden, Code: "forbidden", Message: msg}
}

func errNotFound(msg string) *APIError {
	return &APIError{Status: http.StatusNotFound, Code: "not_found", Message: msg}
}

func errConflict(code, msg string) *APIError {
	return &APIError{Status: http.StatusConflict, Code: code, Message: msg, Err: ErrConflict}
}

func errPayloadTooLarge(msg string) *APIError {
	return &APIError{Status: http.StatusRequestEntityTooLarge, Code: "payload_too_large", Message: msg}
}

func errInternal(msg string) *APIError {
	return &APIError{Status: http.StatusInternalServerError, Code: "internal", Message: msg}
}
