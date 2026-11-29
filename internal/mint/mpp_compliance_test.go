package mint

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/lescuer97/nutmix/api/cashu"
	mockdb "github.com/lescuer97/nutmix/internal/database/mock_db"
	"github.com/lescuer97/nutmix/internal/lightning"
	"github.com/lescuer97/nutmix/internal/utils"
	"github.com/lightningnetwork/lnd/zpay32"
)

// mppComplianceBackend records the exact amount and MPP flag passed to the
// lightning backend so the MPP compliance tests can assert that the partial
// principal is millisatoshis all the way to QueryFees/PayInvoice.
type mppComplianceBackend struct {
	lightning.FakeWallet
	queryAmount cashu.Amount
	paidAmount  cashu.Amount
	queries     int
	payments    int
	activeMPP   bool
	queryMPP    bool
	paidMPP     bool
}

func (b *mppComplianceBackend) ActiveMPP() bool { return b.activeMPP }

func (b *mppComplianceBackend) QueryFees(_ string, _ *zpay32.Invoice, mpp bool, amount cashu.Amount) (lightning.FeesResponse, error) {
	b.queries++
	b.queryAmount, b.queryMPP = amount, mpp
	return lightning.FeesResponse{
		Fees:         cashu.Amount{Unit: cashu.Msat, Amount: 1000},
		AmountToSend: amount,
		CheckingId:   "mpp-test-checking",
	}, nil
}

func (b *mppComplianceBackend) PayInvoice(_ cashu.MeltRequestDB, _ *zpay32.Invoice, _ cashu.Amount, mpp bool, amount cashu.Amount) (lightning.PaymentResponse, error) {
	b.payments++
	b.paidAmount, b.paidMPP = amount, mpp
	return lightning.PaymentResponse{ //nolint:exhaustruct // Only the state and fee are asserted by the tests.
		PaymentState: lightning.SETTLED,
		PaidFee:      cashu.NewAmount(cashu.Sat, 0),
	}, nil
}

func newMPPBackend(activeMPP bool) *mppComplianceBackend {
	return &mppComplianceBackend{ //nolint:exhaustruct // Only the embedded network and MPP support matter.
		FakeWallet: lightning.FakeWallet{Network: chaincfg.RegressionNetParams}, //nolint:exhaustruct // Only the network is needed.
		activeMPP:  activeMPP,
	}
}

func newMPPMint(backend lightning.LightningBackend, db *mockdb.MockDB, limit *int) *Mint {
	return &Mint{ //nolint:exhaustruct // Only the dependencies used by the melt quote path matter.
		LightningBackend: backend,
		MintDB:           db,
		Config:           utils.Config{PEG_OUT_LIMIT_SATS: limit}, //nolint:exhaustruct // Only the peg-out limit matters.
	}
}

func TestMPPMillisatoshisToUnitRoundsUpForSat(t *testing.T) {
	for _, tc := range []struct {
		msat uint64
		want uint64
	}{
		{msat: 0, want: 0},
		{msat: 1000, want: 1},
		{msat: 50000, want: 50},
		{msat: 50001, want: 51},
		{msat: 1001, want: 2},
	} {
		got, err := millisatoshisToUnit(tc.msat, cashu.Sat)
		if err != nil {
			t.Fatalf("millisatoshisToUnit(%d): %v", tc.msat, err)
		}
		if got.Unit != cashu.Sat || got.Amount != tc.want {
			t.Errorf("millisatoshisToUnit(%d) = %+v, want %d sat", tc.msat, got, tc.want)
		}
	}
}

func TestMPPMillisatoshisToUnitKeepsMillisatoshisExact(t *testing.T) {
	got, err := millisatoshisToUnit(50001, cashu.Msat)
	if err != nil {
		t.Fatal(err)
	}
	if got.Unit != cashu.Msat || got.Amount != 50001 {
		t.Fatalf("got %+v, want 50001 msat", got)
	}
}

