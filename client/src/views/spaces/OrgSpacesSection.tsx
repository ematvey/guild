// Control Center admin page for `/org/spaces`:
//   1. RAG & Indexing Configuration card (embedding model route, dimensions,
//      optional vision captioning route, file size & storage quotas, and
//      org-wide re-index trigger with live progress bar).
//   2. Organization Spaces management table with Open & Delete actions.

import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { toast } from "sonner";
import {
  AlertCircleIcon,
  Delete02Icon,
  FloppyDiskIcon,
  Layers01Icon,
  LinkSquare02Icon,
  RefreshIcon,
  Robot01Icon,
  RotateCcwIcon,
  Share08Icon,
  Tick02Icon,
} from "@hugeicons/core-free-icons";
import { Icon } from "@guild/ui/components/icon";
import {
  AlertDialog,
  AlertDialogAction,
  AlertDialogCancel,
  AlertDialogContent,
  AlertDialogDescription,
  AlertDialogFooter,
  AlertDialogHeader,
  AlertDialogTitle,
} from "@guild/ui/components/alert-dialog";
import { Button } from "@guild/ui/components/button";
import { EmptyState } from "@guild/ui/components/empty-state";
import { FadeText } from "@guild/ui/components/fade-text";
import { Input } from "@guild/ui/components/input";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@guild/ui/components/select";
import { SkeletonForm, SkeletonRows } from "@guild/ui/components/skeleton";
import { Spinner } from "@guild/ui/components/spinner";
import { PageHeader } from "../../components/page-header";
import {
  deleteSpace,
  getOrgSpaceSettings,
  listOrgSpaces,
  restoreSpace,
  triggerOrgSpaceReindex,
  updateOrgSpaceSettings,
  type OCRMode,
  type OrgSpaceSettings,
  type SpaceCreationPolicy,
  type SpaceSummary,
} from "../../lib/api/spaces";
import { formatBytes } from "../../lib/format";
import { relativeTime } from "../../lib/relative-time";
import type { LLMModelRouteRow } from "../org/integrations/gateway-api";
import { useAdminLLMConfig } from "../org/integrations/llm-config-store";
import { Field } from "../settings/components/field";
import { AccessSummaryPill, resolveAccessSummary } from "./access-pill";
import { SpaceShareDialog } from "./SpaceShareDialog";
import { mergeSpaceEventOrgSpaces, subscribeSpaceEvents, useSpaces } from "./spaces-store";

const NONE_ROUTE = "__none__";
const BYTES_PER_MB = 1024 * 1024;
const BYTES_PER_GB = 1024 * 1024 * 1024;

const EMBEDDING_MODEL_RE =
  /(?:embed|bge-m3|bge-(?:large|base|small)|e5-(?:large|base|small|mistral)|gte-(?:large|base|small|qwen))/i;

export function isEmbeddingRoute(route: LLMModelRouteRow): boolean {
  const modalities = (route.modalities ?? []).map((m) => m.toLowerCase());
  if (modalities.includes("embedding") || modalities.includes("embeddings")) return true;
  if (isRerankRoute(route)) return false;
  const hay = `${route.alias} ${route.model} ${route.upstream_model}`;
  return EMBEDDING_MODEL_RE.test(hay);
}

function isVisionRoute(route: LLMModelRouteRow): boolean {
  const modalities = (route.modalities ?? []).map((m) => m.toLowerCase());
  return modalities.includes("image") || modalities.includes("vision");
}

function isRerankRoute(route: LLMModelRouteRow): boolean {
  const modalities = (route.modalities ?? []).map((m) => m.toLowerCase());
  if (modalities.includes("rerank") || modalities.includes("reranker")) return true;
  const hay = `${route.alias} ${route.model} ${route.upstream_model}`.toLowerCase();
  return hay.includes("rerank");
}

function normalizeOCRMode(mode: string | undefined): OCRMode {
  if (mode === "always" || mode === "off") return mode;
  return "auto";
}

function routeValue(route: LLMModelRouteRow): string {
  return route.alias || route.model;
}

export function routeLabel(route: LLMModelRouteRow): string {
  const alias = route.alias?.trim() ?? "";
  const model = route.model?.trim() ?? "";
  if (alias && model && alias.toLowerCase() !== model.toLowerCase()) {
    return `${alias} (${model})`;
  }
  return alias || model;
}

export function filterEmbeddingRoutes(
  routes: LLMModelRouteRow[],
  providerProtocolByName: ReadonlyMap<string, string>,
): LLMModelRouteRow[] {
  return routes
    .filter((r) => {
      if (!r.enabled || !isEmbeddingRoute(r)) return false;
      const protocol = providerProtocolByName.get(r.provider);
      return protocol !== "anthropic";
    })
    .sort((a, b) => routeValue(a).localeCompare(routeValue(b)));
}

