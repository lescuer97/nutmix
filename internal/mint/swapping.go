package mint

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"

	"github.com/jackc/pgx/v5"
	"github.com/lescuer97/nutmix/api/cashu"
	"github.com/lescuer97/nutmix/internal/utils"
)

func (m *Mint) ExecuteSwap(ctx context.Context, request cashu.PostSwapRequest) (cashu.PostSwapResponse, error) {
	amountValidationErr := m.validateSwapBalanceAndUnits(request)
	if amountValidationErr != nil {
		return cashu.PostSwapResponse{}, fmt.Errorf("m.validateSwapBalanceAndUnits(request). %w", amountValidationErr)
	}

	// validate sig all
	err := m.validateSwapProofsAndSpendConditions(request)
	if err != nil {
		return cashu.PostSwapResponse{}, fmt.Errorf("m.validateSwapProofsAndSpendConditions(request). %w", err)
	}

	proofs, err := m.reserveSwapInputs(ctx, request)
	if err != nil {
		return cashu.PostSwapResponse{}, err
	}

	blindSignatures, shouldRemovePendingProofs, err := m.signSwapOutputsAndMarkInputsSpent(ctx, proofs, request)
	if err != nil {
		if shouldRemovePendingProofs {
			cleanupErr := m.removePendingSwapProofs(ctx, proofs, request.Outputs...)
			if cleanupErr != nil {
				return cashu.PostSwapResponse{}, fmt.Errorf("m.signSwapOutputsAndMarkInputsSpent(ctx, proofs, request). %w; m.removePendingSwapProofs(proofs). %w", err, cleanupErr)
			}
		}
		return cashu.PostSwapResponse{}, fmt.Errorf("m.signSwapOutputsAndMarkInputsSpent(ctx, proofs, request). %w", err)
	}
	return cashu.PostSwapResponse{Signatures: blindSignatures}, nil
}

func (m *Mint) reserveSwapInputs(ctx context.Context, request cashu.PostSwapRequest) (cashu.Proofs, error) {
	m.transitionMu.Lock()
	defer m.transitionMu.Unlock()
	sizeCheckTx, err := m.MintDB.GetTx(ctx)
	if err != nil {
		return nil, fmt.Errorf("m.MintDB.GetTx(ctx). %w", err)
	}
	defer func() {
		rollbackErr := m.MintDB.Rollback(ctx, sizeCheckTx)
		if rollbackErr != nil && !errors.Is(rollbackErr, pgx.ErrTxClosed) {
			slog.Warn("rollback error", slog.Any("error", rollbackErr))
		}
	}()

	proofs, err := m.validateProofsUnspent(sizeCheckTx, request.Inputs)
	if err != nil {
		return nil, fmt.Errorf("m.validateProofsUnspent(sizeCheckTx, request.Inputs). %w", err)
	}

	err = m.ValidateOutputsNotSpent(sizeCheckTx, request.Outputs)
	if err != nil {
		return nil, fmt.Errorf("m.ValidateOutputsNotSpent(sizeCheckTx, request.Outputs). %w", err)
	}

	if err := m.MintDB.ReserveBlindMessages(sizeCheckTx, request.Outputs); err != nil {
		return nil, fmt.Errorf("reserve swap outputs: %w", err)
	}

	for i := range proofs {
		proofs[i].State = cashu.PROOF_PENDING
		proofs[i].Quote = nil // Swap inputs do not belong to a melt quote.
	}
	err = m.MintDB.SaveProof(ctx, sizeCheckTx, proofs)
	if err != nil {
		return nil, fmt.Errorf("m.MintDB.SaveProof(ctx, sizeCheckTx, proofs). %w", err)
	}

	err = m.MintDB.Commit(ctx, sizeCheckTx)
	if err != nil {
		return nil, fmt.Errorf("m.MintDB.Commit(ctx, sizeCheckTx). %w", err)
	}
	if m.Observer != nil {
		m.Observer.SendProofsEvent(proofs)
	}

	return proofs, nil
}

