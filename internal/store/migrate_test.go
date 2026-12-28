package store

import (
	"context"
	"database/sql"
	"os"
	"testing"

	"github.com/Carlos20052030/webhook-dispatcher/migrations"
	"github.com/golang-migrate/migrate/v4"
	"github.com/golang-migrate/migrate/v4/database/postgres"
	"github.com/golang-migrate/migrate/v4/source/iofs"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Opens a real Postgres. Skips unless TEST_DATABASE_URL is set, so plain
// `go test ./...` stays hermetic. The URL must point to a throwaway DB.
func openTestPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set; skipping DB-backed test")
	}
	pool, err := pgxpool.New(context.Background(), dsn)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { pool.Close() })
	return pool
}

func resetSchema(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	// Drop everything the migration creates, plus the version table.
	_, err := pool.Exec(context.Background(), `
		DROP TABLE IF EXISTS delivery_attempts, deliveries,
		                     endpoint_subscriptions, endpoints,
		                     seen_events, schema_migrations CASCADE;
	`)
	if err != nil {
		t.Fatalf("reset schema: %v", err)
	}
}

func newTestStore(t *testing.T) *Store {
	t.Helper()
	pool := openTestPool(t)
	resetSchema(t, pool)
	if err := Migrate(context.Background(), pool); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return New(pool)
}

func TestMigrate_AppliesAndIsIdempotent(t *testing.T) {
	pool := openTestPool(t)
	resetSchema(t, pool)
	ctx := context.Background()

	if err := Migrate(ctx, pool); err != nil {
		t.Fatalf("first Migrate: %v", err)
	}

	var count int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM schema_migrations`).Scan(&count); err != nil {
		t.Fatalf("count schema_migrations: %v", err)
	}
	if count != 1 {
		t.Fatalf("after first run: schema_migrations has %d rows, want 1", count)
	}

	// Second run must be a no-op, not an error.
	if err := Migrate(ctx, pool); err != nil {
		t.Fatalf("second Migrate: %v", err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM schema_migrations`).Scan(&count); err != nil {
		t.Fatalf("count schema_migrations (2): %v", err)
	}
	if count != 1 {
		t.Fatalf("after second run: schema_migrations has %d rows, want 1", count)
	}

	// Spot-check that the schema actually exists.
	for _, tbl := range []string{
		"endpoints", "endpoint_subscriptions", "deliveries",
		"delivery_attempts", "seen_events",
	} {
		var exists bool
		err := pool.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM information_schema.tables
				WHERE table_schema = 'public' AND table_name = $1
			)`, tbl).Scan(&exists)
		if err != nil {
			t.Fatalf("check table %s: %v", tbl, err)
		}
		if !exists {
			t.Errorf("table %s missing after Migrate", tbl)
		}
	}

	var version int
	var dirty bool
	if err := pool.QueryRow(ctx, `SELECT version, dirty FROM schema_migrations`).Scan(&version, &dirty); err != nil {
		t.Fatalf("read schema_migrations version: %v", err)
	}
	if version != 3 || dirty {
		t.Errorf("schema_migrations: got version=%d dirty=%v, want version=3 dirty=false", version, dirty)
	}

	var hasCycleAttempts bool
	if err := pool.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM information_schema.columns
			WHERE table_schema = 'public'
			  AND table_name = 'deliveries'
			  AND column_name = 'cycle_attempts'
		)`).Scan(&hasCycleAttempts); err != nil {
		t.Fatalf("check cycle_attempts column: %v", err)
	}
	if !hasCycleAttempts {
		t.Errorf("deliveries.cycle_attempts column missing after Migrate")
	}
}

func TestMigrate_003BackfillsCycleAttempts(t *testing.T) {
	pool := openTestPool(t)
	resetSchema(t, pool)
	ctx := context.Background()

	// Apply migrations up to version 2 (before 003_cycle_attempts).
	db, err := sql.Open("pgx", pool.Config().ConnString())
	if err != nil {
		t.Fatalf("open sql.DB: %v", err)
	}
	defer db.Close()

	src, err := iofs.New(migrations.FS, ".")
	if err != nil {
		t.Fatalf("iofs: %v", err)
	}
	driver, err := postgres.WithInstance(db, &postgres.Config{})
	if err != nil {
		t.Fatalf("postgres driver: %v", err)
	}
	m, err := migrate.NewWithInstance("iofs", src, "postgres", driver)
	if err != nil {
		t.Fatalf("migrate instance: %v", err)
	}
	if err := m.Migrate(2); err != nil {
		t.Fatalf("migrate to v2: %v", err)
	}
	_, _ = m.Close()

	const (
		userID = "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
		epID   = "11111111-1111-1111-1111-111111111111"
	)
	if _, err := pool.Exec(ctx, `
		INSERT INTO endpoints (id, user_id, url, secret, active)
		VALUES ($1, $2, 'https://example.com/hook', 'secret', true)`,
		epID, userID,
	); err != nil {
		t.Fatalf("seed endpoint: %v", err)
	}

	rows := []struct {
		id       string
		status   string
		attempts int
		wantCyc  int
	}{
		{"cccccccc-0000-0000-0000-000000000001", "pending", 3, 3},
		{"cccccccc-0000-0000-0000-000000000002", "queued", 4, 4},
		{"cccccccc-0000-0000-0000-000000000003", "in_flight", 5, 5},
		{"cccccccc-0000-0000-0000-000000000004", "succeeded", 2, 0},
		{"cccccccc-0000-0000-0000-000000000005", "dead", 10, 0},
	}
	for _, r := range rows {
		if _, err := pool.Exec(ctx, `
			INSERT INTO deliveries (id, event_id, endpoint_id, user_id, event_type, payload, status, attempts)
			VALUES ($1, $1, $2, $3, 'bookmark.created', '{}'::jsonb, $4, $5)`,
			r.id, epID, userID, r.status, r.attempts,
		); err != nil {
			t.Fatalf("seed delivery %s: %v", r.status, err)
		}
	}

	// Run Migrate to apply version 3 and verify backfill.
	if err := Migrate(ctx, pool); err != nil {
		t.Fatalf("Migrate to latest: %v", err)
	}

	for _, r := range rows {
		var gotAttempts, gotCycle int
		if err := pool.QueryRow(ctx,
			`SELECT attempts, cycle_attempts FROM deliveries WHERE id = $1`, r.id,
		).Scan(&gotAttempts, &gotCycle); err != nil {
			t.Fatalf("query %s: %v", r.status, err)
		}
		if gotAttempts != r.attempts || gotCycle != r.wantCyc {
			t.Errorf("status=%s: got attempts=%d cycle_attempts=%d, want %d and %d",
				r.status, gotAttempts, gotCycle, r.attempts, r.wantCyc)
		}
	}
}
