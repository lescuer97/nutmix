package mint

import (
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/lescuer97/nutmix/api/cashu"
	mockdb "github.com/lescuer97/nutmix/internal/database/mock_db"
)

type mintReservationDB struct {
	mockdb.MockDB
	refWrites int
}

func (db *mintReservationDB) SaveMintOutputRefs(tx pgx.Tx, quote string, outputs []cashu.BlindedMessage) error {
	db.refWrites++
	return db.MockDB.SaveMintOutputRefs(tx, quote, outputs)
}

func mintReservationRequest(t *testing.T, db *mintReservationDB, state cashu.ACTION_STATE) cashu.PostMintBolt11Request {
	t.Helper()
	quote := newMintPaidEventMintQuote("mint", state)
	// RegtestRequest is a 1,000 sat invoice.
	*quote.Amount = 1000
	db.MintRequest = append(db.MintRequest, quote)
	amounts := cashu.AmountSplit(*quote.Amount)
	outputs := make(cashu.BlindedMessages, len(amounts))
	for i, amount := range amounts {
		outputs[i] = cashu.BlindedMessage{Amount: amount, Id: meltEventKeysetId, B_: newMeltEventProof(t).C, Witness: ""}
	}
	return cashu.PostMintBolt11Request{Quote: quote.Quote, Outputs: outputs, Signature: nil}
}

func reserveMintTestMeltBlank(t *testing.T, db *mintReservationDB, output cashu.BlindedMessage) string {
	t.Helper()
	quote := newMeltEventQuote("other-melt", cashu.PENDING)
	db.MeltRequest = append(db.MeltRequest, quote)
	output.Amount = 0
	if err := db.SaveMeltChange(nil, []cashu.BlindedMessage{output}, quote.Quote); err != nil {
		t.Fatal(err)
	}
	return quote.Quote
}

func TestIssueTokensReservationConflict(t *testing.T) {
	for _, tc := range []struct {
		want  error
		name  string
		state cashu.ACTION_STATE
	}{
		{name: "pending quote", state: cashu.PENDING, want: cashu.ErrQuoteIsPending},
		{name: "output pending for another melt", state: cashu.PAID, want: cashu.ErrBlindMessageAlreadySigned},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var db mintReservationDB
			request := mintReservationRequest(t, &db, tc.state)
			fresh := request.Outputs
			var reserved cashu.BlindedMessages
			if tc.state == cashu.PAID {
				// Put the conflict last to expose partial batch reservations.
				last := len(fresh) - 1
				reserved, fresh = fresh[last:], fresh[:last]
				reserveMintTestMeltBlank(t, &db, reserved[0])
			}
			observer := newObserverForTest()
			events := make(chan cashu.MintRequestDB, 4)
			observer.AddMintWatch(request.Quote, MintQuoteChannel{Channel: events, SubId: "mint"})
			m := newEventMint(&db, newMeltEventSuccessBackend(), &observer)
			m.Signer = reviewSigner{Signer: nil, verify: nil, sign: func() { t.Error("signed outputs after conflict") }}
			response, err := m.IssueTokens(t.Context(), request, Bolt11)
			if !errors.Is(err, tc.want) {
				t.Fatalf("IssueTokens error = %v, want %v", err, tc.want)
			}
			quote := db.MintRequest[0]
			if quote.State != tc.state || quote.Minted {
				t.Errorf("quote after conflict: state=%s minted=%t", quote.State, quote.Minted)
			}
			if len(response.Signatures) != 0 || len(db.RecoverSigDB) != 0 || db.refWrites != 0 || len(events) != 0 {
				t.Errorf("after conflict: signatures=%d recovery records=%d reference writes=%d events=%d", len(response.Signatures), len(db.RecoverSigDB), db.refWrites, len(events))
			}
			if len(reserved) > 0 {
				if err := db.ReserveBlindMessages(nil, reserved); !errors.Is(err, cashu.ErrBlindMessageAlreadySigned) {
					t.Errorf("other operation's reservation lost: %v", err)
				}
			}
			if err := db.ReserveBlindMessages(nil, fresh); err != nil {
				t.Errorf("fresh outputs were not left available: %v", err)
			}
		})
	}
}