// TestCreateMeltQuoteMPPKeepsExactMillisatoshis is the core MPP guarantee: a
// 50001 msat partial is charged 51 sat (rounded up) but the exact 50001 msat is
// persisted and handed to the lightning backend.
func TestCreateMeltQuoteMPPKeepsExactMillisatoshis(t *testing.T) {
	ctx := context.Background()
	backend := newMPPBackend(true)
	db := &mockdb.MockDB{} //nolint:exhaustruct // Empty store is the fixture.
	m := newMPPMint(backend, db, nil)

	request := cashu.PostMeltQuoteBolt11Request{
		Request: RegtestRequest,
		Unit:    cashu.Sat.String(),
		Options: cashu.PostMeltQuoteBolt11Options{Mpp: map[string]uint64{"amount": 50001}},
	}
	quote, err := m.CreateMeltQuote(ctx, request, Bolt11)
	if err != nil {
		t.Fatalf("CreateMeltQuote: %v", err)
	}

	if !quote.Mpp {
		t.Fatalf("quote.Mpp = false, want true")
	}
	if quote.Amount != 51 {
		t.Errorf("quote.Amount = %d, want 51 (ceil of 50001 msat)", quote.Amount)
	}
	if quote.AmountMsat != 50001 {
		t.Errorf("quote.AmountMsat = %d, want exact 50001", quote.AmountMsat)
	}
	if quote.Amount == quote.FeeReserve {
		t.Errorf("principal and fee reserve were conflated: amount=%d feeReserve=%d", quote.Amount, quote.FeeReserve)
	}
	if backend.queries != 1 || backend.queryAmount != cashu.NewAmount(cashu.Msat, 50001) || !backend.queryMPP {
		t.Fatalf("QueryFees got amount=%+v mpp=%v queries=%d, want exact 50001 msat and mpp=true", backend.queryAmount, backend.queryMPP, backend.queries)
	}
	if len(db.MeltRequest) != 1 {
		t.Fatalf("stored melt requests = %d, want 1", len(db.MeltRequest))
	}
	stored := db.MeltRequest[0]
	if stored.Quote != quote.Quote || stored.Amount != 51 || stored.AmountMsat != 50001 || !stored.Mpp {
		t.Fatalf("stored quote mismatch: %+v", stored)
	}

	// Simulate the later melt execution reading the quote back from the store:
	// the payment must carry the exact millisatoshi principal.
	stored.State = cashu.PENDING
	final, _, err := m.attemptBolt11MeltPayment(ctx, cashu.PostMeltBolt11Request{Quote: stored.Quote}, stored) //nolint:exhaustruct // Only the quote is needed.
	if err != nil {
		t.Fatalf("attemptBolt11MeltPayment: %v", err)
	}
	if backend.paidAmount != cashu.NewAmount(cashu.Msat, 50001) || !backend.paidMPP || final.State != cashu.PAID {
		t.Fatalf("payment got amount=%+v mpp=%v state=%v, want exact 50001 msat, mpp=true, PAID", backend.paidAmount, backend.paidMPP, final.State)
	}
}

