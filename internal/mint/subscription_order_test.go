package mint

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/lescuer97/nutmix/api/cashu"
	"github.com/lescuer97/nutmix/internal/lightning"
)

type snapshotBarrierDB struct {
	*mintPaidEventDB
	read    chan struct{}
	release chan struct{}
	kind    cashu.SubscriptionKind
	reads   int
	atRead  int
	fail    bool
}

func (db *snapshotBarrierDB) barrier(kind cashu.SubscriptionKind) error {
	if db.kind != kind {
		return nil
	}
	db.reads++
	if db.reads == db.atRead {
		if db.fail {
			return errors.New("snapshot read failed")
		}
		close(db.read)
		<-db.release
	}
	return nil
}

func (db *snapshotBarrierDB) GetMintRequestById(tx pgx.Tx, id string) (cashu.MintRequestDB, error) {
	quote, err := db.mintPaidEventDB.GetMintRequestById(tx, id)
	quote.Quote = id
	if err == nil {
		err = db.barrier(cashu.Bolt11MintQuote)
	}
	return quote, err
}

func (db *snapshotBarrierDB) GetMeltRequestById(ctx context.Context, tx pgx.Tx, id string) (cashu.MeltRequestDB, error) {
	quote, err := db.meltEventDB.GetMeltRequestById(ctx, tx, id)
	if id != quote.Quote {
		quote = newMeltEventQuote(id, cashu.UNPAID)
	}
	if err == nil {
		err = db.barrier(cashu.Bolt11MeltQuote)
	}
	return quote, err
}

func (db *snapshotBarrierDB) GetProofsFromSecretCurve(ctx context.Context, tx pgx.Tx, ys []cashu.WrappedPublicKey) (cashu.Proofs, error) {
	proofs, err := db.meltEventDB.GetProofsFromSecretCurve(ctx, tx, ys)
	if err == nil {
		err = db.barrier(cashu.ProofStateWs)
	}
	return proofs, err
}

