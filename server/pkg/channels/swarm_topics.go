package channels

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"

	"github.com/jackc/pgx/v5"
	"guild.dev/server/pkg/db"
)

var topicName = regexp.MustCompile("^[a-z0-9][a-z0-9_-]*$")

// Channel posts are pull-only. A subscription surfaces unread counts at
// the next turn without waking a peer or injecting the message body.
func (s *SwarmWorkspace) Channel(ctx context.Context, org, user, chat, profile, action, topic, body, query string) (json.RawMessage, error) {
	var result json.RawMessage
	err := db.WithTx(ctx, s.Pool, func(tx pgx.Tx) error {
		instance, handle, err := activePeer(ctx, tx, org, user, chat, profile)
		if err != nil {
			return err
		}
		if action == "list" {
			return tx.QueryRow(ctx, `WITH names AS (
 SELECT topic FROM swarm_posts WHERE instance_id=$1 AND topic<>''
 UNION SELECT topic FROM swarm_subscriptions WHERE instance_id=$1 AND chat_id=$2
 ) SELECT coalesce(json_agg(x ORDER BY x.topic),'[]') FROM (
 SELECT n.topic,coalesce(s.subscribed,false) subscribed,
 count(p.id) FILTER(WHERE p.id>coalesce(s.consumed,0) AND p.author<>$3) unread
 FROM names n LEFT JOIN swarm_subscriptions s ON s.instance_id=$1 AND s.chat_id=$2 AND s.topic=n.topic
 LEFT JOIN swarm_posts p ON p.instance_id=$1 AND p.topic=n.topic
 GROUP BY n.topic,s.subscribed,s.consumed) x`, instance, chat, "@"+handle).Scan(&result)
		}
		if !topicName.MatchString(topic) {
			return errors.New("use a lowercase channel name without #")
		}
		switch action {
		case "post":
			if body == "" {
				return errors.New("body required")
			}
			// Serialize publishes before assigning IDs to preserve cursor order.
			if _, err = tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1,0))", instance+":"+topic); err != nil {
				return err
			}
			err = tx.QueryRow(ctx, `INSERT INTO swarm_posts(instance_id,topic,author,body) VALUES($1,$2,$3,$4)
 RETURNING json_build_object('id',id,'topic',topic)`, instance, topic, "@"+handle, body).Scan(&result)
			if err != nil {
				return err
			}
			return notifySwarmInstanceChanged(ctx, tx, org, instance)
		case "subscribe", "unsubscribe":
			return tx.QueryRow(ctx, `INSERT INTO swarm_subscriptions(instance_id,chat_id,topic,subscribed)
 VALUES($1,$2,$3,$4) ON CONFLICT(instance_id,chat_id,topic) DO UPDATE SET subscribed=excluded.subscribed
 RETURNING json_build_object('topic',topic,'subscribed',subscribed)`, instance, chat, topic, action == "subscribe").Scan(&result)
		case "read", "unread", "search":
			if action == "search" && query == "" {
				return errors.New("query required")
			}
			var high int64
			err = tx.QueryRow(ctx, `SELECT coalesce(json_agg(json_build_object('id',p.id,'author',p.author,'body',p.body,'created_at',p.created_at) ORDER BY p.id),'[]'),coalesce(max(p.id),0)
 FROM swarm_posts p LEFT JOIN swarm_subscriptions s ON s.instance_id=p.instance_id AND s.chat_id=$2 AND s.topic=p.topic
 WHERE p.instance_id=$1 AND p.topic=$3 AND ($4<>'unread' OR (p.id>coalesce(s.consumed,0) AND p.author<>$5))
 AND ($4<>'search' OR strpos(lower(p.body),lower($6))>0)`, instance, chat, topic, action, "@"+handle, query).Scan(&result, &high)
			if err != nil || action == "search" || high == 0 {
				return err
			}
			_, err = tx.Exec(ctx, `INSERT INTO swarm_subscriptions(instance_id,chat_id,topic,consumed) VALUES($1,$2,$3,$4)
 ON CONFLICT(instance_id,chat_id,topic) DO UPDATE SET consumed=greatest(swarm_subscriptions.consumed,excluded.consumed)`, instance, chat, topic, high)
			return err
		default:
			return errors.New("invalid swarm channel action")
		}
	})
	return result, err
}
