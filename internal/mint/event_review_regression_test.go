package mint

import (
	"context"
	"errors"
	"reflect"
	"sync/atomic"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/lescuer97/nutmix/api/cashu"
	"github.com/lescuer97/nutmix/internal/lightning"
	"github.com/lescuer97/nutmix/internal/signer"
	"github.com/lightningnetwork/lnd/zpay32"
)

type reviewBackend struct {
	meltEventBackend
	check func() lightning.PaymentStatus
	pay   func() lightning.PaymentResponse
}

func (b reviewBackend) CheckPayed(context.Context, string, *zpay32.Invoice, string) (lightning.PaymentStatus, string, cashu.Amount, error) {
	return b.check(), "preimage", cashu.NewAmount(cashu.Sat, 0), nil
}

func (b reviewBackend) PayInvoice(cashu.MeltRequestDB, *zpay32.Invoice, cashu.Amount, bool, cashu.Amount) (lightning.PaymentResponse, error) {
	return b.pay(), nil
}

type reviewSigner struct {
	signer.Signer
	sign   func()
	verify func()
}

func (s reviewSigner) GetKeysets() (signer.GetKeysetsResponse, error) {
	return signer.GetKeysetsResponse{Keysets: []cashu.BasicKeysetResponse{{Id: meltEventKeysetId, Unit: cashu.Sat.String()}}}, nil //nolint:exhaustruct_v5 // Only unit and fee identity are needed.
}

func (s reviewSigner) GetAuthKeys() (signer.GetKeysetsResponse, error) {
	return signer.GetKeysetsResponse{Keysets: []cashu.BasicKeysetResponse{{Id: meltEventKeysetId, Unit: cashu.AUTH.String()}}}, nil //nolint:exhaustruct_v5 // Only unit and fee identity are needed.
}

func (s reviewSigner) VerifyProofs([]cashu.Proof) error {
	if s.verify != nil {
		s.verify()
	}
	return nil
}

func (s reviewSigner) SignBlindMessages(_ context.Context, messages []cashu.BlindedMessage) ([]cashu.BlindSignature, []cashu.SignedOutput, error) {
	if s.sign != nil {
		s.sign()
	}
	signatures := make([]cashu.BlindSignature, len(messages))
	outputs := make([]cashu.SignedOutput, len(messages))
	for i, message := range messages {
		outputs[i] = cashu.SignedOutput{B_: message.B_, C_: message.B_, Id: message.Id, Amount: message.Amount, Dleq: nil, CreatedAt: 0}
		signatures[i] = cashu.BlindSignature{Id: message.Id, Amount: message.Amount, C_: message.B_} //nolint:exhaustruct_v5 // Cryptographic signing is unrelated to ordering.
	}
	return signatures, outputs, nil
}

func reviewPendingMelt(t *testing.T) (*meltEventDB, cashu.Proofs, cashu.PostMeltBolt11Request) {
	t.Helper()
	db := newMeltEventDB()
	db.quote = newMeltEventQuote("review-reservation", cashu.PENDING)
	proofs := cashu.Proofs{newMeltEventProof(t)}
	proofs[0].Amount = 2 * meltEventAmount
	proofs.SetPendingAndQuoteRef(db.quote.Quote)
	db.proofs[proofs[0].Y.ToHex()] = proofs[0]
	output := cashu.BlindedMessage{Id: meltEventKeysetId, B_: proofs[0].C, Amount: 0, Witness: ""}
	db.change[db.quote.Quote] = []cashu.BlindedMessage{output}
	return db, proofs, cashu.PostMeltBolt11Request{Quote: db.quote.Quote, Inputs: proofs, Outputs: []cashu.BlindedMessage{output}}
}

