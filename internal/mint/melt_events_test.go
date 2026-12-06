package mint

import (
	"context"
	"errors"
	"maps"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/decred/dcrd/dcrec/secp256k1/v4"
	"github.com/jackc/pgx/v5"
	"github.com/lescuer97/nutmix/api/cashu"
	"github.com/lescuer97/nutmix/internal/database"
	"github.com/lescuer97/nutmix/internal/lightning"
	"github.com/lescuer97/nutmix/internal/signer"
	"github.com/lightningnetwork/lnd/zpay32"
)

const meltEventKeysetId = "melt-event-keyset"

// meltEventAmount is the invoice amount shared by the event-ordering fixtures.
const meltEventAmount uint64 = 8

// meltEventDB is a Docker-independent transaction double for the melt flow. It
// stages mutations and only applies them when Commit succeeds, mirroring the
// transaction boundaries the melt code relies on so event ordering can be
// asserted against the committed view rather than against staged writes.
type meltEventDB struct { //nolint:govet // Test double field order is not performance critical.
	database.MintDB

	commits     int
	commitErrAt int
	rollbackErr error

	quote       cashu.MeltRequestDB
	proofs      map[string]cashu.Proof
	deleted     map[string]bool
	change      map[string][]cashu.BlindedMessage
	outputState map[string]string
	recovery    map[string]cashu.RecoverSigDB

	staged []func()
}

func newMeltEventDB() *meltEventDB {
	return &meltEventDB{ //nolint:exhaustruct_v5 // Only the maps need initialising.
		proofs:      make(map[string]cashu.Proof),
		deleted:     make(map[string]bool),
		change:      make(map[string][]cashu.BlindedMessage),
		outputState: make(map[string]string),
		recovery:    make(map[string]cashu.RecoverSigDB),
	}
}

// meltEventTx routes the direct pgx.Tx Commit/Rollback calls made by the melt
// code back into the fake database so commit ordering is tracked consistently.
type meltEventTx struct {
	pgx.Tx
	db *meltEventDB
}

func (tx *meltEventTx) Commit(ctx context.Context) error   { return tx.db.Commit(ctx, tx) }
func (tx *meltEventTx) Rollback(ctx context.Context) error { return tx.db.Rollback(ctx, tx) }

func (db *meltEventDB) GetTx(context.Context) (pgx.Tx, error) {
	db.staged = nil
	return &meltEventTx{db: db}, nil //nolint:exhaustruct_v5 // Only the routing database matters.
}

func (db *meltEventDB) Commit(context.Context, pgx.Tx) error {
	db.commits++
	if db.commitErrAt != 0 && db.commits == db.commitErrAt {
		return errors.New("commit failed")
	}
	for _, op := range db.staged {
		op()
	}
	db.staged = nil
	return nil
}

func (db *meltEventDB) Rollback(context.Context, pgx.Tx) error {
	db.staged = nil
	return db.rollbackErr
}

func (db *meltEventDB) GetMeltRequestById(pgx.Tx, string) (cashu.MeltRequestDB, error) {
	return db.quote, nil
}

func (db *meltEventDB) GetMintRequestByRequest(pgx.Tx, string) (cashu.MintRequestDB, error) {
	return cashu.MintRequestDB{}, pgx.ErrNoRows //nolint:exhaustruct_v5 // No matching request.
}

func (db *meltEventDB) GetProofsFromQuote(_ pgx.Tx, quote string) (cashu.Proofs, error) {
	proofs := cashu.Proofs{}
	for _, proof := range db.proofs {
		if db.deleted[proof.Y.ToHex()] {
			continue
		}
		if proof.Quote != nil && *proof.Quote == quote {
			proofs = append(proofs, proof)
		}
	}
	return proofs, nil
}

func (db *meltEventDB) GetProofsFromSecretCurve(_ pgx.Tx, ys []cashu.WrappedPublicKey) (cashu.Proofs, error) {
	proofs := cashu.Proofs{}
	for _, y := range ys {
		key := y.ToHex()
		if db.deleted[key] {
			continue
		}
		if proof, exists := db.proofs[key]; exists {
			proofs = append(proofs, proof)
		}
	}
	return proofs, nil
}

