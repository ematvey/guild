import { ResizeHandle, useResizableWidth } from "../../components/ResizeHandle";
import { useEffect, useMemo, useRef, useState, type ReactNode, type CSSProperties } from "react";
import { FadeText } from "@guild/ui/components/fade-text";
import { Tick02Icon } from "@hugeicons/core-free-icons";
import { Icon } from "@guild/ui/components/icon";
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuTrigger,
} from "@guild/ui/components/dropdown-menu";
import type { ChannelTask, TaskComment } from "../../lib/api/channel-tasks";
import type {
  AddSwarmPeerInput,
  SaveSwarmTemplateInput,
  SwarmInstance,
  SwarmPeer,
  SwarmStatus,
  SwarmWorkspace,
  UpdateSwarmInstanceInput,
  UpdateSwarmPeerInput,
} from "../../lib/api/swarms";
import type { TeamExecutor } from "../../lib/api/executors";
import type { ChannelMember } from "../../lib/api/channels";
import type { ProfileRow, UpsertProfileInput } from "../org/runtime/runtime-api";
import { request } from "../../lib/api/request";
import { formatTurnElapsed } from "./active-swarms";
import { SwarmFoldedBody } from "./SwarmConversation";
import { SwarmMemberEditor, memberInputFromPeer, type Choice } from "./SwarmMemberEditor";
import { CompactMarkdownEditor } from "../spaces/editor/CompactMarkdownEditor";

const panels = ["files", "team", "channels", "settings", "task", "closed"] as const;
const ADD_PARTICIPANT_ROUTE_KEY = "+add";
type View = "activity" | "chat";
export function resolveView(value?: string): View {
  return value?.split(":")[0] === "chat" ? "chat" : "activity";
}
const encode = (s: string) => encodeURIComponent(s).replaceAll("~", "%7E");
function decode(value: string) {
  try {
    return decodeURIComponent(value);
  } catch {
    return "";
  }
}
export function panelRoute(route = "") {
  const [base, rawTab = "", key = "", rev = "", size = ""] = route.split(":");
  const tab = rawTab === "topics" ? "channels" : rawTab;
  const panel = panels.find((x) => x === tab) ?? (base === "team" ? "team" : undefined);
  return { panel, key: decode(key), rev, expanded: size === "wide" };
}
type Post = {
  id: string;
  author_label: string;
  created_at: string;
  sender_handle?: string;
  addressed_handles?: string[];
  body: string;
  human_reply?: boolean;
};
type Peer = Pick<
  SwarmPeer,
  | "handle"
  | "working"
  | "profile_id"
  | "profile_slug"
  | "profile_label"
  | "role_summary"
  | "system_prompt"
  | "machine_pool"
  | "harness_id"
  | "mcp_policy"
  | "model_override"
  | "model_route"
  | "runtime_kind"
  | "harness"
  | "chat_id"
  | "turn_count"
  | "turn_started_at"
  | "last_activity_at"
  | "status_reason"
  | "current_focus"
  | "brief"
  | "dormant"
> & {
  id?: string;
  status?: SwarmStatus;
};
type Props = {
  view: View;
  route?: string;
  activity?: TaskComment[];
  cite?: (s: string) => void;
  chat?: ReactNode;
  composer?: ReactNode;
  peers: Peer[];
  totalPeers?: number;
  dormantCount?: number;
  showingAllDormant?: boolean;
  loadingDormant?: boolean;
  onToggleShowDormant?: () => void;
  posts: Post[];
  display: (handle: string) => string;
  task?: ChannelTask | null;
  workspace?: SwarmWorkspace;
  instance?: SwarmInstance | null;
  paused?: boolean;
  isAdmin?: boolean;
  profiles?: Pick<ProfileRow, "id" | "slug" | "label" | "description">[];
  modelChoices?: Choice[];
  integrations?: Choice[];
  executors?: TeamExecutor[];
  onToggleSwarmPause?: () => void;
  onOpenParticipants?: () => void;
  onChat?: (id: string) => void;
  onTogglePeerPause?: (peerId: string, nextPaused: boolean) => void;
  onUpdatePeer?: (peerId: string, patch: UpdateSwarmPeerInput) => Promise<void>;
  onRetirePeer?: (peerId: string) => Promise<void>;
  onAddPeer?: (input: AddSwarmPeerInput) => Promise<void>;
  onUpdateInstance?: (patch: UpdateSwarmInstanceInput) => Promise<void>;
  onSaveAsTemplate?: (input?: SaveSwarmTemplateInput) => Promise<void>;
  composerHeight: number;
  members: ChannelMember[];
  mention: (handle: string) => void;
  onTask: (id: string) => void;
  change: (v: string) => void;
};
const STATUS_RANK: Record<SwarmStatus, number> = {
  working: 0,
  failed: 1,
  paused: 2,
  idle: 3,
  done: 4,
};
function peerStatusLabel(status: SwarmStatus) {
  switch (status) {
    case "working":
      return "Working";
    case "paused":
      return "Paused";
    case "done":
      return "Stopped";
    case "failed":
      return "Failed";
    default:
      return "Idle";
  }
}
function peerDotClass(status: SwarmStatus) {
  switch (status) {
    case "working":
      return "bg-blue-500";
    case "paused":
      return "bg-amber-500";
    case "done":
      return "bg-emerald-500";
    case "failed":
      return "bg-destructive";
    default:
      return "bg-muted-foreground/50";
  }
}
function peerStatusTextClass(status: SwarmStatus) {
  switch (status) {
    case "working":
      return "working-shimmer font-medium";
    case "paused":
      return "text-amber-600 dark:text-amber-400 font-medium";
    case "done":
      return "text-emerald-600 dark:text-emerald-400";
    case "failed":
      return "text-destructive font-medium";
    default:
      return "text-muted-foreground";
  }
}
const clock = (stamp: string) => new Date(stamp).toLocaleTimeString([], { hour: "2-digit", minute: "2-digit" });
const label = "text-xs font-medium text-muted-foreground";
export function exchanges(posts: Post[]) {
  const groups: Post[][] = [];
  for (const p of posts) {
    const tail = groups.at(-1);
    if (p.sender_handle && p.addressed_handles?.length && tail?.[0]?.sender_handle && tail[0].addressed_handles?.length)
      tail.push(p);
    else groups.push([p]);
  }
  return groups;
}
export function excerpt(body: string) {
  return body
    .replace(/```[\s\S]*?```/g, " [code] ")
    .replace(/[*`]+|^#+\s+/gm, "")
    .replace(/\s+/g, " ")
    .trim()
    .slice(0, 240);
}
function countLabel(n: number, noun: string) {
  return `${n} ${noun}${n === 1 ? "" : "s"}`;
}
type FileInfo = SwarmWorkspace["files"][number];
type ReadResult = { content: string; history?: { revision: string; author: string; time: string }[] };
function FileBody({
  id,
  file,
  rev,
  select,
  cite,
  back,
}: {
  id: string;
  file: FileInfo;
  rev: string;
  select: (rev: string) => void;
  cite?: (s: string) => void;
  back: () => void;
}) {
  const [result, setResult] = useState<ReadResult | null>();
  const revision = rev || file.revision;
  useEffect(() => {
    let live = true;
    const query = new URLSearchParams({ path: file.path, revision });
    void request<ReadResult>("GET", `/api/v1/swarm-instances/${id}/file?${query}`)
      .then((r) => {
        if (live) setResult(r);
      })
      .catch(() => {
        if (live) setResult(null);
      });
    return () => {
      live = false;
    };
  }, [id, file.path, revision]);
  return (
    <div className="space-y-3">
      <div className="flex justify-between text-xs">
        <button onClick={back}>← All files</button>
        <button className="text-blue-500" onClick={() => cite?.(`\`${file.path}\` (${revision.slice(0, 7)}) `)}>
          Cite in chat
        </button>
      </div>
      <h3 className="font-mono text-sm font-medium">{file.path}</h3>
      {result?.history?.length ? (
        <select
          aria-label="File revision"
          className="w-full bg-transparent text-xs text-muted-foreground"
          value={revision}
          onChange={(e) => select(e.target.value)}
        >
          {result.history.map((r) => (
            <option key={r.revision} value={r.revision}>
              {r.revision.slice(0, 7)} · {r.author} · {new Date(r.time).toLocaleString()}
            </option>
          ))}
        </select>
      ) : null}
      <pre
        data-scrollable
        className="overflow-auto whitespace-pre-wrap [overflow-wrap:anywhere] border-t border-border/60 pt-3 text-xs leading-relaxed"
      >
        {result === null ? "File unavailable" : (result?.content ?? "Opening file…")}
      </pre>
    </div>
  );
}
function groupBy<T, K>(rows: T[], key: (row: T) => K) {
  const groups = new Map<K, T[]>();
  for (const row of rows) {
    const k = key(row);
    const group = groups.get(k);
    if (group) group.push(row);
    else groups.set(k, [row]);
  }
  return groups;
}
function emptyCustomPeerDraft(): UpsertProfileInput {
  return {
    label: "",
    slug: "",
    description: "",
    system_prompt: "",
    model_route: "",
    runtime_kind: "guild",
    external_harness: "",
    machine_pool: "",
    mcp_policy: {
      mode: "all_allowed",
      include_machine_tools: true,
      include_space_tools: true,
      include_guild_history_tools: true,
    },
    subagent_policy: { enabled: false },
    session_mode: "per_task",
    available_in_work: false,
    allowed_teams: [],
    is_default_thread: false,
    is_default_routine: false,
  };
}

