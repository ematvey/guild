package testutil

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"guild.dev/server/internal/crypto"
	"guild.dev/server/internal/db"
)

const DefaultTestPGURL = "postgres://guild:guild@localhost:5432/guild"

// NewTestDB creates a fresh isolated PostgreSQL database on GUILD_TEST_PG_URL
// (defaulting to postgres://guild:guild@localhost:5432/guild) and registers
// automatic cleanup to close the pool and drop the database.
func NewTestDB(t *testing.T) (*pgxpool.Pool, string) {
	t.Helper()

	baseURL := strings.TrimSpace(os.Getenv("GUILD_TEST_PG_URL"))
	if baseURL == "" {
		baseURL = DefaultTestPGURL
	}
	parsed, err := url.Parse(baseURL)
	if err != nil {
		t.Fatalf("parse GUILD_TEST_PG_URL %q: %v", baseURL, err)
	}

	ctx := context.Background()
	adminConn, err := pgx.Connect(ctx, baseURL)
	if err != nil {
		t.Fatalf("connect admin postgres (%s): %v", baseURL, err)
	}

	suffix, err := crypto.RandomHex(6)
	if err != nil {
		_ = adminConn.Close(ctx)
		t.Fatalf("random suffix: %v", err)
	}
	dbName := "guild_test_" + suffix
	if _, err := adminConn.Exec(ctx, "CREATE DATABASE "+pgx.Identifier{dbName}.Sanitize()); err != nil {
		_ = adminConn.Close(ctx)
		t.Fatalf("create test database %s: %v", dbName, err)
	}
	_ = adminConn.Close(ctx)

	testURL := *parsed
	testURL.Path = "/" + dbName
	connStr := testURL.String()

	pool, err := db.Open(ctx, connStr, 5)
	if err != nil {
		dropTestDB(baseURL, dbName)
		t.Fatalf("open pool for %s: %v", dbName, err)
	}

	t.Cleanup(func() {
		pool.Close()
		dropTestDB(baseURL, dbName)
	})
	return pool, connStr
}

func dropTestDB(adminURL, dbName string) {
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, adminURL)
	if err != nil {
		return
	}
	defer conn.Close(ctx)
	_, _ = conn.Exec(ctx, fmt.Sprintf("DROP DATABASE IF EXISTS %s WITH (FORCE)", pgx.Identifier{dbName}.Sanitize()))
}