func (db *meltEventDB) GetRestoreSigsFromBlindedMessages(_ pgx.Tx, keys []cashu.WrappedPublicKey) ([]cashu.RecoverSigDB, error) {
	var result []cashu.RecoverSigDB
	for _, key := range keys {
		if sig, ok := db.recovery[key.ToHex()]; ok {
			result = append(result, sig)
		}
	}
	return result, nil
}

func (db *meltEventDB) GetMeltChangeByQuote(_ pgx.Tx, quote string) ([]cashu.MeltChange, error) {
	messages := db.change[quote]
	change := make([]cashu.MeltChange, 0, len(messages))
	for _, message := range messages {
		change = append(change, cashu.MeltChange{B_: message.B_, Id: message.Id, Quote: quote, CreatedAt: 0}) //nolint:exhaustruct_v5 // Only identity fields matter.
	}
	return change, nil
}

func (db *meltEventDB) SaveProof(_ context.Context, _ pgx.Tx, proofs []cashu.Proof) error {
	staged := make(map[string]cashu.Proof, len(proofs))
	for _, proof := range proofs {
		key := proof.Y.ToHex()
		stored, exists := staged[key]
		if !exists && !db.deleted[key] {
			stored, exists = db.proofs[key]
		}
		if exists {
			if stored.State == cashu.PROOF_PENDING {
				return cashu.ErrProofPending
			}
			if stored.State != cashu.PROOF_UNSPENT || proof.State != cashu.PROOF_PENDING {
				return cashu.ErrProofSpent
			}
		}
		staged[key] = proof
	}
	db.staged = append(db.staged, func() {
		for key, proof := range staged {
			db.proofs[key] = proof
			delete(db.deleted, key)
		}
	})
	return nil
}

func (db *meltEventDB) SetProofsState(_ pgx.Tx, proofs cashu.Proofs, state cashu.ProofState) error {
	staged := append(cashu.Proofs(nil), proofs...)
	db.staged = append(db.staged, func() {
		for _, proof := range staged {
			key := proof.Y.ToHex()
			existing, exists := db.proofs[key]
			if !exists {
				continue
			}
			existing.State = state
			db.proofs[key] = existing
		}
	})
	return nil
}

func (db *meltEventDB) DeleteProofs(_ pgx.Tx, proofs cashu.Proofs) error {
	staged := append(cashu.Proofs(nil), proofs...)
	db.staged = append(db.staged, func() {
		for _, proof := range staged {
			key := proof.Y.ToHex()
			delete(db.proofs, key)
			db.deleted[key] = true
		}
	})
	return nil
}

func (db *meltEventDB) ChangeMeltRequestState(_ pgx.Tx, _ string, state cashu.ACTION_STATE, melted bool, feePaid uint64) error {
	db.staged = append(db.staged, func() {
		db.quote.State = state
		db.quote.Melted = melted
		db.quote.FeePaid = feePaid
	})
	return nil
}

func (db *meltEventDB) AddPreimageMeltRequest(_ pgx.Tx, _ string, preimage string) error {
	db.staged = append(db.staged, func() { db.quote.PaymentPreimage = preimage })
	return nil
}

func (db *meltEventDB) ChangeCheckingId(_ pgx.Tx, _ string, checkingId string) error {
	db.staged = append(db.staged, func() { db.quote.CheckingId = checkingId })
	return nil
}

func (db *meltEventDB) SaveMeltChange(_ pgx.Tx, change []cashu.BlindedMessage, quote string) error {
	staged := append([]cashu.BlindedMessage(nil), change...)
	for _, message := range staged {
		if _, ok := db.outputState[message.B_.ToHex()]; ok {
			return cashu.ErrBlindMessageAlreadySigned
		}
	}
	db.staged = append(db.staged, func() {
		db.change[quote] = staged
		for _, message := range staged {
			db.outputState[message.B_.ToHex()] = "PENDING"
		}
	})
	return nil
}

func (db *meltEventDB) DeleteChangeByQuote(_ pgx.Tx, quote string) error {
	db.staged = append(db.staged, func() {
		for _, message := range db.change[quote] {
			key := message.B_.ToHex()
			if db.outputState[key] == "PENDING" {
				delete(db.outputState, key)
			}
		}
		delete(db.change, quote)
	})
	return nil
}

func (db *meltEventDB) SaveRestoreSigs(_ pgx.Tx, sigs []cashu.RecoverSigDB) error {
	for _, sig := range sigs {
		key := sig.B_.ToHex()
		if db.outputState[key] != "PENDING" {
			return errors.New("missing pending output")
		}
		db.staged = append(db.staged, func() {
			db.outputState[key] = "SIGNED"
			db.recovery[key] = sig
		})
	}
	return nil
}

