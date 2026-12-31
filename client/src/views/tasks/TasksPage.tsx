// Global Tasks & Boards surface (`/tasks`, `/boards/<id>`, `/tasks/<task_id>`,
// `/boards/<id>/tasks/<task_id>`, `/boards/<id>/settings[/<column>]`):
// Supports viewing either All tasks or a specific top-level Board with full
// Kanban, List, Column Workflow Pop-ups, Board Settings, and a `+ New board` dialog.

import { useCallback, useEffect, useMemo, useState, type FormEvent } from "react";
import { Add01Icon } from "@hugeicons/core-free-icons";
import { Icon } from "@guild/ui/components/icon";
import { Button } from "@guild/ui/components/button";
import { FadeText } from "@guild/ui/components/fade-text";
import { Input } from "@guild/ui/components/input";
import { Textarea } from "@guild/ui/components/textarea";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogHeader,
  DialogTitle,
} from "@guild/ui/components/dialog";
import { toast } from "sonner";
import {
  createBoard,
  listBoards,
  listBoardTasks,
  type Board,
} from "../../lib/api/boards";
import { listAllTasks, type ChannelTask } from "../../lib/api/channel-tasks";
import { CAPTION_BUTTONS_INSET, TOP_ROW, titleBarDragDeep } from "../../lib/titlebar";
import { setSyncedBoards, useSyncedBoards } from "../../lib/workspace-sync-store";
import { listAccessPeople } from "../access/access-api";
import { ChannelBoardView, type TaskAssigneePerson } from "../channels/ChannelBoardView";
import { ChannelTaskDrawer } from "../channels/ChannelTaskDrawer";
import type { DeepLinkHashTarget } from "../channels/ChannelThreadDrawer";
import {
  applyBoardTasks,
  applyGlobalTasks,
  useAllTasks,
  useBoardTasksLoaded,
} from "../channels/channel-tasks-store";
import type { TasksLayoutMode, TasksQuickFilter } from "../thread/route";
import { MobileShellHeaderLeading } from "../thread/surfaces/mobile-shell-context";

type TaskWithBoardId = ChannelTask & { board_id?: string | null };

