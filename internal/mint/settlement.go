package mint

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"reflect"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/lescuer97/nutmix/api/cashu"
	"github.com/lescuer97/nutmix/internal/database"
	"github.com/lescuer97/nutmix/internal/utils"
)

const (
	transactionCleanupTimeout      = 2 * time.Second
	meltReconciliationQuoteTimeout = 60 * time.Second
)

func (m *Mint) rollbackIndependent(ctx context.Context, tx pgx.Tx) {
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), transactionCleanupTimeout)
	defer cancel()
	if err := m.MintDB.Rollback(cleanupCtx, tx); err != nil && !errors.Is(err, pgx.ErrTxClosed) {
		slog.Warn("rollback error", slog.Any("error", err))
	}
}

func (m *Mint) settlePaidMelt(ctx context.Context, op *meltOperation, snapshot cashu.MeltRequestDB, preimage string, proofs cashu.Proofs, pending []cashu.MeltChange, inputFee *cashu.Amount, lightningFee cashu.Amount) (cashu.MeltRequestDB, cashu.Proofs, error) {
	spent, err := database.ValidateMeltSettlementInputs(snapshot.Quote, proofs, proofs)
	if err != nil {
		return cashu.MeltRequestDB{}, nil, err
	}
	if spent {
		if snapshot.State != cashu.PAID || !snapshot.Melted || len(pending) != 0 {
			return cashu.MeltRequestDB{}, nil, database.ErrMeltSettlementState
		}
		return snapshot, proofs, nil
	}
	if (snapshot.State != cashu.PENDING || snapshot.Melted) && (snapshot.State != cashu.PAID || !snapshot.Melted) || len(snapshot.Change) != 0 {
		return cashu.MeltRequestDB{}, nil, database.ErrMeltSettlementState
	}
	unit, err := cashu.UnitFromString(snapshot.Unit)
	if err != nil {
		return cashu.MeltRequestDB{}, nil, err
	}
	if snapshot.State == cashu.PAID {
		// Internal preparation has already recorded the authoritative payment.
		lightningFee = cashu.NewAmount(unit, snapshot.FeePaid)
		preimage = snapshot.PaymentPreimage
	}
	if inputFee == nil {
		response, err := m.Signer.GetKeysets()
		if err != nil {
			return cashu.MeltRequestDB{}, nil, fmt.Errorf("m.Signer.GetKeysets(): %w", err)
		}
		calculatedFee, err := cashu.Fees(proofs, response.Keysets)
		if err != nil {
			return cashu.MeltRequestDB{}, nil, err
		}
		calculatedAmount := cashu.Amount{Unit: unit, Amount: calculatedFee}
		inputFee = &calculatedAmount
	}
	lf := lightningFee
	if err = lf.To(unit); err != nil {
		return cashu.MeltRequestDB{}, nil, err
	}
	fee := *inputFee
	if err = fee.To(unit); err != nil {
		return cashu.MeltRequestDB{}, nil, err
	}
	amount, err := proofs.Amount()
	if err != nil {
		return cashu.MeltRequestDB{}, nil, err
	}
	if snapshot.Amount > math.MaxUint64-lf.Amount || snapshot.Amount+lf.Amount > math.MaxUint64-fee.Amount {
		return cashu.MeltRequestDB{}, nil, cashu.ErrAmountOverflow
	}
	total := snapshot.Amount + lf.Amount + fee.Amount
	var refund uint64
	if amount > total {
		refund = amount - total
	}
	blanks := make([]cashu.BlindedMessage, len(pending))
	for i, p := range pending {
		blanks[i] = cashu.BlindedMessage{B_: p.B_, Id: p.Id, Witness: "", Amount: 0}
	}
	plan := utils.GetMessagesForChange(refund, append([]cashu.BlindedMessage(nil), blanks...))
	var sigs []cashu.BlindSignature
	var outputs []cashu.SignedOutput
	if len(plan) > 0 {
		signerBlanks := append([]cashu.BlindedMessage(nil), blanks...)
		sigs, outputs, err = m.GetChangeOutput(ctx, signerBlanks, refund, snapshot.Unit)
		if err != nil {
			return cashu.MeltRequestDB{}, nil, err
		}
		if len(sigs) != len(plan) || len(outputs) != len(plan) {
			return cashu.MeltRequestDB{}, nil, database.ErrMeltSettlementState
		}
		for i, msg := range plan {
			if outputs[i].B_.PublicKey == nil || outputs[i].C_.PublicKey == nil ||
				(outputs[i].Dleq != nil && (outputs[i].Dleq.E == nil || outputs[i].Dleq.S == nil)) ||
				outputs[i].B_.ToHex() != msg.B_.ToHex() || outputs[i].Id != msg.Id || outputs[i].Amount != msg.Amount ||
				sigs[i].C_.PublicKey == nil || sigs[i].Id != outputs[i].Id || sigs[i].Amount != outputs[i].Amount ||
				sigs[i].C_.ToHex() != outputs[i].C_.ToHex() || !reflect.DeepEqual(sigs[i].Dleq, outputs[i].Dleq) {
				return cashu.MeltRequestDB{}, nil, database.ErrMeltSettlementState
			}
		}
	}
	command := database.MeltSettlementCommand{QuoteID: snapshot.Quote, CheckingID: snapshot.CheckingId, Unit: snapshot.Unit, Inputs: proofs, Outputs: outputs, LightningFee: lf.Amount, InputFee: fee.Amount, Preimage: preimage}
	return m.commitPreparedMelt(ctx, op, snapshot, pending, command)
}

