import { useMemo } from "react";
import { FadeText } from "@guild/ui/components/fade-text";
import type { SwarmArtifactVersion, TaskComment, TaskSwarmState } from "../../lib/api/channel-tasks";
import { collaborationModes } from "../../lib/api/coordination";

function Version({ v }: { v: SwarmArtifactVersion }) {
  return (
    <div className="space-y-1">
      <p className="text-muted-foreground">
        Revision {v.revision} · @{v.author} · {new Date(v.updated_at).toLocaleString()}
      </p>
      <p className="whitespace-pre-wrap break-words">{v.body}</p>
      {v.evidence && <p className="whitespace-pre-wrap break-words text-muted-foreground">Evidence · {v.evidence}</p>}
    </div>
  );
}

function conversationSummary(comments: TaskComment[]) {
  const conversations = new Map<string, TaskComment[]>();
  for (const item of comments) {
    if (!item.sender_handle && !item.author_profile_id) continue;
    const sender = item.sender_handle ? `@${item.sender_handle}` : item.author_label;
    const key = item.recipient_handle ? `${sender} → @${item.recipient_handle}` : sender;
    const items = conversations.get(key) ?? [];
    items.push(item);
    conversations.set(key, items);
  }
  return [...conversations]
    .map(([name, items]) => ({
      name,
      items: items.sort((a, b) => Date.parse(b.created_at) - Date.parse(a.created_at)),
    }))
    .sort((a, b) => Date.parse(b.items[0]!.created_at) - Date.parse(a.items[0]!.created_at));
}

export function TaskSharedWork({
  swarm,
  comments,
  onJump,
}: {
  swarm: TaskSwarmState;
  comments: TaskComment[];
  onJump: (item: TaskComment) => void;
}) {
  const groups = useMemo(() => conversationSummary(comments), [comments]);
  const work = swarm.work_items ?? [];
  const artifacts = swarm.artifacts ?? [];
  const mode = swarm.collaboration && collaborationModes[swarm.collaboration];
  const disputes = artifacts.flatMap((a) => a.disputes ?? []).filter((d) => !d.resolved_at).length;
  if (!work.length && !artifacts.length && !groups.length && !mode) return null;
  return (
    <section aria-label="Shared work" className="space-y-3 border-t border-border/50 py-3 text-xs leading-relaxed">
      {mode && (
        <div>
          <h3 className="font-medium">Collaboration · {mode[0]}</h3>
          <p className="whitespace-pre-wrap break-words text-muted-foreground">
            {swarm.collaboration_reason || mode[1]}
          </p>
        </div>
      )}
      {work.length > 0 && (
        <div>
          <h3 className="mb-1 font-medium">
            Shared work · {work.filter((w) => w.state === "done").length} of {work.length} complete
          </h3>
          {work.map((w) => (
            <details key={w.id} className="space-y-1 border-b border-border/40 py-1.5">
              <summary className="cursor-pointer break-words">
                {w.title}{" "}
                <span
                  className={w.state === "blocked" ? "text-amber-700 dark:text-amber-400" : "text-muted-foreground"}
                >
                  · {w.state} · {w.owner ? `@${w.owner}` : "Unassigned"}
                </span>
              </summary>
              <div className="space-y-1 pl-3.5">
                <p className="text-muted-foreground">
                  Created by @{w.creator} · Revision {w.revision}
                </p>
                {w.body && <p className="whitespace-pre-wrap break-words">{w.body}</p>}
                {Boolean(w.depends_on?.length) && (
                  <p className="break-words text-muted-foreground">
                    Depends on {w.depends_on.map((id) => work.find((item) => item.id === id)?.title ?? id).join(", ")}
                  </p>
                )}
                {w.result && <p className="whitespace-pre-wrap break-words">Result · {w.result}</p>}
              </div>
            </details>
          ))}
        </div>
      )}
      {artifacts.length > 0 && (
        <div>
          <h3 className="mb-1 font-medium">
            Artifacts, facts and decisions
            {disputes > 0 && (
              <span className="text-amber-700 dark:text-amber-400">
                {" "}
                · {disputes} open {disputes === 1 ? "dispute" : "disputes"}
              </span>
            )}
          </h3>
          {artifacts.map((a) => {
            const open = a.disputes?.filter((d) => !d.resolved_at).length ?? 0;
            return (
              <details key={a.id} className="space-y-1 border-b border-border/40 py-1.5">
                <summary className="cursor-pointer break-words">
                  {a.title}{" "}
                  <span className="text-muted-foreground">
                    · {a.kind} · Revision {a.revision}
                  </span>
                  {open > 0 && <span className="text-amber-700 dark:text-amber-400"> · Disputed</span>}
                </summary>
                <div className="space-y-2 pl-3.5">
                  <Version v={a} />
                  {a.disputes?.map((d) => (
                    <div key={d.id} className="space-y-1 border-l-2 border-border pl-2">
                      <p className={d.resolved_at ? "text-muted-foreground" : "text-amber-700 dark:text-amber-400"}>
                        {d.resolved_at ? "Resolved" : "Open dispute"} · @{d.author} challenged revision {d.revision}
                      </p>
                      <p className="whitespace-pre-wrap break-words">{d.body}</p>
                      {d.evidence && (
                        <p className="whitespace-pre-wrap break-words text-muted-foreground">Evidence · {d.evidence}</p>
                      )}
                      {d.resolved_at && (
                        <>
                          <p className="whitespace-pre-wrap break-words">
                            Resolved by @{d.resolved_by} at revision {d.resolved_revision} · {d.resolution}
                          </p>
                          {d.resolution_evidence && (
                            <p className="whitespace-pre-wrap break-words text-muted-foreground">
                              Evidence · {d.resolution_evidence}
                            </p>
                          )}
                        </>
                      )}
                    </div>
                  ))}
                  {a.versions?.map((v) => (
                    <details key={v.revision}>
                      <summary className="cursor-pointer break-words text-muted-foreground">
                        Revision {v.revision} · {v.title}
                      </summary>
                      <Version v={v} />
                    </details>
                  ))}
                </div>
              </details>
            );
          })}
        </div>
      )}
      {groups.length > 0 && (
        <div>
          <h3 className="mb-1 font-medium">Agent activity</h3>
          {groups.map(({ name, items }) => (
            <details key={name} className="border-b border-border/40 py-1.5">
              <summary className="cursor-pointer break-words">
                {name}{" "}
                <span className="text-muted-foreground">
                  · {items.length} {items.length === 1 ? "update" : "updates"}
                </span>
                <FadeText className="block pl-3.5 text-muted-foreground">
                  {items[0]!.body.replace(/\s+/g, " ")}
                </FadeText>
              </summary>
              <div className="space-y-1 pl-3.5">
                {items.map((item) => (
                  <button
                    type="button"
                    key={item.id}
                    onClick={() => onJump(item)}
                    className="block w-full whitespace-pre-wrap break-words py-1 text-left hover:underline"
                  >
                    <span className="text-muted-foreground">
                      {new Date(item.created_at).toLocaleString()} · Open {item.kind === "event" ? "event" : "message"}{" "}
                      ↗
                    </span>
                    {"\n"}
                    {item.body}
                  </button>
                ))}
              </div>
            </details>
          ))}
        </div>
      )}
    </section>
  );
}