func TestReviewMeltSameInputRetryRejectsStaleGeneration(t *testing.T) {
	for _, phase := range []string{"refresh", "payment", "finalization"} {
		t.Run(phase, func(t *testing.T) {
			db, proofs, request := reviewPendingMelt(t)
			entered, release := make(chan struct{}), make(chan struct{})
			var checks atomic.Int32
			backend := reviewBackend{
				meltEventBackend: newMeltEventSuccessBackend(),
				check: func() lightning.PaymentStatus {
					if phase == "refresh" && checks.Add(1) == 1 {
						close(entered)
						<-release
					}
					return lightning.FAILED
				},
				pay: func() lightning.PaymentResponse {
					close(entered)
					<-release
					return lightning.PaymentResponse{PaymentState: lightning.PENDING, PaidFee: cashu.NewAmount(cashu.Sat, 0)} //nolint:exhaustruct_v5 // Preserve the same checking ID on the delayed response.
				},
			}
			observer := newObserverForTest()
			events := make(chan cashu.Proof, 8)
			observer.AddProofWatch(proofs[0].Y.ToHex(), ProofWatchChannel{Channel: events, SubId: "review"})
			m := newEventMint(db, backend, &observer)
			sig := reviewSigner{Signer: nil, verify: nil, sign: nil}
			if phase == "finalization" {
				sig.sign = func() { close(entered); <-release }
			}
			m.Signer = sig
			done := make(chan error, 1)
			states := make(chan cashu.ACTION_STATE, 1)
			go func() {
				op := m.beginMeltOperation(request.Quote)
				var quote cashu.MeltRequestDB
				var err error
				switch phase {
				case "refresh":
					quote, err = m.refreshMeltQuoteStateForOperation(context.Background(), request.Quote, op)
				case "payment":
					quote, _, err = m.attemptMeltPaymentForOperation(context.Background(), request, db.quote, op)
				default:
					paid := db.quote
					paid.State, paid.Melted = cashu.PAID, true
					data := bolt11MeltData{Unit: cashu.Sat, Fee: cashu.NewAmount(cashu.Sat, 0), AmountProofs: cashu.NewAmount(cashu.Sat, proofs[0].Amount)}
					quote, _, _, err = m.finalizeMeltForOperation(context.Background(), data, request, paid, cashu.NewAmount(cashu.Sat, 0), op)
				}
				m.endMeltOperation(op)
				states <- quote.State
				done <- err
			}()
			<-entered
			if _, err := m.RefreshMeltQuoteState(context.Background(), request.Quote); err != nil {
				t.Fatal(err)
			}
			if db.quote.State != cashu.UNPAID || len(db.proofs) != 0 {
				t.Fatal("second refresh did not release the original reservation")
			}
			if _, err := m.reserveMeltInputsAndMarkPending(context.Background(), request); err != nil {
				t.Fatal(err)
			}
			if db.quote.CheckingId != "" || db.proofs[proofs[0].Y.ToHex()].State != cashu.PROOF_PENDING {
				t.Fatal("retry did not reuse the same quote, checking ID, and inputs")
			}
			close(release)
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			if state := <-states; state != cashu.PENDING {
				t.Fatalf("stale operation returned %v", state)
			}
			if db.proofs[proofs[0].Y.ToHex()].State != cashu.PROOF_PENDING || db.quote.State != cashu.PENDING {
				t.Fatal("stale response mutated the fresh same-input reservation")
			}
			if got := drainMeltEventProofStates(events); !reflect.DeepEqual(got, []cashu.ProofState{cashu.PROOF_UNSPENT, cashu.PROOF_PENDING}) {
				t.Fatalf("events = %v", got)
			}
			if len(m.meltOperations) != 0 {
				t.Fatal("completed operations leaked generation tracking")
			}
		})
	}
}

type reviewTxDB struct {
	*meltEventDB
	open        map[pgx.Tx]bool
	afterCommit func()
	commitError error
}

func (db *reviewTxDB) GetTx(ctx context.Context) (pgx.Tx, error) {
	tx, err := db.meltEventDB.GetTx(ctx)
	if err == nil {
		db.open[tx] = true
	}
	return tx, err
}

func (db *reviewTxDB) Commit(ctx context.Context, tx pgx.Tx) error {
	err := db.meltEventDB.Commit(ctx, tx)
	if err == nil {
		delete(db.open, tx)
		if db.afterCommit != nil {
			db.afterCommit()
		}
	}
	if err != nil {
		return err
	}
	return db.commitError
}

func (db *reviewTxDB) Rollback(ctx context.Context, tx pgx.Tx) error {
	delete(db.open, tx)
	return db.meltEventDB.Rollback(ctx, tx)
}

