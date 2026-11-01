package mint

import (
	"context"
	"reflect"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/lescuer97/nutmix/api/cashu"
	"github.com/lescuer97/nutmix/internal/lightning"
	"github.com/lightningnetwork/lnd/zpay32"
)

// The barrier exposes committed state while Commit has not returned yet: the
// exact window in which a second transaction used to overtake publication.
type committedBarrierDB struct {
	*mintPaidEventDB
	committed chan struct{}
	release   chan struct{}
	paused    bool
}

func (db *committedBarrierDB) Commit(ctx context.Context, tx pgx.Tx) error {
	if err := db.mintPaidEventDB.Commit(ctx, tx); err != nil {
		return err
	}
	if !db.paused {
		db.paused = true
		close(db.committed)
		<-db.release
	}
	return nil
}

func issueEmptyMintQuote(ctx context.Context, m *Mint, quoteID string) error {
	request := cashu.PostMintBolt11Request{Quote: quoteID, Signature: nil, Outputs: nil}
	reserved, err := m.reserveMintQuoteForIssuance(ctx, request)
	if err != nil {
		return err
	}
	_, err = m.signMintOutputsAndMarkIssued(ctx, request, reserved)
	return err
}

func TestTransitionPaidPublicationPrecedesIssuance(t *testing.T) {
	for _, internal := range []bool{false, true} {
		t.Run(map[bool]string{false: "lightning", true: "internal"}[internal], func(t *testing.T) {
			quote := newMintPaidEventMintQuote("ordered-mint", cashu.UNPAID)
			db := &committedBarrierDB{mintPaidEventDB: newMintPaidEventDB(quote), committed: make(chan struct{}), release: make(chan struct{}), paused: false}
			db.quote = newMeltEventQuote("ordered-melt", cashu.UNPAID)
			observer := newObserverForTest()
			events := make(chan cashu.MintRequestDB, 8)
			observer.AddMintWatch(quote.Quote, MintQuoteChannel{Channel: events, SubId: "test"})
			m := newEventMint(db, newMeltEventSuccessBackend(), &observer)
			m.Signer = &swapEventSigner{} //nolint:exhaustruct_v5 // Output-free signing needs no keysets.
			first := make(chan error, 1)
			proof := newMeltEventProof(t)
			go func() {
				var err error
				if internal {
					_, err = m.reserveMeltInputsAndMarkPending(context.Background(), cashu.PostMeltBolt11Request{Quote: db.quote.Quote, Inputs: cashu.Proofs{proof}, Outputs: nil})
				} else {
					_, err = m.reconcileBolt11MintQuoteState(context.Background(), quote, Bolt11)
				}
				first <- err
			}()
			<-db.committed
			if db.mintQuote.State != cashu.PAID {
				t.Fatal("PAID commit not visible at barrier")
			}
			if m.transitionMu.TryLock() {
				m.transitionMu.Unlock()
				t.Fatal("transition unlocked before commit returned and event enqueued")
			}
			started := make(chan struct{})
			issued := make(chan error, 1)
			go func() {
				close(started)
				issued <- issueEmptyMintQuote(context.Background(), m, quote.Quote)
			}()
			<-started
			close(db.release)
			if err := <-first; err != nil {
				t.Fatal(err)
			}
			if err := <-issued; err != nil {
				t.Fatal(err)
			}
			states := make([]cashu.ACTION_STATE, 0, len(events))
			for _, event := range drainEvents(events) {
				states = append(states, event.State)
			}
			if !reflect.DeepEqual(states, []cashu.ACTION_STATE{cashu.PAID, cashu.ISSUED}) {
				t.Fatalf("states = %v", states)
			}
		})
	}
}

type refreshBarrierBackend struct {
	meltEventBackend
	checked chan struct{}
	release chan struct{}
}

func (b refreshBarrierBackend) CheckPayed(context.Context, string, *zpay32.Invoice, string) (lightning.PaymentStatus, string, cashu.Amount, error) {
	close(b.checked)
	<-b.release
	return lightning.FAILED, "", cashu.NewAmount(cashu.Sat, 0), nil
}

func TestTransitionStaleMeltRefreshDoesNotOverwriteCompletion(t *testing.T) {
	db := newMeltEventDB()
	db.quote = newMeltEventQuote("stale-refresh", cashu.PENDING)
	proof := newMeltEventProof(t)
	proofs := cashu.Proofs{proof}
	proofs.SetPendingAndQuoteRef(db.quote.Quote)
	db.proofs[proof.Y.ToHex()] = proofs[0]
	backend := refreshBarrierBackend{meltEventBackend: newMeltEventSuccessBackend(), checked: make(chan struct{}), release: make(chan struct{})}
	observer := newObserverForTest()
	events := make(chan cashu.MeltRequestDB, 8)
	observer.AddMeltWatch(db.quote.Quote, MeltQuoteChannel{Channel: events, SubId: "test"})
	m := newEventMint(db, backend, &observer)
	result := make(chan cashu.MeltRequestDB, 1)
	refreshErr := make(chan error, 1)
	go func() {
		quote, err := m.RefreshMeltQuoteState(context.Background(), db.quote.Quote)
		result <- quote
		refreshErr <- err
	}()
	<-backend.checked
	quote := db.quote
	quote.State, quote.Melted = cashu.PAID, true
	data := bolt11MeltData{Unit: cashu.Sat, Fee: cashu.NewAmount(cashu.Sat, 0), AmountProofs: cashu.NewAmount(cashu.Sat, meltEventAmount)}
	op := m.beginMeltOperation(quote.Quote)
	_, _, spent, err := m.finalizeMeltForOperation(context.Background(), data, cashu.PostMeltBolt11Request{Quote: quote.Quote, Inputs: proofs, Outputs: nil}, quote, cashu.NewAmount(cashu.Sat, 0), op)
	m.endMeltOperation(op)
	if err != nil {
		t.Fatal(err)
	}
	if len(spent) != 1 || spent[0].State != cashu.PROOF_SPENT {
		t.Fatalf("finalized proofs = %v", spent)
	}
	close(backend.release)
	if err := <-refreshErr; err != nil {
		t.Fatal(err)
	}
	if quote := <-result; quote.State != cashu.PAID {
		t.Fatalf("stale backend response returned %v", quote.State)
	}
	if db.quote.State != cashu.PAID || db.proofs[proof.Y.ToHex()].State != cashu.PROOF_SPENT {
		t.Fatal("stale refresh rewrote completed state")
	}
	if states := drainMeltEventQuoteStates(events); !reflect.DeepEqual(states, []cashu.ACTION_STATE{cashu.PAID}) {
		t.Fatalf("events = %v", states)
	}
}