function LivePeerDetailPanel({
  peer,
  display,
  color,
  isPaused,
  modelChoices,
  integrations,
  executors,
  onBack,
  onMention,
  onChat,
  onTogglePeerPause,
  onUpdatePeer,
  onRetirePeer,
  postsNode,
}: {
  peer: Peer;
  display: (h: string) => string;
  color: string;
  isPaused: boolean;
  modelChoices: Choice[];
  integrations: Choice[];
  executors: TeamExecutor[];
  onBack: () => void;
  onMention: () => void;
  onChat?: (id: string) => void;
  onTogglePeerPause?: (peerId: string, nextPaused: boolean) => void;
  onUpdatePeer?: (peerId: string, patch: UpdateSwarmPeerInput) => Promise<void>;
  onRetirePeer?: (peerId: string) => Promise<void>;
  postsNode: ReactNode;
}) {
  const peerKey = peer.id || peer.handle;
  const status: SwarmStatus = peer.status ?? (peer.working ? "working" : "idle");
  const mcpPolicyKey = JSON.stringify(peer.mcp_policy ?? null);
  const initialDraft = useMemo(
    () =>
      memberInputFromPeer({
        id: peerKey,
        handle: peer.handle,
        working: false,
        status: "idle",
        profile_id: peer.profile_id,
        profile_slug: peer.profile_slug,
        profile_label: peer.profile_label,
        role_summary: peer.role_summary,
        system_prompt: peer.system_prompt,
        machine_pool: peer.machine_pool,
        harness_id: peer.harness_id,
        mcp_policy: mcpPolicyKey === "null" ? undefined : JSON.parse(mcpPolicyKey),
        model_override: peer.model_override,
        model_route: peer.model_route,
        runtime_kind: peer.runtime_kind,
        harness: peer.harness,
      }),
    [
      peerKey,
      peer.handle,
      peer.profile_id,
      peer.profile_slug,
      peer.profile_label,
      peer.role_summary,
      peer.system_prompt,
      peer.machine_pool,
      peer.harness_id,
      mcpPolicyKey,
      peer.model_override,
      peer.model_route,
      peer.runtime_kind,
      peer.harness,
    ],
  );
  const initialSig = useMemo(() => JSON.stringify(initialDraft), [initialDraft]);
  const [baseDraft, setBaseDraft] = useState<UpsertProfileInput>(initialDraft);
  const [draft, setDraft] = useState<UpsertProfileInput>(initialDraft);
  const [saving, setSaving] = useState(false);
  const prevPeerKeyRef = useRef(peerKey);
  const draftSigRef = useRef(initialSig);
  const baseSigRef = useRef(initialSig);
  draftSigRef.current = JSON.stringify(draft);
  baseSigRef.current = JSON.stringify(baseDraft);

  useEffect(() => {
    if (prevPeerKeyRef.current !== peerKey) {
      prevPeerKeyRef.current = peerKey;
      setBaseDraft(initialDraft);
      setDraft(initialDraft);
      return;
    }
    // Same peer: preserve unsaved edits across incoming live snapshots.
    if (draftSigRef.current === baseSigRef.current && initialSig !== baseSigRef.current) {
      setBaseDraft(initialDraft);
      setDraft(initialDraft);
    }
  }, [peerKey, initialDraft, initialSig]);

  const isDirty = useMemo(() => JSON.stringify(draft) !== JSON.stringify(baseDraft), [draft, baseDraft]);

  async function savePeer() {
    if (!onUpdatePeer || saving) return;
    setSaving(true);
    try {
      const patch: UpdateSwarmPeerInput = {
        label: draft.label,
        role_summary: draft.description,
        system_prompt: draft.system_prompt,
        model_route: draft.model_route,
        runtime_kind: draft.runtime_kind,
        external_harness: draft.external_harness,
        machine_pool: draft.machine_pool,
        harness_id: draft.harness_id,
        mcp_policy: draft.mcp_policy,
      };
      if (draft.slug && draft.slug !== peer.handle) {
        patch.handle = draft.slug;
      }
      await onUpdatePeer(peerKey, patch);
      setBaseDraft(draft);
    } finally {
      setSaving(false);
    }
  }

  async function reactivatePeer() {
    if (!onUpdatePeer || saving) return;
    setSaving(true);
    try {
      await onUpdatePeer(peerKey, { status: "idle" });
    } finally {
      setSaving(false);
    }
  }

  async function retirePeer() {
    if (!onRetirePeer || saving) return;
    setSaving(true);
    try {
      await onRetirePeer(peerKey);
    } finally {
      setSaving(false);
    }
  }

  const canPauseToggle = Boolean(onTogglePeerPause && !isPaused && (status === "working" || status === "paused"));

  return (
    <div className="space-y-3">
      <div className="flex items-center justify-between gap-2 text-xs">
        <button type="button" className="text-muted-foreground hover:text-foreground" onClick={onBack}>
          ← Team
        </button>
        <div className="flex items-center gap-2.5">
          {canPauseToggle && (
            <button
              type="button"
              disabled={saving}
              className="text-muted-foreground hover:text-foreground"
              onClick={() => onTogglePeerPause?.(peerKey, status === "working")}
            >
              {status === "paused" ? "Resume" : "Pause"}
            </button>
          )}
          {status === "done" && onUpdatePeer && (
            <button
              type="button"
              disabled={saving}
              className="text-blue-500 hover:underline"
              onClick={() => void reactivatePeer()}
            >
              Re-activate
            </button>
          )}
          {status !== "done" && onRetirePeer && (
            <button
              type="button"
              disabled={saving}
              className="text-destructive/80 hover:text-destructive"
              onClick={() => void retirePeer()}
            >
              Retire
            </button>
          )}
        </div>
      </div>

      <div className="flex items-center justify-between gap-2">
        <div className="flex min-w-0 items-center gap-2">
          <span className={`size-1.5 shrink-0 rounded-full ${peerDotClass(status)}`} />
          <FadeText className="min-w-0 font-semibold" style={{ color }}>
            @{display(peer.handle)}
          </FadeText>
          <span className={`shrink-0 text-xs ${peerStatusTextClass(status)}`}>{peerStatusLabel(status)}</span>
        </div>
        <div className="flex shrink-0 items-center gap-2.5 text-xs text-blue-500">
          <button type="button" onClick={onMention}>
            Address
          </button>
          {peer.chat_id && onChat && (
            <button type="button" onClick={() => onChat(peer.chat_id!)}>
              Thread →
            </button>
          )}
        </div>
      </div>

      {onUpdatePeer && (
        <div className="border-t border-border/50 pt-2">
          <SwarmMemberEditor
            id={peerKey}
            value={draft}
            existing={true}
            compact
            showMachinePool
            instructionsHint="Applies on next turn"
            onChange={setDraft}
            modelChoices={modelChoices}
            integrations={integrations}
            executors={executors}
          />
          {isDirty && (
            <div className="mt-2 flex items-center justify-end gap-2 border-t border-border/40 pt-2 text-xs">
              <button
                type="button"
                disabled={saving}
                onClick={() => {
                  setBaseDraft(initialDraft);
                  setDraft(initialDraft);
                }}
                className="px-2 py-1 text-muted-foreground hover:text-foreground"
              >
                Revert
              </button>
              <button
                type="button"
                disabled={saving}
                onClick={() => void savePeer()}
                className="rounded-md bg-foreground px-2.5 py-1 font-medium text-background hover:opacity-90 disabled:opacity-50"
              >
                {saving ? "Saving…" : "Save changes"}
              </button>
            </div>
          )}
        </div>
      )}

      {postsNode && (
        <div className="border-t border-border/50 pt-3">
          <div className="mb-1 text-xs font-medium text-muted-foreground">Messages</div>
          {postsNode}
        </div>
      )}
    </div>
  );
}