func TestExecuteMeltRejectsChangeReservedByPendingMint(t *testing.T) {
	db := SetupMintWithLightningMockPostgres(t).MintDB
	backend := newMeltEventSuccessBackend()
	backend.onPayInvoice = func() { t.Fatal("melt attempted payment with reserved change") }
	m := newEventMint(db, backend, nil)
	mintQuote := newMintPaidEventMintQuote("mint-owner", cashu.PAID)
	meltQuote := newMeltEventQuote("melt-contender", cashu.UNPAID)
	ctx := t.Context()
	tx, err := db.GetTx(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Rollback(ctx, tx) }()
	if err := db.SaveMintRequest(tx, mintQuote); err != nil {
		t.Fatal(err)
	}
	if err := db.SaveMeltRequest(tx, meltQuote); err != nil {
		t.Fatal(err)
	}
	if err := db.Commit(ctx, tx); err != nil {
		t.Fatal(err)
	}

	// Stop at the real commit between reserving the mint outputs and signing them.
	output := cashu.BlindedMessage{Amount: *mintQuote.Amount, Id: meltEventKeysetId, B_: newMeltEventProof(t).C, Witness: ""}
	mintRequest := cashu.PostMintBolt11Request{Quote: mintQuote.Quote, Outputs: cashu.BlindedMessages{output}, Signature: nil}
	if _, err := m.reserveMintQuoteForIssuance(ctx, mintRequest); err != nil {
		t.Fatal(err)
	}
	blank := output
	blank.Amount = 0
	fresh := blank
	fresh.B_ = newMeltEventProof(t).C
	proof := newMeltEventProof(t)
	request := cashu.PostMeltBolt11Request{Quote: meltQuote.Quote, Inputs: cashu.Proofs{proof}, Outputs: cashu.BlindedMessages{fresh, blank}}
	if _, err := m.ExecuteMelt(ctx, request, Bolt11); !errors.Is(err, cashu.ErrBlindMessageAlreadySigned) {
		t.Fatalf("melt with pending mint output: got %v, want %v", err, cashu.ErrBlindMessageAlreadySigned)
	}

	check, err := db.GetTx(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Rollback(ctx, check) }()
	var mintIntact, meltUnchanged, freshAbsent, proofAbsent bool
	err = check.QueryRow(ctx, `SELECT
		EXISTS (SELECT FROM mint_request q JOIN blind_messages m ON m."B_" = $1
		        WHERE q.quote = $2 AND q.state = 'PENDING' AND q.output_b_refs = ARRAY[encode($1, 'hex')]
		          AND m.state = 'PENDING' AND m.amount = $3 AND m.blind_sig_id IS NULL),
		EXISTS (SELECT FROM melt_request WHERE quote = $4 AND state = 'UNPAID' AND output_b_refs IS NULL),
		NOT EXISTS (SELECT FROM blind_messages WHERE "B_" = $5),
		NOT EXISTS (SELECT FROM proofs WHERE y = $6)`, output.B_, mintQuote.Quote, output.Amount, meltQuote.Quote, fresh.B_, proof.Y).
		Scan(&mintIntact, &meltUnchanged, &freshAbsent, &proofAbsent)
	if err != nil {
		t.Fatal(err)
	}
	if !mintIntact || !meltUnchanged || !freshAbsent || !proofAbsent {
		t.Fatalf("after rejected melt: mint reservation intact=%t, melt unchanged=%t, fresh output absent=%t, proof absent=%t", mintIntact, meltUnchanged, freshAbsent, proofAbsent)
	}
}

func TestIssueTokensReusesUnusedMeltOutput(t *testing.T) {
	var db mintReservationDB
	request := mintReservationRequest(t, &db, cashu.PAID)
	reused := request.Outputs[0]
	meltQuote := reserveMintTestMeltBlank(t, &db, reused)
	if err := db.FinishMeltChange(nil, meltQuote); err != nil {
		t.Fatal(err)
	}
	if err := db.ChangeMeltRequestState(nil, meltQuote, cashu.PAID, true, 0); err != nil {
		t.Fatal(err)
	}
	m := newEventMint(&db, newMeltEventSuccessBackend(), nil)
	m.Signer = reviewSigner{Signer: nil, verify: nil, sign: nil}
	response, err := m.IssueTokens(t.Context(), request, Bolt11)
	if err != nil {
		t.Fatalf("IssueTokens with UNUSED melt output: %v", err)
	}
	if len(response.Signatures) != len(request.Outputs) || db.MintRequest[0].State != cashu.ISSUED || !db.MintRequest[0].Minted {
		t.Fatalf("issuance returned %d signatures, quote state=%s minted=%t", len(response.Signatures), db.MintRequest[0].State, db.MintRequest[0].Minted)
	}
	restored, err := db.GetRestoreSigsFromBlindedMessages(nil, []cashu.WrappedPublicKey{reused.B_})
	if err != nil || len(restored) != 1 || restored[0].Amount != reused.Amount || restored[0].C_.ToHex() != response.Signatures[0].C_.ToHex() {
		t.Fatalf("reused output did not restore the issued signature: records=%v err=%v", restored, err)
	}
}
