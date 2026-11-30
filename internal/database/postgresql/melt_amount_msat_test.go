package postgresql

import (
	"math"
	"testing"
	"time"

	"github.com/lescuer97/nutmix/api/cashu"
)

// TestSaveAndGetMeltRequestPreservesExactAmountMsat is the persisted-DB
// counterpart of the mint-level MPP test: the exact millisatoshi partial amount
// must survive a real PostgreSQL round trip through the numeric(20, 0) column,
// while the satoshi principal stays the rounded-up value.
func TestSaveAndGetMeltRequestPreservesExactAmountMsat(t *testing.T) {
	db, ctx := setupTestDB(t)
	since := time.Unix(1700000000, 0)
	now := since.Unix()

	quote := cashu.MeltRequestDB{ //nolint:exhaustruct // Only persisted fields relevant to the assertion are set.
		PaymentPreimage: "",
		Quote:           "mpp-exact-quote",
		Request:         "lnbc-mpp-exact",
		Unit:            cashu.Sat.String(),
		State:           cashu.UNPAID,
		CheckingId:      "mpp-checking",
		Expiry:          now + 900,
		SeenAt:          now,
		Amount:          51,
		AmountMsat:      50001,
		FeeReserve:      2,
		FeePaid:         0,
		Melted:          false,
		Mpp:             true,
	}

	tx, err := db.GetTx(ctx)
	if err != nil {
		t.Fatalf("GetTx: %v", err)
	}
	if err := db.SaveMeltRequest(tx, quote); err != nil {
		t.Fatalf("SaveMeltRequest: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("Commit: %v", err)
	}

	readTx, err := db.GetTx(ctx)
	if err != nil {
		t.Fatalf("GetTx: %v", err)
	}
	defer func() { _ = readTx.Rollback(ctx) }()

	stored, err := db.GetMeltRequestById(readTx, quote.Quote)
	if err != nil {
		t.Fatalf("GetMeltRequestById: %v", err)
	}
	if stored.AmountMsat != 50001 {
		t.Errorf("stored amount_msat = %d, want 50001", stored.AmountMsat)
	}
	if stored.Amount != 51 {
		t.Errorf("stored amount = %d, want 51", stored.Amount)
	}
	if !stored.Mpp {
		t.Errorf("stored mpp = false, want true")
	}

	byState, err := db.GetMeltQuotesByState(cashu.UNPAID)
	if err != nil {
		t.Fatalf("GetMeltQuotesByState: %v", err)
	}
	if len(byState) != 1 || byState[0].AmountMsat != 50001 {
		t.Fatalf("GetMeltQuotesByState amount_msat mismatch: %+v", byState)
	}

	byTime, err := db.GetMeltRequestsByTime(ctx, since)
	if err != nil {
		t.Fatalf("GetMeltRequestsByTime: %v", err)
	}
	if len(byTime) != 1 {
		t.Fatalf("GetMeltRequestsByTime returned %d quotes, want 1 at inclusive cutoff", len(byTime))
	}
	if got := byTime[0]; got.Quote != quote.Quote || got.AmountMsat != 50001 || got.Amount != 51 || !got.Mpp {
		t.Errorf("GetMeltRequestsByTime exact amount mismatch: %+v", got)
	}
}

func TestMeltRequestAmountMsatUpperBounds(t *testing.T) {
	db, ctx := setupTestDB(t)
	for _, tc := range []struct {
		name string
		msat uint64
	}{
		// Bitcoin Core's subsidy_limit_test sums the scheduled mainnet subsidy in satoshis.
		{"scheduled-subsidy", 2_099_999_997_690_000 * 1_000},
		{"consensus-max-money", 21_000_000 * 100_000_000 * 1_000},
		// Storage boundary only, not a realizable Bitcoin payment.
		{"max-uint64", math.MaxUint64},
	} {
		t.Run(tc.name, func(t *testing.T) {
			quote := cashu.MeltRequestDB{ //nolint:exhaustruct // Only fields relevant to this round trip are set.
				Quote: tc.name, Request: "lnbc-" + tc.name, Unit: cashu.Sat.String(),
				State: cashu.UNPAID, Mpp: true, AmountMsat: tc.msat,
				// Isolate amount_msat: the separate satoshi amount column is int4.
				Amount: 1,
			}
			tx, err := db.GetTx(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback(ctx) }()
			if err := db.SaveMeltRequest(tx, quote); err != nil {
				t.Fatalf("SaveMeltRequest: %v", err)
			}
			stored, err := db.GetMeltRequestById(tx, quote.Quote)
			if err != nil {
				t.Fatalf("GetMeltRequestById: %v", err)
			}
			if stored.AmountMsat != tc.msat {
				t.Errorf("stored amount_msat = %d, want %d", stored.AmountMsat, tc.msat)
			}
		})
	}
}

// TestLegacyMeltRequestAmountMsatDefaultsToZero documents the migration
// behaviour for quotes that existed before amount_msat was added: the column
// defaults to 0, the recorded Amount is unchanged, and the zero sentinel tells
// the payment path to fall back to the stored unit amount rather than infer a
// fraction that was never persisted.
func TestLegacyMeltRequestAmountMsatDefaultsToZero(t *testing.T) {
	db, ctx := setupTestDB(t)
	since := time.Unix(1700000000, 0)
	now := since.Unix()

	// Insert as a pre-migration row would look: no amount_msat value supplied.
	tx, err := db.GetTx(ctx)
	if err != nil {
		t.Fatalf("GetTx: %v", err)
	}
	_, err = tx.Exec(ctx,
		"INSERT INTO melt_request (quote, request, fee_reserve, expiry, unit, amount, melted, state, payment_preimage, seen_at, mpp, fee_paid, checking_id) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)",
		"legacy-mpp-quote", "lnbc-legacy", 2, now+900, cashu.Sat.String(), 51, false, cashu.PENDING, "", now, true, 0, "legacy-checking")
	if err != nil {
		t.Fatalf("insert legacy melt request: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("Commit: %v", err)
	}

	readTx, err := db.GetTx(ctx)
	if err != nil {
		t.Fatalf("GetTx: %v", err)
	}
	defer func() { _ = readTx.Rollback(ctx) }()

	stored, err := db.GetMeltRequestById(readTx, "legacy-mpp-quote")
	if err != nil {
		t.Fatalf("GetMeltRequestById: %v", err)
	}
	if stored.AmountMsat != 0 {
		t.Errorf("legacy amount_msat = %d, want 0 sentinel", stored.AmountMsat)
	}
	if stored.Amount != 51 {
		t.Errorf("legacy amount changed to %d, want unchanged 51", stored.Amount)
	}
	if !stored.Mpp {
		t.Errorf("legacy mpp = false, want true")
	}

	byTime, err := db.GetMeltRequestsByTime(ctx, since)
	if err != nil {
		t.Fatalf("GetMeltRequestsByTime: %v", err)
	}
	if len(byTime) != 1 {
		t.Fatalf("GetMeltRequestsByTime returned %d quotes, want 1 at inclusive cutoff", len(byTime))
	}
	if got := byTime[0]; got.Quote != "legacy-mpp-quote" || got.AmountMsat != 0 || got.Amount != 51 || !got.Mpp {
		t.Errorf("GetMeltRequestsByTime legacy zero sentinel mismatch: %+v", got)
	}
}