function LiveSwarmSettingsPanel({
  instance,
  executors,
  isAdmin,
  onUpdateInstance,
  onSaveAsTemplate,
}: {
  instance: SwarmInstance;
  executors: TeamExecutor[];
  isAdmin: boolean;
  onUpdateInstance?: (patch: UpdateSwarmInstanceInput) => Promise<void>;
  onSaveAsTemplate?: (input?: SaveSwarmTemplateInput) => Promise<void>;
}) {
  const initialName = instance.label || instance.slug || "";
  const initialInstructions = instance.instructions ?? "";
  const initialPool = instance.machine_pool ?? "";
  const [baseSettings, setBaseSettings] = useState({
    name: initialName,
    instructions: initialInstructions,
    machinePool: initialPool,
  });
  const [name, setName] = useState(initialName);
  const [instructions, setInstructions] = useState(initialInstructions);
  const [machinePool, setMachinePool] = useState(initialPool);
  const [saving, setSaving] = useState(false);
  const [savingTemplate, setSavingTemplate] = useState(false);
  const [templateName, setTemplateName] = useState("");
  const prevInstanceIdRef = useRef(instance.id);
  const dirtySettingsRef = useRef(false);
  dirtySettingsRef.current =
    name.trim() !== baseSettings.name.trim() ||
    instructions.trim() !== baseSettings.instructions.trim() ||
    machinePool.trim() !== baseSettings.machinePool.trim();

  useEffect(() => {
    const next = { name: initialName, instructions: initialInstructions, machinePool: initialPool };
    if (prevInstanceIdRef.current !== instance.id) {
      prevInstanceIdRef.current = instance.id;
      setBaseSettings(next);
      setName(next.name);
      setInstructions(next.instructions);
      setMachinePool(next.machinePool);
      return;
    }
    if (!dirtySettingsRef.current) {
      setBaseSettings(next);
      setName(next.name);
      setInstructions(next.instructions);
      setMachinePool(next.machinePool);
    }
  }, [instance.id, initialName, initialInstructions, initialPool]);

  const isDirty =
    name.trim() !== baseSettings.name.trim() ||
    instructions.trim() !== baseSettings.instructions.trim() ||
    machinePool.trim() !== baseSettings.machinePool.trim();

  async function saveSettings() {
    if (!onUpdateInstance || saving) return;
    setSaving(true);
    try {
      await onUpdateInstance({
        label: name.trim(),
        instructions,
        machine_pool: machinePool.trim(),
      });
      setBaseSettings({ name: name.trim(), instructions, machinePool: machinePool.trim() });
    } finally {
      setSaving(false);
    }
  }

  async function saveTemplate() {
    if (!onSaveAsTemplate || savingTemplate) return;
    setSavingTemplate(true);
    try {
      await onSaveAsTemplate({
        label: templateName.trim() || name.trim() || instance.slug,
      });
      setTemplateName("");
    } finally {
      setSavingTemplate(false);
    }
  }

  const canSaveTemplate = Boolean(onSaveAsTemplate && (instance.personal || isAdmin));
  const selectedMachineLabel = machinePool.trim()
    ? executors.find((ex) => ex.machine_id === machinePool || ex.pool === machinePool)?.label || machinePool
    : "Any compatible machine";

  return (
    <div className="space-y-4">
      <div className="space-y-1">
        <span className="text-xs font-medium text-muted-foreground">Swarm name</span>
        <input
          type="text"
          aria-label="Swarm name"
          value={name}
          onChange={(e) => setName(e.target.value)}
          placeholder="Swarm name"
          className="w-full border-0 bg-transparent text-base font-semibold text-foreground placeholder:text-muted-foreground/45 shadow-none outline-none"
        />
        <div className="font-mono text-xs text-muted-foreground/75">{instance.slug}</div>
      </div>

      <div className="h-px bg-border/40" />

      <div className="space-y-1.5">
        <div className="flex items-baseline justify-between gap-2">
          <span className="text-xs font-medium text-muted-foreground">Shared instructions</span>
          <span className="text-2xs text-muted-foreground/65">Applies on next turn</span>
        </div>
        <CompactMarkdownEditor
          docKey={"live-swarm-instructions:" + instance.id}
          ariaLabel="Shared instructions"
          value={instructions}
          editable={Boolean(onUpdateInstance)}
          onChange={setInstructions}
          placeholder="Shared coordination instructions for every participant in this swarm…"
          minHeightClassName="min-h-[6rem]"
        />
      </div>

      <div className="h-px bg-border/40" />

      <div className="grid grid-cols-[104px_minmax(0,1fr)] items-center gap-2 text-xs">
        <span className="text-muted-foreground">Machine pool</span>
        <DropdownMenu>
          <DropdownMenuTrigger asChild>
            <button
              type="button"
              aria-label="Machine pool"
              className="flex w-full items-center gap-1.5 rounded-md px-1.5 py-1 text-left text-xs text-foreground transition-colors hover:bg-accent/50"
            >
              <FadeText className="flex-1">{selectedMachineLabel}</FadeText>
            </button>
          </DropdownMenuTrigger>
          <DropdownMenuContent align="start" className="w-60">
            <DropdownMenuItem onSelect={() => setMachinePool("")}>
              <span className="flex-1 text-xs">Any compatible machine</span>
              {!machinePool && <Icon icon={Tick02Icon} className="size-3.5" />}
            </DropdownMenuItem>
            {executors.map((ex) => (
              <DropdownMenuItem key={ex.machine_id} onSelect={() => setMachinePool(ex.machine_id)}>
                <FadeText className="flex-1 text-xs">{ex.label || ex.device_name || ex.machine_id}</FadeText>
                {machinePool === ex.machine_id && <Icon icon={Tick02Icon} className="size-3.5" />}
              </DropdownMenuItem>
            ))}
          </DropdownMenuContent>
        </DropdownMenu>
      </div>

      {onUpdateInstance && isDirty && (
        <div className="flex items-center justify-end gap-2 border-t border-border/40 pt-2 text-xs">
          <button
            type="button"
            disabled={saving}
            onClick={() => {
              const next = { name: initialName, instructions: initialInstructions, machinePool: initialPool };
              setBaseSettings(next);
              setName(next.name);
              setInstructions(next.instructions);
              setMachinePool(next.machinePool);
            }}
            className="px-2 py-1 text-muted-foreground hover:text-foreground"
          >
            Revert
          </button>
          <button
            type="button"
            disabled={saving}
            onClick={() => void saveSettings()}
            className="rounded-md bg-foreground px-2.5 py-1 font-medium text-background hover:opacity-90 disabled:opacity-50"
          >
            {saving ? "Saving…" : "Save settings"}
          </button>
        </div>
      )}

      {canSaveTemplate && (
        <>
          <div className="h-px bg-border/40" />
          <div className="space-y-2">
            <div className="text-xs font-medium text-muted-foreground">Reusable template</div>
            <p className="text-xs text-muted-foreground/80">
              Snapshot this swarm&apos;s current settings and active participants into a reusable template.
            </p>
            <div className="flex items-center gap-2">
              <input
                type="text"
                aria-label="Template name"
                value={templateName}
                onChange={(e) => setTemplateName(e.target.value)}
                placeholder={name.trim() || instance.slug}
                className="min-w-0 flex-1 border-0 border-b border-border/60 bg-transparent py-1 text-xs text-foreground placeholder:text-muted-foreground/50 shadow-none outline-none"
              />
              <button
                type="button"
                disabled={savingTemplate}
                onClick={() => void saveTemplate()}
                className="shrink-0 rounded-md border border-border px-2.5 py-1 text-xs font-medium text-foreground transition-colors hover:bg-accent/50 disabled:opacity-50"
              >
                {savingTemplate ? "Saving…" : "Save as template"}
              </button>
            </div>
          </div>
        </>
      )}
    </div>
  );
}

