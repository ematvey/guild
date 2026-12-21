// Control Center admin page for `/org/libraries`:
//   1. RAG & Indexing Configuration card (embedding model route, dimensions,
//      optional vision captioning route, file size & storage quotas, and
//      org-wide re-index trigger with live progress bar).
//   2. Organization Libraries management table with Open & Delete actions.

import { useCallback, useEffect, useMemo, useState } from "react";
import { toast } from "sonner";
import { AlertCircle, BookOpen, Bot, ExternalLink, Loader2, RefreshCw, Save, Share2, Trash2 } from "lucide-react";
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
import { Badge } from "@guild/ui/components/badge";
import { Button } from "@guild/ui/components/button";
import { EmptyState } from "@guild/ui/components/empty-state";
import { FadeText } from "@guild/ui/components/fade-text";
import { Input } from "@guild/ui/components/input";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@guild/ui/components/select";
import { SkeletonForm, SkeletonRows } from "@guild/ui/components/skeleton";
import { PageHeader } from "../../components/page-header";
import {
  deleteLibrary,
  getOrgLibrarySettings,
  listOrgLibraries,
  triggerOrgLibraryReindex,
  updateOrgLibrarySettings,
  type LibraryCreationPolicy,
  type LibrarySummary,
  type OCRMode,
  type OrgLibrarySettings,
} from "../../lib/api/libraries";
import { formatBytes } from "../../lib/format";
import { relativeTime } from "../../lib/relative-time";
import type { LLMModelRouteRow } from "../org/integrations/gateway-api";
import { useAdminLLMConfig } from "../org/integrations/llm-config-store";
import { Field } from "../settings/components/field";
import { AccessSummaryPill, resolveAccessSummary } from "./access-pill";
import { useLibraryEventVersion } from "./libraries-store";
import { LibraryShareDialog } from "./LibraryShareDialog";

const NONE_ROUTE = "__none__";
const BYTES_PER_MB = 1024 * 1024;
const BYTES_PER_GB = 1024 * 1024 * 1024;