func TestReviewBlockingSignerAllowsUnrelatedSnapshotAndTransition(t *testing.T) {
	for _, phase := range []string{"auth-verification", "melt-change-signing"} {
		t.Run(phase, func(t *testing.T) {
			base, proofs, _ := reviewPendingMelt(t)
			unrelated := proofs[0]
			unrelated.Y, unrelated.Quote = unrelated.C, nil
			base.proofs[unrelated.Y.ToHex()] = unrelated
			db := &reviewTxDB{meltEventDB: base, open: make(map[pgx.Tx]bool), afterCommit: nil, commitError: nil}
			observer := newObserverForTest()
			m := newEventMint(db, reviewBackend{meltEventBackend: newMeltEventSuccessBackend(), check: func() lightning.PaymentStatus { return lightning.SETTLED }, pay: nil}, &observer)
			entered, release := make(chan struct{}), make(chan struct{})
			openAtSigner := make(chan int, 1)
			block := func() {
				openAtSigner <- len(db.open)
				close(entered)
				<-release
			}
			sig := reviewSigner{Signer: nil, sign: nil, verify: nil}
			if phase == "auth-verification" {
				sig.verify = block
			} else {
				sig.sign = block
			}
			m.Signer = sig
			done := make(chan error, 1)
			go func() {
				var err error
				if phase == "auth-verification" {
					_, err = m.ReserveAuthBlindToken(t.Context(), cashu.AuthProof{Id: meltEventKeysetId, C: proofs[0].C, Secret: "review-auth", Amount: 1})
				} else {
					_, err = m.RefreshMeltQuoteState(context.Background(), base.quote.Quote)
				}
				done <- err
			}()
			select {
			case <-entered:
			case err := <-done:
				t.Fatalf("operation returned before reaching the signer barrier: %v", err)
			}
			if open := <-openAtSigner; open != 0 {
				t.Fatalf("signer called with %d open transactions", open)
			}
			if !m.transitionMu.TryLock() {
				t.Fatal("remote signer held the transition mutex")
			}
			m.transitionMu.Unlock()
			// Use a different point so this transition cannot invalidate the
			// signer's reservation or consume its prepared change.
			snapshot, err := m.SnapshotAndWatch(context.Background(), cashu.ProofStateWs, []string{unrelated.Y.ToHex()}, "unrelated")
			if err != nil {
				t.Fatal(err)
			}
			if err := m.removePendingSwapProofs(context.Background(), cashu.Proofs{unrelated}); err != nil {
				t.Fatal(err)
			}
			if event := <-snapshot.Proofs; event.State != cashu.PROOF_UNSPENT {
				t.Fatal("unrelated transition was not published while signer blocked")
			}
			if _, exists := base.proofs[unrelated.Y.ToHex()]; exists {
				t.Fatal("unrelated reservation was not released while signer blocked")
			}
			observer.RemoveWatch("unrelated")
			close(release)
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			if len(m.meltOperations) != 0 {
				t.Fatal("signer operation leaked generation tracking")
			}
		})
	}
}

func TestReviewMeltSnapshotRetainsMatchingRefreshedChange(t *testing.T) {
	db, _, request := reviewPendingMelt(t)
	observer := newObserverForTest()
	m := newEventMint(db, reviewBackend{meltEventBackend: newMeltEventSuccessBackend(), check: func() lightning.PaymentStatus { return lightning.SETTLED }, pay: nil}, &observer)
	m.Signer = reviewSigner{Signer: nil, sign: nil, verify: nil}
	snapshot, err := m.SnapshotAndWatch(context.Background(), cashu.Bolt11MeltQuote, []string{request.Quote}, "change")
	if err != nil {
		t.Fatal(err)
	}
	response, ok := snapshot.Payloads[0].(cashu.PostMeltQuoteBolt11Response)
	if !ok || response.State != cashu.PAID || len(response.Change) != 1 || response.Change[0].Amount != meltEventAmount {
		t.Fatalf("snapshot lost refreshed change: %+v", response)
	}
	if len(snapshot.Melt) != 0 || len(db.quote.Change) != 1 || len(m.meltOperations) != 0 {
		t.Fatal("expected durable change without replay or leaked operation tracking")
	}
	observer.RemoveWatch("change")
}