export function SwarmRunView(props: Props) {
  const {
    view,
    route,
    peers,
    totalPeers,
    dormantCount = 0,
    showingAllDormant = false,
    loadingDormant = false,
    onToggleShowDormant,
    posts,
    display,
    task,
    instance,
    paused: pausedProp,
    isAdmin = false,
    profiles = [],
    modelChoices = [],
    integrations = [],
    executors = [],
    onToggleSwarmPause,
    onOpenParticipants,
    onChat,
    onTogglePeerPause,
    onUpdatePeer,
    onRetirePeer,
    onAddPeer,
    onUpdateInstance,
    onSaveAsTemplate,
    composerHeight,
    members,
    mention,
    onTask,
    change,
    workspace: w,
    activity = [],
    chat,
    composer,
    cite,
  } = props;
  const [selectedProfileId, setSelectedProfileId] = useState("");
  const [addHandle, setAddHandle] = useState("");
  const [addBrief, setAddBrief] = useState("");
  const [addStartNow, setAddStartNow] = useState(false);
  const [customDraft, setCustomDraft] = useState<UpsertProfileInput>(emptyCustomPeerDraft);
  const [submittingAdd, setSubmittingAdd] = useState(false);
  const { panel, key, rev, expanded } = panelRoute(route);
  const tab = panel ?? "team";
  const addingPeer = tab === "team" && key === ADD_PARTICIPANT_ROUTE_KEY;
  const addMode: "existing" | "custom" = rev === "custom" || profiles.length === 0 ? "custom" : "existing";
  const effectiveSelectedProfileId = selectedProfileId || profiles[0]?.id || "";
  const isPaused = Boolean(pausedProp ?? instance?.paused);
  const resize = useResizableWidth({
    storageKey: "guild.swarm.inspector",
    defaultWidth: 340,
    min: 260,
    max: 700,
    edge: "left",
  });
  function go(next: string, item = "", revision = "", wide = false, main = view) {
    change([main, next, encode(item), revision, wide ? "wide" : ""].join(":").replace(/:+$/, ""));
  }
  const [nowTick, setNowTick] = useState(() => Date.now());
  const effectiveStatus = (p: Peer): SwarmStatus => {
    const base = p.status ?? (p.working ? "working" : "idle");
    if (isPaused && base === "working") return "paused";
    return base;
  };
  const orderedPeers = peers.slice().sort((a, b) => STATUS_RANK[effectiveStatus(a)] - STATUS_RANK[effectiveStatus(b)]);
  const hasWorkingTimer = orderedPeers.some((p) => effectiveStatus(p) === "working" && Boolean(p.turn_started_at));
  useEffect(() => {
    if (!hasWorkingTimer) return;
    setNowTick(Date.now());
    const id = window.setInterval(() => setNowTick(Date.now()), 30_000);
    return () => window.clearInterval(id);
  }, [hasWorkingTimer]);

  const files = w?.files ?? [];
  const file = files.find((f) => f.path === key);
  const topics = groupBy(w?.topics ?? [], (p) => p.topic);
  const pending = new Set(task?.unread_mentions?.map((m) => m.comment_id));
  const alerts = posts.filter((p) => pending.has(p.id));
  const alertIds = new Set(alerts.map((p) => p.id));
  const byAuthor = groupBy(
    posts.filter((p) => !alertIds.has(p.id)),
    (p) => p.sender_handle,
  );
  const handles = Array.from(
    new Set([...posts.flatMap((p) => (p.sender_handle ? [p.sender_handle] : [])), ...peers.map((p) => p.handle)]),
  );
  const color = (h: string) => `var(--chart-${1 + (Math.max(0, handles.indexOf(h)) % 6)})`;
  const postIds = new Set(posts.map((p) => p.id));
  const work = activity.filter((p) => !postIds.has(p.id));
  const entries = [
    ...exchanges(posts.filter((p) => !alertIds.has(p.id))).map((group) => ({
      kind: "post" as const,
      time: group.at(-1)!.created_at,
      group,
    })),
    ...files.map((f) => ({ kind: "file" as const, time: f.time, f })),
    ...Array.from(topics, ([name, items]) => ({ kind: "topic" as const, time: items[0]!.time, name, items })),
    ...work.map((p) => ({ kind: "task" as const, time: p.created_at, p })),
  ].sort((a, b) => Date.parse(b.time) - Date.parse(a.time));

  function update(p: Post) {
    const h = p.sender_handle;
    return (
      <article key={p.id} className="min-w-0 border-b border-border/50 py-3">
        <div className="mb-1 flex items-baseline gap-2 text-xs">
          <span className="font-semibold" style={{ color: h ? color(h) : undefined }}>
            {h ? display(h) : p.author_label}
          </span>
          <FadeText className="min-w-0 flex-1 text-muted-foreground">
            {p.addressed_handles?.length ? `→ ${p.addressed_handles.map(display).join(", ")}` : "Everyone"}
          </FadeText>
          <time className="shrink-0 tabular-nums text-muted-foreground">{clock(p.created_at)}</time>
        </div>
        <SwarmFoldedBody
          body={p.body}
          members={members}
          onMention={mention}
          onOpenTask={onTask}
          className="text-base"
        />
      </article>
    );
  }

  function peerFocusLine(p: Peer, status: SwarmStatus, latest?: Post, published?: FileInfo) {
    if ((status === "paused" || status === "failed" || status === "done") && p.status_reason) {
      return p.status_reason;
    }
    if (p.current_focus) return p.current_focus;
    if (latest) return excerpt(latest.body);
    if (p.brief) return excerpt(p.brief);
    if (published) return `Published ${published.path}`;
    return status === "working" ? "Running active turn" : "Waiting for next message";
  }

  function stateCountsSummary() {
    const counts: Record<SwarmStatus, number> = { working: 0, failed: 0, paused: 0, idle: 0, done: 0 };
    for (const p of orderedPeers) counts[effectiveStatus(p)]++;
    const items: { key: string; dot: string; text: string; cls: string }[] = [];
    if (isPaused)
      items.push({
        key: "swarm-paused",
        dot: "bg-amber-500",
        text: "Swarm paused",
        cls: "text-amber-600 dark:text-amber-400 font-medium",
      });
    if (counts.working)
      items.push({
        key: "working",
        dot: "bg-blue-500",
        text: `${counts.working} working`,
        cls: "text-foreground font-medium",
      });
    if (counts.failed)
      items.push({
        key: "failed",
        dot: "bg-destructive",
        text: `${counts.failed} failed`,
        cls: "text-destructive font-medium",
      });
    if (counts.paused && !isPaused)
      items.push({
        key: "paused",
        dot: "bg-amber-500",
        text: `${counts.paused} paused`,
        cls: "text-amber-600 dark:text-amber-400",
      });
    if (counts.idle)
      items.push({
        key: "idle",
        dot: "bg-muted-foreground/50",
        text: `${counts.idle} idle`,
        cls: "text-muted-foreground",
      });
    if (counts.done)
      items.push({
        key: "done",
        dot: "bg-emerald-500",
        text: `${counts.done} stopped`,
        cls: "text-emerald-600 dark:text-emerald-400",
      });
    return items;
  }

  function lane(p: Peer, compact = false, stacked = false) {
    const h = p.handle;
    const latest = byAuthor.get(h)?.at(-1) ?? posts.filter((x) => x.sender_handle === h).at(-1);
    const published = files.find((f) => f.author.replace(/^@/, "") === h);
    const status = effectiveStatus(p);
    const elapsed = status === "working" ? formatTurnElapsed(p.turn_started_at, nowTick) : "";
    const turns = p.turn_count;
    const lastTime = p.last_activity_at ?? latest?.created_at;
    const chatId = p.chat_id;
    const peerKey = p.id || h;
    const focus = peerFocusLine(p, status, latest, published);
    const canPauseToggle = Boolean(onTogglePeerPause && !isPaused && (status === "working" || status === "paused"));

    if (compact) {
      return (
        <button
          key={h}
          type="button"
          className="flex shrink-0 items-center gap-1.5 py-1 text-xs"
          onClick={() => go("team", h)}
        >
          <span className={`size-1.5 shrink-0 rounded-full ${peerDotClass(status)}`} />
          <span className="font-semibold" style={{ color: color(h) }}>
            @{display(h)}
          </span>
          <span className={peerStatusTextClass(status)}>
            {elapsed ? `${peerStatusLabel(status)} ${elapsed}` : peerStatusLabel(status).toLowerCase()}
          </span>
        </button>
      );
    }

    const dimmed = status === "idle" || status === "done" || Boolean(p.dormant);
    return (
      <section
        key={h}
        className={
          stacked
            ? `min-w-0 border-b border-border/60 py-2.5 first:pt-0 last:border-0 ${dimmed ? "opacity-80" : ""}`
            : `min-w-0 border-b border-border/45 px-5 py-2 last:border-0 ${dimmed ? "opacity-80" : ""}`
        }
      >
        <div className="flex items-center gap-2 text-xs">
          <span className={`size-1.5 shrink-0 rounded-full ${peerDotClass(status)}`} />
          <button
            type="button"
            className="shrink-0 font-semibold hover:underline"
            style={{ color: color(h) }}
            onClick={() => go("team", h)}
          >
            @{display(h)}
          </button>
          <span className={`shrink-0 ${peerStatusTextClass(status)}`}>
            {peerStatusLabel(status)}
            {elapsed ? ` ${elapsed}` : ""}
          </span>
          <FadeText className="min-w-0 flex-1 text-muted-foreground">
            {[p.profile_label, turns ? `${turns}t` : "", lastTime ? clock(lastTime) : ""].filter(Boolean).join(" · ")}
          </FadeText>
          <div className="flex shrink-0 items-center gap-2 text-muted-foreground">
            <button
              type="button"
              className="hover:text-foreground"
              aria-label={`Address ${display(h)}`}
              onClick={() => {
                if (narrow()) change(view);
                mention(h);
              }}
            >
              @
            </button>
            {canPauseToggle && (
              <button
                type="button"
                className="hover:text-foreground"
                onClick={() => onTogglePeerPause?.(peerKey, status === "working")}
              >
                {status === "paused" ? "Resume" : "Pause"}
              </button>
            )}
            {chatId && onChat && (
              <button type="button" className="hover:text-foreground" onClick={() => onChat(chatId)}>
                Thread ↗
              </button>
            )}
          </div>
        </div>
        <div className="mt-0.5 flex items-baseline gap-2 pl-3.5 text-xs">
          <FadeText className="min-w-0 flex-1 text-foreground/90" title={focus}>
            {focus}
          </FadeText>
          {published && (
            <button
              type="button"
              className="shrink-0 font-mono text-xs text-muted-foreground underline decoration-foreground/25 underline-offset-2 hover:text-foreground"
              onClick={() => go("files", published.path)}
            >
              {published.path}
            </button>
          )}
        </div>
      </section>
    );
  }

  const dormantControl =
    dormantCount > 0 && onToggleShowDormant ? (
      <button
        type="button"
        disabled={loadingDormant}
        onClick={onToggleShowDormant}
        className="text-xs text-muted-foreground hover:text-foreground"
      >
        {loadingDormant
          ? "Loading dormant…"
          : showingAllDormant
            ? "Hide dormant"
            : `+ ${dormantCount} dormant · Show all`}
      </button>
    ) : null;

  const selectedPeer = !addingPeer ? orderedPeers.find((p) => p.handle === key) : undefined;
  const summaryItems = stateCountsSummary();
  const working = peers.filter((p) => p.working || p.status === "working").length;
  const effectiveTotal = totalPeers ?? peers.length;
  const inspectorOpen = !!panel && panel !== "closed";
  const tabs = [
    "team",
    "files",
    "channels",
    ...(instance && (onUpdateInstance || onSaveAsTemplate) ? ["settings"] : []),
    ...(task ? ["task"] : []),
  ];
  const button = (v: string, active: boolean, click: () => void) => (
    <button
      key={v}
      type="button"
      onClick={click}
      aria-current={active ? "page" : undefined}
      className={`shrink-0 border-b-2 py-2.5 capitalize ${active ? "border-current font-medium" : "border-transparent text-muted-foreground hover:text-foreground"}`}
    >
      {v}
    </button>
  );
  const inspectorTabs = tabs.map((t) => button(t, t === tab, () => go(t)));
  const stream = (
    <div
      key="stream"
      data-scrollable
      className="min-h-0 flex-1 overflow-y-auto overscroll-contain px-4 pt-3 text-sm [overflow-wrap:anywhere] @3xl:px-6"
      style={{ paddingBottom: composerHeight + 16 }}
    >
      {task && (
        <button className="block w-full text-left text-base font-semibold" onClick={() => onTask(task.id)}>
          <FadeText>{task.title}</FadeText>
        </button>
      )}
      <div className="mb-3 text-xs text-muted-foreground">
        {isPaused ? "Paused" : working ? `${working} of ${effectiveTotal} working` : "Idle"} ·{" "}
        {countLabel(posts.length, "message")}
      </div>
      {alerts.map((p) => (
        <section key={p.id} className="mb-3 border-l-2 border-amber-500 pl-3">
          <div className={label}>Mentioned you · {clock(p.created_at)}</div>
          {update(p)}
          {p.sender_handle && (
            <button
              type="button"
              className="py-1 text-xs font-medium text-foreground underline decoration-foreground/30 underline-offset-2 hover:decoration-foreground"
              onClick={() => mention(p.sender_handle!)}
            >
              Reply to @{display(p.sender_handle)}
            </button>
          )}
        </section>
      ))}
      {!entries.length && !alerts.length && <p className={label}>Waiting for the first update</p>}
      {entries.map((e) => {
        if (e.kind === "post") {
          const g = e.group;
          if (g.length === 1) return update(g[0]!);
          return (
            <details key={g[0]!.id} className="border-b border-border/50 py-3">
              <summary className="flex cursor-pointer list-none items-baseline gap-2 text-xs text-muted-foreground hover:text-foreground [&::-webkit-details-marker]:hidden">
                <time className="shrink-0 tabular-nums">{clock(e.time)}</time>
                <span className="shrink-0 font-medium text-foreground">{g.length} directed messages</span>
                <FadeText className="min-w-0 flex-1">
                  {Array.from(new Set(g.flatMap((p) => [p.sender_handle!, ...p.addressed_handles!])))
                    .map(display)
                    .join(" · ")}
                </FadeText>
              </summary>
              <div className="border-l border-border pl-3">{g.slice().reverse().map(update)}</div>
            </details>
          );
        }
        if (e.kind === "task")
          return (
            <button
              key={e.p.id}
              onClick={() => go("task")}
              className="block w-full border-b border-border/50 py-2 text-left text-xs text-muted-foreground"
            >
              <FadeText>
                {clock(e.time)} · {task?.task_key} · {e.p.author_label} · {excerpt(e.p.body)}
              </FadeText>
            </button>
          );
        return (
          <button
            key={e.kind + (e.kind === "file" ? e.f.path : e.name)}
            className="block w-full border-b border-border/50 py-3 text-left text-xs text-muted-foreground"
            onClick={() => (e.kind === "file" ? go("files", e.f.path) : go("channels", e.name))}
          >
            {clock(e.time)} ·{" "}
            {e.kind === "file" ? (
              <>
                <span style={{ color: color(e.f.author) }}>{display(e.f.author)}</span> published{" "}
                <span className="font-mono text-foreground underline">{e.f.path}</span> · {e.f.revision.slice(0, 7)}
              </>
            ) : (
              <>
                #{e.name} · {excerpt(e.items[0]!.body)}
              </>
            )}
          </button>
        );
      })}
    </div>
  );
  const content = (
    <div
      key={tab + key + rev}
      data-scrollable
      className="min-h-0 flex-1 overflow-y-auto overscroll-contain p-4 text-sm [overflow-wrap:anywhere]"
    >
      {tab === "files" &&
        (file && w ? (
          <FileBody
            id={w.id}
            file={file}
            rev={rev}
            select={(r) => go("files", file.path, r, expanded)}
            back={() => go("files", "", "", expanded)}
            cite={(text) => {
              cite?.(text);
              if (narrow()) change(view);
            }}
          />
        ) : (
          <>
            {files.map((f) => (
              <button
                className="block w-full border-b border-border/50 py-2 text-left"
                key={f.path}
                onClick={() => go("files", f.path, "", expanded)}
              >
                <span className="font-mono text-xs">{f.path}</span>
                <div className={label}>
                  {display(f.author)} · {clock(f.time)} · {f.revision.slice(0, 7)}
                </div>
              </button>
            ))}
            {!files.length && <p className={label}>No shared files yet</p>}
          </>
        ))}
      {tab === "team" &&
        (key && !addingPeer && selectedPeer ? (
          <LivePeerDetailPanel
            peer={selectedPeer}
            display={display}
            color={color(selectedPeer.handle)}
            isPaused={isPaused}
            modelChoices={modelChoices}
            integrations={integrations}
            executors={executors}
            onBack={() => go("team")}
            onMention={() => {
              if (narrow()) change(view);
              mention(selectedPeer.handle);
            }}
            onChat={onChat}
            onTogglePeerPause={onTogglePeerPause}
            onUpdatePeer={onUpdatePeer}
            onRetirePeer={onRetirePeer}
            postsNode={
              (byAuthor.get(key) ?? []).length > 0 ? (byAuthor.get(key) ?? []).slice().reverse().map(update) : null
            }
          />
        ) : key && !addingPeer ? (
          <>
            <button className={label} onClick={() => go("team")}>
              ← Team
            </button>
            <h3 className="my-3 font-semibold" style={{ color: color(key) }}>
              @{display(key)}
            </h3>
            <div className="flex justify-between text-xs text-blue-500">
              <button
                onClick={() => {
                  if (narrow()) change(view);
                  mention(key);
                }}
              >
                Address @{display(key)}
              </button>
            </div>
            {(byAuthor.get(key) ?? []).slice().reverse().map(update)}
          </>
        ) : (
          <div className="space-y-1">
            {orderedPeers.length > 0 && (
              <div className="mb-2 flex flex-wrap items-center justify-between gap-2 border-b border-border/50 pb-2.5 text-xs">
                <div className="flex flex-wrap items-center gap-2.5">
                  {summaryItems.map((item) => (
                    <span key={item.key} className={`inline-flex items-center gap-1.5 tabular-nums ${item.cls}`}>
                      <span className={`size-1.5 shrink-0 rounded-full ${item.dot}`} />
                      {item.text}
                    </span>
                  ))}
                </div>
                <div className="flex items-center gap-2.5">
                  {onToggleSwarmPause && (
                    <button
                      type="button"
                      className="text-muted-foreground hover:text-foreground"
                      onClick={onToggleSwarmPause}
                    >
                      {isPaused ? "Resume" : "Pause"}
                    </button>
                  )}
                  {(onAddPeer || onOpenParticipants) && (
                    <button
                      type="button"
                      className="text-muted-foreground hover:text-foreground"
                      onClick={() => {
                        if (onAddPeer) {
                          if (addingPeer) {
                            go("team");
                          } else {
                            if (!selectedProfileId && profiles.length > 0) {
                              setSelectedProfileId(profiles[0]!.id);
                            }
                            go("team", ADD_PARTICIPANT_ROUTE_KEY, profiles.length > 0 ? "existing" : "custom");
                          }
                        } else {
                          onOpenParticipants?.();
                        }
                      }}
                    >
                      {addingPeer ? "Cancel" : "+ Add participant"}
                    </button>
                  )}
                </div>
              </div>
            )}
            {addingPeer && onAddPeer && (
              <div className="mb-3 space-y-3 border-b border-border/60 pb-3 text-xs">
                <div className="flex items-center gap-3 border-b border-border/40 pb-1.5">
                  {profiles.length > 0 && (
                    <button
                      type="button"
                      onClick={() => go("team", ADD_PARTICIPANT_ROUTE_KEY, "existing")}
                      className={
                        addMode === "existing"
                          ? "font-medium text-foreground underline underline-offset-4"
                          : "text-muted-foreground hover:text-foreground"
                      }
                    >
                      Existing agent
                    </button>
                  )}
                  <button
                    type="button"
                    onClick={() => go("team", ADD_PARTICIPANT_ROUTE_KEY, "custom")}
                    className={
                      addMode === "custom"
                        ? "font-medium text-foreground underline underline-offset-4"
                        : "text-muted-foreground hover:text-foreground"
                    }
                  >
                    Custom peer
                  </button>
                </div>
                {addMode === "existing" && profiles.length > 0 ? (
                  <div className="space-y-2">
                    <select
                      aria-label="Select agent"
                      value={effectiveSelectedProfileId}
                      onChange={(e) => setSelectedProfileId(e.target.value)}
                      className="w-full rounded-md border border-border/60 bg-background px-2 py-1.5 text-xs text-foreground outline-none"
                    >
                      {profiles.map((p) => (
                        <option key={p.id} value={p.id}>
                          {p.label} (@{p.slug})
                        </option>
                      ))}
                    </select>
                    <input
                      type="text"
                      aria-label="Participant handle"
                      value={addHandle}
                      onChange={(e) => setAddHandle(e.target.value)}
                      placeholder="Handle (optional)"
                      className="w-full border-0 border-b border-border/50 bg-transparent py-1 font-mono text-xs text-foreground placeholder:text-muted-foreground/50 shadow-none outline-none"
                    />
                  </div>
                ) : (
                  <SwarmMemberEditor
                    id="add-live-custom-peer"
                    value={customDraft}
                    existing={false}
                    compact
                    showMachinePool
                    instructionsHint="Initial instructions for this peer"
                    onChange={setCustomDraft}
                    modelChoices={modelChoices}
                    integrations={integrations}
                    executors={executors}
                  />
                )}
                <textarea
                  rows={2}
                  aria-label="Opening brief"
                  value={addBrief}
                  onChange={(e) => setAddBrief(e.target.value)}
                  placeholder="Optional opening brief…"
                  className="w-full resize-none border-0 border-b border-border/50 bg-transparent py-1 text-xs text-foreground placeholder:text-muted-foreground/50 shadow-none outline-none"
                />
                <label className="flex items-center gap-2 text-xs text-muted-foreground">
                  <input
                    type="checkbox"
                    checked={addStartNow}
                    onChange={(e) => setAddStartNow(e.target.checked)}
                    className="size-3.5 accent-foreground"
                  />
                  Start immediately
                </label>
                <div className="flex items-center justify-end gap-2">
                  <button
                    type="button"
                    disabled={submittingAdd}
                    onClick={() => go("team")}
                    className="px-2 py-1 text-muted-foreground hover:text-foreground"
                  >
                    Cancel
                  </button>
                  <button
                    type="button"
                    disabled={
                      submittingAdd ||
                      (addMode === "existing"
                        ? !effectiveSelectedProfileId
                        : !customDraft.label.trim() && !customDraft.slug.trim())
                    }
                    onClick={async () => {
                      setSubmittingAdd(true);
                      try {
                        if (addMode === "existing") {
                          await onAddPeer({
                            profile_id: effectiveSelectedProfileId,
                            handle: addHandle.trim() || undefined,
                            brief: addBrief.trim() || undefined,
                            start: addStartNow,
                          });
                        } else {
                          await onAddPeer({
                            handle: customDraft.slug.trim() || undefined,
                            label: customDraft.label.trim() || customDraft.slug.trim(),
                            role_summary: customDraft.description.trim() || undefined,
                            system_prompt: customDraft.system_prompt.trim() || undefined,
                            model_route: customDraft.model_route.trim() || undefined,
                            runtime_kind: customDraft.runtime_kind || undefined,
                            external_harness: customDraft.external_harness?.trim() || undefined,
                            machine_pool: customDraft.machine_pool?.trim() || undefined,
                            mcp_policy: customDraft.mcp_policy,
                            brief: addBrief.trim() || undefined,
                            start: addStartNow,
                          });
                        }
                        go("team");
                        setAddHandle("");
                        setAddBrief("");
                        setAddStartNow(false);
                        setCustomDraft(emptyCustomPeerDraft());
                      } finally {
                        setSubmittingAdd(false);
                      }
                    }}
                    className="rounded-md bg-foreground px-2.5 py-1 font-medium text-background hover:opacity-90 disabled:opacity-50"
                  >
                    {submittingAdd ? "Adding…" : "Add participant"}
                  </button>
                </div>
              </div>
            )}
            {orderedPeers.map((p) => lane(p, false, true))}
            {dormantControl && <div className="pt-2">{dormantControl}</div>}
          </div>
        ))}
      {tab === "settings" && instance && (
        <LiveSwarmSettingsPanel
          instance={instance}
          executors={executors}
          isAdmin={isAdmin}
          onUpdateInstance={onUpdateInstance}
          onSaveAsTemplate={onSaveAsTemplate}
        />
      )}
      {tab === "channels" &&
        (!topics.size ? (
          <p className={label}>No channels yet</p>
        ) : (
          Array.from(topics, ([name, items]) => (
            <section key={name} className="border-b border-border py-2">
              <button className="text-sm font-medium" onClick={() => go("channels", key === name ? "" : name)}>
                #{name} · {items.length}
              </button>
              {key === name &&
                items.map((p, i) => (
                  <article className="border-t border-border/45 py-2.5" key={p.time + i}>
                    <div className="mb-1 flex items-baseline gap-2 text-xs">
                      <FadeText className="min-w-0 flex-1 font-medium">{p.author}</FadeText>
                      <time className="shrink-0 tabular-nums text-muted-foreground">{clock(p.time)}</time>
                    </div>
                    <SwarmFoldedBody
                      body={p.body}
                      members={members}
                      onMention={mention}
                      onOpenTask={onTask}
                      className="text-base"
                    />
                  </article>
                ))}
            </section>
          ))
        ))}
      {tab === "task" && task && (
        <>
          <button className="text-left font-medium" onClick={() => onTask(task.id)}>
            {task.task_key} · {task.title} →
          </button>
          <p className={label}>{task.status.replaceAll("_", " ")}</p>
          {work.slice().reverse().map(update)}
        </>
      )}
    </div>
  );
  function narrow() {
    return root.current && getComputedStyle(root.current).getPropertyValue("--single").trim() === "1";
  }
  const root = useRef<HTMLDivElement>(null);
  return (
    <div className="@container flex min-h-0 min-w-0 flex-1 flex-col text-sm">
      <div ref={root} className="flex min-h-0 flex-1 flex-col [--single:1] @3xl:[--single:0]">
        <div
          data-scrollable
          className="flex shrink-0 items-center gap-3 overflow-x-auto px-4 pt-1.5 text-xs @3xl:hidden"
        >
          {orderedPeers.map((p) => lane(p, true))}
        </div>
        <nav
          data-scrollable
          aria-label="Run view"
          className="flex shrink-0 gap-4 overflow-x-auto border-b border-border/60 px-4 text-xs @3xl:hidden"
        >
          {button("activity", !inspectorOpen && view === "activity", () => change("activity"))}
          {tabs.map((t) => button(t, t === panel, () => go(t)))}
          {button("chat", !inspectorOpen && view === "chat", () => change("chat"))}
        </nav>
        <div className="flex min-h-0 flex-1">
          <main className={`relative min-h-0 min-w-0 flex-1 flex-col ${inspectorOpen ? "hidden @3xl:flex" : "flex"}`}>
            <nav className="hidden shrink-0 items-center gap-5 border-b border-border/50 px-5 text-xs @3xl:flex">
              {(["activity", "chat"] as const).map((v) =>
                button(v, v === view, () => go(panel ?? "", key, rev, expanded, v)),
              )}
              {summaryItems.length > 0 && (
                <button
                  type="button"
                  onClick={() => go("team")}
                  className="ml-auto flex items-center gap-2.5 text-muted-foreground transition-colors hover:text-foreground"
                >
                  {summaryItems.map((item) => (
                    <span key={item.key} className={`inline-flex items-center gap-1.5 tabular-nums ${item.cls}`}>
                      <span className={`size-1.5 shrink-0 rounded-full ${item.dot}`} />
                      {item.text}
                    </span>
                  ))}
                </button>
              )}
              <button
                className={`${summaryItems.length > 0 ? "" : "ml-auto "}text-muted-foreground hover:text-foreground`}
                onClick={() => go(tab === "closed" ? "team" : "closed")}
              >
                {tab === "closed" ? "Show panel" : "Hide panel"}
              </button>
            </nav>
            {view === "chat" ? chat : stream}
            {composer}
          </main>
          {tab !== "closed" && (
            <aside
              aria-label="Swarm inspector"
              className={`relative min-h-0 w-full shrink-0 flex-col border-border bg-background @3xl:flex @3xl:max-w-[60%] @3xl:border-l @3xl:w-[var(--inspector)] ${inspectorOpen ? "flex" : "hidden"}`}
              style={{ "--inspector": expanded ? "58%" : `${resize.width}px` } as CSSProperties}
            >
              {!expanded && (
                <ResizeHandle
                  onMouseDown={resize.startResize}
                  onDoubleClick={resize.resetWidth}
                  isResizing={resize.isResizing}
                  ariaLabel="Resize inspector"
                />
              )}
              <nav
                data-scrollable
                className="hidden shrink-0 items-center gap-3 overflow-x-auto border-b border-border/50 px-3 text-xs @3xl:flex"
              >
                {inspectorTabs}
                <button className="ml-auto text-blue-500" onClick={() => go(tab, key, rev, !expanded)}>
                  {expanded ? "Restore" : "Expand"}
                </button>
              </nav>
              {content}
            </aside>
          )}
        </div>
      </div>
    </div>
  );
}