func (db *meltEventDB) FinishMeltChange(_ pgx.Tx, quote string) error {
	db.staged = append(db.staged, func() {
		for _, message := range db.change[quote] {
			key := message.B_.ToHex()
			if db.outputState[key] == "PENDING" {
				db.outputState[key] = "UNUSED"
			}
		}
	})
	return nil
}

// meltEventSigner is a Docker-independent signer double. The embedded Signer
// makes any unexpected call fail loudly instead of silently succeeding.
type meltEventSigner struct {
	signer.Signer
	keysets signer.GetKeysetsResponse
}

func (s *meltEventSigner) GetKeysets() (signer.GetKeysetsResponse, error) {
	return s.keysets, nil
}

func (s *meltEventSigner) VerifyProofs([]cashu.Proof) error {
	return nil
}

// meltEventBackend wraps the fake wallet so a test can observe the committed
// database state at the moment the backend is asked to pay.
type meltEventBackend struct { //nolint:govet // Test double field order is not performance critical.
	lightning.FakeWallet
	onPayInvoice func()
}

func (b meltEventBackend) PayInvoice(meltQuote cashu.MeltRequestDB, zpayInvoice *zpay32.Invoice, feeReserve cashu.Amount, mpp bool, amount cashu.Amount) (lightning.PaymentResponse, error) {
	if b.onPayInvoice != nil {
		b.onPayInvoice()
	}
	return b.FakeWallet.PayInvoice(meltQuote, zpayInvoice, feeReserve, mpp, amount)
}

func newMeltEventProof(t *testing.T) cashu.Proof {
	t.Helper()

	cPriv, err := secp256k1.GeneratePrivateKey()
	if err != nil {
		t.Fatalf("secp256k1.GeneratePrivateKey(): %v", err)
	}

	// A plain (non P2PK/HTLC) secret built at runtime so it is not mistaken for
	// a hardcoded credential.
	proof := cashu.Proof{ //nolint:exhaustruct_v5 // Only the fields exercised by the melt flow are set.
		Id:     meltEventKeysetId,
		Amount: meltEventAmount,
		Secret: strings.Repeat("cd", 32),
		C:      cashu.WrappedPublicKey{PublicKey: cPriv.PubKey()},
		State:  cashu.PROOF_UNSPENT,
	}
	hashed, err := proof.HashSecretToCurve()
	if err != nil {
		t.Fatalf("proof.HashSecretToCurve(): %v", err)
	}
	return hashed
}

func newMeltEventQuote(quoteId string, state cashu.ACTION_STATE) cashu.MeltRequestDB {
	return cashu.MeltRequestDB{ //nolint:exhaustruct_v5 // Remaining fields are irrelevant to event ordering.
		Quote:      quoteId,
		Request:    RegtestRequest,
		Unit:       cashu.Sat.String(),
		State:      state,
		Amount:     meltEventAmount,
		FeeReserve: 0,
		Expiry:     time.Now().Add(time.Minute).Unix(),
		SeenAt:     time.Now().Unix(),
	}
}

func newEventMint(db database.MintDB, backend lightning.LightningBackend, observer *Observer) *Mint {
	keyset := cashu.BasicKeysetResponse{Id: meltEventKeysetId, Unit: cashu.Sat.String(), InputFeePpk: 0} //nolint:exhaustruct_v5 // Only the fields used for validation are set.
	sig := &meltEventSigner{                                                                             //nolint:exhaustruct_v5 // Only the keysets are needed.
		keysets: signer.GetKeysetsResponse{Keysets: []cashu.BasicKeysetResponse{keyset}},
	}
	return &Mint{ //nolint:exhaustruct_v5 // Only the collaborating pieces are used.
		MintDB:           db,
		Signer:           sig,
		LightningBackend: backend,
		Observer:         observer,
	}
}

func newMeltEventSuccessBackend() meltEventBackend {
	return meltEventBackend{ //nolint:exhaustruct_v5 // Only network and status matter for the fake wallet.
		FakeWallet: lightning.FakeWallet{Network: chaincfg.RegressionNetParams, NodeStatus: lightning.ONLINE_STATUS}, //nolint:exhaustruct_v5 // Only network and status matter.
	}
}