// TestMPPEndToEndJSONPreservesExactMillisatoshis exercises the public API
// semantics from the JSON body through validation, quote creation, storage, and
// the payment attempt on the reloaded quote.
func TestMPPEndToEndJSONPreservesExactMillisatoshis(t *testing.T) {
	ctx := context.Background()
	backend := newMPPBackend(true)
	db := &mockdb.MockDB{} //nolint:exhaustruct // Empty store is the fixture.
	m := newMPPMint(backend, db, nil)

	body := []byte(fmt.Sprintf(`{"request":%q,"unit":"sat","options":{"mpp":{"amount":50001}}}`, RegtestRequest))
	var request cashu.PostMeltQuoteBolt11Request
	if err := json.Unmarshal(body, &request); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}

	quote, err := m.CreateMeltQuote(ctx, request, Bolt11)
	if err != nil {
		t.Fatalf("CreateMeltQuote: %v", err)
	}
	if quote.Amount != 51 || quote.AmountMsat != 50001 || !quote.Mpp {
		t.Fatalf("quote = %+v, want amount 51, amount_msat 50001, mpp", quote)
	}

	// Reload from the persisted store instead of reusing the in-memory quote.
	if len(db.MeltRequest) != 1 {
		t.Fatalf("stored melt requests = %d, want 1", len(db.MeltRequest))
	}
	reloaded := db.MeltRequest[0]
	if reloaded.AmountMsat != 50001 {
		t.Fatalf("reloaded amount_msat = %d, want 50001", reloaded.AmountMsat)
	}
	reloaded.State = cashu.PENDING
	_, _, err = m.attemptBolt11MeltPayment(ctx, cashu.PostMeltBolt11Request{Quote: reloaded.Quote}, reloaded) //nolint:exhaustruct // Only the quote is needed.
	if err != nil {
		t.Fatalf("attemptBolt11MeltPayment: %v", err)
	}
	if backend.paidAmount != cashu.NewAmount(cashu.Msat, 50001) {
		t.Fatalf("payment amount = %+v, want exact 50001 msat", backend.paidAmount)
	}
}

func TestCreateMeltQuoteMPPBoundaries(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name    string
		msat    uint64
		wantSat uint64
	}{
		{name: "exactly one satoshi", msat: 1000, wantSat: 1},
		{name: "one millisatoshi over", msat: 1001, wantSat: 2},
		{name: "full invoice", msat: 1000000, wantSat: 1000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backend := newMPPBackend(true)
			db := &mockdb.MockDB{} //nolint:exhaustruct // Empty store is the fixture.
			m := newMPPMint(backend, db, nil)
			request := cashu.PostMeltQuoteBolt11Request{
				Request: RegtestRequest,
				Unit:    cashu.Sat.String(),
				Options: cashu.PostMeltQuoteBolt11Options{Mpp: map[string]uint64{"amount": tc.msat}},
			}
			quote, err := m.CreateMeltQuote(ctx, request, Bolt11)
			if err != nil {
				t.Fatalf("CreateMeltQuote: %v", err)
			}
			if quote.Amount != tc.wantSat || quote.AmountMsat != tc.msat {
				t.Fatalf("quote = %+v, want amount %d and amount_msat %d", quote, tc.wantSat, tc.msat)
			}
		})
	}
}

func TestCreateMeltQuoteMPPRejectsInvalidAmounts(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		mpp    map[string]uint64
		name   string
		active bool
	}{
		{name: "missing amount field", mpp: map[string]uint64{}, active: true},
		{name: "zero amount", mpp: map[string]uint64{"amount": 0}, active: true},
		{name: "past invoice total", mpp: map[string]uint64{"amount": 1000001}, active: true},
		{name: "mpp not supported", mpp: map[string]uint64{"amount": 50001}, active: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backend := newMPPBackend(tc.active)
			db := &mockdb.MockDB{} //nolint:exhaustruct // Empty store is the fixture.
			m := newMPPMint(backend, db, nil)
			request := cashu.PostMeltQuoteBolt11Request{
				Request: RegtestRequest,
				Unit:    cashu.Sat.String(),
				Options: cashu.PostMeltQuoteBolt11Options{Mpp: tc.mpp},
			}
			_, err := m.CreateMeltQuote(ctx, request, Bolt11)
			if err == nil {
				t.Fatal("CreateMeltQuote succeeded, want rejection")
			}
			if backend.queries != 0 || len(db.MeltRequest) != 0 {
				t.Fatalf("rejected request reached query or storage: queries=%d stored=%d", backend.queries, len(db.MeltRequest))
			}
		})
	}
}