export function OrgSpacesSection({
  showDeleted: controlledShowDeleted,
  onToggleShowDeleted,
  onOpenSpace,
}: {
  showDeleted?: boolean;
  onToggleShowDeleted?: (next: boolean) => void;
  onOpenSpace?: (spaceId: string, opts?: { showDeleted?: boolean }) => void;
}) {
  const { providers: llmProviders, routes: llmRoutes } = useAdminLLMConfig();
  const { spaces: liveSpaces, deletedSpaces: liveDeletedSpaces, ready: liveSpacesReady } = useSpaces();

  const [uncontrolledShowDeleted, setUncontrolledShowDeleted] = useState(false);
  const showDeleted = controlledShowDeleted !== undefined ? controlledShowDeleted : uncontrolledShowDeleted;
  const toggleShowDeleted = () => {
    const next = !showDeleted;
    if (onToggleShowDeleted) onToggleShowDeleted(next);
    else setUncontrolledShowDeleted(next);
  };

  const [settings, setSettings] = useState<OrgSpaceSettings | null>(null);
  const [seededSpaces, setSeededSpaces] = useState<SpaceSummary[] | null>(null);
  const spaces = useMemo(() => {
    if (liveSpacesReady) {
      return showDeleted ? [...liveSpaces, ...liveDeletedSpaces] : liveSpaces.filter((s) => !s.deleted_at);
    }
    if (!seededSpaces) return null;
    return showDeleted ? seededSpaces : seededSpaces.filter((s) => !s.deleted_at);
  }, [showDeleted, liveSpacesReady, liveSpaces, liveDeletedSpaces, seededSpaces]);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<string | null>(null);

  // Editable form state
  const [embeddingRoute, setEmbeddingRoute] = useState("");
  const [embeddingDims, setEmbeddingDims] = useState("0");
  const [visionRoute, setVisionRoute] = useState("");
  const [rerankRoute, setRerankRoute] = useState("");
  const [contextRoute, setContextRoute] = useState("");
  const [ocrMode, setOcrMode] = useState<OCRMode>("auto");
  const [minRelevanceScore, setMinRelevanceScore] = useState("0");
  const [captionEmbeddedImages, setCaptionEmbeddedImages] = useState(false);
  const [creationPolicy, setCreationPolicy] = useState<SpaceCreationPolicy>("admins");
  const [maxFileMb, setMaxFileMb] = useState("50");
  const [quotaGb, setQuotaGb] = useState("0");
  const formDirtyRef = useRef(false);

  const [saving, setSaving] = useState(false);
  const [reindexing, setReindexing] = useState(false);
  const [shareTarget, setShareTarget] = useState<SpaceSummary | null>(null);
  const [deleteTarget, setDeleteTarget] = useState<SpaceSummary | null>(null);
  const [deleting, setDeleting] = useState(false);
  const [permanentDeleteTarget, setPermanentDeleteTarget] = useState<SpaceSummary | null>(null);
  const [permanentDeleting, setPermanentDeleting] = useState(false);
  const [restoringId, setRestoringId] = useState<string | null>(null);

  const hydrateForm = useCallback((st: OrgSpaceSettings) => {
    setEmbeddingRoute(st.embedding_model_route || "");
    setEmbeddingDims(String(st.embedding_dimensions || 0));
    setVisionRoute(st.vision_model_route || "");
    setRerankRoute(st.rerank_model_route || "");
    setContextRoute(st.context_model_route || "");
    setOcrMode(normalizeOCRMode(st.ocr_mode));
    setMinRelevanceScore(st.min_relevance_score > 0 ? String(Math.round(st.min_relevance_score * 1000) / 1000) : "0");
    setCaptionEmbeddedImages(Boolean(st.caption_embedded_images));
    setCreationPolicy(st.creation_policy === "members" ? "members" : "admins");
    setMaxFileMb(String(Math.max(1, Math.round((st.max_file_size_bytes || 50 * BYTES_PER_MB) / BYTES_PER_MB))));
    setQuotaGb(
      st.storage_quota_bytes > 0 ? String(Math.round((st.storage_quota_bytes / BYTES_PER_GB) * 10) / 10) : "0",
    );
    formDirtyRef.current = false;
  }, []);

  const loadAll = useCallback(
    async (syncForm: boolean) => {
      try {
        const [st, rows] = await Promise.all([getOrgSpaceSettings(), listOrgSpaces({ includeDeleted: true })]);
        setSettings(st);
        setSeededSpaces(rows);
        if (syncForm && !formDirtyRef.current) hydrateForm(st);
        setError(null);
      } catch (err: unknown) {
        setError(err instanceof Error ? err.message : "Could not load organization space settings.");
      } finally {
        setLoading(false);
      }
    },
    [hydrateForm],
  );

  useEffect(() => {
    void loadAll(true);
  }, [loadAll]);

  // Apply authoritative space_event frames directly to settings and fallback spaces without HTTP refetches.
  useEffect(() => {
    return subscribeSpaceEvents((event) => {
      if (event.kind === "settings_updated" && event.settings && typeof event.settings === "object") {
        const nextSettings = event.settings as OrgSpaceSettings;
        setSettings(nextSettings);
        if (!formDirtyRef.current) {
          hydrateForm(nextSettings);
        }
        return;
      }
      setSeededSpaces((prev) => (prev ? mergeSpaceEventOrgSpaces(prev, event, { showDeleted: true }) : prev));
    });
  }, [hydrateForm]);

  const providerProtocolByName = useMemo(() => {
    const map = new Map<string, string>();
    for (const p of llmProviders) {
      map.set(p.provider, p.protocol);
    }
    return map;
  }, [llmProviders]);

  const sortedEmbeddingRoutes = useMemo(
    () => filterEmbeddingRoutes(llmRoutes, providerProtocolByName),
    [llmRoutes, providerProtocolByName],
  );

  const sortedVisionRoutes = useMemo(() => {
    const enabled = llmRoutes.filter((r) => r.enabled && !isEmbeddingRoute(r) && !isRerankRoute(r));
    return [...enabled].sort((a, b) => {
      const av = isVisionRoute(a) ? 0 : 1;
      const bv = isVisionRoute(b) ? 0 : 1;
      if (av !== bv) return av - bv;
      return routeValue(a).localeCompare(routeValue(b));
    });
  }, [llmRoutes]);

  const sortedRerankRoutes = useMemo(() => {
    const enabled = llmRoutes.filter((r) => r.enabled && (isRerankRoute(r) || !isEmbeddingRoute(r)));
    return [...enabled].sort((a, b) => {
      const ar = isRerankRoute(a) ? 0 : 1;
      const br = isRerankRoute(b) ? 0 : 1;
      if (ar !== br) return ar - br;
      return routeValue(a).localeCompare(routeValue(b));
    });
  }, [llmRoutes]);

  const sortedContextRoutes = useMemo(() => {
    const enabled = llmRoutes.filter((r) => r.enabled && !isEmbeddingRoute(r) && !isRerankRoute(r));
    return [...enabled].sort((a, b) => routeValue(a).localeCompare(routeValue(b)));
  }, [llmRoutes]);

  const embeddingRouteKnown =
    embeddingRoute === "" || sortedEmbeddingRoutes.some((r) => routeValue(r) === embeddingRoute);
  const visionRouteKnown = visionRoute === "" || sortedVisionRoutes.some((r) => routeValue(r) === visionRoute);
  const rerankRouteKnown = rerankRoute === "" || sortedRerankRoutes.some((r) => routeValue(r) === rerankRoute);
  const contextRouteKnown = contextRoute === "" || sortedContextRoutes.some((r) => routeValue(r) === contextRoute);

  const isDirty = useMemo(() => {
    if (!settings) return false;
    const savedEmbeddingRoute = settings.embedding_model_route || "";
    const savedEmbeddingDims = String(settings.embedding_dimensions || 0);
    const savedVisionRoute = settings.vision_model_route || "";
    const savedRerankRoute = settings.rerank_model_route || "";
    const savedContextRoute = settings.context_model_route || "";
    const savedOcrMode = normalizeOCRMode(settings.ocr_mode);
    const savedMinScore =
      settings.min_relevance_score > 0
        ? String(Math.round(settings.min_relevance_score * 1000) / 1000)
        : "0";
    const savedCaption = Boolean(settings.caption_embedded_images);
    const savedPolicy: SpaceCreationPolicy = settings.creation_policy === "members" ? "members" : "admins";
    const savedMaxFileMb = String(
      Math.max(1, Math.round((settings.max_file_size_bytes || 50 * BYTES_PER_MB) / BYTES_PER_MB)),
    );
    const savedQuotaGb =
      settings.storage_quota_bytes > 0
        ? String(Math.round((settings.storage_quota_bytes / BYTES_PER_GB) * 10) / 10)
        : "0";
    return (
      embeddingRoute !== savedEmbeddingRoute ||
      embeddingDims !== savedEmbeddingDims ||
      visionRoute !== savedVisionRoute ||
      rerankRoute !== savedRerankRoute ||
      contextRoute !== savedContextRoute ||
      ocrMode !== savedOcrMode ||
      minRelevanceScore !== savedMinScore ||
      captionEmbeddedImages !== savedCaption ||
      creationPolicy !== savedPolicy ||
      maxFileMb !== savedMaxFileMb ||
      quotaGb !== savedQuotaGb
    );
  }, [
    settings,
    embeddingRoute,
    embeddingDims,
    visionRoute,
    rerankRoute,
    contextRoute,
    ocrMode,
    minRelevanceScore,
    captionEmbeddedImages,
    creationPolicy,
    maxFileMb,
    quotaGb,
  ]);
  formDirtyRef.current = isDirty;

  const handleSaveSettings = async (e: React.FormEvent) => {
    e.preventDefault();
    const dimsNum = Math.max(0, Number.parseInt(embeddingDims.trim() || "0", 10) || 0);
    const maxMbNum = Math.max(1, Math.min(512, Number.parseFloat(maxFileMb.trim() || "50") || 50));
    const quotaGbNum = Math.max(0, Number.parseFloat(quotaGb.trim() || "0") || 0);
    const rawMinScore = Number.parseFloat(minRelevanceScore.trim() || "0");
    const clampedMinScore = Number.isFinite(rawMinScore) ? Math.max(0, Math.min(1, rawMinScore)) : 0;

    setSaving(true);
    try {
      const updated = await updateOrgSpaceSettings({
        embedding_model_route: embeddingRoute,
        embedding_dimensions: dimsNum,
        vision_model_route: visionRoute,
        rerank_model_route: rerankRoute,
        context_model_route: contextRoute,
        min_relevance_score: clampedMinScore,
        ocr_mode: ocrMode,
        caption_embedded_images: captionEmbeddedImages,
        creation_policy: creationPolicy,
        max_file_size_bytes: Math.round(maxMbNum * BYTES_PER_MB),
        storage_quota_bytes: Math.round(quotaGbNum * BYTES_PER_GB),
      });
      setSettings(updated);
      hydrateForm(updated);
      toast.success("Space settings saved");
    } catch (err: unknown) {
      toast.error("Could not save settings", {
        description: err instanceof Error ? err.message : String(err),
      });
    } finally {
      setSaving(false);
    }
  };

  const handleReindexAll = async () => {
    setReindexing(true);
    try {
      const res = await triggerOrgSpaceReindex();
      toast.success("Organization re-index started", {
        description: `Queued ${res.queued} ${res.queued === 1 ? "document" : "documents"} for re-indexing.`,
      });
      await loadAll(false);
    } catch (err: unknown) {
      toast.error("Could not start re-index", {
        description: err instanceof Error ? err.message : String(err),
      });
    } finally {
      setReindexing(false);
    }
  };

  const handleDeleteSpace = async () => {
    if (!deleteTarget) return;
    const target = deleteTarget;
    setDeleting(true);
    try {
      await deleteSpace(target.id);
      toast.success("Moved to trash", { description: target.name });
      setDeleteTarget(null);
      await loadAll(false);
    } catch (err: unknown) {
      toast.error("Could not move space to trash", {
        description: err instanceof Error ? err.message : String(err),
      });
    } finally {
      setDeleting(false);
    }
  };

  const handleRestoreSpace = async (space: SpaceSummary) => {
    setRestoringId(space.id);
    try {
      await restoreSpace(space.id);
      toast.success("Space restored", { description: space.name });
      await loadAll(false);
    } catch (err: unknown) {
      toast.error("Could not restore space", {
        description: err instanceof Error ? err.message : String(err),
      });
    } finally {
      setRestoringId(null);
    }
  };

  const handlePermanentDeleteSpace = async () => {
    if (!permanentDeleteTarget) return;
    const target = permanentDeleteTarget;
    setPermanentDeleting(true);
    try {
      await deleteSpace(target.id, { permanent: true });
      toast.success("Space permanently deleted", { description: target.name });
      setPermanentDeleteTarget(null);
      await loadAll(false);
    } catch (err: unknown) {
      toast.error("Could not permanently delete space", {
        description: err instanceof Error ? err.message : String(err),
      });
    } finally {
      setPermanentDeleting(false);
    }
  };

  const reindexPercent =
    settings && settings.reindex_total > 0
      ? Math.min(100, Math.round((settings.reindex_completed / settings.reindex_total) * 100))
      : 0;

  return (
    <section className="min-h-0 flex-1 overflow-y-auto overscroll-none" data-scrollable>
      <div className="work-page-content space-y-8 py-6 sm:py-10">
        <PageHeader
          title="Spaces"
          description="Configure organization-wide RAG embeddings, vision captioning, upload limits, and inspect all shared spaces."
        />

        {error && (
          <div className="flex items-center gap-2 rounded-lg border border-destructive/40 bg-destructive/10 px-4 py-3 text-sm text-destructive">
            <Icon icon={AlertCircleIcon} className="size-4 shrink-0" />
            <span>{error}</span>
          </div>
        )}

        {/* RAG & Indexing Configuration Card */}
        <div className="rounded-xl border border-border bg-card p-4 sm:p-6">
          <div className="mb-5 flex flex-wrap items-start justify-between gap-3">
            <div>
              <h2 className="text-base font-semibold text-foreground">RAG & Indexing Configuration</h2>
              <p className="mt-0.5 text-sm text-muted-foreground">
                Select model routes from the LLM Gateway for vector embeddings, reranking, contextual retrieval, vision
                captioning, and PDF OCR behavior.
              </p>
            </div>
            <Button
              type="button"
              variant="outline"
              size="sm"
              className="text-sm"
              disabled={loading || reindexing || settings?.reindex_status === "running"}
              onClick={() => void handleReindexAll()}
            >
              {reindexing || settings?.reindex_status === "running" ? (
                <Spinner className="size-3.5" />
              ) : (
                <Icon icon={RefreshIcon} className="size-3.5" />
              )}
              Re-index all spaces
            </Button>
          </div>

          {loading ? (
            <SkeletonForm />
          ) : (
            <form onSubmit={(e) => void handleSaveSettings(e)} className="space-y-5">
              <div className="grid grid-cols-1 gap-5 sm:grid-cols-2">
                <Field
                  label="Embedding Model Route"
                  hint={
                    sortedEmbeddingRoutes.length === 0
                      ? "No embedding routes enabled yet. Add an embedding model in LLM Gateway to enable semantic retrieval."
                      : "Used for hybrid semantic + keyword retrieval. Only embedding-capable routes are listed; leave as None for keyword FTS only."
                  }
                >
                  <Select
                    value={embeddingRoute || NONE_ROUTE}
                    onValueChange={(val) => {
                      formDirtyRef.current = true;
                      setEmbeddingRoute(val === NONE_ROUTE ? "" : val);
                    }}
                    disabled={saving}
                  >
                    <SelectTrigger className="w-full text-sm">
                      <SelectValue placeholder="None (keyword FTS only)" />
                    </SelectTrigger>
                    <SelectContent>
                      <SelectItem value={NONE_ROUTE} className="text-sm">
                        None (keyword FTS only)
                      </SelectItem>
                      {!embeddingRouteKnown && embeddingRoute && (
                        <SelectItem value={embeddingRoute} className="text-sm">
                          {llmRoutes.length > 0
                            ? `${embeddingRoute} (not an embedding route)`
                            : `${embeddingRoute} (configured)`}
                        </SelectItem>
                      )}
                      {sortedEmbeddingRoutes.map((route) => {
                        const val = routeValue(route);
                        return (
                          <SelectItem key={val} value={val} className="text-sm">
                            <span className="flex items-center gap-2">
                              <span>{routeLabel(route)}</span>
                              <span className="text-sm text-muted-foreground">· embedding</span>
                            </span>
                          </SelectItem>
                        );
                      })}
                    </SelectContent>
                  </Select>
                </Field>

                <Field
                  label="Embedding Dimensions"
                  hint="Optional dimension override for models that support Matryoshka truncation. Use 0 for model default."
                >
                  <Input
                    type="number"
                    min={0}
                    max={4096}
                    value={embeddingDims}
                    disabled={saving}
                    onChange={(e) => {
                      formDirtyRef.current = true;
                      setEmbeddingDims(e.target.value);
                    }}
                    className="text-sm"
                  />
                </Field>

                <Field
                  label="Vision Model Route"
                  hint="Optional VLM route used to generate searchable Markdown captions for uploaded images."
                >
                  <Select
                    value={visionRoute || NONE_ROUTE}
                    onValueChange={(val) => {
                      formDirtyRef.current = true;
                      setVisionRoute(val === NONE_ROUTE ? "" : val);
                    }}
                    disabled={saving}
                  >
                    <SelectTrigger className="w-full text-sm">
                      <SelectValue placeholder="None (skip image captioning)" />
                    </SelectTrigger>
                    <SelectContent>
                      <SelectItem value={NONE_ROUTE} className="text-sm">
                        None (skip image captioning)
                      </SelectItem>
                      {!visionRouteKnown && visionRoute && (
                        <SelectItem value={visionRoute} className="text-sm">
                          {visionRoute} (configured)
                        </SelectItem>
                      )}
                      {sortedVisionRoutes.map((route) => {
                        const val = routeValue(route);
                        const vision = isVisionRoute(route);
                        return (
                          <SelectItem key={val} value={val} className="text-sm">
                            <span className="flex items-center gap-2">
                              <span>{routeLabel(route)}</span>
                              {vision && <span className="text-sm text-muted-foreground">· vision</span>}
                            </span>
                          </SelectItem>
                        );
                      })}
                    </SelectContent>
                  </Select>
                </Field>

                <Field
                  label="Reranker Model Route"
                  hint="Cross-encoder (/v1/rerank) or LLM route for reranking hybrid search candidates."
                >
                  <Select
                    value={rerankRoute || NONE_ROUTE}
                    onValueChange={(val) => {
                      formDirtyRef.current = true;
                      setRerankRoute(val === NONE_ROUTE ? "" : val);
                    }}
                    disabled={saving}
                  >
                    <SelectTrigger className="w-full text-sm">
                      <SelectValue placeholder="None (RRF only)" />
                    </SelectTrigger>
                    <SelectContent>
                      <SelectItem value={NONE_ROUTE} className="text-sm">
                        None (RRF only)
                      </SelectItem>
                      {!rerankRouteKnown && rerankRoute && (
                        <SelectItem value={rerankRoute} className="text-sm">
                          {rerankRoute} (configured)
                        </SelectItem>
                      )}
                      {sortedRerankRoutes.map((route) => {
                        const val = routeValue(route);
                        const tagged = isRerankRoute(route);
                        return (
                          <SelectItem key={val} value={val} className="text-sm">
                            <span className="flex items-center gap-2">
                              <span>{routeLabel(route)}</span>
                              {tagged && <span className="text-sm text-muted-foreground">· rerank</span>}
                            </span>
                          </SelectItem>
                        );
                      })}
                    </SelectContent>
                  </Select>
                </Field>

                <Field
                  label="Contextual Retrieval Route"
                  hint="Optional fast LLM route for 1-sentence chunk context summaries during indexing."
                >
                  <Select
                    value={contextRoute || NONE_ROUTE}
                    onValueChange={(val) => {
                      formDirtyRef.current = true;
                      setContextRoute(val === NONE_ROUTE ? "" : val);
                    }}
                    disabled={saving}
                  >
                    <SelectTrigger className="w-full text-sm">
                      <SelectValue placeholder="Structural headers only (fast)" />
                    </SelectTrigger>
                    <SelectContent>
                      <SelectItem value={NONE_ROUTE} className="text-sm">
                        Structural headers only (fast)
                      </SelectItem>
                      {!contextRouteKnown && contextRoute && (
                        <SelectItem value={contextRoute} className="text-sm">
                          {contextRoute} (configured)
                        </SelectItem>
                      )}
                      {sortedContextRoutes.map((route) => {
                        const val = routeValue(route);
                        return (
                          <SelectItem key={val} value={val} className="text-sm">
                            {routeLabel(route)}
                          </SelectItem>
                        );
                      })}
                    </SelectContent>
                  </Select>
                </Field>

                <Field label="PDF OCR Mode" hint="Controls optical character recognition during PDF text extraction.">
                  <Select
                    value={ocrMode}
                    onValueChange={(val) => {
                      formDirtyRef.current = true;
                      setOcrMode(normalizeOCRMode(val));
                    }}
                    disabled={saving}
                  >
                    <SelectTrigger className="w-full text-sm">
                      <SelectValue />
                    </SelectTrigger>
                    <SelectContent>
                      <SelectItem value="auto" className="text-sm">
                        Auto (fast digital PDFs, OCR scanned)
                      </SelectItem>
                      <SelectItem value="always" className="text-sm">
                        Always run OCR
                      </SelectItem>
                      <SelectItem value="off" className="text-sm">
                        Off (embedded text only)
                      </SelectItem>
                    </SelectContent>
                  </Select>
                </Field>

                <Field label="Minimum Relevance Score" hint="0 = no cutoff; try 0.2 when reranking">
                  <Input
                    type="number"
                    min={0}
                    max={1}
                    step="0.05"
                    value={minRelevanceScore}
                    disabled={saving}
                    onChange={(e) => {
                      formDirtyRef.current = true;
                      setMinRelevanceScore(e.target.value);
                    }}
                    className="text-sm"
                  />
                </Field>

                <Field
                  label="Who can create spaces"
                  hint="Controls whether only organization admins or all members can create new spaces."
                >
                  <Select
                    value={creationPolicy}
                    onValueChange={(val) => {
                      formDirtyRef.current = true;
                      setCreationPolicy(val === "members" ? "members" : "admins");
                    }}
                    disabled={saving}
                  >
                    <SelectTrigger className="w-full text-sm">
                      <SelectValue />
                    </SelectTrigger>
                    <SelectContent>
                      <SelectItem value="admins" className="text-sm">
                        Admins only (default)
                      </SelectItem>
                      <SelectItem value="members" className="text-sm">
                        All organization members
                      </SelectItem>
                    </SelectContent>
                  </Select>
                </Field>

                <Field label="Max File Size (MB)" hint="Per-file upload ceiling (1–512 MB).">
                  <Input
                    type="number"
                    min={1}
                    max={512}
                    value={maxFileMb}
                    disabled={saving}
                    onChange={(e) => {
                      formDirtyRef.current = true;
                      setMaxFileMb(e.target.value);
                    }}
                    className="text-sm"
                  />
                </Field>

                <Field label="Storage Quota (GB)" hint="0 = unlimited organization storage.">
                  <Input
                    type="number"
                    min={0}
                    step="0.5"
                    value={quotaGb}
                    disabled={saving}
                    onChange={(e) => {
                      formDirtyRef.current = true;
                      setQuotaGb(e.target.value);
                    }}
                    className="text-sm"
                  />
                </Field>

                <div className="sm:col-span-2">
                  <label className="flex cursor-pointer items-start gap-2.5 rounded-lg border border-border bg-muted/20 p-3 text-sm transition-colors hover:bg-muted/35">
                    <input
                      type="checkbox"
                      checked={captionEmbeddedImages}
                      disabled={saving}
                      onChange={(e) => {
                        formDirtyRef.current = true;
                        setCaptionEmbeddedImages(e.target.checked);
                      }}
                      className="mt-0.5 size-4 shrink-0 rounded border-border accent-primary"
                    />
                    <span className="min-w-0 space-y-0.5">
                      <span className="block text-sm font-medium leading-snug text-foreground">
                        Caption Embedded Figures
                      </span>
                      <span className="block text-sm text-muted-foreground">
                        Describes charts &amp; diagrams inside PDFs/Office docs using Vision Model Route
                      </span>
                    </span>
                  </label>
                </div>
              </div>

              {/* Live Re-index Progress Bar */}
              {settings && (settings.reindex_status === "running" || settings.reindex_status === "failed") && (
                <div className="space-y-2 rounded-lg border border-border bg-muted/25 p-3.5">
                  <div className="flex flex-wrap items-center justify-between gap-2 text-sm">
                    <span className="flex items-center gap-1.5 font-medium text-foreground">
                      {settings.reindex_status === "running" ? (
                        <>
                          <Spinner className="size-3.5 text-amber-500" />
                          Re-indexing organization spaces…
                        </>
                      ) : (
                        <>
                          <Icon icon={AlertCircleIcon} className="size-3.5 text-destructive" />
                          Last re-index encountered errors
                        </>
                      )}
                    </span>
                    <span className="tabular-nums text-muted-foreground">
                      {settings.reindex_completed} / {settings.reindex_total} documents ({reindexPercent}%)
                    </span>
                  </div>
                  <div className="h-2 w-full overflow-hidden rounded-full bg-muted">
                    <div
                      className={`h-full transition-all ${
                        settings.reindex_status === "failed" ? "bg-destructive" : "bg-primary"
                      }`}
                      style={{ width: `${reindexPercent}%` }}
                    />
                  </div>
                  {settings.reindex_error && <p className="text-sm text-destructive">{settings.reindex_error}</p>}
                </div>
              )}

              <div className="flex items-center justify-end gap-2 border-t border-border pt-4">
                {isDirty && (
                  <Button
                    type="button"
                    variant="outline"
                    size="sm"
                    disabled={saving}
                    onClick={() => {
                      if (settings) hydrateForm(settings);
                    }}
                    className="text-sm"
                  >
                    Revert
                  </Button>
                )}
                <Button type="submit" size="sm" disabled={saving || !isDirty} className="text-sm">
                  {saving ? <Spinner className="size-3.5" /> : <Icon icon={FloppyDiskIcon} className="size-3.5" />}
                  Save Settings
                </Button>
              </div>
            </form>
          )}
        </div>

        {/* Organization Spaces Table */}
        <div className="space-y-3">
          <div className="flex flex-wrap items-center justify-between gap-2">
            <h2 className="text-base font-semibold text-foreground">Organization Spaces</h2>
            <div className="flex items-center gap-3">
              <Button
                type="button"
                variant={showDeleted ? "secondary" : "outline"}
                size="sm"
                onClick={toggleShowDeleted}
                aria-pressed={showDeleted}
                className="h-7 gap-1.5 px-2.5 text-sm"
              >
                <Icon icon={Delete02Icon} className="size-3.5" />
                <span>Show deleted</span>
                {showDeleted && <Icon icon={Tick02Icon} className="size-3.5" />}
              </Button>
              {spaces && (
                <span className="text-sm text-muted-foreground">
                  {spaces.length} {spaces.length === 1 ? "space" : "spaces"}
                </span>
              )}
            </div>
          </div>

          {spaces === null ? (
            <SkeletonRows rows={4} />
          ) : spaces.length === 0 ? (
            <div className="rounded-xl border border-border bg-card py-12">
              <EmptyState
                icon={Layers01Icon}
                title="No spaces in this organization"
                hint="Spaces created by members in Work will appear here for administration."
              />
            </div>
          ) : (
            <div data-scrollable className="overflow-x-auto rounded-xl border border-border bg-card">
              <table className="w-full border-collapse text-left">
                <thead>
                  <tr className="border-b border-border bg-muted/30 text-sm font-semibold uppercase tracking-wide text-muted-foreground">
                    <th className="min-w-44 px-4 py-2.5">Name</th>
                    <th className="whitespace-nowrap px-4 py-2.5">Owner</th>
                    <th className="whitespace-nowrap px-4 py-2.5">Access</th>
                    <th className="whitespace-nowrap px-4 py-2.5">Behavior</th>
                    <th className="whitespace-nowrap px-4 py-2.5 text-right">Documents</th>
                    <th className="whitespace-nowrap px-4 py-2.5 text-right">Failed</th>
                    <th className="whitespace-nowrap px-4 py-2.5 text-right">Size</th>
                    <th className="whitespace-nowrap px-4 py-2.5">Updated</th>
                    <th className="whitespace-nowrap px-4 py-2.5 text-right">Actions</th>
                  </tr>
                </thead>
                <tbody className="divide-y divide-border text-sm">
                  {spaces.map((space) => {
                    const isTrashed = Boolean(space.deleted_at);
                    const restoringThis = restoringId === space.id;
                    return (
                      <tr
                        key={space.id}
                        className={`transition-colors hover:bg-muted/20 ${isTrashed ? "bg-muted/15 text-muted-foreground" : ""}`}
                      >
                        <td className="max-w-xs px-4 py-3">
                          <div className="flex min-w-0 items-center gap-2">
                            <FadeText
                              as="div"
                              className={`font-medium ${isTrashed ? "text-foreground/80" : "text-foreground"}`}
                            >
                              {space.name}
                            </FadeText>
                            {isTrashed && (
                              <span className="shrink-0 text-sm font-medium text-destructive">· In trash</span>
                            )}
                          </div>
                          {space.description && (
                            <FadeText as="div" className="mt-0.5 text-sm text-muted-foreground">
                              {space.description}
                            </FadeText>
                          )}
                        </td>
                        <td className="whitespace-nowrap px-4 py-3 text-sm text-muted-foreground">
                          {space.owner_label || "—"}
                        </td>
                        <td className="whitespace-nowrap px-4 py-3">
                          <AccessSummaryPill label={resolveAccessSummary(space)} />
                        </td>
                        <td className="whitespace-nowrap px-4 py-3">
                          <div className="flex flex-wrap items-center gap-2 text-sm text-muted-foreground">
                            {space.agent_writable ? (
                              <span className="inline-flex items-center gap-1 text-foreground">
                                <Icon icon={Robot01Icon} className="size-3.5" />
                                Agent write
                              </span>
                            ) : (
                              <span>Read only</span>
                            )}
                          </div>
                        </td>
                        <td className="whitespace-nowrap px-4 py-3 text-right text-sm tabular-nums text-foreground">
                          {space.document_count}
                          {space.indexing_count > 0 && (
                            <span className="ml-1.5 text-sm text-amber-600 dark:text-amber-400">
                              ({space.indexing_count} indexing)
                            </span>
                          )}
                        </td>
                        <td className="whitespace-nowrap px-4 py-3 text-right text-sm tabular-nums">
                          {space.failed_count > 0 ? (
                            <span className="font-medium text-destructive">{space.failed_count}</span>
                          ) : (
                            <span className="text-muted-foreground">0</span>
                          )}
                        </td>
                        <td className="whitespace-nowrap px-4 py-3 text-right text-sm tabular-nums text-muted-foreground">
                          {formatBytes(space.total_size_bytes)}
                        </td>
                        <td className="whitespace-nowrap px-4 py-3 text-sm text-muted-foreground">
                          {isTrashed && space.deleted_at
                            ? `Deleted ${relativeTime(space.deleted_at)}`
                            : relativeTime(space.updated_at)}
                        </td>
                        <td className="whitespace-nowrap px-4 py-3 text-right">
                          <div className="inline-flex items-center justify-end gap-1">
                            {isTrashed ? (
                              <>
                                {onOpenSpace && (
                                  <Button
                                    type="button"
                                    variant="ghost"
                                    size="sm"
                                    className="h-7 gap-1 px-2 text-sm"
                                    onClick={() => onOpenSpace(space.id, { showDeleted: true })}
                                  >
                                    <Icon icon={LinkSquare02Icon} className="size-3" />
                                    Open
                                  </Button>
                                )}
                                <Button
                                  type="button"
                                  variant="outline"
                                  size="sm"
                                  disabled={restoringThis}
                                  className="h-7 gap-1 px-2 text-sm"
                                  onClick={() => void handleRestoreSpace(space)}
                                >
                                  {restoringThis ? (
                                    <Spinner className="size-3" />
                                  ) : (
                                    <Icon icon={RotateCcwIcon} className="size-3" />
                                  )}
                                  Restore
                                </Button>
                                <Button
                                  type="button"
                                  variant="ghost"
                                  size="sm"
                                  className="h-7 gap-1 px-2 text-sm text-destructive hover:bg-destructive/10 hover:text-destructive"
                                  onClick={() => setPermanentDeleteTarget(space)}
                                >
                                  <Icon icon={Delete02Icon} className="size-3" />
                                  Delete permanently
                                </Button>
                              </>
                            ) : (
                              <>
                                <Button
                                  type="button"
                                  variant="ghost"
                                  size="sm"
                                  className="h-7 gap-1 px-2 text-sm"
                                  onClick={() => setShareTarget(space)}
                                >
                                  <Icon icon={Share08Icon} className="size-3" />
                                  Sharing
                                </Button>
                                {onOpenSpace && (
                                  <Button
                                    type="button"
                                    variant="ghost"
                                    size="sm"
                                    className="h-7 gap-1 px-2 text-sm"
                                    onClick={() => onOpenSpace(space.id)}
                                  >
                                    <Icon icon={LinkSquare02Icon} className="size-3" />
                                    Open
                                  </Button>
                                )}
                                <Button
                                  type="button"
                                  variant="ghost"
                                  size="icon"
                                  className="size-7 text-muted-foreground hover:text-destructive"
                                  aria-label={`Move ${space.name} to trash`}
                                  title="Move to trash"
                                  onClick={() => setDeleteTarget(space)}
                                >
                                  <Icon icon={Delete02Icon} className="size-3.5" />
                                </Button>
                              </>
                            )}
                          </div>
                        </td>
                      </tr>
                    );
                  })}
                </tbody>
              </table>
            </div>
          )}
        </div>
      </div>

      {/* Inline Sharing & Behavior Dialog */}
      {shareTarget && (
        <SpaceShareDialog
          open={shareTarget !== null}
          onOpenChange={(open) => {
            if (!open) setShareTarget(null);
          }}
          spaceId={shareTarget.id}
          spaceName={shareTarget.name}
          canManage={shareTarget.can_manage ?? true}
          agentWritable={shareTarget.agent_writable ?? false}
          accessSummary={resolveAccessSummary(shareTarget)}
          onSaved={() => void loadAll(false)}
        />
      )}

      {/* Move to Trash Confirmation Dialog */}
      <AlertDialog open={deleteTarget !== null} onOpenChange={(open) => !open && setDeleteTarget(null)}>
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>Move “{deleteTarget?.name}” to trash?</AlertDialogTitle>
            <AlertDialogDescription>
              This space will be hidden from members and search. You can restore it anytime from Show deleted, or
              permanently delete it later.
            </AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel disabled={deleting}>Cancel</AlertDialogCancel>
            <AlertDialogAction
              disabled={deleting}
              onClick={(e) => {
                e.preventDefault();
                void handleDeleteSpace();
              }}
              className="bg-destructive text-destructive-foreground hover:bg-destructive/90"
            >
              {deleting && <Spinner className="size-3.5" />}
              Move to trash
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>

      {/* Permanent Delete Confirmation Dialog */}
      <AlertDialog
        open={permanentDeleteTarget !== null}
        onOpenChange={(open) => !open && setPermanentDeleteTarget(null)}
      >
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>Permanently delete “{permanentDeleteTarget?.name}”?</AlertDialogTitle>
            <AlertDialogDescription>
              This permanently erases all pages, files, versions, and search indexes and cannot be undone.
            </AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel disabled={permanentDeleting}>Cancel</AlertDialogCancel>
            <AlertDialogAction
              disabled={permanentDeleting}
              onClick={(e) => {
                e.preventDefault();
                void handlePermanentDeleteSpace();
              }}
              className="bg-destructive text-destructive-foreground hover:bg-destructive/90"
            >
              {permanentDeleting && <Spinner className="size-3.5" />}
              Delete permanently
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>
    </section>
  );
}