func drainMeltEventProofStates(ch chan cashu.Proof) []cashu.ProofState {
	var states []cashu.ProofState
	for {
		select {
		case event := <-ch:
			states = append(states, event.State)
		default:
			return states
		}
	}
}

func drainMeltEventQuoteStates(ch chan cashu.MeltRequestDB) []cashu.ACTION_STATE {
	var states []cashu.ACTION_STATE
	for {
		select {
		case event := <-ch:
			states = append(states, event.State)
		default:
			return states
		}
	}
}

type watchedMelt struct {
	db       *meltEventDB
	observer *Observer
	proofCh  chan cashu.Proof
	meltCh   chan cashu.MeltRequestDB
	proofY   string
	request  cashu.PostMeltBolt11Request
}

func newWatchedMelt(t *testing.T, quoteID string) watchedMelt {
	t.Helper()
	db := newMeltEventDB()
	db.quote = newMeltEventQuote(quoteID, cashu.UNPAID)
	proof := newMeltEventProof(t)
	observer := newObserverForTest()
	f := watchedMelt{
		db: db, observer: &observer, proofY: proof.Y.ToHex(),
		proofCh: make(chan cashu.Proof, 4), meltCh: make(chan cashu.MeltRequestDB, 4),
		request: cashu.PostMeltBolt11Request{Quote: quoteID, Inputs: cashu.Proofs{proof}, Outputs: nil},
	}
	observer.AddProofWatch(f.proofY, ProofWatchChannel{Channel: f.proofCh, SubId: ""})
	observer.AddMeltWatch(quoteID, MeltQuoteChannel{Channel: f.meltCh, SubId: ""})
	return f
}

// TestMeltEventsEmitsPendingBeforePaymentThenSpent verifies the happy path: the
// PENDING proof and melt events are delivered after the reservation commit and
// before the backend is asked to pay, and SPENT/PAID are delivered once the
// finalization commit succeeds.
func TestMeltEventsEmitsPendingBeforePaymentThenSpent(t *testing.T) {
	f := newWatchedMelt(t, "melt-events-success")

	var proofAtPayment *cashu.Proof
	var meltAtPayment *cashu.MeltRequestDB
	var proofStateAtPayment cashu.ProofState
	var quoteStateAtPayment cashu.ACTION_STATE
	var deletedAtPayment bool

	backend := newMeltEventSuccessBackend()
	backend.onPayInvoice = func() {
		select {
		case event := <-f.proofCh:
			proofAtPayment = &event
		default:
			t.Errorf("no pending proof event before the backend payment")
		}
		select {
		case event := <-f.meltCh:
			meltAtPayment = &event
		default:
			t.Errorf("no pending melt event before the backend payment")
		}
		proofStateAtPayment = f.db.proofs[f.proofY].State
		quoteStateAtPayment = f.db.quote.State
		deletedAtPayment = f.db.deleted[f.proofY]
	}

	mint := newEventMint(f.db, backend, f.observer)

	if _, _, err := mint.bolt11Melt(context.Background(), f.request); err != nil {
		t.Fatalf("bolt11Melt() error = %v", err)
	}

	if proofAtPayment == nil || proofAtPayment.State != cashu.PROOF_PENDING {
		t.Fatalf("proof event before payment = %+v, want PENDING", proofAtPayment)
	}
	if meltAtPayment == nil || meltAtPayment.State != cashu.PENDING {
		t.Fatalf("melt event before payment = %+v, want PENDING", meltAtPayment)
	}
	if proofStateAtPayment != cashu.PROOF_PENDING {
		t.Fatalf("committed proof state before payment = %q, want PENDING", proofStateAtPayment)
	}
	if quoteStateAtPayment != cashu.PENDING {
		t.Fatalf("committed quote state before payment = %q, want PENDING", quoteStateAtPayment)
	}
	if deletedAtPayment {
		t.Fatal("proof was deleted before the backend payment")
	}

	if states := drainMeltEventProofStates(f.proofCh); !reflect.DeepEqual(states, []cashu.ProofState{cashu.PROOF_SPENT}) {
		t.Fatalf("proof event states after finalization = %v, want [SPENT]", states)
	}
	if states := drainMeltEventQuoteStates(f.meltCh); !reflect.DeepEqual(states, []cashu.ACTION_STATE{cashu.PAID}) {
		t.Fatalf("melt event states after finalization = %v, want [PAID]", states)
	}
	if f.db.proofs[f.proofY].State != cashu.PROOF_SPENT {
		t.Fatalf("committed proof state = %q, want SPENT", f.db.proofs[f.proofY].State)
	}
	if f.db.quote.State != cashu.PAID {
		t.Fatalf("committed quote state = %q, want PAID", f.db.quote.State)
	}
}

