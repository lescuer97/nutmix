package mint

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/lescuer97/nutmix/api/cashu"
	"github.com/lescuer97/nutmix/internal/database"
)

type snapshotPostgresBarrierDB struct {
	database.MintDB
	read    chan struct{}
	release chan struct{}
	reads   int
}

func (db *snapshotPostgresBarrierDB) GetMintRequestById(tx pgx.Tx, id string) (cashu.MintRequestDB, error) {
	quote, err := db.MintDB.GetMintRequestById(tx, id)
	db.reads++
	if err == nil && db.reads == 2 {
		close(db.read)
		<-db.release
	}
	return quote, err
}

// A real FOR UPDATE NOWAIT snapshot keeps its row lock until commit. A writer
// must wait at the transition mutex, not race it with another DB transaction.
func TestSubscriptionSnapshotPostgresRowLockOrdering(t *testing.T) {
	m := SetupMintWithLightningMockPostgres(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	quote := newMintPaidEventMintQuote("snapshot-postgres", cashu.PAID)
	tx, err := m.MintDB.GetTx(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = m.MintDB.Rollback(ctx, tx) }()
	if err := m.MintDB.SaveMintRequest(tx, quote); err != nil {
		t.Fatal(err)
	}
	if err := m.MintDB.Commit(ctx, tx); err != nil {
		t.Fatal(err)
	}
	db := &snapshotPostgresBarrierDB{MintDB: m.MintDB, read: make(chan struct{}), release: make(chan struct{}), reads: 0}
	m.MintDB = db
	m.Signer = &swapEventSigner{} //nolint:exhaustruct // Output-free signing needs no keysets.
	snapshots := make(chan SubscriptionSnapshot, 1)
	snapshotErr := make(chan error, 1)
	go func() {
		snapshot, err := m.SnapshotAndWatch(ctx, cashu.Bolt11MintQuote, []string{quote.Quote}, "postgres")
		snapshots <- snapshot
		snapshotErr <- err
	}()
	select {
	case <-db.read:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if m.transitionMu.TryLock() {
		m.transitionMu.Unlock()
		t.Fatal("snapshot row lock acquired outside the transition mutex")
	}
	started := make(chan struct{})
	issued := make(chan error, 1)
	go func() {
		close(started)
		request := cashu.PostMintBolt11Request{Quote: quote.Quote, Signature: nil, Outputs: nil}
		reserved, err := m.reserveMintQuoteForIssuance(ctx, request)
		if err == nil {
			_, err = m.signMintOutputsAndMarkIssued(ctx, request, reserved)
		}
		issued <- err
	}()
	<-started
	close(db.release)
	if err := <-snapshotErr; err != nil {
		t.Fatal(err)
	}
	snapshot := <-snapshots
	if err := <-issued; err != nil {
		t.Fatalf("writer raced PostgreSQL snapshot row lock: %v", err)
	}
	state, ok := snapshot.Payloads[0].(cashu.PostMintQuoteBolt11Response)
	if !ok || state.State != cashu.PAID {
		t.Fatalf("snapshot = %v", snapshot.Payloads)
	}
	if event := <-snapshot.Mint; event.State != cashu.ISSUED {
		t.Fatalf("event = %v", event.State)
	}
	m.Observer.RemoveWatch("postgres")
}