// TestCreateMeltQuoteMPPPegOutLimitUsesRequestedAmount checks that the operator
// limit is applied to the requested partial principal, not the whole invoice.
func TestCreateMeltQuoteMPPPegOutLimitUsesRequestedAmount(t *testing.T) {
	ctx := context.Background()
	limit := 100
	for _, tc := range []struct {
		mppAmount *uint64
		wantErr   error
		name      string
	}{
		{name: "partial within limit", wantErr: nil, mppAmount: amountPointer(99999)},
		{name: "partial exactly at limit", wantErr: nil, mppAmount: amountPointer(100000)},
		{name: "partial over limit", wantErr: cashu.ErrAmountOutsideLimit, mppAmount: amountPointer(100001)},
		{name: "full invoice over limit", wantErr: cashu.ErrAmountOutsideLimit, mppAmount: nil},
		{name: "zero partial", wantErr: nil, mppAmount: amountPointer(0)},
		{name: "partial past invoice", wantErr: nil, mppAmount: amountPointer(1000001)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backend := newMPPBackend(true)
			db := &mockdb.MockDB{} //nolint:exhaustruct // Empty store is the fixture.
			m := newMPPMint(backend, db, &limit)
			request := cashu.PostMeltQuoteBolt11Request{
				Options: cashu.PostMeltQuoteBolt11Options{Mpp: nil},
				Request: RegtestRequest,
				Unit:    cashu.Sat.String(),
			}
			if tc.mppAmount != nil {
				request.Options.Mpp = map[string]uint64{"amount": *tc.mppAmount}
			}
			quote, err := m.CreateMeltQuote(ctx, request, Bolt11)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("CreateMeltQuote error = %v, want %v", err, tc.wantErr)
				}
				if backend.queries != 0 || len(db.MeltRequest) != 0 {
					t.Fatalf("rejected request reached query or storage: queries=%d stored=%d", backend.queries, len(db.MeltRequest))
				}
				return
			}
			if tc.mppAmount != nil && *tc.mppAmount == 0 {
				// A provided zero amount is invalid regardless of the limit.
				if err == nil {
					t.Fatal("zero partial accepted, want rejection")
				}
				return
			}
			if tc.mppAmount != nil && *tc.mppAmount > 1000000 {
				if err == nil {
					t.Fatal("partial past invoice accepted, want rejection")
				}
				return
			}
			if err != nil {
				t.Fatalf("CreateMeltQuote: %v", err)
			}
			if quote.Amount == 0 {
				t.Fatalf("accepted quote has zero principal: %+v", quote)
			}
		})
	}
}

// TestAttemptMeltPaymentLegacyMPPFallsBackToRecordedAmount documents that a
// legacy MPP quote without amount_msat keeps its recorded principal meaning and
// is paid in the stored unit instead of sending zero.
func TestAttemptMeltPaymentLegacyMPPFallsBackToRecordedAmount(t *testing.T) {
	ctx := context.Background()
	backend := newMPPBackend(true)
	db := &mockdb.MockDB{} //nolint:exhaustruct // Empty store is the fixture.
	m := newMPPMint(backend, db, nil)

	legacy := cashu.MeltRequestDB{ //nolint:exhaustruct // Only the fields used by the payment path matter.
		Quote:   "legacy-mpp-quote",
		Request: RegtestRequest,
		Unit:    cashu.Sat.String(),
		State:   cashu.PENDING,
		Amount:  51,
		Mpp:     true,
	}
	if legacy.AmountMsat != 0 {
		t.Fatalf("legacy fixture amount_msat = %d, want 0 sentinel", legacy.AmountMsat)
	}

	_, _, err := m.attemptBolt11MeltPayment(ctx, cashu.PostMeltBolt11Request{Quote: legacy.Quote}, legacy) //nolint:exhaustruct // Only the quote is needed.
	if err != nil {
		t.Fatalf("attemptBolt11MeltPayment: %v", err)
	}
	if backend.paidAmount != cashu.NewAmount(cashu.Sat, 51) {
		t.Fatalf("legacy payment amount = %+v, want recorded 51 sat", backend.paidAmount)
	}
}

func amountPointer(amount uint64) *uint64 { return &amount }