// TestMeltEventsReleasesProofsWhenPaymentConfirmedFailed verifies that a
// confirmed payment failure releases the reserved proofs: UNSPENT and UNPAID
// are delivered after the cleanup commit and no SPENT/PAID event is emitted.
func TestMeltEventsReleasesProofsWhenPaymentConfirmedFailed(t *testing.T) {
	f := newWatchedMelt(t, "melt-events-failed")

	backend := meltEventBackend{ //nolint:exhaustruct_v5 // Only the fake wallet errors matter.
		FakeWallet: lightning.FakeWallet{ //nolint:exhaustruct_v5 // Only the fields exercised by the failure path are set.
			Network:         chaincfg.RegressionNetParams,
			NodeStatus:      lightning.ONLINE_STATUS,
			UnpurposeErrors: []lightning.FakeWalletError{lightning.FailPaymentFailed, lightning.FailQueryFailed},
		},
	}
	mint := newEventMint(f.db, backend, f.observer)

	if _, _, err := mint.bolt11Melt(context.Background(), f.request); err != nil {
		t.Fatalf("bolt11Melt() error = %v", err)
	}

	if states := drainMeltEventProofStates(f.proofCh); !reflect.DeepEqual(states, []cashu.ProofState{cashu.PROOF_PENDING, cashu.PROOF_UNSPENT}) {
		t.Fatalf("proof event states = %v, want [PENDING UNSPENT]", states)
	}
	if states := drainMeltEventQuoteStates(f.meltCh); !reflect.DeepEqual(states, []cashu.ACTION_STATE{cashu.PENDING, cashu.UNPAID}) {
		t.Fatalf("melt event states = %v, want [PENDING UNPAID]", states)
	}
	if _, exists := f.db.proofs[f.proofY]; exists {
		t.Fatal("proof still committed after confirmed failure")
	}
	if !f.db.deleted[f.proofY] {
		t.Fatal("proof was not deleted after confirmed failure")
	}
	if f.db.quote.State != cashu.UNPAID {
		t.Fatalf("committed quote state = %q, want UNPAID", f.db.quote.State)
	}
}

// TestMeltEventsNoEventWhenReservationCommitFails verifies that no proof or melt
// event is advertised when the reservation transaction cannot be committed.
func TestMeltEventsNoEventWhenReservationCommitFails(t *testing.T) {
	f := newWatchedMelt(t, "melt-events-reserve-commit-fail")
	f.db.commitErrAt = 2

	mint := newEventMint(f.db, newMeltEventSuccessBackend(), f.observer)

	if _, _, err := mint.bolt11Melt(context.Background(), f.request); err == nil {
		t.Fatal("bolt11Melt() error = nil, want reservation commit error")
	}

	if events := drainMeltEventProofStates(f.proofCh); len(events) != 0 {
		t.Fatalf("proof events = %v, want none", events)
	}
	if events := drainMeltEventQuoteStates(f.meltCh); len(events) != 0 {
		t.Fatalf("melt events = %v, want none", events)
	}
}

// TestMeltEventsNoUnspentWhenCleanupCommitFails verifies that a failed cleanup
// commit never advertises UNSPENT: the proofs may still be reserved in the
// database.
func TestMeltEventsNoUnspentWhenCleanupCommitFails(t *testing.T) {
	f := newWatchedMelt(t, "melt-events-cleanup-commit-fail")
	f.db.commitErrAt = 4

	backend := meltEventBackend{ //nolint:exhaustruct_v5 // Only the fake wallet errors matter.
		FakeWallet: lightning.FakeWallet{ //nolint:exhaustruct_v5 // Only the fields exercised by the failure path are set.
			Network:         chaincfg.RegressionNetParams,
			NodeStatus:      lightning.ONLINE_STATUS,
			UnpurposeErrors: []lightning.FakeWalletError{lightning.FailPaymentFailed, lightning.FailQueryFailed},
		},
	}
	mint := newEventMint(f.db, backend, f.observer)

	if _, _, err := mint.bolt11Melt(context.Background(), f.request); err == nil {
		t.Fatal("bolt11Melt() error = nil, want cleanup commit error")
	}

	if states := drainMeltEventProofStates(f.proofCh); !reflect.DeepEqual(states, []cashu.ProofState{cashu.PROOF_PENDING}) {
		t.Fatalf("proof event states = %v, want [PENDING]", states)
	}
	if states := drainMeltEventQuoteStates(f.meltCh); !reflect.DeepEqual(states, []cashu.ACTION_STATE{cashu.PENDING}) {
		t.Fatalf("melt event states = %v, want [PENDING]", states)
	}
	if _, exists := f.db.proofs[f.proofY]; !exists {
		t.Fatal("proof unexpectedly removed although cleanup commit failed")
	}
	if f.db.quote.State != cashu.PENDING {
		t.Fatalf("committed quote state = %q, want untouched PENDING", f.db.quote.State)
	}
}