func (m *Mint) commitPreparedMelt(ctx context.Context, op *meltOperation, snapshot cashu.MeltRequestDB, pending []cashu.MeltChange, command database.MeltSettlementCommand) (cashu.MeltRequestDB, cashu.Proofs, error) {
	// Signing may race a completed payment or a same-input retry. Only apply the
	// plan to the exact reservation and ordered blanks from the closed read tx.
	m.transitionMu.Lock()
	defer m.transitionMu.Unlock()
	tx, err := m.MintDB.GetTx(ctx)
	if err != nil {
		return cashu.MeltRequestDB{}, nil, err
	}
	defer m.rollbackIndependent(ctx, tx)
	locked, err := m.MintDB.GetMeltRequestById(ctx, tx, snapshot.Quote)
	if err != nil {
		return cashu.MeltRequestDB{}, nil, err
	}
	if !op.currentLocked() || !sameMeltReservationDetails(locked, snapshot) {
		return locked, nil, nil
	}
	stored, err := m.MintDB.GetProofsFromQuote(ctx, tx, locked.Quote)
	if err != nil {
		return cashu.MeltRequestDB{}, nil, err
	}
	completed, err := database.ValidateMeltSettlementInputs(locked.Quote, command.Inputs, stored)
	if err != nil || !sameProofYs(command.Inputs, stored) {
		return cashu.MeltRequestDB{}, nil, database.ErrMeltSettlementState
	}
	blanksNow, err := m.MintDB.LoadPendingMeltChangeForUpdate(ctx, tx, locked.Quote)
	if err != nil {
		return cashu.MeltRequestDB{}, nil, err
	}
	if completed {
		if locked.State != cashu.PAID || !locked.Melted || len(blanksNow) != 0 {
			return cashu.MeltRequestDB{}, nil, database.ErrMeltSettlementState
		}
		return locked, stored, nil
	}
	if snapshot.State != locked.State || snapshot.Melted != locked.Melted || (snapshot.State == cashu.PAID && !sameMeltSettlement(snapshot, locked)) || !sameOrderedMeltChange(pending, blanksNow) {
		return locked, nil, cashu.ErrQuoteIsPending
	}
	result, err := m.MintDB.CompleteMeltSettlement(ctx, tx, command)
	if err != nil {
		return cashu.MeltRequestDB{}, nil, err
	}
	if err = m.MintDB.Commit(ctx, tx); err != nil {
		return cashu.MeltRequestDB{}, nil, err
	}
	if !result.AlreadyCompleted && m.Observer != nil {
		m.Observer.SendProofsEvent(result.Proofs)
		m.Observer.SendMeltEvent(result.Quote)
	}
	return result.Quote, result.Proofs, nil
}