func (m *Mint) signSwapOutputsAndMarkInputsSpent(ctx context.Context, inputs cashu.Proofs, swapRequest cashu.PostSwapRequest) (blindedSignatures []cashu.BlindSignature, shouldRemovePendingProofs bool, err error) {
	// sign the outputs
	blindedSignatures, recoverySigsDb, err := m.Signer.SignBlindMessages(swapRequest.Outputs)
	if err != nil {
		return nil, true, fmt.Errorf("m.Signer.SignBlindMessages(outputs). %w", err)
	}

	m.transitionMu.Lock()
	defer m.transitionMu.Unlock()
	afterSigningTx, err := m.MintDB.GetTx(ctx)
	if err != nil {
		return nil, true, fmt.Errorf("m.MintDB.GetTx(ctx). %w", err)
	}

	defer func() {
		rollbackErr := m.MintDB.Rollback(ctx, afterSigningTx)
		if rollbackErr != nil {
			if !errors.Is(rollbackErr, pgx.ErrTxClosed) {
				slog.Warn("could not swap state", slog.Any("error", rollbackErr))
			}
			return
		}

		shouldRemovePendingProofs = true
	}()
	err = m.MintDB.SetProofsState(afterSigningTx, inputs, cashu.PROOF_SPENT)
	if err != nil {
		return nil, false, fmt.Errorf("m.MintDB.SetProofsState(afterSigningTx, inputs, cashu.PROOF_SPENT). %w", err)
	}
	err = m.MintDB.SaveRestoreSigs(afterSigningTx, recoverySigsDb)
	if err != nil {
		return nil, false, fmt.Errorf("m.MintDB.SaveRestoreSigs(afterSigningTx, recoverySigsDb). %w", err)
	}
	err = m.MintDB.Commit(ctx, afterSigningTx)
	if err != nil {
		// Otherwise the outcome is unknown unless the deferred rollback succeeds.
		return nil, errors.Is(err, pgx.ErrTxCommitRollback), fmt.Errorf("m.MintDB.Commit(ctx, afterSigningTx). %w", err)
	}
	inputs.SetProofsState(cashu.PROOF_SPENT)
	if m.Observer != nil {
		m.Observer.SendProofsEvent(inputs)
	}
	return blindedSignatures, false, nil
}

func (m *Mint) removePendingSwapProofs(ctx context.Context, proofs cashu.Proofs, outputs ...cashu.BlindedMessage) error {
	m.transitionMu.Lock()
	defer m.transitionMu.Unlock()
	tx, err := m.MintDB.GetTx(ctx)
	if err != nil {
		return fmt.Errorf("m.MintDB.GetTx(cleanupCtx). %w", err)
	}
	defer func() {
		rollbackErr := m.MintDB.Rollback(ctx, tx)
		if rollbackErr != nil {
			if !errors.Is(rollbackErr, pgx.ErrTxClosed) {
				slog.Warn("rollback error", slog.Any("error", rollbackErr))
			}
		}
	}()

	err = m.MintDB.DeleteProofs(tx, proofs)
	if err != nil {
		return fmt.Errorf("m.MintDB.DeleteProofs(tx, proofs). %w", err)
	}

	if len(outputs) > 0 {
		if err := m.MintDB.ReleaseBlindMessages(tx, outputs); err != nil {
			return fmt.Errorf("release swap outputs: %w", err)
		}
	}

	err = m.MintDB.Commit(ctx, tx)
	if err != nil {
		return fmt.Errorf("m.MintDB.Commit(cleanupCtx, tx). %w", err)
	}
	proofs.SetProofsState(cashu.PROOF_UNSPENT)
	if m.Observer != nil {
		m.Observer.SendProofsEvent(proofs)
	}

	return nil
}

func (m *Mint) validateSwapProofsAndSpendConditions(request cashu.PostSwapRequest) error {
	// validate if the proofs are correctly signed
	err := m.VerifyProofsBDHKE(request.Inputs)
	if err != nil {
		return fmt.Errorf("m.VerifyProofsBDHKE(proofs). %w", err)
	}

	// Verify spending conditions - EXCLUSIVE paths following CDK pattern
	hasSigAll, err := cashu.ProofsHaveSigAll(request.Inputs)
	if err != nil {
		return fmt.Errorf("cashu.ProofsHaveSigAll(inputs). %w", err)
	}

	if hasSigAll {
		// SIG_ALL path: verify all conditions match and signature is valid against combined message
		err = request.ValidateSigflag()
		if err != nil {
			return fmt.Errorf("request.ValidateSigflag(). %w", err)
		}
	} else {
		// Individual verification path: verify each proof's P2PK/HTLC spend conditions
		err = cashu.VerifyProofsSpendConditions(request.Inputs)
		if err != nil {
			return fmt.Errorf("cashu.VerifyProofsSpendConditions(request.Inputs). %w", err)
		}
	}
	return nil
}

