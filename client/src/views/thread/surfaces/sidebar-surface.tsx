import { memo, useCallback } from "react";
import { useMachines } from "../../../lib/machines-store";
import type { PickedProject } from "../../projects/projects";
import { ChatsPanel } from "../../sidebar/chats-panel";
import {
  archivedProjectsStore,
  chatPaginationStore,
  loadMoreArchivedChats,
  loadMoreProjectChats,
  loadMoreRecentChats,
  projectsStore,
  useSidebarRows,
} from "../chat-stores";
import { useChatActions } from "../hooks/use-chat-actions";
import type { ChatRoute } from "../route";

export const SidebarSurface = memo(function SidebarSurface({
  mode,
  historyFilter,
  onHistoryFilter,
  chatId,
  projectId,
  onOpenChat,
  onNewChatInProject,
  onNewProject,
  onOpenProject,
  onOpenProjectsDirectory,
  projectsPageActive,
  onOpenProjectWorkspace,
  onBackToProjects,
  onOpenChatDeleted,
}: {
  mode?: "history" | "projects";
  historyFilter?: ChatRoute["historyFilter"];
  onHistoryFilter?: (filter: ChatRoute["historyFilter"] | null) => void;
  /** The chat selected by the route. */
  chatId: string | null;
  projectId: string | null;
  onOpenChat: (chatId: string) => void;
  onNewChatInProject: (project: PickedProject) => void;
  onNewProject: () => void;
  onOpenProject?: (id: string) => void;
  onOpenProjectsDirectory?: () => void;
  projectsPageActive?: boolean;
  onOpenProjectWorkspace?: (id: string) => void;
  onBackToProjects?: () => void;
  /** The shown chat was deleted from its row. */
  onOpenChatDeleted: () => void;
}) {
  const { chats, grouping, archivedRows } = useSidebarRows();
  const pagination = chatPaginationStore.use();
  const projects = projectsStore.use();
  const archivedProjects = archivedProjectsStore.use();
  const machines = useMachines();
  const hasMoreProject = useCallback(
    (pid: string) => Boolean(pagination.projects[pid]?.hasMore),
    [pagination.projects],
  );
  const loadingMoreProject = useCallback(
    (pid: string) => Boolean(pagination.projects[pid]?.loading),
    [pagination.projects],
  );
  const handleLoadMoreRecent = useCallback(() => {
    void loadMoreRecentChats();
  }, []);
  const handleLoadMoreProject = useCallback((pid: string) => {
    void loadMoreProjectChats(pid);
  }, []);
  const handleLoadMoreArchived = useCallback(() => {
    void loadMoreArchivedChats();
  }, []);
  const {
    reorderPin,
    pinChat,
    pinProject,
    renameChat,
    archiveChat,
    unarchiveChat,
    deleteChat,
    moveChatToProject,
    renameProject,
    archiveProject,
    unarchiveProject,
  } = useChatActions();
  const renameChatRow = useCallback(
    (id: string, title: string) => {
      void renameChat(id, title);
    },
    [renameChat],
  );
  const archiveChatRow = useCallback(
    (id: string) => {
      void archiveChat(id);
    },
    [archiveChat],
  );
  const unarchiveChatRow = useCallback(
    (id: string) => {
      void unarchiveChat(id);
    },
    [unarchiveChat],
  );
  const deleteChatRow = useCallback(
    (id: string) => {
      void deleteChat(id);
      if (chatId === id) onOpenChatDeleted();
    },
    [deleteChat, chatId, onOpenChatDeleted],
  );
  const renameProjectRow = useCallback(
    (id: string, name: string) => {
      void renameProject(id, name);
    },
    [renameProject],
  );
  const archiveProjectRow = useCallback(
    (id: string) => {
      void archiveProject(id);
    },
    [archiveProject],
  );
  const unarchiveProjectRow = useCallback(
    (id: string) => {
      void unarchiveProject(id);
    },
    [unarchiveProject],
  );

  const moveChatRow = useCallback(
    async (id: string, nextProjectId: string | null) => {
      await moveChatToProject(id, nextProjectId);
    },
    [moveChatToProject],
  );

  return (
    <ChatsPanel
      mode={mode}
      historyFilter={historyFilter}
      onHistoryFilter={onHistoryFilter}
      grouping={grouping}
      loadingChats={chats === null}
      chatId={chatId}
      archivedChats={archivedRows}
      projects={projects}
      archivedProjects={archivedProjects}
      machines={machines}
      projectId={projectId}
      onNewProject={onNewProject}
      onOpenProject={onOpenProject}
      onOpenProjectsDirectory={onOpenProjectsDirectory}
      projectsPageActive={projectsPageActive}
      onOpenProjectWorkspace={onOpenProjectWorkspace}
      onBackToProjects={onBackToProjects}
      onNewChatInProject={onNewChatInProject}
      onRenameProject={renameProjectRow}
      onArchiveProject={archiveProjectRow}
      onUnarchiveProject={unarchiveProjectRow}
      onReorderPin={reorderPin}
      onPinChat={pinChat}
      onPinProject={pinProject}
      onOpenChat={onOpenChat}
      onRenameChat={renameChatRow}
      onArchiveChat={archiveChatRow}
      onUnarchiveChat={unarchiveChatRow}
      onDeleteChat={deleteChatRow}
      onMoveChatToProject={moveChatRow}
      hasMoreRecent={pagination.recent.hasMore}
      loadingMoreRecent={pagination.recent.loading}
      onLoadMoreRecent={handleLoadMoreRecent}
      hasMoreProject={hasMoreProject}
      loadingMoreProject={loadingMoreProject}
      onLoadMoreProject={handleLoadMoreProject}
      hasMoreArchived={pagination.archived.hasMore}
      loadingMoreArchived={pagination.archived.loading}
      onLoadMoreArchived={handleLoadMoreArchived}
    />
  );
});
