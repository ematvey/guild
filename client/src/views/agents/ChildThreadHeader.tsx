// Hierarchical provenance breadcrumb for child, subagent, swarm, and task-linked
// threads: `[swarm /]` or `[RES /] [RES-4 /]` -> `[parent / ...] current [distinct subtitle]`.

import { Fragment } from "react";
import { FadeText } from "@guild/ui/components/fade-text";
import type { ThreadLinkedBoard, ThreadLinkedSwarm, ThreadLinkedTask, ThreadProvenance } from "../thread/provenance";

export function ChildThreadHeader({
  provenance,
  onOpenChat,
  onOpenBoard,
  onOpenTask,
  onOpenSwarm,
}: {
  provenance: ThreadProvenance | null;
  onOpenChat: (chatId: string) => void;
  onOpenBoard?: (board: ThreadLinkedBoard) => void;
  onOpenTask?: (task: ThreadLinkedTask) => void;
  onOpenSwarm?: (swarm: ThreadLinkedSwarm) => void;
}) {
  if (
    !provenance ||
    (provenance.ancestors.length === 0 && provenance.task === null && !provenance.board && !provenance.swarm)
  ) {
    return null;
  }

  return (
    <nav aria-label="Thread hierarchy" className="flex min-w-0 items-center gap-1.5 overflow-hidden text-sm">
      {provenance.swarm ? (
        <>
          <button
            type="button"
            onClick={() => onOpenSwarm?.(provenance.swarm!)}
            title={provenance.swarm.label}
            aria-label={`Open swarm ${provenance.swarm.slug}`}
            className="flex min-w-0 max-w-52 shrink-0 rounded-sm font-mono text-xs font-medium text-muted-foreground transition-colors hover:text-foreground hover:underline"
          >
            <FadeText className="min-w-0">{provenance.swarm.slug}</FadeText>
          </button>
          <span aria-hidden="true" className="shrink-0 text-muted-foreground/60">
            /
          </span>
        </>
      ) : (
        <>
          {provenance.board && (
            <>
              <button
                type="button"
                onClick={() => onOpenBoard?.(provenance.board!)}
                title={provenance.board.name}
                aria-label={`Open board ${provenance.board.boardKey}: ${provenance.board.name}`}
                className="shrink-0 rounded-sm font-mono text-xs font-medium text-muted-foreground transition-colors hover:text-foreground hover:underline"
              >
                {provenance.board.boardKey}
              </button>
              <span aria-hidden="true" className="shrink-0 text-muted-foreground/60">
                /
              </span>
            </>
          )}
          {provenance.task && (
            <>
              <button
                type="button"
                onClick={() => onOpenTask?.(provenance.task!)}
                title={provenance.task.title}
                aria-label={`Open task ${provenance.task.identifier}: ${provenance.task.title}`}
                className="shrink-0 rounded-sm font-mono text-xs font-medium text-muted-foreground transition-colors hover:text-foreground hover:underline"
              >
                {provenance.task.identifier}
              </button>
              <span aria-hidden="true" className="shrink-0 text-muted-foreground/60">
                /
              </span>
            </>
          )}
        </>
      )}
      {provenance.ancestors.map((ancestor, idx) => (
        <Fragment key={ancestor.chatId || `segment-${idx}-${ancestor.label}`}>
          {ancestor.chatId ? (
            <button
              type="button"
              onClick={() => onOpenChat(ancestor.chatId)}
              title={ancestor.label}
              aria-label={`Open ${ancestor.label}`}
              className="flex min-w-0 max-w-44 rounded-sm text-sm text-muted-foreground transition-colors hover:text-foreground hover:underline"
            >
              <FadeText className="min-w-0">{ancestor.label}</FadeText>
            </button>
          ) : (
            <span title={ancestor.label} className="flex min-w-0 max-w-44 font-mono text-xs text-muted-foreground">
              <FadeText className="min-w-0">{ancestor.label}</FadeText>
            </span>
          )}
          <span aria-hidden="true" className="shrink-0 text-muted-foreground/60">
            /
          </span>
        </Fragment>
      ))}
      <FadeText className="min-w-0 font-medium text-foreground">{provenance.currentLabel}</FadeText>
      {provenance.subtitle && (
        <FadeText className="ml-2 hidden min-w-0 max-w-60 text-xs text-muted-foreground sm:inline">
          {provenance.subtitle}
        </FadeText>
      )}
    </nav>
  );
}
