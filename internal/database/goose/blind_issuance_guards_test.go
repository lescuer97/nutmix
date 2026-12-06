package goose

import (
	"database/sql"
	"errors"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

const pendingMelt43 = `INSERT INTO melt_request (quote, expiry, fee_reserve, request, amount, state)
	VALUES ('q', 10, 1, 'invoice', 5, 'PENDING')`

// Snapshot the complete fixture rows (including Goose's ledger) without relying
// on connection-local temp tables or PostgreSQL's physical row order.
func snapshot43Guards(t *testing.T, db *sql.DB, tables ...string) string {
	t.Helper()
	snapshot := make([]string, 0, len(tables))
	for _, table := range tables {
		var rows string
		if err := db.QueryRow(`SELECT COALESCE(jsonb_agg(to_jsonb(r) ORDER BY to_jsonb(r)), '[]')::text FROM ` + table + ` r`).Scan(&rows); err != nil {
			t.Fatalf("snapshot %s: %v", table, err)
		}
		snapshot = append(snapshot, rows)
	}
	return strings.Join(snapshot, "\n")
}

func assert43MigrationRejected(t *testing.T, db *sql.DB, migrate func(*sql.DB) error, tables []string, state, reason string) {
	t.Helper()
	before := snapshot43Guards(t, db, tables...)
	err := migrate(db)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != state || !strings.Contains(pgErr.Message, reason) {
		t.Fatalf("want SQLSTATE %s with %q, got %v", state, reason, err)
	}
	if after := snapshot43Guards(t, db, tables...); after != before {
		t.Fatalf("rejected migration changed rows:\nbefore %s\nafter %s", before, after)
	}
}

func TestMigration43UpGuardRollback(t *testing.T) {
	db := migration43DB(t)
	tables := []string{"goose_db_version", "mint_request", "melt_request", "recovery_signature", "melt_change_message"}
	for _, tc := range []struct{ name, setup, state, reason string }{
		{"orphan change", `DELETE FROM melt_request WHERE quote = 'q'`, "P0001", "Legacy change has no pending melt quote: q"},
		{"nonpending melt", `UPDATE melt_request SET state = 'PAID' WHERE quote = 'q'`, "P0001", "Legacy change has no pending melt quote: q"},
		{"ambiguous pending melt", `INSERT INTO melt_change_message ("B_", created_at, quote, id) VALUES ('\x02', 12, 'q', 'k')`, "P0001", "Reconcile pending melt quote q on the old mint before upgrading"},
		{"unknown signed amount", `INSERT INTO recovery_signature ("B_", "C_", created_at, id) VALUES ('\x77', '\x03', 12, 'k')`, "P0001", "Unknown amount for legacy recovery signature B_=77"},
		{"pending and signed collision", `INSERT INTO recovery_signature ("B_", "C_", created_at, id, amount) VALUES ('\x01', '\x03', 12, 'k', 2)`, "23505", "blind_messages_pkey"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			exec43(t, db, `TRUNCATE melt_request, recovery_signature, melt_change_message`)
			exec43(t, db, pendingMelt43)
			exec43(t, db, `INSERT INTO melt_change_message ("B_", created_at, quote, id) VALUES ('\x01', 11, 'q', 'k')`)
			exec43(t, db, tc.setup)
			assert43MigrationRejected(t, db, migration43Up, tables, tc.state, tc.reason)
			assert43(t, db, `SELECT to_regclass('blind_messages') IS NULL AND to_regclass('blind_signatures') IS NULL
				AND to_regtype('blind_issuance_state') IS NULL AND to_regprocedure('valid_output_b_refs(text[])') IS NULL
				AND NOT EXISTS (SELECT FROM information_schema.columns WHERE table_schema = current_schema()
					AND table_name IN ('mint_request', 'melt_request') AND column_name = 'output_b_refs')`)
		})
	}
}