func (m *Mint) validateSwapBalanceAndUnits(request cashu.PostSwapRequest) error {
	if len(request.Inputs) == 0 || len(request.Outputs) == 0 {
		return fmt.Errorf("inputs or outputs are empty")
	}
	proofsAmount, err := request.Inputs.Amount()
	if err != nil {
		return errors.Join(cashu.ErrUnbalanced, err)
	}
	blindMessageAmount, err := request.Outputs.Amount()
	if err != nil {
		return errors.Join(cashu.ErrUnbalanced, err)
	}

	keysets, err := m.Signer.GetKeysets()
	if err != nil {
		return err
	}

	// check for needed amount of fees
	fee, err := cashu.Fees(request.Inputs, keysets.Keysets)
	if err != nil {
		if errors.Is(err, cashu.ErrAmountOverflow) {
			return errors.Join(cashu.ErrUnbalanced, err)
		}
		return fmt.Errorf("cashu.Fees(request.Inputs, keysets.Keysets). %w", err)
	}

	if blindMessageAmount > math.MaxUint64-fee {
		return errors.Join(cashu.ErrUnbalanced, cashu.ErrAmountOverflow)
	}
	if proofsAmount != blindMessageAmount+fee {
		return fmt.Errorf("proofs amount != outputs amount + fee. %w", cashu.ErrUnbalanced)
	}

	// get unit from proofs
	proofUnit, err := checkProofsAreSameUnit(request.Inputs, keysets.Keysets)
	if err != nil {
		return fmt.Errorf("m.CheckProofsAreSameUnit(proofs, keysets.Keysets). %w", err)
	}

	// check if outputs are
	outputUnit, err := verifyOutputs(request.Outputs, keysets.Keysets)
	if err != nil {
		return fmt.Errorf("m.VerifyOutputs(outputs). %w", err)
	}

	if proofUnit != outputUnit {
		return fmt.Errorf("proofUnit != messageUnit. %w", cashu.ErrDifferentInputOutputUnit)
	}

	return nil
}

// returns the proofs with the Y's and seen at.
func (m *Mint) validateProofsUnspent(tx pgx.Tx, proofs cashu.Proofs) (cashu.Proofs, error) {
	// gets the list of Y's. You need to calculate
	YsList, err := utils.GetAndCalculateProofsValues(&proofs)
	if err != nil {
		return nil, fmt.Errorf("utils.GetAndCalculateProofsValues(&proofs). %w", err)
	}

	// check if we know any of the proofs
	knownProofs, err := m.MintDB.GetProofsFromSecretCurve(tx, YsList)
	if err != nil {
		return nil, fmt.Errorf("m.MintDB.GetProofsFromSecretCurve(tx, SecretsList). %w", err)
	}

	var blocked error
	for _, p := range knownProofs {
		if p.State == cashu.PROOF_PENDING {
			return nil, cashu.ErrProofPending
		}
		if p.State != cashu.PROOF_UNSPENT {
			blocked = cashu.ErrProofSpent
		}
	}
	if blocked != nil {
		return nil, blocked
	}

	return proofs, nil
}
func (m *Mint) ValidateOutputsNotSpent(tx pgx.Tx, blindedMessages cashu.BlindedMessages) error {
	outputsMap := make(map[string]bool)
	blindingFactors := []cashu.WrappedPublicKey{}

	// Check if there is a repeated output, if not add it to the blindingFactors
	for _, output := range blindedMessages {
		outputKey := output.B_.String()
		exists := outputsMap[outputKey]
		if exists {
			return cashu.ErrRepeatedOutput
		}
		outputsMap[outputKey] = true

		blindingFactors = append(blindingFactors, output.B_)
	}

	blindRecoverySigs, err := m.MintDB.GetRestoreSigsFromBlindedMessages(tx, blindingFactors)
	if err != nil {
		return fmt.Errorf("m.GetRestorySigsFromBlindFactor(blindingFactors). %w", err)
	}

	if len(blindRecoverySigs) != 0 {
		return fmt.Errorf("blind message already has been signed: %w", cashu.ErrBlindMessageAlreadySigned)
	}

	return nil
}