func TestReviewMeltSnapshotDoesNotAttachChangeToDifferentSettlement(t *testing.T) {
	base, _, request := reviewPendingMelt(t)
	db := &reviewTxDB{meltEventDB: base, open: make(map[pgx.Tx]bool), afterCommit: nil, commitError: nil}
	// Simulate a persisted settlement changing after refresh has captured its
	// response but before SnapshotAndWatch performs its fresh read.
	db.afterCommit = func() {
		if base.quote.State == cashu.PAID {
			base.quote.PaymentPreimage = "different-settlement"
			base.quote.Change = nil
			db.afterCommit = nil
		}
	}
	observer := newObserverForTest()
	m := newEventMint(db, reviewBackend{meltEventBackend: newMeltEventSuccessBackend(), check: func() lightning.PaymentStatus { return lightning.SETTLED }, pay: nil}, &observer)
	m.Signer = reviewSigner{Signer: nil, sign: nil, verify: nil}
	snapshot, err := m.SnapshotAndWatch(context.Background(), cashu.Bolt11MeltQuote, []string{request.Quote}, "different")
	if err != nil {
		t.Fatal(err)
	}
	response, ok := snapshot.Payloads[0].(cashu.PostMeltQuoteBolt11Response)
	if !ok || response.PaymentPreimage != "different-settlement" || len(response.Change) != 0 {
		t.Fatalf("stale refresh replaced fresh settlement data: %+v", response)
	}
	if len(m.meltOperations) != 0 {
		t.Fatal("subscription leaked tracking")
	}
	observer.RemoveWatch("different")
}

func TestReviewSameReservationUpdateDoesNotInvalidateSettlement(t *testing.T) {
	db, _, request := reviewPendingMelt(t)
	entered, release := make(chan struct{}), make(chan struct{})
	m := newEventMint(db, reviewBackend{
		meltEventBackend: newMeltEventSuccessBackend(),
		check: func() lightning.PaymentStatus {
			close(entered)
			<-release
			return lightning.SETTLED
		},
		pay: nil,
	}, nil)
	m.Signer = reviewSigner{Signer: nil, sign: nil, verify: nil}
	done := make(chan error, 1)
	go func() {
		_, err := m.RefreshMeltQuoteState(context.Background(), request.Quote)
		done <- err
	}()
	<-entered
	// An ordinary pending-state fee update does not create a new reservation.
	m.transitionMu.Lock()
	tx, err := db.GetTx(context.Background())
	if err == nil {
		err = db.ChangeMeltRequestState(context.Background(), tx, request.Quote, cashu.PENDING, false, 1)
	}
	if err == nil {
		err = db.Commit(context.Background(), tx)
	}
	_ = db.Rollback(context.Background(), tx)
	m.transitionMu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if db.quote.State != cashu.PAID || db.quote.FeePaid != 0 || len(m.meltOperations) != 0 {
		t.Fatal("same-reservation metadata update invalidated a correct settled result")
	}
}

func TestReviewDefiniteReservationRollbackDoesNotAdvanceGeneration(t *testing.T) {
	db, _, request := reviewPendingMelt(t)
	db.quote.State = cashu.UNPAID
	db.proofs = make(map[string]cashu.Proof)
	db.commitErrAt = 1
	m := newEventMint(db, newMeltEventSuccessBackend(), nil)
	op := m.beginMeltOperation(request.Quote)
	if _, err := m.reserveMeltInputsAndMarkPending(context.Background(), request); err == nil {
		t.Fatal("expected reservation commit failure")
	}
	m.transitionMu.Lock()
	valid := op.currentLocked()
	m.transitionMu.Unlock()
	if !valid {
		t.Fatal("definitively rolled-back reservation advanced or fenced generation")
	}
	m.endMeltOperation(op)
	if len(m.meltOperations) != 0 {
		t.Fatal("failed reservation leaked tracking")
	}
}