func TestMigration43DownGuardRollback(t *testing.T) {
	db := migration43DB(t)
	if err := migration43Up(db); err != nil {
		t.Fatal(err)
	}
	tables := []string{"goose_db_version", "mint_request", "melt_request", "blind_messages", "blind_signatures"}
	for _, tc := range []struct{ name, setup, state, reason string }{
		{"unused message", `INSERT INTO blind_messages ("B_", id, created_at, state) VALUES ('\x02', 'k', 12, 'UNUSED')`,
			"P0001", "unused state"},
		{"ordered multi-blank melt", pendingMelt43 + `;
			INSERT INTO blind_messages ("B_", id, amount, created_at, state) VALUES
				('\x01', 'k', 0, 12, 'PENDING'), ('\x02', 'k', 0, 12, 'PENDING');
			UPDATE melt_request SET output_b_refs = ARRAY['02','01'] WHERE quote = 'q'`,
			"P0001", "Legacy melt change requires exactly one pending output per referenced quote"},
		{"signed amount exceeds int4", `INSERT INTO blind_signatures ("C_", id, amount, created_at, state)
			VALUES ('\x03', 'k', 2147483648, 12, 'SIGNED');
			INSERT INTO blind_messages ("B_", id, amount, created_at, state, blind_sig_id)
			VALUES ('\x01', 'k', 2147483648, 12, 'SIGNED', '\x03')`,
			"22003", "integer out of range"},
		{"mint output refs", `INSERT INTO blind_signatures ("C_", id, amount, created_at, state)
					VALUES ('\x03', 'k', 1, 12, 'SIGNED');
					INSERT INTO blind_messages ("B_", id, amount, created_at, state, blind_sig_id)
					VALUES ('\x01', 'k', 1, 12, 'SIGNED', '\x03');
					INSERT INTO mint_request (quote, request, expiry, minted, state, output_b_refs)
			VALUES ('issued', 'invoice', 10, true, 'ISSUED', ARRAY['01'])`,
			"P0001", "Legacy mint quotes cannot store output references"},
		{"empty but non-null mint refs", `INSERT INTO mint_request (quote, request, expiry, minted, state, output_b_refs)
			VALUES ('issued', 'invoice', 10, true, 'ISSUED', ARRAY[]::text[])`,
			"P0001", "Legacy mint quotes cannot store output references"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			exec43(t, db, `TRUNCATE mint_request, melt_request, blind_messages, blind_signatures`)
			exec43(t, db, tc.setup)
			assert43MigrationRejected(t, db, migration43Down, tables, tc.state, tc.reason)
			assert43(t, db, `SELECT to_regclass('recovery_signature') IS NOT NULL AND to_regclass('melt_change_message') IS NOT NULL
				AND to_regclass('idx_blind_signatures_created_at') IS NOT NULL
				AND to_regprocedure('valid_output_b_refs(text[])') IS NOT NULL`)
		})
	}
}

func TestMigration43BlindIssuanceConstraints(t *testing.T) {
	db := migration43DB(t)
	exec43(t, db, pendingMelt43)
	if err := migration43Up(db); err != nil {
		t.Fatal(err)
	}
	const signature = `INSERT INTO blind_signatures ("C_", id, amount, created_at, state) VALUES `
	const message = `INSERT INTO blind_messages ("B_", id, amount, created_at, state, blind_sig_id) VALUES `
	exec43(t, db, signature+`('\x01', 'k', 8, 10, 'SIGNED'), ('\x04', 'k', 8, 10, 'SIGNED')`)
	exec43(t, db, message+`('\x02', 'k', NULL, 10, 'PENDING', NULL)`)
	exec43(t, db, `UPDATE blind_messages SET amount = 8, state = 'SIGNED', blind_sig_id = '\x01' WHERE "B_" = '\x02'`)
	for _, tc := range []struct{ name, query, state string }{
		{"unknown signature amount", signature + `('\x03', 'k', NULL, 10, 'SIGNED')`, "23502"},
		{"link with unknown amount", message + `('\x03', 'k', NULL, 10, 'SIGNED', '\x04')`, "23514"},
		{"mismatched denomination", message + `('\x03', 'k', 4, 10, 'SIGNED', '\x04')`, "23503"},
		{"change linked signature amount", `UPDATE blind_signatures SET amount = 16 WHERE "C_" = '\x01'`, "23503"},
		{"pending signature", signature + `('\x03', 'k', 8, 10, 'PENDING')`, "23514"},
		{"signed without signature", message + `('\x03', 'k', 8, 10, 'SIGNED', NULL)`, "23514"},
		{"pending with signature", message + `('\x03', 'k', 8, 10, 'PENDING', '\x04')`, "23514"},
		{"missing signature", message + `('\x03', 'k', 8, 10, 'SIGNED', '\xff')`, "23503"},
		{"reused signature", message + `('\x03', 'k', 8, 10, 'SIGNED', '\x01')`, "23505"},
		{"noncanonical reference", `UPDATE melt_request SET output_b_refs = ARRAY['AB'] WHERE quote = 'q'`, "23514"},
		{"null reference element", `UPDATE melt_request SET output_b_refs = ARRAY[NULL::text] WHERE quote = 'q'`, "23514"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := db.Exec(tc.query)
			var pgErr interface{ SQLState() string }
			if !errors.As(err, &pgErr) || pgErr.SQLState() != tc.state {
				t.Fatalf("want SQLSTATE %s, got %v", tc.state, err)
			}
		})
	}
}
