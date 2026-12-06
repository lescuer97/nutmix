package postgresql

import (
	"errors"
	"testing"

	"github.com/decred/dcrd/dcrec/secp256k1/v4"
	"github.com/jackc/pgx/v5"
	"github.com/lescuer97/nutmix/api/cashu"
	"github.com/lescuer97/nutmix/internal/database"
)

func TestReserveBlindMessagesPostgres(t *testing.T) {
	db, ctx := setupTestDB(t)
	t.Cleanup(db.pool.Close)
	var store database.MintDB = db
	key := func(n byte) cashu.WrappedPublicKey {
		return cashu.WrappedPublicKey{PublicKey: secp256k1.PrivKeyFromBytes([]byte{n}).PubKey()}
	}
	begin := func(t *testing.T) pgx.Tx {
		t.Helper()
		tx, err := db.GetTx(ctx)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := tx.Rollback(ctx); err != nil && !errors.Is(err, pgx.ErrTxClosed) {
				t.Errorf("rollback: %v", err)
			}
		})
		return tx
	}

	t.Run("reuses UNUSED", func(t *testing.T) {
		output := cashu.BlindedMessage{B_: key(1), Id: "new", Amount: 8, Witness: "new witness"}
		_, err := db.pool.Exec(ctx, `INSERT INTO blind_messages ("B_", id, created_at, state) VALUES ($1, 'old', 1, 'UNUSED')`, output.B_)
		if err != nil {
			t.Fatal(err)
		}
		tx := begin(t)
		if err := store.ReserveBlindMessages(tx, []cashu.BlindedMessage{output}); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		var state, id, witness string
		var amount uint64
		var createdAt int64
		err = db.pool.QueryRow(ctx, `SELECT state, id, amount, witness, created_at FROM blind_messages WHERE "B_" = $1`, output.B_).Scan(&state, &id, &amount, &witness, &createdAt)
		if err != nil {
			t.Fatal(err)
		}
		if state != "PENDING" || id != output.Id || amount != output.Amount || witness != output.Witness || createdAt <= 1 {
			t.Fatalf("unexpected reservation: state=%s id=%s amount=%d witness=%q created_at=%d", state, id, amount, witness, createdAt)
		}
	})

	for i, state := range []string{"PENDING", "SIGNED"} {
		t.Run("rollback fresh plus "+state, func(t *testing.T) {
			blocked := cashu.BlindedMessage{B_: key(byte(2 + i)), Id: "retry", Amount: 8, Witness: "retry witness"}
			fresh := cashu.BlindedMessage{B_: key(byte(4 + i)), Id: "fresh", Amount: 1, Witness: ""}
			var sig []byte
			if state == "SIGNED" {
				sig = key(6).SerializeCompressed()
				_, err := db.pool.Exec(ctx, `INSERT INTO blind_signatures ("C_", id, amount, created_at, state) VALUES ($1, 'original', 2, 1, 'SIGNED')`, sig)
				if err != nil {
					t.Fatal(err)
				}
			}
			_, err := db.pool.Exec(ctx, `INSERT INTO blind_messages ("B_", id, amount, created_at, state, blind_sig_id) VALUES ($1, 'original', 2, 1, $2, $3)`, blocked.B_, state, sig)
			if err != nil {
				t.Fatal(err)
			}
			tx := begin(t)
			err = store.ReserveBlindMessages(tx, []cashu.BlindedMessage{fresh, blocked})
			if !errors.Is(err, cashu.ErrBlindMessageAlreadySigned) {
				t.Fatalf("reserve batch: got %v, want %v", err, cashu.ErrBlindMessageAlreadySigned)
			}
			if err := tx.Rollback(ctx); err != nil {
				t.Fatal(err)
			}
			var freshExists, originalIntact bool
			err = db.pool.QueryRow(ctx, `SELECT
				EXISTS (SELECT FROM blind_messages WHERE "B_" = $1),
				EXISTS (SELECT FROM blind_messages WHERE "B_" = $2 AND state = $3 AND id = 'original'
					AND amount = 2 AND created_at = 1 AND witness IS NULL AND blind_sig_id IS NOT DISTINCT FROM $4)`,
				fresh.B_, blocked.B_, state, sig).Scan(&freshExists, &originalIntact)
			if err != nil {
				t.Fatal(err)
			}
			if freshExists || !originalIntact {
				t.Fatalf("after caller rollback: fresh exists=%t, original intact=%t", freshExists, originalIntact)
			}
		})
	}
}
