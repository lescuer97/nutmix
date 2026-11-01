package mint

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/lescuer97/nutmix/api/cashu"
	"github.com/lescuer97/nutmix/internal/lightning"
)

type losingSettlementResult struct {
	err      error
	snapshot SubscriptionSnapshot
	response cashu.PostMeltQuoteBolt11Response
	quote    cashu.MeltRequestDB
}

func TestLosingMeltSettlementReturnsDurableWinnerChange(t *testing.T) {
	for _, phase := range []string{"subscription-refresh", "finalization"} {
		for _, outcome := range []string{"matching", "different-settlement", "different-generation"} {
			t.Run(phase+"/"+outcome, func(t *testing.T) {
				db, proofs, request := reviewPendingMelt(t)
				observer := newObserverForTest()
				events := make(chan cashu.MeltRequestDB, 8)
				observer.AddMeltWatch(request.Quote, MeltQuoteChannel{Channel: events, SubId: "existing"})
				var failNext atomic.Bool
				backend := reviewBackend{
					meltEventBackend: newMeltEventSuccessBackend(),
					check: func() lightning.PaymentStatus {
						if failNext.Swap(false) {
							return lightning.FAILED
						}
						return lightning.SETTLED
					},
					pay: nil,
				}
				m := newEventMint(db, backend, &observer)
				signing, release := make(chan struct{}), make(chan struct{})
				var signs atomic.Int32
				m.Signer = reviewSigner{
					Signer: nil,
					sign: func() {
						if signs.Add(1) == 1 {
							close(signing)
							<-release
						}
					},
					verify: nil,
				}
				// Capture exactly the settlement that the delayed finalizer
				// prepares. The winning refresh will persist identical fields.
				prepared := db.quote
				prepared.State, prepared.Melted = cashu.PAID, true
				prepared.PaymentPreimage = "preimage"
				done := make(chan losingSettlementResult, 1)
				go func() {
					var result losingSettlementResult
					if phase == "subscription-refresh" {
						result.snapshot, result.err = m.SnapshotAndWatch(context.Background(), cashu.Bolt11MeltQuote, []string{request.Quote}, "loser")
						if result.err == nil {
							var ok bool
							result.response, ok = result.snapshot.Payloads[0].(cashu.PostMeltQuoteBolt11Response)
							if !ok {
								result.err = errors.New("unexpected snapshot payload type")
							}
						}
					} else {
						data := bolt11MeltData{Unit: cashu.Sat, Fee: cashu.NewAmount(cashu.Sat, 0), AmountProofs: cashu.NewAmount(cashu.Sat, proofs[0].Amount)}
						op := m.beginMeltOperation(prepared.Quote)
						result.quote, result.response, _, result.err = m.finalizeMeltForOperation(context.Background(), data, request, prepared, cashu.NewAmount(cashu.Sat, 0), op)
						m.endMeltOperation(op)
					}
					done <- result
				}()
				select {
				case <-signing:
				case result := <-done:
					t.Fatalf("loser did not reach its signer barrier: %v", result.err)
				}
				if outcome == "different-generation" {
					// A real failure + same-input retry changes identity, but
					// leaves the eventual persisted settlement fields identical.
					failNext.Store(true)
					if _, err := m.RefreshMeltQuoteState(context.Background(), request.Quote); err != nil {
						t.Fatal(err)
					}
					if _, err := m.reserveMeltInputsAndMarkPending(context.Background(), request); err != nil {
						t.Fatal(err)
					}
				}
				winner, err := m.RefreshMeltQuoteState(context.Background(), request.Quote)
				if err != nil {
					t.Fatal(err)
				}
				if winner.State != cashu.PAID || len(winner.Change) != 1 {
					t.Fatalf("winner did not settle with change: %+v", winner)
				}
				preimage := winner.PaymentPreimage
				if outcome == "different-settlement" {
					// Keep the generation and state, but alter the persisted
					// settlement identity before the loser revalidates.
					m.transitionMu.Lock()
					tx, updateErr := db.GetTx(context.Background())
					if updateErr == nil {
						updateErr = db.AddPreimageMeltRequest(context.Background(), tx, request.Quote, outcome)
					}
					if updateErr == nil {
						updateErr = db.Commit(context.Background(), tx)
					}
					_ = db.Rollback(context.Background(), tx)
					m.transitionMu.Unlock()
					if updateErr != nil {
						t.Fatal(updateErr)
					}
					preimage = outcome
				}
				commitsAfterWinner := db.commits
				close(release)
				result := <-done
				if result.err != nil {
					t.Fatal(result.err)
				}
				if result.response.State != cashu.PAID || result.response.PaymentPreimage != preimage {
					t.Fatalf("loser replaced fresh persisted settlement: %+v", result.response)
				}
				wantChange := len(winner.Change)
				if len(result.response.Change) != wantChange {
					t.Fatalf("losing response change count = %d, want %d", len(result.response.Change), wantChange)
				}
				if wantChange != 0 && result.response.Change[0].Amount != meltEventAmount {
					t.Fatalf("losing response change = %+v", result.response.Change)
				}
				if phase == "finalization" {
					if len(result.quote.Change) != wantChange || !sameMeltSettlement(result.quote, db.quote) {
						t.Fatalf("finalizer returned stale state or dropped quote change: %+v", result.quote)
					}
					if db.commits != commitsAfterWinner {
						t.Fatal("losing finalizer committed another transition")
					}
				} else {
					if len(result.snapshot.Melt) != 0 {
						t.Fatal("subscription replayed the winner's historical event")
					}
					observer.RemoveWatch("loser")
				}
				paidEvents := 0
				for _, event := range drainEvents(events) {
					if event.State == cashu.PAID {
						paidEvents++
					}
				}
				if paidEvents != 1 || len(db.quote.Change) != wantChange || len(m.meltOperations) != 0 {
					t.Fatalf("paid events=%d, persisted change=%d, retained operations=%d", paidEvents, len(db.quote.Change), len(m.meltOperations))
				}
				observer.RemoveWatch("existing")
			})
		}
	}
}