function isEmbeddingRoute(route: LLMModelRouteRow): boolean {
  const modalities = (route.modalities ?? []).map((m) => m.toLowerCase());
  if (modalities.includes("embedding") || modalities.includes("embeddings")) return true;
  const hay = `${route.alias} ${route.model} ${route.upstream_model}`.toLowerCase();
  return hay.includes("embed");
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

export function OrgLibrariesSection({ onOpenLibrary }: { onOpenLibrary?: (libraryId: string) => void }) {
  const { providers: llmProviders, routes: llmRoutes } = useAdminLLMConfig();
  const eventVersion = useLibraryEventVersion();

  const [settings, setSettings] = useState<OrgLibrarySettings | null>(null);
  const [libraries, setLibraries] = useState<LibrarySummary[] | null>(null);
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
  const [creationPolicy, setCreationPolicy] = useState<LibraryCreationPolicy>("admins");
  const [maxFileMb, setMaxFileMb] = useState("50");
  const [quotaGb, setQuotaGb] = useState("0");
  const [formSynced, setFormSynced] = useState(false);

  const [saving, setSaving] = useState(false);
  const [reindexing, setReindexing] = useState(false);
  const [shareTarget, setShareTarget] = useState<LibrarySummary | null>(null);
  const [deleteTarget, setDeleteTarget] = useState<LibrarySummary | null>(null);
  const [deleting, setDeleting] = useState(false);

  const hydrateForm = useCallback((st: OrgLibrarySettings) => {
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
    setFormSynced(true);
  }, []);

  const loadAll = useCallback(
    async (syncForm: boolean) => {
      try {
        const [st, libs] = await Promise.all([getOrgLibrarySettings(), listOrgLibraries()]);
        setSettings(st);
        setLibraries(libs);
        if (syncForm) hydrateForm(st);
        setError(null);
      } catch (err: unknown) {
        setError(err instanceof Error ? err.message : "Could not load organization library settings.");
      } finally {
        setLoading(false);
      }
    },
    [hydrateForm],
  );

  useEffect(() => {
    void loadAll(true);
  }, [loadAll]);

  // Refresh live settings progress & org library stats when WS library_event fires.
  useEffect(() => {
    if (eventVersion === 0) return;
    void loadAll(!formSynced);
  }, [eventVersion, loadAll, formSynced]);

  const providerProtocolByName = useMemo(() => {
    const map = new Map<string, string>();
    for (const p of llmProviders) {
      map.set(p.provider, p.protocol);
    }
    return map;
  }, [llmProviders]);

  const sortedEmbeddingRoutes = useMemo(() => {
    const enabled = llmRoutes.filter((r) => {
      if (!r.enabled) return false;
      if (isEmbeddingRoute(r)) return true;
      const protocol = providerProtocolByName.get(r.provider);
      // Include OpenAI-compatible routes (or unknown protocol if providers haven't loaded yet).
      return protocol === undefined || protocol === "openai";
    });
    return [...enabled].sort((a, b) => {
      const ae = isEmbeddingRoute(a) ? 0 : 1;
      const be = isEmbeddingRoute(b) ? 0 : 1;
      if (ae !== be) return ae - be;
      return routeValue(a).localeCompare(routeValue(b));
    });
  }, [llmRoutes, providerProtocolByName]);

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

  const handleSaveSettings = async (e: React.FormEvent) => {
    e.preventDefault();
    const dimsNum = Math.max(0, Number.parseInt(embeddingDims.trim() || "0", 10) || 0);
    const maxMbNum = Math.max(1, Math.min(512, Number.parseFloat(maxFileMb.trim() || "50") || 50));
    const quotaGbNum = Math.max(0, Number.parseFloat(quotaGb.trim() || "0") || 0);
    const rawMinScore = Number.parseFloat(minRelevanceScore.trim() || "0");
    const clampedMinScore = Number.isFinite(rawMinScore) ? Math.max(0, Math.min(1, rawMinScore)) : 0;

    setSaving(true);
    try {
      const updated = await updateOrgLibrarySettings({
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
      toast.success("Library settings saved");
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
      const res = await triggerOrgLibraryReindex();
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

  const handleDeleteLibrary = async () => {
    if (!deleteTarget) return;
    setDeleting(true);
    try {
      await deleteLibrary(deleteTarget.id);
      toast.success("Library deleted", { description: deleteTarget.name });
      setDeleteTarget(null);
      await loadAll(false);
    } catch (err: unknown) {
      toast.error("Could not delete library", {
        description: err instanceof Error ? err.message : String(err),
      });
    } finally {
      setDeleting(false);
    }
  };

  const reindexPercent =
    settings && settings.reindex_total > 0
      ? Math.min(100, Math.round((settings.reindex_completed / settings.reindex_total) * 100))
      : 0;

  return (
    <section className="min-h-0 flex-1 overflow-y-auto overscroll-contain" data-scrollable>
      <div className="work-page-content space-y-8 py-6 sm:py-10">
        <PageHeader
          title="Libraries"
          description="Configure organization-wide RAG embeddings, vision captioning, upload limits, and inspect all shared libraries."
        />

        {error && (
          <div className="flex items-center gap-2 rounded-lg border border-destructive/40 bg-destructive/10 px-4 py-3 text-sm text-destructive">
            <AlertCircle className="size-4 shrink-0" />
            <span>{error}</span>
          </div>
        )}

        {/* RAG & Indexing Configuration Card */}
        <div className="rounded-xl border border-border bg-card p-4 sm:p-6">
          <div className="mb-5 flex flex-wrap items-start justify-between gap-3">
            <div>
              <h2 className="text-base font-semibold text-foreground">RAG & Indexing Configuration</h2>
              <p className="mt-0.5 text-xs text-muted-foreground">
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
                <Loader2 className="size-3.5 animate-spin" />
              ) : (
                <RefreshCw className="size-3.5" />
              )}
              Re-index all libraries
            </Button>
          </div>

          {loading ? (
            <SkeletonForm />
          ) : (
            <form onSubmit={(e) => void handleSaveSettings(e)} className="space-y-5">
              <div className="grid grid-cols-1 gap-5 sm:grid-cols-2">
                <Field
                  label="Embedding Model Route"
                  hint="Used for hybrid semantic + keyword retrieval. Leave as None for keyword FTS only."
                >
                  <Select
                    value={embeddingRoute || NONE_ROUTE}
                    onValueChange={(val) => setEmbeddingRoute(val === NONE_ROUTE ? "" : val)}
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
                          {embeddingRoute} (configured)
                        </SelectItem>
                      )}
                      {sortedEmbeddingRoutes.map((route) => {
                        const val = routeValue(route);
                        const tagged = isEmbeddingRoute(route);
                        return (
                          <SelectItem key={val} value={val} className="text-sm">
                            <span className="flex items-center gap-2">
                              <span>{val}</span>
                              {tagged && (
                                <Badge variant="secondary" className="text-3xs">
                                  embedding
                                </Badge>
                              )}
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
                    onChange={(e) => setEmbeddingDims(e.target.value)}
                    className="text-sm"
                  />
                </Field>

                <Field
                  label="Vision Model Route"
                  hint="Optional VLM route used to generate searchable Markdown captions for uploaded images."
                >
                  <Select
                    value={visionRoute || NONE_ROUTE}
                    onValueChange={(val) => setVisionRoute(val === NONE_ROUTE ? "" : val)}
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
                              <span>{val}</span>
                              {vision && (
                                <Badge variant="secondary" className="text-3xs">
                                  vision
                                </Badge>
                              )}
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
                    onValueChange={(val) => setRerankRoute(val === NONE_ROUTE ? "" : val)}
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
                              <span>{val}</span>
                              {tagged && (
                                <Badge variant="secondary" className="text-3xs">
                                  rerank
                                </Badge>
                              )}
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
                    onValueChange={(val) => setContextRoute(val === NONE_ROUTE ? "" : val)}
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
                            {val}
                          </SelectItem>
                        );
                      })}
                    </SelectContent>
                  </Select>
                </Field>

                <Field label="PDF OCR Mode" hint="Controls optical character recognition during PDF text extraction.">
                  <Select value={ocrMode} onValueChange={(val) => setOcrMode(normalizeOCRMode(val))} disabled={saving}>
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
                    onChange={(e) => setMinRelevanceScore(e.target.value)}
                    className="text-sm"
                  />
                </Field>

                <Field
                  label="Who can create libraries"
                  hint="Controls whether only organization admins or all members can create new libraries."
                >
                  <Select
                    value={creationPolicy}
                    onValueChange={(val) => setCreationPolicy(val === "members" ? "members" : "admins")}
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
                    onChange={(e) => setMaxFileMb(e.target.value)}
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
                    onChange={(e) => setQuotaGb(e.target.value)}
                    className="text-sm"
                  />
                </Field>

                <div className="sm:col-span-2">
                  <label className="flex cursor-pointer items-start gap-2.5 rounded-lg border border-border bg-muted/20 p-3 text-sm transition-colors hover:bg-muted/35">
                    <input
                      type="checkbox"
                      checked={captionEmbeddedImages}
                      disabled={saving}
                      onChange={(e) => setCaptionEmbeddedImages(e.target.checked)}
                      className="mt-0.5 size-4 shrink-0 rounded border-border accent-primary"
                    />
                    <span className="min-w-0 space-y-0.5">
                      <span className="block text-sm font-medium leading-snug text-foreground">
                        Caption Embedded Figures
                      </span>
                      <span className="block text-xs text-muted-foreground">
                        Describes charts &amp; diagrams inside PDFs/Office docs using Vision Model Route
                      </span>
                    </span>
                  </label>
                </div>
              </div>

              {/* Live Re-index Progress Bar */}
              {settings && (settings.reindex_status === "running" || settings.reindex_status === "failed") && (
                <div className="space-y-2 rounded-lg border border-border bg-muted/25 p-3.5">
                  <div className="flex flex-wrap items-center justify-between gap-2 text-xs">
                    <span className="flex items-center gap-1.5 font-medium text-foreground">
                      {settings.reindex_status === "running" ? (
                        <>
                          <Loader2 className="size-3.5 animate-spin text-amber-500" />
                          Re-indexing organization libraries…
                        </>
                      ) : (
                        <>
                          <AlertCircle className="size-3.5 text-destructive" />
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
                  {settings.reindex_error && <p className="text-xs text-destructive">{settings.reindex_error}</p>}
                </div>
              )}

              <div className="flex items-center justify-end gap-2 border-t border-border pt-4">
                <Button type="submit" size="sm" disabled={saving} className="text-sm">
                  {saving ? <Loader2 className="size-3.5 animate-spin" /> : <Save className="size-3.5" />}
                  Save Settings
                </Button>
              </div>
            </form>
          )}
        </div>

        {/* Organization Libraries Table */}
        <div className="space-y-3">
          <div className="flex items-center justify-between gap-2">
            <h2 className="text-base font-semibold text-foreground">Organization Libraries</h2>
            {libraries && (
              <span className="text-xs text-muted-foreground">
                {libraries.length} {libraries.length === 1 ? "library" : "libraries"}
              </span>
            )}
          </div>

          {libraries === null ? (
            <SkeletonRows rows={4} />
          ) : libraries.length === 0 ? (
            <div className="rounded-xl border border-border bg-card py-12">
              <EmptyState
                icon={BookOpen}
                title="No libraries in this organization"
                hint="Libraries created by members in Work will appear here for administration."
              />
            </div>
          ) : (
            <div className="overflow-x-auto rounded-xl border border-border bg-card">
              <table className="w-full border-collapse text-left">
                <thead>
                  <tr className="border-b border-border bg-muted/30 text-2xs font-semibold uppercase tracking-wide text-muted-foreground">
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
                  {libraries.map((lib) => (
                    <tr key={lib.id} className="transition-colors hover:bg-muted/20">
                      <td className="max-w-xs px-4 py-3">
                        <FadeText as="div" className="font-medium text-foreground">
                          {lib.name}
                        </FadeText>
                        {lib.description && (
                          <FadeText as="div" className="mt-0.5 text-xs text-muted-foreground">
                            {lib.description}
                          </FadeText>
                        )}
                      </td>
                      <td className="whitespace-nowrap px-4 py-3 text-xs text-muted-foreground">
                        {lib.owner_label || "—"}
                      </td>
                      <td className="whitespace-nowrap px-4 py-3">
                        <AccessSummaryPill label={resolveAccessSummary(lib)} />
                      </td>
                      <td className="whitespace-nowrap px-4 py-3">
                        <div className="flex flex-wrap items-center gap-1.5">
                          <Badge variant={lib.auto_search === false ? "outline" : "secondary"} className="text-2xs">
                            {lib.auto_search === false ? "On-demand" : "Auto-search"}
                          </Badge>
                          {lib.agent_writable && (
                            <Badge variant="outline" className="gap-1 text-2xs text-muted-foreground">
                              <Bot className="size-3" />
                              Agent write
                            </Badge>
                          )}
                        </div>
                      </td>
                      <td className="whitespace-nowrap px-4 py-3 text-right text-xs tabular-nums text-foreground">
                        {lib.document_count}
                        {lib.indexing_count > 0 && (
                          <span className="ml-1.5 text-2xs text-amber-600 dark:text-amber-400">
                            ({lib.indexing_count} indexing)
                          </span>
                        )}
                      </td>
                      <td className="whitespace-nowrap px-4 py-3 text-right text-xs tabular-nums">
                        {lib.failed_count > 0 ? (
                          <span className="font-medium text-destructive">{lib.failed_count}</span>
                        ) : (
                          <span className="text-muted-foreground">0</span>
                        )}
                      </td>
                      <td className="whitespace-nowrap px-4 py-3 text-right text-xs tabular-nums text-muted-foreground">
                        {formatBytes(lib.total_size_bytes)}
                      </td>
                      <td className="whitespace-nowrap px-4 py-3 text-xs text-muted-foreground">
                        {relativeTime(lib.updated_at)}
                      </td>
                      <td className="whitespace-nowrap px-4 py-3 text-right">
                        <div className="inline-flex items-center justify-end gap-1">
                          <Button
                            type="button"
                            variant="ghost"
                            size="sm"
                            className="h-7 gap-1 px-2 text-xs"
                            onClick={() => setShareTarget(lib)}
                          >
                            <Share2 className="size-3" />
                            Sharing
                          </Button>
                          {onOpenLibrary && (
                            <Button
                              type="button"
                              variant="ghost"
                              size="sm"
                              className="h-7 gap-1 px-2 text-xs"
                              onClick={() => onOpenLibrary(lib.id)}
                            >
                              <ExternalLink className="size-3" />
                              Open
                            </Button>
                          )}
                          <Button
                            type="button"
                            variant="ghost"
                            size="icon"
                            className="size-7 text-muted-foreground hover:text-destructive"
                            aria-label={`Delete ${lib.name}`}
                            onClick={() => setDeleteTarget(lib)}
                          >
                            <Trash2 className="size-3.5" />
                          </Button>
                        </div>
                      </td>
                    </tr>
                  ))}
                </tbody>
              </table>
            </div>
          )}
        </div>
      </div>

      {/* Inline Sharing & Behavior Dialog */}
      {shareTarget && (
        <LibraryShareDialog
          open={shareTarget !== null}
          onOpenChange={(open) => {
            if (!open) setShareTarget(null);
          }}
          libraryId={shareTarget.id}
          libraryName={shareTarget.name}
          canManage={shareTarget.can_manage ?? true}
          autoSearch={shareTarget.auto_search ?? true}
          agentWritable={shareTarget.agent_writable ?? false}
          accessSummary={resolveAccessSummary(shareTarget)}
          onSaved={() => void loadAll(false)}
        />
      )}

      {/* Delete Confirmation Dialog */}
      <AlertDialog open={deleteTarget !== null} onOpenChange={(open) => !open && setDeleteTarget(null)}>
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>Delete library “{deleteTarget?.name}”?</AlertDialogTitle>
            <AlertDialogDescription>
              This permanently removes the library, all folders, documents, versions, and search index entries.
            </AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel disabled={deleting}>Cancel</AlertDialogCancel>
            <AlertDialogAction
              disabled={deleting}
              onClick={(e) => {
                e.preventDefault();
                void handleDeleteLibrary();
              }}
              className="bg-destructive text-destructive-foreground hover:bg-destructive/90"
            >
              {deleting && <Loader2 className="size-3.5 animate-spin" />}
              Delete library
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>
    </section>
  );
}