func TestSubscriptionSnapshotOrdersConcurrentWriter(t *testing.T) {
	for _, kind := range []cashu.SubscriptionKind{cashu.ProofStateWs, cashu.Bolt11MintQuote, cashu.Bolt11MeltQuote} {
		for _, writerFirst := range []bool{false, true} {
			name := string(kind) + map[bool]string{false: "/snapshot-first", true: "/writer-first"}[writerFirst]
			t.Run(name, func(t *testing.T) {
				quote := newMintPaidEventMintQuote("snapshot-mint", cashu.PAID)
				db := &snapshotBarrierDB{mintPaidEventDB: newMintPaidEventDB(quote), kind: kind, read: make(chan struct{}), release: make(chan struct{}), reads: 0, atRead: 0, fail: false}
				db.quote = newMeltEventQuote("snapshot-melt", cashu.PENDING)
				proof := newMeltEventProof(t)
				proofs := cashu.Proofs{proof}
				proofs.SetPendingAndQuoteRef(db.quote.Quote)
				db.proofs[proof.Y.ToHex()] = proofs[0]
				observer := newObserverForTest()
				m := newEventMint(db, reviewBackend{meltEventBackend: newMeltEventSuccessBackend(), pay: nil, check: func() lightning.PaymentStatus { return lightning.PENDING }}, &observer)
				m.Signer = &swapEventSigner{} //nolint:exhaustruct_v5 // Output-free signing needs no keysets.
				filters := []string{quote.Quote, "second-mint"}
				switch kind {
				case cashu.ProofStateWs:
					second := newMeltEventProof(t)
					// A second valid point gives a genuine multifilter snapshot.
					filters = []string{proof.Y.ToHex(), second.C.ToHex()}
				case cashu.Bolt11MeltQuote:
					filters = []string{db.quote.Quote, "second-melt"}
				}
				write := func() error {
					switch kind {
					case cashu.ProofStateWs:
						return m.removePendingSwapProofs(context.Background(), proofs)
					case cashu.Bolt11MintQuote:
						return issueEmptyMintQuote(context.Background(), m, quote.Quote)
					default:
						paid := db.quote
						paid.State, paid.Melted, paid.PaymentPreimage = cashu.PAID, true, "completed"
						data := bolt11MeltData{Unit: cashu.Sat, Fee: cashu.NewAmount(cashu.Sat, 0), AmountProofs: cashu.NewAmount(cashu.Sat, meltEventAmount)}
						op := m.beginMeltOperation(paid.Quote)
						_, _, _, err := m.finalizeMeltForOperation(context.Background(), data, cashu.PostMeltBolt11Request{Quote: paid.Quote, Inputs: proofs, Outputs: nil}, paid, cashu.NewAmount(cashu.Sat, 0), op)
						m.endMeltOperation(op)
						return err
					}
				}
				if writerFirst {
					if err := write(); err != nil {
						t.Fatal(err)
					}
				} else {
					db.atRead = 1
					if kind != cashu.ProofStateWs {
						db.atRead = len(filters) + 1 // Refresh reads precede the protected snapshot.
					}
				}
				snapshots := make(chan SubscriptionSnapshot, 1)
				snapshotErr := make(chan error, 1)
				go func() {
					snapshot, err := m.SnapshotAndWatch(context.Background(), kind, filters, "test")
					snapshots <- snapshot
					snapshotErr <- err
				}()
				written := make(chan error, 1)
				if !writerFirst {
					<-db.read
					if m.transitionMu.TryLock() {
						m.transitionMu.Unlock()
						t.Fatal("snapshot read was not protected")
					}
					started := make(chan struct{})
					go func() { close(started); written <- write() }()
					<-started
					close(db.release)
				}
				if err := <-snapshotErr; err != nil {
					t.Fatal(err)
				}
				snapshot := <-snapshots
				if !writerFirst {
					if err := <-written; err != nil {
						t.Fatal(err)
					}
				}
				if len(snapshot.Payloads) != 2 {
					t.Fatalf("payloads = %v", snapshot.Payloads)
				}
				switch kind {
				case cashu.ProofStateWs:
					want := cashu.PROOF_PENDING
					if writerFirst {
						want = cashu.PROOF_UNSPENT
					}
					state, ok := snapshot.Payloads[0].(cashu.CheckState)
					if !ok || state.State != want {
						t.Fatalf("snapshot state = %v, want %v", state, want)
					}
					if !writerFirst && (<-snapshot.Proofs).State != cashu.PROOF_UNSPENT {
						t.Fatal("legitimate reversal was lost")
					}
					if len(snapshot.Proofs) != 0 {
						t.Fatal("historical proof event replayed")
					}
					if _, err := m.reserveSwapInputs(context.Background(), cashu.PostSwapRequest{Inputs: cashu.Proofs{proof}, Outputs: nil}); err != nil {
						t.Fatal(err)
					}
					if event := <-snapshot.Proofs; event.State != cashu.PROOF_PENDING {
						t.Fatal("new transition after reversal was lost")
					}
				case cashu.Bolt11MintQuote:
					want := cashu.PAID
					if writerFirst {
						want = cashu.ISSUED
					}
					state, ok := snapshot.Payloads[0].(cashu.PostMintQuoteBolt11Response)
					if !ok || state.State != want {
						t.Fatalf("snapshot state = %v, want %v", state, want)
					}
					if !writerFirst && (<-snapshot.Mint).State != cashu.ISSUED {
						t.Fatal("issuance event missing")
					}
					if len(snapshot.Mint) != 0 {
						t.Fatal("historical mint event replayed")
					}
				case cashu.Bolt11MeltQuote:
					want := ""
					if writerFirst {
						want = "completed"
					}
					state, ok := snapshot.Payloads[0].(cashu.PostMeltQuoteBolt11Response)
					if !ok || state.PaymentPreimage != want {
						t.Fatalf("snapshot = %v", state)
					}
					if !writerFirst && (<-snapshot.Melt).PaymentPreimage != "completed" {
						t.Fatal("completion event missing")
					}
					if len(snapshot.Melt) != 0 {
						t.Fatal("historical melt event replayed")
					}
				}
				observer.RemoveWatch("test")
			})
		}
	}
}

