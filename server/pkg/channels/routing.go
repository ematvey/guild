package channels

import (
	"context"
	"fmt"
	"strings"
	"time"

	"guild.dev/server/pkg/crypto"
)

// ThreadSubscription maps an external conversation stream (e.g. a channel reply
// thread or task thread) to one or more Guild agent threads (many-to-many).
// This implements DeepSeek Super-Agent Tier-2 direct routing so follow-up
// messages bypass the persistent router/lead LLM completely.
type ThreadSubscription struct {
	ID           string `json:"id"`
	OrgID        string `json:"org_id"`
	Source       string `json:"source"`
	ExternalID   string `json:"external_id"`
	ChatID       string `json:"chat_id"`
	ProfileID    string `json:"profile_id,omitempty"`
	ParentChatID string `json:"parent_chat_id,omitempty"`
	WakeParent   bool   `json:"wake_parent"`
	CreatedAt    string `json:"created_at"`
	UpdatedAt    string `json:"updated_at"`
}

// SubscribeThread registers (or updates) a direct Tier-2 routing subscription
// from (source, externalID) to chatID.
func (s *Store) SubscribeThread(
	ctx context.Context,
	orgID, source, externalID, chatID, profileID, parentChatID string,
	wakeParent bool,
) (*ThreadSubscription, error) {
	if s == nil || s.pool == nil {
		return nil, errInternal("channels store unavailable")
	}
	source = strings.TrimSpace(source)
	externalID = strings.TrimSpace(externalID)
	if source == "" || externalID == "" || !crypto.IsUUID(chatID) {
		return nil, errBadRequest("source, external_id, and valid chat_id are required")
	}
	var profPtr *string
	if crypto.IsUUID(profileID) {
		profPtr = &profileID
	}
	var parentPtr *string
	if crypto.IsUUID(parentChatID) {
		parentPtr = &parentChatID
	}
	var sub ThreadSubscription
	var created, updated time.Time
	err := s.pool.QueryRow(ctx, `
		INSERT INTO thread_subscriptions
			(org_id, source, external_id, chat_id, profile_id, parent_chat_id, wake_parent)
		VALUES ($1::uuid, $2, $3, $4::uuid, $5::uuid, $6::uuid, $7)
		ON CONFLICT (org_id, source, external_id, chat_id) DO UPDATE
			SET profile_id = COALESCE(EXCLUDED.profile_id, thread_subscriptions.profile_id),
			    parent_chat_id = COALESCE(EXCLUDED.parent_chat_id, thread_subscriptions.parent_chat_id),
			    wake_parent = EXCLUDED.wake_parent,
			    updated_at = now()
		RETURNING id::text, org_id::text, source, external_id, chat_id::text,
		          COALESCE(profile_id::text, ''), COALESCE(parent_chat_id::text, ''),
		          wake_parent, created_at, updated_at`,
		orgID, source, externalID, chatID, profPtr, parentPtr, wakeParent,
	).Scan(
		&sub.ID, &sub.OrgID, &sub.Source, &sub.ExternalID, &sub.ChatID,
		&sub.ProfileID, &sub.ParentChatID, &sub.WakeParent, &created, &updated,
	)
	if err != nil {
		return nil, err
	}
	sub.CreatedAt = created.UTC().Format(time.RFC3339Nano)
	sub.UpdatedAt = updated.UTC().Format(time.RFC3339Nano)
	return &sub, nil
}

// UnsubscribeThread removes a Tier-2 routing subscription.
func (s *Store) UnsubscribeThread(ctx context.Context, orgID, source, externalID, chatID string) error {
	if s == nil || s.pool == nil {
		return nil
	}
	_, err := s.pool.Exec(ctx, `
		DELETE FROM thread_subscriptions
		WHERE org_id = $1::uuid AND source = $2 AND external_id = $3 AND chat_id = $4::uuid`,
		orgID, strings.TrimSpace(source), strings.TrimSpace(externalID), chatID,
	)
	return err
}

// ListThreadSubscriptions returns all subscribed agent threads for (source, externalID).
func (s *Store) ListThreadSubscriptions(ctx context.Context, orgID, source, externalID string) ([]ThreadSubscription, error) {
	if s == nil || s.pool == nil {
		return nil, nil
	}
	rows, err := s.pool.Query(ctx, `
		SELECT id::text, org_id::text, source, external_id, chat_id::text,
		       COALESCE(profile_id::text, ''), COALESCE(parent_chat_id::text, ''),
		       wake_parent, created_at, updated_at
		FROM thread_subscriptions
		WHERE org_id = $1::uuid AND source = $2 AND external_id = $3
		ORDER BY created_at ASC`,
		orgID, strings.TrimSpace(source), strings.TrimSpace(externalID),
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ThreadSubscription
	for rows.Next() {
		var sub ThreadSubscription
		var created, updated time.Time
		if err := rows.Scan(
			&sub.ID, &sub.OrgID, &sub.Source, &sub.ExternalID, &sub.ChatID,
			&sub.ProfileID, &sub.ParentChatID, &sub.WakeParent, &created, &updated,
		); err != nil {
			return nil, err
		}
		sub.CreatedAt = created.UTC().Format(time.RFC3339Nano)
		sub.UpdatedAt = updated.UTC().Format(time.RFC3339Nano)
		out = append(out, sub)
	}
	return out, rows.Err()
}

// FormatConversationEnvelope wraps an inbound channel/thread conversation for a
// Model A (singleton Unified Brain) agent so it sees both the routing envelope
// (channel ID, thread ID, speaker) AND the recent thread messages (including any
// messages sent before the @mention) while retaining one continuous mind.
func FormatConversationEnvelope(channelName, channelTopic, channelID, rootMessageID string, messages []ChannelMessage, profileName string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "[conv: channel:%s:thread:%s · #%s]\n", channelID, rootMessageID, channelName)
	if topic := strings.TrimSpace(channelTopic); topic != "" {
		fmt.Fprintf(&b, "Channel topic: %s\n", topic)
	}
	fmt.Fprintf(&b, "Current channel_id: %s (pass this channel_id to channel_tasks_list when checking this channel's board).\n\n", channelID)
	b.WriteString("Recent messages in this thread:\n")
	for _, m := range messages {
		speaker := strings.TrimSpace(m.AuthorLabel)
		if speaker == "" {
			speaker = "Member"
		}
		fmt.Fprintf(&b, "[%s]: %s\n", speaker, strings.TrimSpace(m.Body))
	}
	fmt.Fprintf(&b, "\nRespond concisely and helpfully as %s to the conversation above.", profileName)
	return b.String()
}
