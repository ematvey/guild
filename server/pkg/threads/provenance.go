package threads

import (
	"context"
	"errors"
	"net/http"
	"regexp"
	"strings"

	"github.com/jackc/pgx/v5"
	"guild.dev/server/pkg/auth"
	"guild.dev/server/pkg/crypto"
)

const maxProvenanceDepth = 10

var provenanceHandleRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)

// ProvenanceBoard identifies the Board owning a task-linked thread.
type ProvenanceBoard struct {
	ID       string `json:"id"`
	BoardKey string `json:"board_key"`
	Name     string `json:"name"`
}

// ProvenanceTask identifies the Task owning a thread or its ancestor chain.
type ProvenanceTask struct {
	ID         string  `json:"id"`
	TaskKey    string  `json:"task_key,omitempty"`
	TaskNumber int     `json:"task_number,omitempty"`
	Title      string  `json:"title"`
	BoardID    *string `json:"board_id,omitempty"`
	ChannelID  *string `json:"channel_id,omitempty"`
	ProjectID  *string `json:"project_id,omitempty"`
}

// ProvenanceNode is one breadcrumb segment (an ancestor or the current thread).
type ProvenanceNode struct {
	ID       string `json:"id"`
	Label    string `json:"label"`
	Subtitle string `json:"subtitle,omitempty"`
}

// ChatProvenance is the permanent, route-independent server-side hierarchy of a Thread.
type ChatProvenance struct {
	Board             *ProvenanceBoard `json:"board,omitempty"`
	Task              *ProvenanceTask  `json:"task,omitempty"`
	SwarmInstanceSlug string           `json:"swarm_instance_slug,omitempty"`
	Ancestors         []ProvenanceNode `json:"ancestors"`
	Current           ProvenanceNode   `json:"current"`
}

type chatChainRow struct {
	ID           string
	Title        string
	ParentChatID string
	ProfileID    string
	Internal     bool
	Type         string
}

type swarmMemberMatch struct {
	TaskID    string
	ChatID    string
	Handle    string
	Role      string
	ChatTitle string
}

type taskMatch struct {
	ID                string
	TaskKey           string
	TaskNumber        int
	Title             string
	BoardID           *string
	ChannelID         *string
	ProjectID         *string
	SwarmInstanceSlug string
	ChatID            string
}

func splitInstanceTitle(raw string) (string, string) {
	cleaned := strings.TrimSpace(raw)
	if cleaned == "" {
		return "", ""
	}
	for _, sep := range []string{" · ", " — "} {
		idx := strings.Index(cleaned, sep)
		if idx <= 0 {
			continue
		}
		left := strings.TrimSpace(cleaned[:idx])
		right := strings.TrimSpace(cleaned[idx+len(sep):])
		if left != "" && right != "" && provenanceHandleRe.MatchString(left) {
			return left, right
		}
	}
	return cleaned, ""
}

