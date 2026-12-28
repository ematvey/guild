import { memo, useCallback } from "react";
import type { PickedProject } from "../../projects/projects";
import { useChannelList } from "../../channels/channels-store";
import { ChatsPanel, type ChatsPanelMode } from "../../sidebar/chats-panel";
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
  mode = "all",
  historyFilter,
  onHistoryFilter,
  chatId,
  projectId,
  channelId,
  channelsPageActive,
  onOpenChannel,
  onOpenChannelsHome,
  onNewChannel,
  onOpenChat,
  onNewChatInProject,
  onNewProject,
  onOpenProject,
  onOpenProjectsDirectory,
  projectsPageActive,
  onOpenChatDeleted,
  onOpenChatMoved,
}: {
  mode?: ChatsPanelMode;
  historyFilter?: ChatRoute["historyFilter"];
  onHistoryFilter?: (filter: ChatRoute["historyFilter"] | null) => void;
  /** The chat selected by the route. */
  chatId: string | null;
  projectId: string | null;
  channelId?: string | null;
  channelsPageActive?: boolean;
  onOpenChannel?: (channelId: string) => void;
  onOpenChannelsHome?: () => void;
  onNewChannel?: () => void;
  onOpenChat: (chatId: string) => void;
  onNewChatInProject: (project: PickedProject) => void;
  onNewProject: () => void;
  onOpenProject?: (id: string) => void;
  onOpenProjectsDirectory?: () => void;
  projectsPageActive?: boolean;
  /** The shown chat was deleted from its row. */
  onOpenChatDeleted: () => void;
  /** The shown chat was moved to a different project (or ungrouped). */
  onOpenChatMoved?: (projectId: string | null) => void;
}) {
  const { chats, grouping, archivedRows } = useSidebarRows();
  const pagination = chatPaginationStore.use();
  const projects = projectsStore.use();
  const archivedProjects = archivedProjectsStore.use();
  const channels = useChannelList();
  const hasMoreProject = useCallback(
    (pid: string) => Boolean(pagination.projects[pid]?.hasMore),
    [pagination.projects],
  );
  const loadingMoreProject = useCallback(
    (pid: string) => Boolean(pagination.projects[pid]?.loading),
    [pagination.projects],
  );
  const failedMoreProject = useCallback(
    (pid: string) => Boolean(pagination.projects[pid]?.failed),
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
      const ok = await moveChatToProject(id, nextProjectId);
      if (ok && chatId === id) {
        onOpenChatMoved?.(nextProjectId);
      }
    },
    [moveChatToProject, chatId, onOpenChatMoved],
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
      projectId={projectId}
      channels={channels}
      channelId={channelId}
      channelsPageActive={channelsPageActive}
      onOpenChannel={onOpenChannel}
      onOpenChannelsHome={onOpenChannelsHome}
      onNewChannel={onNewChannel}
      onNewProject={onNewProject}
      onOpenProject={onOpenProject}
      onOpenProjectsDirectory={onOpenProjectsDirectory}
      projectsPageActive={projectsPageActive}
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
      recentPageFailed={Boolean(pagination.recent.failed)}
      onLoadMoreRecent={handleLoadMoreRecent}
      hasMoreProject={hasMoreProject}
      loadingMoreProject={loadingMoreProject}
      projectPageFailed={failedMoreProject}
      onLoadMoreProject={handleLoadMoreProject}
      hasMoreArchived={pagination.archived.hasMore}
      loadingMoreArchived={pagination.archived.loading}
      onLoadMoreArchived={handleLoadMoreArchived}
    />
  );
});