// TestMeltEventsNoTerminalEventWhenFinalizeCommitFails verifies that a failed
// finalization commit emits no SPENT/PAID terminal event.
func TestMeltEventsNoTerminalEventWhenFinalizeCommitFails(t *testing.T) {
	f := newWatchedMelt(t, "melt-events-finalize-commit-fail")
	f.db.commitErrAt = 3

	mint := newEventMint(f.db, newMeltEventSuccessBackend(), f.observer)

	if _, _, err := mint.bolt11Melt(context.Background(), f.request); err == nil {
		t.Fatal("bolt11Melt() error = nil, want finalize commit error")
	}

	if states := drainMeltEventProofStates(f.proofCh); !reflect.DeepEqual(states, []cashu.ProofState{cashu.PROOF_PENDING}) {
		t.Fatalf("proof event states = %v, want [PENDING]", states)
	}
	if states := drainMeltEventQuoteStates(f.meltCh); !reflect.DeepEqual(states, []cashu.ACTION_STATE{cashu.PENDING}) {
		t.Fatalf("melt event states = %v, want [PENDING]", states)
	}
	if f.db.proofs[f.proofY].State != cashu.PROOF_PENDING {
		t.Fatalf("committed proof state = %q, want PENDING", f.db.proofs[f.proofY].State)
	}
	if f.db.quote.State != cashu.PENDING {
		t.Fatalf("committed quote state = %q, want PENDING", f.db.quote.State)
	}
}

// TestMeltEventsNilObserverIsSafe verifies the baseline: the melt flow completes
// and persists its terminal state without an observer configured.
func TestMeltEventsNilObserverIsSafe(t *testing.T) {
	db := newMeltEventDB()
	quote := newMeltEventQuote("melt-events-nil-observer", cashu.UNPAID)
	db.quote = quote

	proof := newMeltEventProof(t)
	proofY := proof.Y.ToHex()

	mint := newEventMint(db, newMeltEventSuccessBackend(), nil)
	request := cashu.PostMeltBolt11Request{Quote: quote.Quote, Inputs: cashu.Proofs{proof}} //nolint:exhaustruct_v5 // Outputs are intentionally empty.

	if _, _, err := mint.bolt11Melt(context.Background(), request); err != nil {
		t.Fatalf("bolt11Melt() error = %v", err)
	}
	if db.quote.State != cashu.PAID {
		t.Fatalf("committed quote state = %q, want PAID", db.quote.State)
	}
	if db.proofs[proofY].State != cashu.PROOF_SPENT {
		t.Fatalf("committed proof state = %q, want SPENT", db.proofs[proofY].State)
	}
}

