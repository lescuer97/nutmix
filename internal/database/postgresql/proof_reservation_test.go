package postgresql

import (
	"context"
	"errors"
	"testing"

	"github.com/lescuer97/nutmix/api/cashu"
	"github.com/lescuer97/nutmix/internal/database"
	mockdb "github.com/lescuer97/nutmix/internal/database/mock_db"
)

func TestProofReservationPostgres(t *testing.T) {
	db, _ := setupTestDB(t)
	testProofReservation(t, db)
}

func TestProofReservationMock(t *testing.T) {
	testProofReservation(t, new(mockdb.MockDB))
}

func testProofReservation(t *testing.T, db database.MintDB) {
	t.Helper()
	ctx := context.Background()
	makeProof := func(secret string, state cashu.ProofState) cashu.Proof {
		var p cashu.Proof
		p.Secret, p.State, p.Id, p.Amount = secret, state, "keyset", 1
		p, err := p.HashSecretToCurve()
		if err != nil {
			t.Fatal(err)
		}
		p.C = p.Y
		return p
	}
	save := func(ps ...cashu.Proof) error {
		tx, err := db.GetTx(ctx)
		if err != nil {
			return err
		}
		defer func() { _ = db.Rollback(ctx, tx) }()
		if err := db.SaveProof(ctx, tx, ps); err != nil {
			return err
		}
		return db.Commit(ctx, tx)
	}
	available := makeProof("available", cashu.PROOF_UNSPENT)
	pending := makeProof("pending", cashu.PROOF_PENDING)
	spent := makeProof("spent", cashu.PROOF_SPENT)
	if err := save(available, pending, spent); err != nil {
		t.Fatal(err)
	}
	quote := "new-quote"
	reservation := makeProof(available.Secret, cashu.PROOF_PENDING)
	reservation.Witness, reservation.SeenAt, reservation.Quote = "new witness", 42, &quote
	fresh := makeProof("fresh", cashu.PROOF_PENDING)
	for _, tc := range []struct {
		want    error
		blocked cashu.Proof
	}{
		{want: cashu.ErrProofPending, blocked: pending},
		{want: cashu.ErrProofSpent, blocked: spent},
	} {
		blocked := tc.blocked
		blocked.State = cashu.PROOF_PENDING
		err := save(fresh, reservation, blocked)
		if !errors.Is(err, tc.want) {
			t.Fatalf("blocked batch: got %v, want %v", err, tc.want)
		}
		tx, err := db.GetTx(ctx)
		if err != nil {
			t.Fatal(err)
		}
		rows, err := db.GetProofsFromSecret(tx, []string{available.Secret, fresh.Secret, blocked.Secret})
		if err != nil {
			t.Fatal(err)
		}
		wantStates := map[string]cashu.ProofState{
			available.Secret:  available.State,
			tc.blocked.Secret: tc.blocked.State,
		}
		if len(rows) != len(wantStates) {
			t.Fatalf("after rejected batch: got %d rows, want %d", len(rows), len(wantStates))
		}
		for _, row := range rows {
			want, ok := wantStates[row.Secret]
			if !ok || row.State != want {
				t.Fatalf("unexpected proof after rejected batch: %+v; remaining expected states: %v", row, wantStates)
			}
			delete(wantStates, row.Secret)
		}
		if err := db.Commit(ctx, tx); err != nil {
			t.Fatal(err)
		}
	}
	results := make(chan error, 2)
	for range 2 {
		go func() { results <- save(reservation) }()
	}
	first, second := <-results, <-results
	if first != nil {
		first, second = second, first
	}
	if first != nil || !errors.Is(second, cashu.ErrProofPending) {
		t.Fatalf("competing reservations: %v, %v", first, second)
	}
	tx, err := db.GetTx(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Rollback(ctx, tx) }()
	rows, err := db.GetProofsFromSecretCurve(tx, []cashu.WrappedPublicKey{available.Y})
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].State != reservation.State || rows[0].Quote == nil || *rows[0].Quote != quote || rows[0].Witness != reservation.Witness || rows[0].SeenAt != reservation.SeenAt {
		t.Fatalf("reserved row: %+v", rows)
	}
}