func TestReviewInitialReadCapturesReservationUnderLock(t *testing.T) {
	db, _, request := reviewPendingMelt(t)
	db.quote.State = cashu.UNPAID
	db.proofs = make(map[string]cashu.Proof)
	m := newEventMint(db, newMeltEventSuccessBackend(), nil)
	op := m.beginMeltOperation(request.Quote)
	if _, err := m.reserveMeltInputsAndMarkPending(context.Background(), request); err != nil {
		t.Fatal(err)
	}
	quote, proofs, _, err := m.readMeltRefreshState(context.Background(), request.Quote, op)
	if err != nil {
		t.Fatal(err)
	}
	m.transitionMu.Lock()
	valid := op.currentLocked()
	m.transitionMu.Unlock()
	if !valid || quote.State != cashu.PENDING || len(proofs) != 1 {
		t.Fatal("initial read was associated with the generation from before pin acquisition")
	}
	m.endMeltOperation(op)
	if len(m.meltOperations) != 0 {
		t.Fatal("initial read leaked tracking")
	}
}

func TestReviewAmbiguousAppliedReservationFencesOldPaymentResult(t *testing.T) {
	base, _, request := reviewPendingMelt(t)
	base.quote.State = cashu.UNPAID
	base.proofs = make(map[string]cashu.Proof)
	base.rollbackErr = pgx.ErrTxClosed
	db := &reviewTxDB{meltEventDB: base, open: make(map[pgx.Tx]bool), afterCommit: nil, commitError: errors.New("commit response lost")}
	m := newEventMint(db, newMeltEventSuccessBackend(), nil)
	old := m.beginMeltOperation(request.Quote)
	if _, err := m.reserveMeltInputsAndMarkPending(context.Background(), request); err == nil {
		t.Fatal("ambiguous commit unexpectedly reported success")
	}
	if base.quote.State != cashu.PENDING || len(base.proofs) != 1 {
		t.Fatal("fixture did not commit the potentially fresh reservation")
	}
	_, applied, err := m.updateMeltCheckingID(context.Background(), base.quote, "stale", request.Inputs, old)
	if err != nil || applied || base.quote.CheckingId == "stale" || len(base.proofs) != 1 {
		t.Fatalf("old result mutated ambiguously committed reservation: applied=%v, err=%v", applied, err)
	}
	m.endMeltOperation(old)
	if len(m.meltOperations) != 0 {
		t.Fatal("ambiguous commit leaked tracking")
	}
}

func TestReviewMeltOperationCleanupAndCommitFence(t *testing.T) {
	db, _, request := reviewPendingMelt(t)
	m := newEventMint(db, newMeltEventSuccessBackend(), nil)
	old := m.beginMeltOperation(request.Quote)
	other := m.beginMeltOperation("unrelated")
	db.quote.State = cashu.UNPAID
	db.proofs = make(map[string]cashu.Proof)
	db.commitErrAt = db.commits + 1
	db.rollbackErr = pgx.ErrTxClosed
	if _, err := m.reserveMeltInputsAndMarkPending(context.Background(), request); err == nil {
		t.Fatal("failed reservation commit unexpectedly succeeded")
	}
	m.transitionMu.Lock()
	valid := old.currentLocked()
	unrelatedValid := other.currentLocked()
	m.transitionMu.Unlock()
	if valid || !unrelatedValid {
		t.Fatal("ambiguous reservation commit did not isolate its fence to the old quote")
	}
	m.endMeltOperation(old)
	m.endMeltOperation(other)
	if len(m.meltOperations) != 0 {
		t.Fatal("failed reservation leaked tracking")
	}
	db.rollbackErr = nil
	db.quote.Request = "invalid invoice"
	db.quote.State = cashu.PENDING
	if _, err := m.RefreshMeltQuoteState(context.Background(), request.Quote); err == nil {
		t.Fatal("invalid invoice unexpectedly refreshed")
	}
	if len(m.meltOperations) != 0 {
		t.Fatal("refresh error leaked tracking")
	}
	if _, err := m.SnapshotAndWatch(context.Background(), cashu.Bolt11MeltQuote, []string{request.Quote}, "error"); err == nil {
		t.Fatal("invalid invoice unexpectedly subscribed")
	}
	if len(m.meltOperations) != 0 {
		t.Fatal("subscription error leaked tracking")
	}
}