// GetChatProvenance resolves a thread's permanent server-side provenance hierarchy
// (Board -> Task -> Ancestors -> Current) directly from PostgreSQL.
func (s *Store) GetChatProvenance(ctx context.Context, orgID, chatID string) (*ChatProvenance, error) {
	// 1. Walk chats.parent_chat_id upward with cycle guard and max depth 10.
	var reverseChain []chatChainRow
	visited := make(map[string]bool, maxProvenanceDepth+1)
	curID := chatID
	for depth := 0; depth <= maxProvenanceDepth && curID != ""; depth++ {
		if visited[curID] {
			break
		}
		visited[curID] = true

		var row chatChainRow
		var parentID, profileID *string
		err := s.pool.QueryRow(ctx,
			`SELECT id::text, COALESCE(title, ''), parent_chat_id::text, profile_id::text,
			        COALESCE(internal, false), COALESCE(type, 'user')
			 FROM chats
			 WHERE id = $1::uuid AND org_id = $2::uuid`,
			curID, orgID,
		).Scan(&row.ID, &row.Title, &parentID, &profileID, &row.Internal, &row.Type)
		if errors.Is(err, pgx.ErrNoRows) {
			if depth == 0 {
				return nil, ErrNotFound("no such thread")
			}
			break
		}
		if err != nil {
			return nil, err
		}
		if parentID != nil {
			row.ParentChatID = *parentID
		}
		if profileID != nil {
			row.ProfileID = *profileID
		}
		reverseChain = append(reverseChain, row)
		curID = row.ParentChatID
	}

	if len(reverseChain) == 0 {
		return nil, ErrNotFound("no such thread")
	}

	currentChat := reverseChain[0]
	// Build oldest/root-first ancestor list and full chainIDs slice.
	ancestorChats := make([]chatChainRow, 0, len(reverseChain)-1)
	chainIDs := make([]string, 0, len(reverseChain))
	for i := len(reverseChain) - 1; i >= 1; i-- {
		ancestorChats = append(ancestorChats, reverseChain[i])
		chainIDs = append(chainIDs, reverseChain[i].ID)
	}
	chainIDs = append(chainIDs, currentChat.ID)

	// 2. Look up task_swarm_members matching chat_id = ANY(chainIDs).
	tsmByChat := make(map[string]swarmMemberMatch)
	tsmTaskIDs := make([]string, 0)
	tsmTaskSeen := make(map[string]bool)
	tsmRows, err := s.pool.Query(ctx,
		`SELECT m.task_id::text, m.chat_id::text, m.handle, m.role,
		        COALESCE(c.title, '')
		 FROM task_swarm_members m
		 LEFT JOIN chats c ON c.id = m.chat_id
		 WHERE m.org_id = $1::uuid AND m.chat_id = ANY($2::uuid[])`,
		orgID, chainIDs,
	)
	if err != nil {
		return nil, err
	}
	for tsmRows.Next() {
		var m swarmMemberMatch
		if err := tsmRows.Scan(&m.TaskID, &m.ChatID, &m.Handle, &m.Role, &m.ChatTitle); err != nil {
			tsmRows.Close()
			return nil, err
		}
		tsmByChat[m.ChatID] = m
		if !tsmTaskSeen[m.TaskID] {
			tsmTaskSeen[m.TaskID] = true
			tsmTaskIDs = append(tsmTaskIDs, m.TaskID)
		}
	}
	if err := tsmRows.Err(); err != nil {
		tsmRows.Close()
		return nil, err
	}
	tsmRows.Close()

	// Look up channel_tasks matching id = ANY(tsmTaskIDs) OR chat_id = ANY(chainIDs).
	var matchedTask *taskMatch
	taskRows, err := s.pool.Query(ctx,
		`SELECT id::text, COALESCE(task_key, ''), COALESCE(task_number, 0), title,
		        board_id::text, channel_id::text, project_id::text,
		        COALESCE(swarm_instance_slug, ''), COALESCE(chat_id::text, '')
		 FROM channel_tasks
		 WHERE org_id = $1::uuid AND deleted_at IS NULL
		   AND (id = ANY($2::uuid[]) OR chat_id = ANY($3::uuid[]))`,
		orgID, tsmTaskIDs, chainIDs,
	)
	if err != nil {
		return nil, err
	}
	currentTSM, hasCurrentTSM := tsmByChat[currentChat.ID]
	for taskRows.Next() {
		var tm taskMatch
		if err := taskRows.Scan(
			&tm.ID, &tm.TaskKey, &tm.TaskNumber, &tm.Title,
			&tm.BoardID, &tm.ChannelID, &tm.ProjectID,
			&tm.SwarmInstanceSlug, &tm.ChatID,
		); err != nil {
			taskRows.Close()
			return nil, err
		}
		if matchedTask == nil {
			c := tm
			matchedTask = &c
		} else if hasCurrentTSM && tm.ID == currentTSM.TaskID {
			c := tm
			matchedTask = &c
		}
	}
	if err := taskRows.Err(); err != nil {
		taskRows.Close()
		return nil, err
	}
	taskRows.Close()

	// 3. If task.board_id is set, look up boards (id, board_key, name).
	var board *ProvenanceBoard
	if matchedTask != nil && matchedTask.BoardID != nil && *matchedTask.BoardID != "" {
		var b ProvenanceBoard
		err := s.pool.QueryRow(ctx,
			`SELECT id::text, board_key, name
			 FROM boards
			 WHERE id = $1::uuid AND org_id = $2::uuid`,
			*matchedTask.BoardID, orgID,
		).Scan(&b.ID, &b.BoardKey, &b.Name)
		if err == nil {
			board = &b
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return nil, err
		}
	}

	// 4. If current chat is a swarm worker and its parent_chat_id is NULL, include the
	// task's Lead chat (role = 'lead' in task_swarm_members, or task.chat_id) as parent ancestor.
	if hasCurrentTSM && currentTSM.Role == "worker" && currentChat.ParentChatID == "" && matchedTask != nil {
		var leadChatID, leadHandle, leadTitle string
		err := s.pool.QueryRow(ctx,
			`SELECT m.chat_id::text, m.handle, COALESCE(c.title, '')
			 FROM task_swarm_members m
			 LEFT JOIN chats c ON c.id = m.chat_id
			 WHERE m.org_id = $1::uuid AND m.task_id = $2::uuid
			   AND m.role = 'lead' AND m.chat_id IS NOT NULL
			 ORDER BY m.created_at ASC
			 LIMIT 1`,
			orgID, matchedTask.ID,
		).Scan(&leadChatID, &leadHandle, &leadTitle)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, err
		}
		if leadChatID == "" && matchedTask.ChatID != "" {
			leadChatID = matchedTask.ChatID
			_ = s.pool.QueryRow(ctx,
				`SELECT COALESCE(title, '') FROM chats WHERE id = $1::uuid AND org_id = $2::uuid`,
				leadChatID, orgID,
			).Scan(&leadTitle)
		}
		if leadChatID != "" && leadChatID != currentChat.ID {
			alreadyPresent := false
			for _, anc := range ancestorChats {
				if anc.ID == leadChatID {
					alreadyPresent = true
					break
				}
			}
			if !alreadyPresent {
				ancestorChats = append(ancestorChats, chatChainRow{
					ID:    leadChatID,
					Title: leadTitle,
				})
				if leadHandle != "" {
					tsmByChat[leadChatID] = swarmMemberMatch{
						TaskID:    matchedTask.ID,
						ChatID:    leadChatID,
						Handle:    leadHandle,
						Role:      "lead",
						ChatTitle: leadTitle,
					}
				}
			}
		}
	}

	swarmSlug := ""
	if matchedTask != nil {
		swarmSlug = strings.TrimSpace(matchedTask.SwarmInstanceSlug)
	}

	// Build normalized ancestors slice (oldest/root first).
	// When the linked task belongs to a Swarm instance, include the Swarm instance
	// as a collective container segment between Task and the Lead/Worker threads.
	ancestors := make([]ProvenanceNode, 0, len(ancestorChats)+1)
	if swarmSlug != "" {
		ancestors = append(ancestors, ProvenanceNode{
			ID:    "",
			Label: swarmSlug,
		})
	}
	for _, anc := range ancestorChats {
		var label string
		tsm, hasTSM := tsmByChat[anc.ID]
		if hasTSM && strings.TrimSpace(tsm.Handle) != "" {
			label = strings.TrimSpace(tsm.Handle)
		} else {
			left, _ := splitInstanceTitle(anc.Title)
			label = left
		}
		if label == "" {
			label = "Parent thread"
		}
		ancestors = append(ancestors, ProvenanceNode{
			ID:    anc.ID,
			Label: label,
		})
	}

	// Build current node label + optional distinct subtitle.
	rawTitle := strings.TrimSpace(currentChat.Title)
	splitLabel, splitSub := splitInstanceTitle(rawTitle)

	var currentLabel, currentSubtitle string
	switch {
	case hasCurrentTSM && strings.TrimSpace(currentTSM.Handle) != "":
		currentLabel = strings.TrimSpace(currentTSM.Handle)
		if splitSub != "" && strings.EqualFold(splitLabel, currentLabel) {
			currentSubtitle = splitSub
		} else if rawTitle != "" && !strings.EqualFold(rawTitle, currentLabel) {
			currentSubtitle = rawTitle
		}
	case splitSub != "":
		currentLabel = splitLabel
		currentSubtitle = splitSub
	default:
		currentLabel = rawTitle
		if currentLabel == "" {
			switch currentChat.Type {
			case "routine":
				currentLabel = "Scheduled task run"
			case "subagent":
				currentLabel = "Subagent thread"
			}
		}
	}

	if strings.EqualFold(currentSubtitle, currentLabel) {
		currentSubtitle = ""
	}

	out := &ChatProvenance{
		Board:             board,
		SwarmInstanceSlug: swarmSlug,
		Ancestors:         ancestors,
		Current: ProvenanceNode{
			ID:       currentChat.ID,
			Label:    currentLabel,
			Subtitle: currentSubtitle,
		},
	}
	if matchedTask != nil {
		out.Task = &ProvenanceTask{
			ID:         matchedTask.ID,
			TaskKey:    matchedTask.TaskKey,
			TaskNumber: matchedTask.TaskNumber,
			Title:      matchedTask.Title,
			BoardID:    matchedTask.BoardID,
			ChannelID:  matchedTask.ChannelID,
			ProjectID:  matchedTask.ProjectID,
		}
	}
	return out, nil
}

func (h *Handler) handleGetChatProvenance(w http.ResponseWriter, r *http.Request) {
	user := auth.UserFromContext(r.Context())
	if user == nil {
		writeErr(w, ErrUnauthorized("authentication required"))
		return
	}
	chatID := r.PathValue("chatID")
	if !crypto.IsUUID(chatID) {
		writeErr(w, ErrBadRequest("invalid chat id"))
		return
	}
	if _, err := h.store.GetChat(r.Context(), user.OrgID, chatID, user); err != nil {
		writeErr(w, err)
		return
	}
	prov, err := h.store.GetChatProvenance(r.Context(), user.OrgID, chatID)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, prov)
}