// TestRefreshMeltEventsEmitsSpentAndPaidOnSettlement verifies that reconciling a
// PENDING quote that the backend settled emits SPENT and a PAID melt event after
// the settlement commit.
func TestRefreshMeltEventsEmitsSpentAndPaidOnSettlement(t *testing.T) {
	db := newMeltEventDB()
	quote := newMeltEventQuote("refresh-melt-settled", cashu.PENDING)
	db.quote = quote

	proof := newMeltEventProof(t)
	proof.Quote = &quote.Quote
	proof.State = cashu.PROOF_PENDING
	db.proofs[proof.Y.ToHex()] = proof

	observer := newObserverForTest()
	proofCh := make(chan cashu.Proof, 4)
	meltCh := make(chan cashu.MeltRequestDB, 4)
	observer.AddProofWatch(proof.Y.ToHex(), ProofWatchChannel{Channel: proofCh}) //nolint:exhaustruct_v5 // Subscription ID is irrelevant.
	observer.AddMeltWatch(quote.Quote, MeltQuoteChannel{Channel: meltCh})        //nolint:exhaustruct_v5 // Subscription ID is irrelevant.

	mint := newEventMint(db, newMeltEventSuccessBackend(), &observer)

	refreshed, err := mint.RefreshMeltQuoteState(context.Background(), quote.Quote)
	if err != nil {
		t.Fatalf("RefreshMeltQuoteState() error = %v", err)
	}
	if refreshed.State != cashu.PAID || !refreshed.Melted {
		t.Fatalf("refreshed quote = %+v, want PAID and melted", refreshed)
	}

	if states := drainMeltEventProofStates(proofCh); !reflect.DeepEqual(states, []cashu.ProofState{cashu.PROOF_SPENT}) {
		t.Fatalf("proof event states = %v, want [SPENT]", states)
	}
	quotes := drainEvents(meltCh)
	if len(quotes) != 1 || quotes[0].State != cashu.PAID || !quotes[0].Melted {
		t.Fatalf("melt events = %+v, want a single PAID melted event", quotes)
	}
	if db.quote.State != cashu.PAID {
		t.Fatalf("committed quote state = %q, want PAID", db.quote.State)
	}
	if db.proofs[proof.Y.ToHex()].State != cashu.PROOF_SPENT {
		t.Fatalf("committed proof state = %q, want SPENT", db.proofs[proof.Y.ToHex()].State)
	}
}

// TestRefreshMeltEventsEmitsUnspentAndUnpaidOnFailure verifies that reconciling a
// PENDING quote the backend failed emits UNSPENT and an UNPAID melt event after
// the cleanup commit.
func TestRefreshMeltEventsEmitsUnspentAndUnpaidOnFailure(t *testing.T) {
	db := newMeltEventDB()
	quote := newMeltEventQuote("refresh-melt-failed", cashu.PENDING)
	db.quote = quote

	proof := newMeltEventProof(t)
	proof.Quote = &quote.Quote
	proof.State = cashu.PROOF_PENDING
	proofY := proof.Y.ToHex()
	db.proofs[proofY] = proof

	observer := newObserverForTest()
	proofCh := make(chan cashu.Proof, 4)
	meltCh := make(chan cashu.MeltRequestDB, 4)
	observer.AddProofWatch(proofY, ProofWatchChannel{Channel: proofCh})   //nolint:exhaustruct_v5 // Subscription ID is irrelevant.
	observer.AddMeltWatch(quote.Quote, MeltQuoteChannel{Channel: meltCh}) //nolint:exhaustruct_v5 // Subscription ID is irrelevant.

	backend := meltEventBackend{ //nolint:exhaustruct_v5 // Only the fake wallet errors matter.
		FakeWallet: lightning.FakeWallet{ //nolint:exhaustruct_v5 // Only the fields exercised by the failure path are set.
			Network:         chaincfg.RegressionNetParams,
			NodeStatus:      lightning.ONLINE_STATUS,
			UnpurposeErrors: []lightning.FakeWalletError{lightning.FailQueryFailed},
		},
	}
	mint := newEventMint(db, backend, &observer)

	refreshed, err := mint.RefreshMeltQuoteState(context.Background(), quote.Quote)
	if err != nil {
		t.Fatalf("RefreshMeltQuoteState() error = %v", err)
	}
	if refreshed.State != cashu.UNPAID {
		t.Fatalf("refreshed quote state = %q, want UNPAID", refreshed.State)
	}

	if states := drainMeltEventProofStates(proofCh); !reflect.DeepEqual(states, []cashu.ProofState{cashu.PROOF_UNSPENT}) {
		t.Fatalf("proof event states = %v, want [UNSPENT]", states)
	}
	quotes := drainEvents(meltCh)
	if len(quotes) != 1 || quotes[0].State != cashu.UNPAID {
		t.Fatalf("melt events = %+v, want a single UNPAID event", quotes)
	}
	if _, exists := db.proofs[proofY]; exists {
		t.Fatal("proof still committed after failed refresh")
	}
	if db.quote.State != cashu.UNPAID {
		t.Fatalf("committed quote state = %q, want UNPAID", db.quote.State)
	}
}