func TestSubscriptionSnapshotFailureInstallsNoWatchers(t *testing.T) {
	db := &snapshotBarrierDB{mintPaidEventDB: newMintPaidEventDB(newMintPaidEventMintQuote("failed", cashu.PAID)), kind: cashu.Bolt11MintQuote, atRead: 3, fail: true, reads: 0, read: nil, release: nil}
	observer := newObserverForTest()
	m := newEventMint(db, newMeltEventSuccessBackend(), &observer)
	if _, err := m.SnapshotAndWatch(context.Background(), cashu.Bolt11MintQuote, []string{"first", "second"}, "failed"); err == nil {
		t.Fatal("snapshot succeeded despite read failure")
	}
	if len(observer.MintQuote) != 0 {
		t.Fatal("partial watchers installed on failure")
	}
	m.Observer = nil
	if _, err := m.SnapshotAndWatch(context.Background(), cashu.ProofStateWs, []string{newMeltEventProof(t).Y.ToHex()}, "nil"); err == nil {
		t.Fatal("nil observer accepted")
	}
}

func TestSubscriptionSnapshotRefreshDoesNotReplayPublication(t *testing.T) {
	for _, kind := range []cashu.SubscriptionKind{cashu.Bolt11MintQuote, cashu.Bolt11MeltQuote} {
		t.Run(string(kind), func(t *testing.T) {
			db := newMintPaidEventDB(newMintPaidEventMintQuote("refresh-mint", cashu.UNPAID))
			db.quote = newMeltEventQuote("refresh-melt", cashu.PENDING)
			proof := newMeltEventProof(t)
			proofs := cashu.Proofs{proof}
			proofs.SetPendingAndQuoteRef(db.quote.Quote)
			db.proofs[proof.Y.ToHex()] = proofs[0]
			observer := newObserverForTest()
			mintEvents := make(chan cashu.MintRequestDB, 2)
			meltEvents := make(chan cashu.MeltRequestDB, 2)
			observer.AddMintWatch(db.mintQuote.Quote, MintQuoteChannel{Channel: mintEvents, SubId: "existing"})
			observer.AddMeltWatch(db.quote.Quote, MeltQuoteChannel{Channel: meltEvents, SubId: "existing"})
			m := newEventMint(db, newMeltEventSuccessBackend(), &observer)
			filter := db.mintQuote.Quote
			if kind == cashu.Bolt11MeltQuote {
				filter = db.quote.Quote
			}
			snapshot, err := m.SnapshotAndWatch(context.Background(), kind, []string{filter}, "new")
			if err != nil {
				t.Fatal(err)
			}
			if kind == cashu.Bolt11MintQuote {
				state, ok := snapshot.Payloads[0].(cashu.PostMintQuoteBolt11Response)
				if !ok || state.State != cashu.PAID || len(mintEvents) != 1 || len(snapshot.Mint) != 0 {
					t.Fatalf("snapshot = %v, existing events = %d, new events = %d", state, len(mintEvents), len(snapshot.Mint))
				}
			} else {
				state, ok := snapshot.Payloads[0].(cashu.PostMeltQuoteBolt11Response)
				if !ok || state.State != cashu.PAID || len(meltEvents) != 1 || len(snapshot.Melt) != 0 {
					t.Fatalf("snapshot = %v, existing events = %d, new events = %d", state, len(meltEvents), len(snapshot.Melt))
				}
			}
			observer.RemoveWatch("new")
			observer.RemoveWatch("existing")
		})
	}
}

func TestSubscriptionFullQueueDoesNotBlockTransitionOrCleanup(t *testing.T) {
	db := newMintPaidEventDB(newMintPaidEventMintQuote("unused", cashu.PAID))
	proof := newMeltEventProof(t)
	proof.State = cashu.PROOF_PENDING
	db.proofs[proof.Y.ToHex()] = proof
	observer := newObserverForTest()
	m := newEventMint(db, newMeltEventSuccessBackend(), &observer)
	snapshot, err := m.SnapshotAndWatch(context.Background(), cashu.ProofStateWs, []string{proof.Y.ToHex()}, "full")
	if err != nil {
		t.Fatal(err)
	}
	for range cap(snapshot.Proofs) + 1 {
		observer.SendProofsEvent(cashu.Proofs{proof})
	}
	if len(snapshot.Proofs) != cap(snapshot.Proofs) {
		t.Fatal("subscriber queue was not filled")
	}
	if err := m.removePendingSwapProofs(context.Background(), cashu.Proofs{proof}); err != nil {
		t.Fatal(err)
	}
	observer.RemoveWatch("full")
	if len(observer.Proofs) != 0 {
		t.Fatal("full subscriber queue prevented watcher removal")
	}
	if !m.transitionMu.TryLock() {
		t.Fatal("overflow path leaked the transition mutex")
	}
	m.transitionMu.Unlock()
}
