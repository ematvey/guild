// Global Tasks surface (`/tasks`, `/tasks/<task_id>`): first-class tasks across
// standalone, project-linked, and channel-linked work with Guild's minimal 44px
// header, shared Linear-style List/Board view, and split-pane Task Detail Drawer.

import { useEffect, useMemo, useState } from "react";
import { listAllTasks } from "../../lib/api/channel-tasks";
import { CAPTION_BUTTONS_INSET, TOP_ROW, titleBarDragDeep } from "../../lib/titlebar";
import { listAccessPeople } from "../access/access-api";
import { ChannelBoardView, type TaskAssigneePerson } from "../channels/ChannelBoardView";
import { ChannelTaskDrawer } from "../channels/ChannelTaskDrawer";
import { applyGlobalTasks, useAllTasks } from "../channels/channel-tasks-store";

export function TasksPage({
  taskId = null,
  onOpenTask,
  onCloseTask,
  onOpenChat,
}: {
  taskId?: string | null;
  onOpenTask: (taskId: string) => void;
  onCloseTask: () => void;
  onOpenChat?: (chatId: string) => void;
}) {
  const { tasks, loaded } = useAllTasks();
  const [people, setPeople] = useState<TaskAssigneePerson[]>([]);
  const [fullScreen, setFullScreen] = useState(false);

  useEffect(() => {
    if (!taskId) setFullScreen(false);
  }, [taskId]);

  useEffect(() => {
    if (loaded) return;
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
  }, [loaded]);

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

  const activeCount = useMemo(
    () => tasks.filter((t) => t.status !== "done").length,
    [tasks],
  );
  const drawerOpen = taskId !== null && taskId !== "";

  return (
    <div className="guild-chat-surface flex min-h-0 flex-1 overflow-hidden bg-background text-foreground">
      {/* Main tasks pane (hidden on < md when task detail drawer is open, or always when fullScreen) */}
      <div
        className={`min-h-0 min-w-0 flex-1 flex-col ${
          drawerOpen ? (fullScreen ? "hidden" : "hidden md:flex") : "flex"
        }`}
      >
        <header
          {...titleBarDragDeep}
          className={`flex shrink-0 items-center justify-between gap-2 border-b border-border/50 px-4 ${TOP_ROW} ${drawerOpen ? "" : CAPTION_BUTTONS_INSET}`}
        >
          <div className="flex min-w-0 items-baseline gap-2">
            <span className="font-semibold text-foreground">Tasks</span>
            {activeCount > 0 && (
              <span className="text-xs tabular-nums text-muted-foreground">
                {activeCount}
              </span>
            )}
          </div>
        </header>

        <ChannelBoardView
          tasks={tasks}
          loaded={loaded}
          members={people}
          selectedTaskId={taskId}
          onSelectTask={onOpenTask}
        />
      </div>

      {drawerOpen && (
        <ChannelTaskDrawer
          taskId={taskId}
          tasks={tasks}
          fullScreen={fullScreen}
          onToggleFullScreen={() => setFullScreen((v) => !v)}
          onClose={onCloseTask}
          onOpenChat={onOpenChat}
        />
      )}
    </div>
  );
}