func TestExecuteMeltReservationConflicts(t *testing.T) {
	const other = "other-melt"
	for _, tc := range []struct {
		want error
		name string
	}{
		{cashu.ErrProofPending, "foreign pending proof"},
		{cashu.ErrProofSpent, "spent proof"},
		{cashu.ErrQuoteIsPending, "pending quote"},
		{cashu.ErrBlindMessageAlreadySigned, "pending change"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newWatchedMelt(t, "requested-melt")
			proof := f.request.Inputs[0]
			owner := other
			output := cashu.BlindedMessage{B_: proof.C, Id: proof.Id, Amount: 1, Witness: ""}
			f.request.Outputs = []cashu.BlindedMessage{output}
			switch tc.want {
			case cashu.ErrQuoteIsPending:
				owner = f.request.Quote
				f.db.quote.State = cashu.PENDING
				fallthrough
			case cashu.ErrProofPending:
				proof.State = cashu.PROOF_PENDING
			case cashu.ErrProofSpent:
				proof.State = cashu.PROOF_SPENT
			case cashu.ErrBlindMessageAlreadySigned:
				// The UNSPENT-to-PENDING update must roll back with the output conflict.
				f.db.change[owner] = []cashu.BlindedMessage{output}
				f.db.outputState[output.B_.ToHex()] = "PENDING"
			}
			proof.Quote = &owner
			f.db.proofs[f.proofY] = proof
			quote, proofs := f.db.quote, maps.Clone(f.db.proofs)
			change, outputs := maps.Clone(f.db.change), maps.Clone(f.db.outputState)
			backend := reviewBackend{
				meltEventBackend: newMeltEventSuccessBackend(),
				check: func() lightning.PaymentStatus {
					t.Fatal("unexpected payment status check")
					return lightning.SETTLED
				},
				pay: func() lightning.PaymentResponse {
					t.Fatal("unexpected payment attempt")
					return lightning.PaymentResponse{
						Preimage: "", PaymentRequest: "", Rhash: "", CheckingId: "",
						PaymentState: lightning.FAILED, PaidFee: cashu.NewAmount(cashu.Sat, 0),
					}
				},
			}
			m := newEventMint(f.db, backend, f.observer)
			_, err := m.ExecuteMelt(context.Background(), f.request, Bolt11)
			if !errors.Is(err, tc.want) {
				t.Fatalf("ExecuteMelt error = %v, want %v", err, tc.want)
			}
			if !reflect.DeepEqual(f.db.quote, quote) || !reflect.DeepEqual(f.db.proofs, proofs) || len(f.db.deleted) != 0 {
				t.Fatalf("quote or proofs changed: %+v, %+v", f.db.quote, f.db.proofs)
			}
			if !reflect.DeepEqual(f.db.change, change) || !maps.Equal(f.db.outputState, outputs) || len(f.db.recovery) != 0 {
				t.Fatalf("change reservation or signatures changed: %+v, %+v, %+v", f.db.change, f.db.outputState, f.db.recovery)
			}
			if len(f.proofCh) != 0 || len(f.meltCh) != 0 {
				t.Fatal("rejected melt emitted events")
			}
		})
	}
}

func TestExecuteMeltReusesStoredUnspentProof(t *testing.T) {
	f := newWatchedMelt(t, "reuse-unspent")
	oldQuote := "old-quote"
	proof := f.request.Inputs[0]
	proof.Quote = &oldQuote
	f.db.proofs[f.proofY] = proof
	backend := newMeltEventSuccessBackend()
	payments := 0
	backend.onPayInvoice = func() {
		payments++
		stored := f.db.proofs[f.proofY]
		if stored.Quote == nil || *stored.Quote != f.request.Quote || stored.State != cashu.PROOF_PENDING || f.db.quote.State != cashu.PENDING {
			t.Fatalf("payment without committed reservation: %+v, %+v", stored, f.db.quote)
		}
	}
	m := newEventMint(f.db, backend, f.observer)
	response, err := m.ExecuteMelt(context.Background(), f.request, Bolt11)
	if err != nil {
		t.Fatal(err)
	}
	if payments != 1 || response.State != cashu.PAID || f.db.quote.State != cashu.PAID || f.db.proofs[f.proofY].State != cashu.PROOF_SPENT {
		t.Fatalf("payments=%d, response=%s, quote=%s, proof=%s", payments, response.State, f.db.quote.State, f.db.proofs[f.proofY].State)
	}
}
