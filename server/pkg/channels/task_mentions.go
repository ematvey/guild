package channels

import (
	"context"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
)

type TaskMention struct {
	SwarmMessage bool      `json:"swarm_message,omitempty"`
	CommentID    string    `json:"comment_id"`
	AuthorLabel  string    `json:"author_label"`
	Excerpt      string    `json:"excerpt"`
	CreatedAt    time.Time `json:"created_at"`
}

// Leave Markdown links and code intact. Only a unique, complete person name
// outside these spans can become a new structured mention.
var taskMentionProtected = regexp.MustCompile("(?s)```.*?(?:```|$)|``.*?(?:``|$)|`[^`]*(?:`|$)|\\[[^\\]]*\\]\\([^)]*\\)")

func resolveTaskPeople(ctx context.Context, tx pgx.Tx, org, task, body string) (string, error) {
	if !strings.Contains(body, "@") {
		return body, nil
	}
	rows, err := tx.Query(ctx, `SELECT u.id::text,COALESCE(NULLIF(u.display_name,''),split_part(u.email,'@',1)),split_part(u.email,'@',1) FROM users u WHERE u.org_id=$1 AND u.active`, org)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	names := map[string]string{}
	for rows.Next() {
		var id, label, alias string
		if err := rows.Scan(&id, &label, &alias); err != nil {
			return "", err
		}
		for _, name := range []string{label, alias} {
			name = strings.ToLower(strings.TrimSpace(name))
			if name == "" || strings.ContainsAny(name, "[]\n\r\\") || !bodyMentionsToken(body, name) {
				continue
			}
			if prev, exists := names[name]; exists && prev != id {
				names[name] = ""
			} else {
				names[name] = id
			}
		}
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	if len(names) == 0 {
		return body, nil
	}
	peers, err := tx.Query(ctx, "SELECT lower(handle) FROM task_swarm_members WHERE task_id=$1", task)
	if err != nil {
		return "", err
	}
	defer peers.Close()
	for peers.Next() {
		var h string
		if err := peers.Scan(&h); err != nil {
			return "", err
		}
		names[h] = ""
	}
	if err := peers.Err(); err != nil {
		return "", err
	}
	keys := make([]string, 0, len(names))
	for name := range names {
		keys = append(keys, regexp.QuoteMeta(name))
	}
	sort.Slice(keys, func(i, j int) bool { return len(keys[i]) > len(keys[j]) })
	pattern, err := regexp.Compile(`(?i)@(?:` + strings.Join(keys, "|") + `)`)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	protected := taskMentionProtected.FindAllStringIndex(body, -1)
	cursor := 0
	for _, pos := range pattern.FindAllStringIndex(body, -1) {
		for len(protected) > 0 && protected[0][1] <= pos[0] {
			protected = protected[1:]
		}
		if len(protected) > 0 && protected[0][0] < pos[1] {
			continue
		}
		raw := body[pos[0]:pos[1]]
		id := names[strings.ToLower(raw[1:])]
		if id == "" {
			continue
		}
		before := body[:pos[0]]
		after := body[pos[1]:]
		if before != "" {
			r, _ := utf8.DecodeLastRuneInString(before)
			before = string(r)
		}
		if after != "" {
			r, _ := utf8.DecodeRuneInString(after)
			after = string(r)
		}
		if !bodyMentionsToken(before+raw+after, raw[1:]) {
			continue
		}
		b.WriteString(body[cursor:pos[0]])
		b.WriteString("[" + raw + "](/mention/person/" + id + ")")
		cursor = pos[1]
	}
	b.WriteString(body[cursor:])
	return b.String(), nil
}

func recordTaskMentions(ctx context.Context, tx pgx.Tx, org string, c TaskComment) error {
	if c.RecipientMemberID != nil || c.RecipientHandle != "" {
		return nil
	}
	for id := range extractStructuredMentionIDs(stripMarkdownCode(c.Body), "person") {
		if !crypto.IsUUID(id) || (c.AuthorUserID != nil && *c.AuthorUserID == id) {
			continue
		}
		if _, err := tx.Exec(ctx, `INSERT INTO task_comment_mentions(comment_id,user_id)
 SELECT $1,id FROM users WHERE id=$2 AND org_id=$3 AND active ON CONFLICT DO NOTHING`, c.ID, id, org); err != nil {
			return err
		}
	}
	return nil
}

// Only project the viewer's unread comments onto tasks that passed the access check.
func (s *Store) attachTaskMentions(ctx context.Context, org, user string, tasks []ChannelTask) error {
	if len(tasks) == 0 || !crypto.IsUUID(user) {
		return nil
	}
	byID := make(map[string]*ChannelTask, len(tasks))
	for i := range tasks {
		byID[tasks[i].ID] = &tasks[i]
	}
	rows, err := s.pool.Query(ctx, `SELECT c.task_id::text,c.id::text,c.author_label,left(c.body,240),c.created_at,c.swarm_message
 FROM task_comment_mentions m JOIN channel_task_comments c ON c.id=m.comment_id
 WHERE m.user_id=$1 AND m.read_at IS NULL AND c.org_id=$2 AND c.recipient_member_id IS NULL AND coalesce(c.recipient_handle,'')=''
 ORDER BY c.created_at DESC`, user, org)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var task string
		var m TaskMention
		if err := rows.Scan(&task, &m.CommentID, &m.AuthorLabel, &m.Excerpt, &m.CreatedAt, &m.SwarmMessage); err != nil {
			return err
		}
		if t := byID[task]; t != nil {
			m.Excerpt = formatStructuredMentionsPlain(m.Excerpt)
			t.UnreadMentions = append(t.UnreadMentions, m)
		}
	}
	return rows.Err()
}

func (h *Handler) handleReadTaskMention(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller"))
		return
	}
	task, id := r.PathValue("task_id"), r.PathValue("comment_id")
	if !crypto.IsUUID(task) || !crypto.IsUUID(id) {
		writeError(w, errBadRequest("invalid task or comment"))
		return
	}
	t, err := h.store.GetTaskByID(r.Context(), c.OrgID, c.UserID, c.IsAdmin, task)
	if err != nil {
		writeError(w, err)
		return
	}
	err = db.WithTx(r.Context(), h.store.pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(r.Context(), `UPDATE task_comment_mentions SET read_at=now() WHERE user_id=$1 AND comment_id=$2 AND read_at IS NULL AND EXISTS(SELECT 1 FROM channel_task_comments WHERE id=$2 AND task_id=$3 AND org_id=$4)`, c.UserID, id, task, c.OrgID)
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		return notifyTasksChanged(r.Context(), tx, c.OrgID, t.ChannelID, t.ProjectID, t.ID)
	})
	if err != nil {
		writeError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