export function TasksPage({
  taskId = null,
  boardId = null,
  boardNew = false,
  onOpenBoardNew,
  onCloseBoardNew,
  hashTarget = null,
  view,
  filter = "all",
  boardSettings = false,
  boardSettingsColumn = null,
  onSelectBoard,
  onOpenTask,
  onCloseTask,
  onViewChange,
  onFilterChange,
  onOpenBoardSettings,
  onCloseBoardSettings,
  onSelectBoardSettingsColumn,
  onOpenChat,
}: {
  taskId?: string | null;
  boardId?: string | null;
  boardNew?: boolean;
  onOpenBoardNew?: () => void;
  onCloseBoardNew?: () => void;
  hashTarget?: DeepLinkHashTarget | null;
  view?: TasksLayoutMode;
  filter?: TasksQuickFilter;
  boardSettings?: boolean;
  boardSettingsColumn?: string | null;
  onSelectBoard?: (boardId: string | null) => void;
  onOpenTask: (taskId: string) => void;
  onCloseTask: () => void;
  onViewChange?: (view: TasksLayoutMode) => void;
  onFilterChange?: (filter: TasksQuickFilter) => void;
  onOpenBoardSettings?: (columnSlug?: string | null) => void;
  onCloseBoardSettings?: () => void;
  onSelectBoardSettingsColumn?: (columnSlug: string | null) => void;
  onOpenChat?: (chatId: string) => void;
}) {
  const { tasks: allTasks, loaded: allTasksLoaded } = useAllTasks();
  const selectedBoardId = boardId ?? null;
  const boardTasksLoaded = useBoardTasksLoaded(selectedBoardId);
  const syncedBoards = useSyncedBoards();
  const [people, setPeople] = useState<TaskAssigneePerson[]>([]);
  const [boards, setBoards] = useState<Board[]>(() => syncedBoards ?? []);

  // `+ New board` dialog state (driven by `boardNew` prop or local button click)
  const [createBoardOpen, setCreateBoardOpen] = useState(() => Boolean(boardNew));
  const [newBoardName, setNewBoardName] = useState("");
  const [newBoardKey, setNewBoardKey] = useState("");
  const [newBoardDescription, setNewBoardDescription] = useState("");
  const [creatingBoard, setCreatingBoard] = useState(false);

  useEffect(() => {
    setCreateBoardOpen(Boolean(boardNew));
  }, [boardNew]);

  useEffect(() => {
    const onBoardNew = () => {
      setCreateBoardOpen(true);
    };
    window.addEventListener("guild:board-new", onBoardNew);
    return () => {
      window.removeEventListener("guild:board-new", onBoardNew);
    };
  }, []);

  // Sync boards list from live `workspace_sync` frames; seed once over HTTP on initial paint.
  useEffect(() => {
    if (syncedBoards !== null) {
      setBoards(syncedBoards);
    }
  }, [syncedBoards]);

  useEffect(() => {
    let cancelled = false;
    const load = () => {
      void listBoards()
        .then((rows) => {
          if (!cancelled) {
            const list = Array.isArray(rows) ? rows : [];
            setSyncedBoards(list);
            setBoards(list);
          }
        })
        .catch(() => {
          /* ignore */
        });
    };
    if (syncedBoards === null) {
      load();
    }
    window.addEventListener("guild:boards-changed", load);
    return () => {
      cancelled = true;
      window.removeEventListener("guild:boards-changed", load);
    };
  }, [syncedBoards === null]);

  // Seed all tasks once if store hasn't loaded them yet.
  useEffect(() => {
    if (allTasksLoaded) return;
    let cancelled = false;
    void listAllTasks()
      .then((list) => {
        if (!cancelled) applyGlobalTasks(list);
      })
      .catch(() => {
        /* live socket frames will populate tasks when available */
      });
    return () => {
      cancelled = true;
    };
  }, [allTasksLoaded]);

  // Seed board-specific tasks when a board is selected or after WS reconnect invalidates load flags.
  useEffect(() => {
    if (!selectedBoardId || boardTasksLoaded) return;
    let cancelled = false;
    void listBoardTasks(selectedBoardId)
      .then((list) => {
        if (!cancelled) applyBoardTasks(selectedBoardId, list);
      })
      .catch(() => {
        /* live socket frames will populate tasks when available */
      });
    return () => {
      cancelled = true;
    };
  }, [selectedBoardId, boardTasksLoaded]);

  useEffect(() => {
    let cancelled = false;
    void listAccessPeople()
      .then((list) => {
        if (!cancelled) setPeople(list);
      })
      .catch(() => {
        /* ignore people fetch failure */
      });
    return () => {
      cancelled = true;
    };
  }, []);

  const selectBoard = useCallback(
    (nextBoardId: string | null) => {
      if (onSelectBoard) {
        onSelectBoard(nextBoardId);
      } else if (taskId) {
        onCloseTask();
      }
    },
    [onSelectBoard, taskId, onCloseTask],
  );

  const boardsById = useMemo<Record<string, Board>>(() => {
    const map: Record<string, Board> = {};
    for (const b of boards) map[b.id] = b;
    return map;
  }, [boards]);

  const selectedBoard = useMemo(
    () => (selectedBoardId ? boardsById[selectedBoardId] ?? null : null),
    [boardsById, selectedBoardId],
  );

  const activeTask = useMemo(
    () => (taskId ? allTasks.find((t) => t.id === taskId) ?? null : null),
    [allTasks, taskId],
  );

  const activeTaskBoard = useMemo(() => {
    const targetBoardId =
      (activeTask as TaskWithBoardId | null)?.board_id ?? selectedBoardId;
    return targetBoardId ? boardsById[targetBoardId] ?? null : null;
  }, [activeTask, selectedBoardId, boardsById]);

  const showBoardSettings = Boolean(boardSettings && selectedBoardId);

  const displayedTasks = useMemo(() => {
    if (!selectedBoardId) return allTasks;
    return allTasks.filter((t) => (t as TaskWithBoardId).board_id === selectedBoardId);
  }, [allTasks, selectedBoardId]);

  const displayedLoaded = selectedBoardId
    ? Boolean(boardTasksLoaded || allTasksLoaded)
    : allTasksLoaded;

  const activeCount = useMemo(
    () => displayedTasks.filter((t) => t.status !== "done").length,
    [displayedTasks],
  );
  const drawerOpen = taskId !== null && taskId !== "";

  const handleCreateBoard = async (e: FormEvent) => {
    e.preventDefault();
    const trimmedName = newBoardName.trim();
    if (!trimmedName || creatingBoard) return;
    const trimmedKey = newBoardKey.trim().toUpperCase();
    if (trimmedKey && (trimmedKey.length < 2 || trimmedKey.length > 10 || !/^[A-Z0-9]+$/.test(trimmedKey))) {
      toast.error("Board code must be 2–10 uppercase letters or digits.");
      return;
    }
    setCreatingBoard(true);
    try {
      const created = await createBoard({
        name: trimmedName,
        ...(trimmedKey ? { board_key: trimmedKey } : {}),
        ...(newBoardDescription.trim() ? { description: newBoardDescription.trim() } : {}),
      });
      setBoards((prev) => [...prev, created]);
      window.dispatchEvent(new Event("guild:boards-changed"));
      setCreateBoardOpen(false);
      setNewBoardName("");
      setNewBoardKey("");
      setNewBoardDescription("");
      selectBoard(created.id);
      toast.success(`Created board ${created.name}.`);
    } catch (err) {
      toast.error(err instanceof Error ? err.message : "Could not create board.");
    } finally {
      setCreatingBoard(false);
    }
  };

  const handleBoardUpdated = useCallback((updated: Board) => {
    setBoards((prev) => prev.map((b) => (b.id === updated.id ? updated : b)));
  }, []);

  const handleBoardDeleted = useCallback(
    (deletedId: string) => {
      setBoards((prev) => prev.filter((b) => b.id !== deletedId));
      if (selectedBoardId === deletedId) {
        selectBoard(null);
      }
    },
    [selectedBoardId, selectBoard],
  );

  return (
    <div className="guild-chat-surface flex min-h-0 flex-1 overflow-hidden bg-background text-foreground">
      {/* Main tasks/board pane (hidden when task detail drawer is open) */}
      <div
        className={`min-h-0 min-w-0 flex-1 flex-col ${
          drawerOpen ? "hidden" : "flex"
        }`}
      >
        {!showBoardSettings && (
          <header
            {...titleBarDragDeep}
            className={`flex shrink-0 items-center justify-between gap-2 border-b border-border/50 px-4 ${TOP_ROW} ${drawerOpen ? "" : CAPTION_BUTTONS_INSET}`}
          >
            <div className="flex min-w-0 items-center gap-1.5 text-sm">
              <MobileShellHeaderLeading />
              {selectedBoard ? (
                <>
                  <button
                    type="button"
                    onClick={() => selectBoard(null)}
                    className="shrink-0 text-muted-foreground transition-colors hover:text-foreground"
                  >
                    Tasks
                  </button>
                  <span className="shrink-0 text-muted-foreground/50" aria-hidden="true">
                    /
                  </span>
                  <span className="shrink-0 font-mono text-xs uppercase tracking-wider text-muted-foreground">
                    {selectedBoard.board_key}
                  </span>
                  <FadeText className="min-w-0 font-semibold text-foreground">
                    {selectedBoard.name}
                  </FadeText>
                  {activeCount > 0 && (
                    <span className="shrink-0 text-xs tabular-nums text-muted-foreground">
                      {activeCount}
                    </span>
                  )}
                </>
              ) : (
                <>
                  <span className="font-semibold text-foreground">Tasks</span>
                  {activeCount > 0 && (
                    <span className="text-xs tabular-nums text-muted-foreground">
                      {activeCount}
                    </span>
                  )}
                </>
              )}
            </div>

            <Button
              type="button"
              variant="ghost"
              size="sm"
              onClick={() => (onOpenBoardNew ? onOpenBoardNew() : setCreateBoardOpen(true))}
              className="h-7 shrink-0 gap-1 px-2 text-xs text-muted-foreground hover:text-foreground"
            >
              <Icon icon={Add01Icon} className="size-3.5" aria-hidden="true" />
              <span>New board</span>
            </Button>
          </header>
        )}

        <ChannelBoardView
          boardId={selectedBoardId}
          board={selectedBoard}
          boardsById={boardsById}
          onBoardUpdated={handleBoardUpdated}
          onBoardDeleted={handleBoardDeleted}
          tasks={displayedTasks}
          loaded={displayedLoaded}
          members={people}
          selectedTaskId={taskId}
          onSelectTask={onOpenTask}
          layout={view}
          onLayoutChange={onViewChange}
          filter={filter}
          onFilterChange={onFilterChange}
          settingsOpen={boardSettings}
          settingsColumnSlug={boardSettingsColumn}
          onOpenSettings={onOpenBoardSettings}
          onCloseSettings={onCloseBoardSettings}
          onSelectSettingsColumn={onSelectBoardSettingsColumn}
        />
      </div>

      {drawerOpen && (
        <ChannelTaskDrawer
          taskId={taskId}
          tasks={allTasks}
          loaded={displayedLoaded}
          hashTarget={hashTarget}
          board={activeTaskBoard}
          onOpenBoard={(bId) => selectBoard(bId)}
          onClose={onCloseTask}
          onOpenTask={onOpenTask}
          onOpenChat={onOpenChat}
        />
      )}

      {/* New board dialog */}
      <Dialog
        open={createBoardOpen}
        onOpenChange={(open) => {
          if (!creatingBoard) {
            setCreateBoardOpen(open);
            if (!open) onCloseBoardNew?.();
          }
        }}
      >
        <DialogContent className="max-w-md">
          <DialogHeader>
            <DialogTitle>New board</DialogTitle>
            <DialogDescription>
              Create a top-level board with its own columns, task keys, and agent collective.
            </DialogDescription>
          </DialogHeader>
          <form onSubmit={(e) => void handleCreateBoard(e)} className="space-y-4">
            <div className="space-y-1.5">
              <label htmlFor="new-board-name" className="text-xs font-medium text-foreground">
                Name
              </label>
              <Input
                id="new-board-name"
                autoFocus
                value={newBoardName}
                onChange={(e) => setNewBoardName(e.target.value)}
                placeholder="e.g. Research"
                disabled={creatingBoard}
                className="outline-none focus-visible:ring-0"
              />
            </div>

            <div className="space-y-1.5">
              <label htmlFor="new-board-code" className="text-xs font-medium text-foreground">
                Board code <span className="font-normal text-muted-foreground">(optional)</span>
              </label>
              <Input
                id="new-board-code"
                value={newBoardKey}
                maxLength={10}
                onChange={(e) =>
                  setNewBoardKey(
                    e.target.value
                      .toUpperCase()
                      .replace(/[^A-Z0-9]/g, "")
                      .slice(0, 10),
                  )
                }
                placeholder="e.g. RES"
                disabled={creatingBoard}
                className="font-mono uppercase tracking-wider outline-none focus-visible:ring-0"
              />
            </div>

            <div className="space-y-1.5">
              <label htmlFor="new-board-description" className="text-xs font-medium text-foreground">
                Description <span className="font-normal text-muted-foreground">(optional)</span>
              </label>
              <Textarea
                id="new-board-description"
                value={newBoardDescription}
                onChange={(e) => setNewBoardDescription(e.target.value)}
                rows={2}
                placeholder="What work does this board organize?"
                disabled={creatingBoard}
                className="resize-none outline-none focus-visible:ring-0"
              />
            </div>

            <div className="flex justify-end gap-2">
              <Button
                type="button"
                variant="ghost"
                size="sm"
                disabled={creatingBoard}
                onClick={() => {
                  setCreateBoardOpen(false);
                  onCloseBoardNew?.();
                }}
              >
                Cancel
              </Button>
              <Button type="submit" size="sm" disabled={!newBoardName.trim() || creatingBoard}>
                {creatingBoard ? "Creating…" : "Create board"}
              </Button>
            </div>
          </form>
        </DialogContent>
      </Dialog>
    </div>
  );
}
