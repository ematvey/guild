package db

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"guild.dev/server/pkg/bus"
)

// Querier is the common query interface satisfied by *pgxpool.Pool, *pgxpool.Conn, and pgx.Tx.
type Querier interface {
	Exec(ctx context.Context, sql string, arguments ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// Open opens a pgxpool connection pool and verifies connectivity.
func Open(ctx context.Context, databaseURL string, maxConns int32) (*pgxpool.Pool, error) {
	cfg, err := pgxpool.ParseConfig(databaseURL)
	if err != nil {
		return nil, fmt.Errorf("parse database url: %w", err)
	}
	if maxConns > 0 {
		cfg.MaxConns = maxConns
	}
	cfg.MaxConnIdleTime = 30 * time.Second
	cfg.HealthCheckPeriod = 30 * time.Second

	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("create pgx pool: %w", err)
	}
	if err := HealthCheck(ctx, pool); err != nil {
		pool.Close()
		return nil, err
	}
	return pool, nil
}

// HealthCheck pings PostgreSQL using a short query.
func HealthCheck(ctx context.Context, pool *pgxpool.Pool) error {
	var one int
	if err := pool.QueryRow(ctx, "SELECT 1").Scan(&one); err != nil {
		return fmt.Errorf("postgres health check: %w", err)
	}
	return nil
}

type pendingNotify struct {
	channel string
	payload string
}

type txWithNotify struct {
	pgx.Tx
	pool    *pgxpool.Pool
	mu      sync.Mutex
	pending []pendingNotify
}

func (t *txWithNotify) enqueue(channel, payload string) {
	t.mu.Lock()
	t.pending = append(t.pending, pendingNotify{channel: channel, payload: payload})
	t.mu.Unlock()
}

func (t *txWithNotify) flush() {
	t.mu.Lock()
	items := t.pending
	t.pending = nil
	t.mu.Unlock()
	if len(items) == 0 {
		return
	}
	b := busForPool(t.pool)
	if b == nil {
		return
	}
	for _, item := range items {
		if err := b.PublishString(bus.NotifySubject(item.channel), item.payload); err != nil {
			slog.Default().Warn("post-commit notify publish failed", "channel", item.channel, "err", err)
		}
	}
}

// WithTx executes fn inside a single PostgreSQL transaction, committing on nil error
// and rolling back on any error or panic. Notifications queued via Notify inside fn
// are published to Core NATS in FIFO order only after tx.Commit succeeds.
func WithTx(ctx context.Context, pool *pgxpool.Pool, fn func(tx pgx.Tx) error) error {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	ntx := &txWithNotify{
		Tx:   tx,
		pool: pool,
	}
	defer func() {
		if p := recover(); p != nil {
			_ = tx.Rollback(ctx)
			panic(p)
		}
	}()
	if err := fn(ntx); err != nil {
		_ = tx.Rollback(ctx)
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit tx: %w", err)
	}
	ntx.flush()
	return nil
}
