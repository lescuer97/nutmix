package goose

import (
	"context"
	"database/sql"
	"testing"

	_ "github.com/jackc/pgx/v5/stdlib"
	migrations "github.com/pressly/goose/v3"
	"github.com/testcontainers/testcontainers-go/modules/postgres"
)

// Start at the last legacy version rather than using the application's setup,
// which would migrate to the latest version before we could insert fixtures.
func migration43DB(t *testing.T) *sql.DB {
	t.Helper()
	ctx := context.Background()
	container, err := postgres.Run(ctx, "postgres:16.2", postgres.BasicWaitStrategies())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := container.Terminate(ctx); err != nil {
			t.Error(err)
		}
	})
	dsn, err := container.ConnectionString(ctx, "sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	migrations.SetBaseFS(embedMigrations)
	if err := migrations.SetDialect(string(POSTGRES)); err != nil {
		t.Fatal(err)
	}
	if err := migrations.UpTo(db, "migrations", 42); err != nil {
		t.Fatal(err)
	}
	return db
}

func migration43Up(db *sql.DB) error   { return migrations.UpTo(db, "migrations", 43) }
func migration43Down(db *sql.DB) error { return migrations.DownTo(db, "migrations", 42) }

func exec43(t *testing.T, db *sql.DB, query string) {
	t.Helper()
	if _, err := db.Exec(query); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}

func assert43(t *testing.T, db *sql.DB, query string) {
	t.Helper()
	var ok bool
	if err := db.QueryRow(query).Scan(&ok); err != nil || !ok {
		t.Fatalf("assertion failed: %s (result %t, error %v)", query, ok, err)
	}
}

func TestMigration43RoundTrip(t *testing.T) {
	db := migration43DB(t)
	exec43(t, db, pendingMelt43)
	exec43(t, db, `INSERT INTO mint_request (quote, request, expiry, minted, state) VALUES ('issued', 'invoice', 10, true, 'ISSUED')`)
	exec43(t, db, `INSERT INTO recovery_signature (id, amount, "B_", "C_", created_at, dleq_e, dleq_s) VALUES
		('key', 8, '\xab01', '\xcd02', 123, '\x0010', '\x00ff'),
		('other', 2, '\x03', '\x04', 456, NULL, NULL)`)
	exec43(t, db, `INSERT INTO melt_request (quote, expiry, fee_reserve, request, amount, state) VALUES
			('q2', 20, 1, 'invoice-2', 7, 'PENDING'), ('no-blanks', 30, 0, 'invoice-3', 9, 'PAID')`)
	exec43(t, db, `INSERT INTO melt_change_message ("B_", created_at, quote, id) VALUES
			('\xff06', 890, 'q2', 'other'), ('\xff05', 789, 'q', 'key')`)
	legacyTables := []string{"mint_request", "melt_request", "melt_change_message", "recovery_signature"}
	before := snapshot43Guards(t, db, legacyTables...)
	if err := migration43Up(db); err != nil {
		t.Fatal(err)
	}
	assert43(t, db, `SELECT count(*) = 2 AND bool_and(m.state = 'SIGNED' AND s.state = 'SIGNED'
		AND m.id = s.id AND m.amount IS NOT DISTINCT FROM s.amount AND m.created_at = s.created_at)
		FROM blind_messages m JOIN blind_signatures s ON s."C_" = m.blind_sig_id`)
	assert43(t, db, `SELECT s.id = 'key' AND s.amount = 8 AND s.created_at = 123 AND s."C_" = '\xcd02'
		AND s.dleq_e = '\x0010' AND s.dleq_s = '\x00ff' FROM blind_messages m
		JOIN blind_signatures s ON s."C_" = m.blind_sig_id WHERE m."B_" = '\xab01'`)
	assert43(t, db, `SELECT s.id = 'other' AND s.created_at = 456 AND m.blind_sig_id = '\x04'
			AND s.amount = 2 AND s.dleq_e IS NULL AND s.dleq_s IS NULL FROM blind_messages m
			JOIN blind_signatures s ON s."C_" = m.blind_sig_id WHERE m."B_" = '\x03'`)
	assert43(t, db, `SELECT (SELECT count(*) FROM blind_messages) = 4 AND (SELECT count(*) FROM blind_signatures) = 2`)
	assert43(t, db, `SELECT state = 'PENDING' AND blind_sig_id IS NULL AND amount IS NULL AND id = 'key'
		AND created_at = 789 FROM blind_messages WHERE "B_" = '\xff05'`)
	assert43(t, db, `SELECT output_b_refs = ARRAY['ff05'] FROM melt_request WHERE quote = 'q'`)
	assert43(t, db, `SELECT output_b_refs = ARRAY['ff06'] FROM melt_request WHERE quote = 'q2'`)
	assert43(t, db, `SELECT output_b_refs IS NULL FROM melt_request WHERE quote = 'no-blanks'`)
	assert43(t, db, `SELECT output_b_refs IS NULL FROM mint_request WHERE quote = 'issued'`)
	assert43(t, db, `SELECT to_regclass('idx_blind_signatures_created_at') IS NOT NULL
		AND to_regclass('recovery_signature') IS NOT NULL AND to_regclass('melt_change_message') IS NOT NULL`)
	if err := migration43Down(db); err != nil {
		t.Fatal(err)
	}
	if after := snapshot43Guards(t, db, legacyTables...); after != before {
		t.Fatalf("round trip changed legacy rows:\nbefore: %s\nafter: %s", before, after)
	}
	// Reapplying also checks that Down removed the new enum, function and index.
	if err := migration43Up(db); err != nil {
		t.Fatalf("reapply migration 43: %v", err)
	}
}