type paymentBarrierBackend struct {
	meltEventBackend
	paying  chan struct{}
	release chan struct{}
}

func (b paymentBarrierBackend) PayInvoice(cashu.MeltRequestDB, *zpay32.Invoice, cashu.Amount, bool, cashu.Amount) (lightning.PaymentResponse, error) {
	close(b.paying)
	<-b.release
	return lightning.PaymentResponse{PaymentState: lightning.PENDING, CheckingId: "late-checking-id", PaidFee: cashu.NewAmount(cashu.Sat, 0)}, nil //nolint:exhaustruct_v5 // This delayed response has no settlement data.
}

func TestTransitionStalePaymentResultDoesNotOverwriteCompletion(t *testing.T) {
	db := newMeltEventDB()
	db.quote = newMeltEventQuote("stale-payment", cashu.PENDING)
	proofs := cashu.Proofs{newMeltEventProof(t)}
	proofs.SetPendingAndQuoteRef(db.quote.Quote)
	db.proofs[proofs[0].Y.ToHex()] = proofs[0]
	backend := paymentBarrierBackend{meltEventBackend: newMeltEventSuccessBackend(), paying: make(chan struct{}), release: make(chan struct{})}
	observer := newObserverForTest()
	events := make(chan cashu.MeltRequestDB, 8)
	observer.AddMeltWatch(db.quote.Quote, MeltQuoteChannel{Channel: events, SubId: "test"})
	m := newEventMint(db, backend, &observer)
	quote := db.quote
	request := cashu.PostMeltBolt11Request{Quote: quote.Quote, Inputs: proofs, Outputs: nil}
	result := make(chan cashu.MeltRequestDB, 1)
	paymentErr := make(chan error, 1)
	go func() {
		current, _, err := m.attemptBolt11MeltPayment(context.Background(), request, quote)
		result <- current
		paymentErr <- err
	}()
	<-backend.paying
	quote.State, quote.Melted = cashu.PAID, true
	quote.PaymentPreimage = "settled"
	data := bolt11MeltData{Unit: cashu.Sat, Fee: cashu.NewAmount(cashu.Sat, 0), AmountProofs: cashu.NewAmount(cashu.Sat, meltEventAmount)}
	op := m.beginMeltOperation(quote.Quote)
	defer m.endMeltOperation(op)
	if _, _, _, err := m.finalizeMeltForOperation(context.Background(), data, request, quote, cashu.NewAmount(cashu.Sat, 0), op); err != nil {
		t.Fatal(err)
	}
	close(backend.release)
	if err := <-paymentErr; err != nil {
		t.Fatal(err)
	}
	if current := <-result; current.State != cashu.PAID || current.PaymentPreimage != "settled" {
		t.Fatalf("returned stale payment state: %+v", current)
	}
	if db.quote.CheckingId == "late-checking-id" || db.quote.State != cashu.PAID {
		t.Fatalf("late payment response rewrote persisted state: %+v", db.quote)
	}
	if states := drainMeltEventQuoteStates(events); !reflect.DeepEqual(states, []cashu.ACTION_STATE{cashu.PAID}) {
		t.Fatalf("events = %v", states)
	}
}

func TestTransitionIssuedPublicationNilObserverAndFailedCommit(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(map[bool]string{false: "nil-observer", true: "failed-commit"}[fail], func(t *testing.T) {
			quote := newMintPaidEventMintQuote("issue-publication", cashu.PENDING)
			db := newMintPaidEventDB(quote)
			observer := newObserverForTest()
			events := make(chan cashu.MintRequestDB, 1)
			observer.AddMintWatch(quote.Quote, MintQuoteChannel{Channel: events, SubId: "test"})
			m := newEventMint(db, newMeltEventSuccessBackend(), &observer)
			m.Signer = &swapEventSigner{} //nolint:exhaustruct_v5 // Output-free signing needs no keysets.
			if fail {
				db.commitErrAt = 1
			} else {
				m.Observer = nil
			}
			_, err := m.signMintOutputsAndMarkIssued(context.Background(), cashu.PostMintBolt11Request{Quote: quote.Quote, Signature: nil, Outputs: nil}, quote)
			if (err != nil) != fail {
				t.Fatalf("error = %v, commit failure = %v", err, fail)
			}
			if len(events) != 0 {
				t.Fatal("event published without a successful commit and observer")
			}
			if !m.transitionMu.TryLock() {
				t.Fatal("transition mutex leaked")
			}
			m.transitionMu.Unlock()
		})
	}
}
