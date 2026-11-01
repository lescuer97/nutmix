package mint

import (
	"context"
	"errors"
	"testing"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/jackc/pgx/v5"
	"github.com/lescuer97/nutmix/api/cashu"
	"github.com/lescuer97/nutmix/internal/database"
	"github.com/lescuer97/nutmix/internal/signer"
)

// Signer methods must not be reached when the auth proof is already used.
type transactionCleanupSigner struct {
	signer.Signer
}

type transactionCleanupDB struct { //nolint:govet // Test double field order is not performance critical.
	database.MintDB
	meltRequest cashu.MeltRequestDB
	proofs      cashu.Proofs
	restoreErr  error
	rollbacks   int
}

func (db *transactionCleanupDB) GetTx(context.Context) (pgx.Tx, error) {
	return nil, nil
}

func (db *transactionCleanupDB) Rollback(context.Context, pgx.Tx) error {
	db.rollbacks++
	return nil
}

func (db *transactionCleanupDB) GetMeltRequestById(context.Context, pgx.Tx, string) (cashu.MeltRequestDB, error) {
	return db.meltRequest, nil
}

func (db *transactionCleanupDB) GetRestoreSigsFromBlindedMessages(context.Context, pgx.Tx, []cashu.WrappedPublicKey) ([]cashu.RecoverSigDB, error) {
	return nil, db.restoreErr
}

func (db *transactionCleanupDB) GetProofsFromSecretCurve(context.Context, pgx.Tx, []cashu.WrappedPublicKey) (cashu.Proofs, error) {
	return db.proofs, nil
}

func TestTransactionCleanupOnEarlyReturns(t *testing.T) {
	t.Run("paid melt quote", func(t *testing.T) {
		db := &transactionCleanupDB{meltRequest: cashu.MeltRequestDB{Quote: "quote", State: cashu.PAID}} //nolint:exhaustruct_v5 // Only quote state matters.
		mint := Mint{MintDB: db}                                                                         //nolint:exhaustruct_v5 // Only the database is used.

		_, err := CheckMeltRequest(context.Background(), &mint, "quote")
		if err != nil {
			t.Fatalf("CheckMeltRequest() error = %v", err)
		}
		if db.rollbacks != 1 {
			t.Fatalf("rollback count = %d, want 1", db.rollbacks)
		}
	})

	t.Run("restore query error", func(t *testing.T) {
		db := &transactionCleanupDB{restoreErr: errors.New("restore failed")} //nolint:exhaustruct_v5 // Only the injected error matters.
		mint := Mint{MintDB: db}                                              //nolint:exhaustruct_v5 // Only the database is used.

		_, err := mint.Restore(context.Background(), cashu.PostRestoreRequest{}) //nolint:exhaustruct_v5 // Empty outputs exercise the query error path.
		if err == nil {
			t.Fatal("Restore() error = nil, want query error")
		}
		if db.rollbacks != 1 {
			t.Fatalf("rollback count = %d, want 1", db.rollbacks)
		}
	})

	t.Run("used auth proof", func(t *testing.T) {
		db := &transactionCleanupDB{proofs: cashu.Proofs{{}}}        //nolint:exhaustruct_v5 // Only proof presence matters.
		mint := Mint{MintDB: db, Signer: transactionCleanupSigner{}} //nolint:exhaustruct_v5 // Signer methods must not be called.
		_, publicKey := btcec.PrivKeyFromBytes([]byte{1})

		err := mint.VerifyAuthBlindToken(t.Context(), cashu.AuthProof{ //nolint:exhaustruct_v5 // Only fields required before the used-proof check matter.
			Id:     "auth",
			Secret: "used",
			C:      cashu.WrappedPublicKey{PublicKey: publicKey},
		})
		if err == nil || err.Error() != "authProof already used" {
			t.Fatalf("VerifyAuthBlindToken() error = %v, want authProof already used", err)
		}
		if db.rollbacks != 1 {
			t.Fatalf("rollback count = %d, want 1", db.rollbacks)
		}
	})
}
