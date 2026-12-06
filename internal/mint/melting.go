package mint

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/lescuer97/nutmix/api/cashu"
	"github.com/lescuer97/nutmix/internal/lightning"
	"github.com/lescuer97/nutmix/internal/utils"
	"github.com/lightningnetwork/lnd/zpay32"
)

func (m *Mint) CreateMeltQuote(ctx context.Context, meltRequest cashu.PostMeltQuoteBolt11Request, method METHOD) (cashu.MeltRequestDB, error) {
	switch method {
	case Bolt11:
		response, err := m.createBolt11MeltQuote(ctx, meltRequest)
		if err != nil {
			return cashu.MeltRequestDB{}, fmt.Errorf("m.createBolt11MeltQuote(ctx, meltRequest). %w ", err)
		}
		return response, nil

	default:
		return cashu.MeltRequestDB{}, cashu.ErrPaymentMethodNotSupported
	}
}

func (m *Mint) createBolt11MeltQuote(ctx context.Context, meltRequest cashu.PostMeltQuoteBolt11Request) (cashu.MeltRequestDB, error) {
	requestData, err := m.validateBolt11MeltQuoteRequest(ctx, meltRequest)
	if err != nil {
		return cashu.MeltRequestDB{}, fmt.Errorf("m.validateBolt11MeltQuoteRequest. %w ", err)
	}

	dbRequest, err := m.createAndStoreBolt11MeltQuote(ctx, meltRequest, requestData)
	if err != nil {
		return cashu.MeltRequestDB{}, fmt.Errorf("m.createAndStoreBolt11MeltQuote. %w ", err)
	}
	return dbRequest, nil
}

func (m *Mint) createAndStoreBolt11MeltQuote(ctx context.Context, meltRequest cashu.PostMeltQuoteBolt11Request, requestData bolt11MeltReqData) (cashu.MeltRequestDB, error) {
	quoteUUID, err := newQuoteUUID()
	if err != nil {
		return cashu.MeltRequestDB{}, fmt.Errorf("newQuoteUUID(). %w", err)
	}
	quoteId := quoteUUID.String()

	expireTime := cashu.ExpiryTimeMinUnit(15)
	now := time.Now().Unix()
	queryFee := uint64(0)
	checkingId := quoteId
	amountToSend := requestData.Amount
	if !requestData.Internal {
		// MPP queries must use the exact millisatoshi partial amount and
		// report MPP to the backend, while a plain external melt keeps its
		// existing unit-based amount and false MPP flag.
		queryAmount := requestData.Amount
		if requestData.Mpp {
			queryAmount = cashu.NewAmount(cashu.Msat, requestData.AmountMsat)
		}
		feesResponse, err := m.LightningBackend.QueryFees(meltRequest.Request, requestData.invoice, requestData.Mpp, queryAmount)
		if err != nil {
			return cashu.MeltRequestDB{}, fmt.Errorf("m.LightningBackend.QueryFees. %w", err)
		}
		checkingId = feesResponse.CheckingId
		queryFee = feesResponse.Fees.Amount
		amountToSend = feesResponse.AmountToSend
		if requestData.Mpp {
			// The backend reports the MPP fee in millisatoshis. Convert it
			// to the quote unit for storage; the existing +1 reserve below
			// keeps the floored sub-satoshi remainder covered.
			if err := queryFeeToUnit(&queryFee, feesResponse.Fees.Unit, requestData.Unit); err != nil {
				return cashu.MeltRequestDB{}, fmt.Errorf("queryFeeToUnit. %w", err)
			}
			// Preserve the exact partial principal instead of trusting the
			// backend's rounded AmountToSend.
			amountToSend = requestData.Amount
		}
	}
	if queryFee == math.MaxUint64 {
		return cashu.MeltRequestDB{}, cashu.ErrAmountOverflow
	}
	dbRequest := cashu.MeltRequestDB{
		Amount:          amountToSend.Amount,
		AmountMsat:      requestData.AmountMsat,
		Quote:           quoteId,
		Request:         meltRequest.Request,
		Unit:            requestData.Unit.String(),
		Expiry:          expireTime,
		FeeReserve:      (queryFee + 1),
		State:           cashu.UNPAID,
		PaymentPreimage: "",
		SeenAt:          now,
		Mpp:             requestData.Mpp,
		CheckingId:      checkingId,
		FeePaid:         0,
		Melted:          false,
		Change:          nil,
	}

	m.transitionMu.Lock()
	defer m.transitionMu.Unlock()
	tx, err := m.MintDB.GetTx(ctx)
	if err != nil {
		return cashu.MeltRequestDB{}, fmt.Errorf("m.MintDB.GetTx. %w", err)
	}
	defer func() {
		rollbackErr := m.MintDB.Rollback(ctx, tx)
		if rollbackErr != nil {
			if !errors.Is(rollbackErr, pgx.ErrTxClosed) {
				slog.Warn("rollback error", slog.Any("error", rollbackErr))
			}
		}
	}()

	err = m.MintDB.SaveMeltRequest(tx, dbRequest)

	if err != nil {
		return cashu.MeltRequestDB{}, fmt.Errorf("m.MintDB.SaveMeltRequest(tx, dbRequest). %w", err)
	}

	err = m.MintDB.Commit(ctx, tx)
	if err != nil {
		return cashu.MeltRequestDB{}, fmt.Errorf("m.MintDB.Commit(ctx, tx). %w", err)
	}
	return dbRequest, nil
}

type bolt11MeltReqData struct {
	invoice    *zpay32.Invoice
	Amount     cashu.Amount
	Unit       cashu.Unit
	AmountMsat uint64
	Internal   bool
	Mpp        bool
}

// queryFeeToUnit converts a lightning fee from the unit the backend reported it
// in into the quote unit so it can be stored and reserved. It relies on the
// existing Amount.To conversion (which floors millisatoshis to satoshis); the
// melt quote's +1 fee reserve covers the floored remainder.
func queryFeeToUnit(fee *uint64, from, to cashu.Unit) error {
	a := cashu.NewAmount(from, *fee)
	if err := a.To(to); err != nil {
		return err
	}
	*fee = a.Amount
	return nil
}

// millisatoshisToUnit converts a millisatoshi amount into the quote unit. For
// satoshi quotes a sub-satoshi remainder is rounded up so the principal is never
// understated, while the exact millisatoshi value is preserved separately in
// MeltRequestDB.AmountMsat. Other units use the regular Amount conversion.
func millisatoshisToUnit(amount uint64, unit cashu.Unit) (cashu.Amount, error) {
	if unit == cashu.Sat {
		sats := amount / 1000
		if amount%1000 != 0 {
			sats++
		}
		return cashu.NewAmount(cashu.Sat, sats), nil
	}
	a := cashu.NewAmount(cashu.Msat, amount)
	if err := a.To(unit); err != nil {
		return cashu.Amount{}, err
	}
	return a, nil
}

func (m *Mint) validateBolt11MeltQuoteRequest(ctx context.Context, meltRequest cashu.PostMeltQuoteBolt11Request) (bolt11MeltReqData, error) {
	unit, err := cashu.UnitFromString(meltRequest.Unit)
	if err != nil {
		return bolt11MeltReqData{}, errors.Join(err, cashu.ErrUnitNotSupported)
	}
	supported := m.LightningBackend.VerifyUnitSupport(unit)
	if !supported {
		return bolt11MeltReqData{}, errors.Join(err, cashu.ErrUnitNotSupported)
	}
	invoice, err := zpay32.Decode(meltRequest.Request, m.LightningBackend.GetNetwork())
	if err != nil {
		return bolt11MeltReqData{}, fmt.Errorf(" zpay32.Decode. %w ", err)
	}

	if invoice.MilliSat == nil || uint64(*invoice.MilliSat) == 0 {
		return bolt11MeltReqData{}, cashu.ErrAmountlessInvoiceNotSupported
	}

	invoiceAmountMilisats := uint64(*invoice.MilliSat)

	// NUT-15 options.mpp.amount is always millisatoshis, independent of the
	// quote unit. A present options.mpp object with a missing or zero amount is
	// invalid, and a partial amount can never exceed the invoice total.
	mppMsat, suppliedMpp := meltRequest.MppAmountMsat()
	if suppliedMpp && (mppMsat == 0 || mppMsat > invoiceAmountMilisats) {
		return bolt11MeltReqData{}, fmt.Errorf("invalid mpp amount")
	}

	// Keep the existing non-MPP principal conversion (floored for sat) and
	// only round a partial MPP principal up. The exact millisatoshi value is
	// carried separately for the lightning backend and persistence.
	cashuAmount := cashu.NewAmount(cashu.Msat, invoiceAmountMilisats)
	err = cashuAmount.To(unit)
	if err != nil {
		return bolt11MeltReqData{}, fmt.Errorf("cashuAmount.To. %w ", err)
	}

	isMpp := false
	requestedMsat := invoiceAmountMilisats
	amountMsat := uint64(0)
	if suppliedMpp {
		isMpp = true
		requestedMsat = mppMsat
		amountMsat = mppMsat
		cashuAmount, err = millisatoshisToUnit(mppMsat, unit)
		if err != nil {
			return bolt11MeltReqData{}, fmt.Errorf("millisatoshisToUnit. %w ", err)
		}
		if !m.LightningBackend.ActiveMPP() {
			// TODO: Add error code multi path payments being not allowed
			return bolt11MeltReqData{}, fmt.Errorf("mpp not supported")
		}
	}
	isInternal, err := m.IsInternalTransaction(ctx, meltRequest.Request)
	if err != nil {
		return bolt11MeltReqData{}, fmt.Errorf("m.IsInternalTransaction(ctx, meltRequest.Request). %w", err)
	}

	if isMpp && isInternal {
		return bolt11MeltReqData{}, fmt.Errorf("mpp is not allowed")
	}

	// The operator peg-out limit applies to the amount actually requested: the
	// partial MPP principal when present, otherwise the whole invoice. Compare
	// in satoshis, rounded up, and treat a negative configured limit as a
	// rejection instead of wrapping it into an enormous unsigned bound.
	if m.Config.PEG_OUT_LIMIT_SATS != nil {
		requestedSats, err := millisatoshisToUnit(requestedMsat, cashu.Sat)
		if err != nil {
			return bolt11MeltReqData{}, fmt.Errorf("millisatoshisToUnit. %w ", err)
		}
		limit := *m.Config.PEG_OUT_LIMIT_SATS
		if limit < 0 || requestedSats.Amount > uint64(limit) {
			return bolt11MeltReqData{}, cashu.ErrAmountOutsideLimit
		}
	}

	return bolt11MeltReqData{Internal: isInternal, Mpp: isMpp, Amount: cashuAmount, AmountMsat: amountMsat, Unit: unit, invoice: invoice}, nil
}

// The caller owns transitionMu and the transaction, including publication after
// commit. Do not acquire transitionMu recursively in transaction helpers.
func (m *Mint) settleIfInternalMelt(tx pgx.Tx, meltQuote cashu.MeltRequestDB) (cashu.MeltRequestDB, error) {
	mintRequest, err := m.MintDB.GetMintRequestByRequest(tx, meltQuote.Request)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return meltQuote, nil
		}
		return cashu.MeltRequestDB{}, fmt.Errorf("m.MintDB.GetMintRequestById() %w", err)
	}

	if mintRequest.Request != meltQuote.Request {
		return meltQuote, nil
	}

	if meltQuote.State == cashu.PAID {
		return meltQuote, cashu.ErrMeltAlreadyPaid
	}

	if meltQuote.Unit != mintRequest.Unit {
		return meltQuote, fmt.Errorf("unit for internal mint are not the same: %w", cashu.ErrUnitNotSupported)
	}

	if mintRequest.State != cashu.UNPAID {
		return meltQuote, fmt.Errorf("mint request has already been paid. mint state: %v", cashu.UNPAID)
	}

	meltQuote.FeePaid = 0
	meltQuote.State = cashu.PAID
	meltQuote.Melted = true

	mintRequest.State = cashu.PAID

	slog.Info(fmt.Sprintf("Settling bolt11 payment internally: %v. mintRequest: %v, %v, %v", meltQuote.Quote, mintRequest.Quote, meltQuote.Amount, meltQuote.Unit))
	err = m.MintDB.ChangeMintRequestState(tx, mintRequest.Quote, mintRequest.State, mintRequest.Minted)
	if err != nil {
		return meltQuote, fmt.Errorf("m.MintDB.ChangeMintRequestState(tx, mintRequest.Quote, mintRequest.State, mintRequest.Minted) %w", err)
	}
	err = m.MintDB.ChangeMeltRequestState(tx, meltQuote.Quote, meltQuote.State, meltQuote.Melted, meltQuote.FeePaid)
	if err != nil {
		return meltQuote, fmt.Errorf("m.MintDB.ChangeMeltRequestState(tx, meltQuote.Quote, meltQuote.State, meltQuote.Melted, meltQuote.FeePaid) %w", err)
	}

	return meltQuote, nil
}

func (m *Mint) RefreshMeltQuoteState(ctx context.Context, quoteId string) (cashu.MeltRequestDB, error) {
	op := m.beginMeltOperation(quoteId)
	defer m.endMeltOperation(op)
	return m.refreshMeltQuoteStateForOperation(ctx, quoteId, op)
}

func (m *Mint) readMeltRefreshState(ctx context.Context, quoteId string, op *meltOperation) (cashu.MeltRequestDB, cashu.Proofs, []cashu.MeltChange, error) {
	m.transitionMu.Lock()
	defer m.transitionMu.Unlock()
	op.captureLocked()
	initialTx, err := m.MintDB.GetTx(ctx)
	if err != nil {
		return cashu.MeltRequestDB{}, nil, nil, fmt.Errorf("m.MintDB.GetTx(ctx). %w", err)
	}

	defer func() {
		rollbackErr := m.MintDB.Rollback(ctx, initialTx)
		if rollbackErr != nil {
			if !errors.Is(rollbackErr, pgx.ErrTxClosed) {
				slog.Warn("rollback error", slog.Any("error", rollbackErr))
			}
		}
	}()
	quote, err := m.MintDB.GetMeltRequestById(initialTx, quoteId)

	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "55P03" {
			// lock not available -> treat as pending
			return quote, nil, nil, cashu.ErrQuoteIsPending
		}
		return quote, nil, nil, fmt.Errorf("m.MintDB.GetMeltRequestById(quoteId): %w", err)
	}
	pending_proofs, err := m.MintDB.GetProofsFromQuote(initialTx, quote.Quote)
	if err != nil {
		return quote, nil, nil, fmt.Errorf("m.MintDB.GetProofsFromQuote(quote.Quote). %w", err)
	}
	var change []cashu.MeltChange
	if quote.State == cashu.PENDING {
		change, err = m.MintDB.GetMeltChangeByQuote(initialTx, quote.Quote)
		if err != nil {
			return quote, nil, nil, err
		}
	}
	err = m.MintDB.Commit(ctx, initialTx)
	if err != nil {
		return quote, nil, nil, fmt.Errorf("m.MintDB.Commit(context.Background(), tx). %w", err)
	}
	return quote, pending_proofs, change, nil
}

func (m *Mint) refreshMeltQuoteStateForOperation(ctx context.Context, quoteId string, op *meltOperation) (cashu.MeltRequestDB, error) {
	quote, pending_proofs, changeMessages, err := m.readMeltRefreshState(ctx, quoteId, op)
	if err != nil {
		return quote, err
	}

	if quote.State == cashu.PENDING {
		err = m.VerifyUnitSupport(quote.Unit)
		if err != nil {
			return quote, fmt.Errorf("m.VerifyUnitSupport(quote.Unit). %w", err)
		}

		invoice, err := zpay32.Decode(quote.Request, m.LightningBackend.GetNetwork())

		if err != nil {
			return quote, fmt.Errorf("zpay32.Decode(quote.Request, m.LightningBackend.GetNetwork()). %w", err)
		}

		status, preimage, feeAmount, err := m.LightningBackend.CheckPayed(quote.Quote, invoice, quote.CheckingId)
		if err != nil {
			return quote, fmt.Errorf("m.LightningBackend.CheckPayed(quote.Quote). %w", err)
		}
		if status != lightning.SETTLED && status != lightning.FAILED {
			return quote, nil
		}
		initialQuote := quote
		var recoverySigs []cashu.RecoverSigDB
		if status == lightning.SETTLED {
			quote, recoverySigs, err = m.prepareMeltRefreshSettlement(quote, pending_proofs, changeMessages, preimage, feeAmount)
			if err != nil {
				return quote, err
			}
		}
		m.transitionMu.Lock()
		defer m.transitionMu.Unlock()
		resultTx, err := m.MintDB.GetTx(ctx)
		if err != nil {
			return quote, fmt.Errorf("m.MintDB.GetTx(ctx). %w", err)
		}
		defer func() { _ = m.MintDB.Rollback(ctx, resultTx) }()
		current, err := m.MintDB.GetMeltRequestById(resultTx, quoteId)
		if err != nil {
			return quote, fmt.Errorf("m.MintDB.GetMeltRequestById(resultTx, quoteId). %w", err)
		}
		if !op.currentLocked() || current.State != cashu.PENDING || !sameMeltReservationDetails(current, initialQuote) {
			if op.currentLocked() && current.State == cashu.PAID && sameMeltSettlement(current, quote) {
				current.Change = quote.Change
			}
			return current, nil
		}
		currentProofs, err := m.MintDB.GetProofsFromQuote(resultTx, quote.Quote)
		if err != nil {
			return quote, fmt.Errorf("m.MintDB.GetProofsFromQuote(resultTx, quote.Quote). %w", err)
		}
		if !sameProofYs(pending_proofs, currentProofs) {
			return current, nil
		}
		pending_proofs = currentProofs
		currentChange, err := m.MintDB.GetMeltChangeByQuote(resultTx, quoteId)
		if err != nil {
			return current, err
		}
		if !sameMeltChange(changeMessages, currentChange) {
			return current, nil
		}

		if status == lightning.SETTLED {
			settleTx := resultTx
			if err := m.finishMeltChange(settleTx, quote.Quote, recoverySigs); err != nil {
				return quote, err
			}

			err = m.MintDB.SetProofsState(settleTx, pending_proofs, cashu.PROOF_SPENT)
			if err != nil {
				return quote, fmt.Errorf("m.MintDB.SetProofsState(settleTx, pending_proofs, cashu.PROOF_SPENT) %w", err)
			}

			err = m.MintDB.ChangeMeltRequestState(settleTx, quote.Quote, quote.State, quote.Melted, quote.FeePaid)
			if err != nil {
				return quote, fmt.Errorf("m.MintDB.ChangeMeltRequestState(quote.Quote, quote.State, quote.Melted, quote.PaidFee) %w", err)
			}

			err = m.MintDB.AddPreimageMeltRequest(settleTx, quote.Quote, quote.PaymentPreimage)
			if err != nil {
				return quote, fmt.Errorf("m.MintDB.AddPreimageMeltRequest(tx, quote.Quote, quote.PaymentPreimage) %w", err)
			}
			err = m.MintDB.Commit(ctx, settleTx)
			if err != nil {
				return quote, fmt.Errorf("m.MintDB.Commit(ctx, settleTx). %w", err)
			}
			pending_proofs.SetProofsState(cashu.PROOF_SPENT)
			if m.Observer != nil {
				m.Observer.SendProofsEvent(pending_proofs)
				m.Observer.SendMeltEvent(quote)
			}
		}
		if status == lightning.FAILED {
			quote = current
			quote.State = cashu.UNPAID
			failedLnTx := resultTx

			err = m.MintDB.ChangeMeltRequestState(failedLnTx, quote.Quote, quote.State, quote.Melted, quote.FeePaid)
			if err != nil {
				return quote, fmt.Errorf("m.MintDB.ChangeMeltRequestState(failedLnTx, quote.Quote, quote.State, quote.Melted, quote.FeePaid) %w", err)
			}

			err = m.MintDB.DeleteChangeByQuote(failedLnTx, quote.Quote)
			if err != nil {
				return quote, fmt.Errorf("m.MintDB.DeleteChangeByQuote(failedLnTx, quote.Quote) %w", err)
			}
			if len(pending_proofs) > 0 {
				err = m.MintDB.DeleteProofs(failedLnTx, pending_proofs)
				if err != nil {
					return quote, fmt.Errorf("m.MintDB.DeleteProofs(failedLnTx, pending_proofs). %w", err)
				}
			}

			err = m.MintDB.Commit(ctx, failedLnTx)
			if err != nil {
				return quote, fmt.Errorf("m.MintDB.Commit(ctx, failedLnTx). %w", err)
			}
			pending_proofs.SetProofsState(cashu.PROOF_UNSPENT)
			if m.Observer != nil {
				m.Observer.SendProofsEvent(pending_proofs)
				m.Observer.SendMeltEvent(quote)
			}
		}
	}

	return quote, nil
}

func (m *Mint) ReconcilePendingMeltQuotes() error {
	quotes, err := m.MintDB.GetMeltQuotesByState(cashu.PENDING)
	if err != nil {
		return fmt.Errorf("m.MintDB.GetMeltQuotesByState(cashu.PENDING). %w", err)
	}

	for _, quote := range quotes {
		slog.Info("Attempting to solve pending quote for", slog.Any("quote", quote))
		quote, err := m.RefreshMeltQuoteState(context.Background(), quote.Quote)
		if err != nil {
			if errors.Is(err, lightning.ErrLNBackendEndOfLife) {
				slog.Error("pending melt quotes cannot be reconciled until the end-of-life lightning backend is replaced", slog.String("quote", quote.Quote), slog.Any("error", err))
				return nil
			}
			return fmt.Errorf("m.RefreshMeltQuoteState(ctx, quote.Quote). %w", err)
		}

		slog.Info("Melt quote state", slog.String("quote", quote.Quote), slog.String("state", string(quote.State)))
	}

	return nil
}

type bolt11MeltData struct {
	Fee          cashu.Amount
	AmountProofs cashu.Amount
	Unit         cashu.Unit
}

func (m *Mint) validateBolt11MeltInputs(meltRequest cashu.PostMeltBolt11Request, quote cashu.MeltRequestDB) (bolt11MeltData, error) {
	if quote.State == cashu.PENDING {
		slog.Warn("Quote is pending")
		return bolt11MeltData{}, cashu.ErrQuoteIsPending
	}

	if quote.Melted {
		slog.Info("Quote already melted", slog.String(utils.LogExtraInfo, quote.Quote))
		return bolt11MeltData{}, cashu.ErrMeltAlreadyPaid
	}
	if quote.Expiry > 0 && time.Now().Unix() >= quote.Expiry {
		return bolt11MeltData{}, cashu.ErrQuoteExpired
	}
	if len(meltRequest.Inputs) == 0 {
		return bolt11MeltData{}, fmt.Errorf("inputs or outputs are empty")
	}

	proofsAmount, err := meltRequest.Inputs.Amount()
	if err != nil {
		return bolt11MeltData{}, errors.Join(cashu.ErrNotEnoughtProofs, err)
	}

	keysets, err := m.Signer.GetKeysets()
	if err != nil {
		return bolt11MeltData{}, err
	}

	// check for needed amount of fees
	fee, err := cashu.Fees(meltRequest.Inputs, keysets.Keysets)
	if err != nil {
		if errors.Is(err, cashu.ErrAmountOverflow) {
			return bolt11MeltData{}, errors.Join(cashu.ErrNotEnoughtProofs, err)
		}
		return bolt11MeltData{}, fmt.Errorf("cashu.Fees(request.Inputs, keysets.Keysets). %w", err)
	}

	if quote.Amount > math.MaxUint64-quote.FeeReserve || quote.Amount+quote.FeeReserve > math.MaxUint64-fee {
		return bolt11MeltData{}, errors.Join(cashu.ErrNotEnoughtProofs, cashu.ErrAmountOverflow)
	}
	if proofsAmount < quote.Amount+quote.FeeReserve+fee {
		slog.Info(fmt.Sprintf("Not enought proofs to expend. Needs: %v", quote.Amount))
		return bolt11MeltData{}, fmt.Errorf("%w", cashu.ErrNotEnoughtProofs)
	}

	unit, err := cashu.UnitFromString(quote.Unit)
	if err != nil {
		return bolt11MeltData{}, fmt.Errorf("cashu.UnitFromString. %w", err)
	}

	// get unit from proofs
	proofUnit, err := checkProofsAreSameUnit(meltRequest.Inputs, keysets.Keysets)
	if err != nil {
		return bolt11MeltData{}, fmt.Errorf("m.CheckProofsAreSameUnit(proofs, keysets.Keysets). %w", err)
	}

	if len(meltRequest.Outputs) > 0 {
		// check if outputs are
		outputUnit, err := verifyOutputs(meltRequest.Outputs, keysets.Keysets)
		if err != nil {
			return bolt11MeltData{}, fmt.Errorf("m.VerifyOutputs(outputs). %w", err)
		}

		if proofUnit != outputUnit {
			return bolt11MeltData{}, fmt.Errorf("proofUnit != messageUnit. %w", cashu.ErrNotSameUnits)
		}
	}
	// validate if the proofs are correctly signed
	err = m.VerifyProofsBDHKE(meltRequest.Inputs)
	if err != nil {
		return bolt11MeltData{}, fmt.Errorf("m.VerifyProofsBDHKE(proofs). %w", err)
	}

	// Verify spending conditions - EXCLUSIVE paths following CDK pattern
	hasSigAll, err := cashu.ProofsHaveSigAll(meltRequest.Inputs)
	if err != nil {
		return bolt11MeltData{}, fmt.Errorf("cashu.ProofsHaveSigAll(inputs). %w", err)
	}

	if hasSigAll {
		// SIG_ALL path: verify all conditions match and signature is valid against combined message
		err = meltRequest.ValidateSigflag()
		if err != nil {
			return bolt11MeltData{}, fmt.Errorf("request.ValidateSigflag(). %w", err)
		}
	} else {
		// Individual verification path: verify each proof's P2PK/HTLC spend conditions
		err = cashu.VerifyProofsSpendConditions(meltRequest.Inputs)
		if err != nil {
			return bolt11MeltData{}, fmt.Errorf("cashu.VerifyProofsSpendConditions(request.Inputs). %w", err)
		}
	}
	if unit != proofUnit {
		return bolt11MeltData{}, fmt.Errorf("proofs unit are not the same as the quote. %w", cashu.ErrDifferentInputOutputUnit)
	}
	return bolt11MeltData{Fee: cashu.NewAmount(proofUnit, fee), Unit: unit, AmountProofs: cashu.NewAmount(proofUnit, proofsAmount)}, nil
}

func (m *Mint) reserveMeltInputsAndMarkPending(ctx context.Context, meltRequest cashu.PostMeltBolt11Request) (cashu.MeltRequestDB, error) {
	op := m.beginMeltOperation(meltRequest.Quote)
	defer m.endMeltOperation(op)
	return m.reserveMeltInputsForOperation(ctx, meltRequest, op, nil)
}

type internalMeltChange struct {
	quote      cashu.MeltRequestDB
	signatures []cashu.BlindSignature
	recovery   []cashu.RecoverSigDB
}

// Prepare change without holding transitionMu or a transaction across a remote signer call.
func (m *Mint) prepareInternalMeltChange(ctx context.Context, quote cashu.MeltRequestDB, outputs cashu.BlindedMessages, data bolt11MeltData) (*internalMeltChange, error) {
	if len(outputs) == 0 {
		return nil, nil
	}
	internal, err := m.IsInternalTransaction(ctx, quote.Request)
	if err != nil || !internal {
		return nil, err
	}
	// Validation already checked that the inputs cover the principal and input fee.
	overpaid := data.AmountProofs.Amount - quote.Amount - data.Fee.Amount
	sigs, recovery, err := m.GetChangeOutput(append(cashu.BlindedMessages(nil), outputs...), overpaid, quote.Unit)
	if err != nil {
		return nil, err
	}
	return &internalMeltChange{quote: quote, signatures: sigs, recovery: recovery}, nil
}

func (m *Mint) reserveMeltInputsForOperation(ctx context.Context, meltRequest cashu.PostMeltBolt11Request, op *meltOperation, change *internalMeltChange) (cashu.MeltRequestDB, error) {
	m.transitionMu.Lock()
	defer m.transitionMu.Unlock()
	// check if proofs are spent and if outputs are spent
	sizeCheckTx, err := m.MintDB.GetTx(ctx)
	if err != nil {
		return cashu.MeltRequestDB{}, fmt.Errorf("m.MintDB.GetTx(ctx). %w", err)
	}
	defer func() {
		rollbackErr := m.MintDB.Rollback(ctx, sizeCheckTx)
		if rollbackErr != nil && !errors.Is(rollbackErr, pgx.ErrTxClosed) {
			slog.Warn("rollback error", slog.Any("error", rollbackErr))
		}
	}()
	quote, err := m.MintDB.GetMeltRequestById(sizeCheckTx, meltRequest.Quote)
	if err != nil {
		return cashu.MeltRequestDB{}, fmt.Errorf("m.MintDB.GetMeltRequestById(preparationTx, meltRequest.Quote): %w", err)
	}
	if quote.State == cashu.PENDING {
		slog.Warn("Quote is pending")
		return cashu.MeltRequestDB{}, cashu.ErrQuoteIsPending
	}

	if quote.Melted {
		slog.Info("Quote already melted", slog.String(utils.LogExtraInfo, quote.Quote))
		return cashu.MeltRequestDB{}, cashu.ErrMeltAlreadyPaid
	}
	if quote.Expiry > 0 && time.Now().Unix() >= quote.Expiry {
		return cashu.MeltRequestDB{}, cashu.ErrQuoteExpired
	}

	proofs, err := m.validateProofsUnspent(sizeCheckTx, meltRequest.Inputs)
	if err != nil {
		return cashu.MeltRequestDB{}, fmt.Errorf("validate melt proofs: %w", err)
	}

	err = m.ValidateOutputsNotSpent(sizeCheckTx, meltRequest.Outputs)
	if err != nil {
		return cashu.MeltRequestDB{}, fmt.Errorf("m.ValidateOutputsNotSpent(sizeCheckTx, request.Outputs). %w", err)
	}

	proofs.SetPendingAndQuoteRef(quote.Quote)
	err = m.MintDB.SaveProof(ctx, sizeCheckTx, proofs)
	if err != nil {
		return cashu.MeltRequestDB{}, fmt.Errorf("m.MintDB.SaveProof(ctx, sizeCheckTx, proofs). %w", err)
	}

	quote.State = cashu.PENDING
	err = m.MintDB.ChangeMeltRequestState(sizeCheckTx, quote.Quote, quote.State, quote.Melted, quote.FeePaid)
	if err != nil {
		return cashu.MeltRequestDB{}, fmt.Errorf("m.MintDB.ChangeMeltRequestState(preparationTx, quote.Quote, quote.State, quote.Melted, quote.FeePaid) %w", err)
	}

	err = m.MintDB.SaveMeltChange(sizeCheckTx, meltRequest.Outputs, quote.Quote)
	if err != nil {
		return cashu.MeltRequestDB{}, fmt.Errorf("m.MintDB.SaveMeltChange(setUpTx, meltRequest.Outputs, quote.Quote) %w", err)
	}

	quote, err = m.settleIfInternalMelt(sizeCheckTx, quote)
	if err != nil {
		return cashu.MeltRequestDB{}, fmt.Errorf("m.settleIfInternalMelt(ctx, preparationTx, quote). %w", err)
	}

	if quote.State == cashu.PAID {
		var recovery []cashu.RecoverSigDB
		if len(meltRequest.Outputs) > 0 {
			if change == nil || !sameMeltReservationDetails(quote, change.quote) {
				return cashu.MeltRequestDB{}, errors.New("internal melt changed during change preparation")
			}
			quote.Change, recovery = change.signatures, change.recovery
		}
		if err := m.finishMeltChange(sizeCheckTx, quote.Quote, recovery); err != nil {
			return cashu.MeltRequestDB{}, err
		}
		if err := m.MintDB.SetProofsState(sizeCheckTx, proofs, cashu.PROOF_SPENT); err != nil {
			return cashu.MeltRequestDB{}, fmt.Errorf("spend internal melt proofs: %w", err)
		}
		proofs.SetProofsState(cashu.PROOF_SPENT)
	} else if change != nil {
		return cashu.MeltRequestDB{}, errors.New("internal melt no longer matches mint quote")
	}

	// An internal settlement pays the matching mint quote in the same
	// transaction. Snapshot the committed mint state before the commit so the
	// notification is not raced by a later write, and skip the read entirely
	// when nobody is listening.
	var internalMintQuote *cashu.MintRequestDB
	if quote.State == cashu.PAID && m.Observer != nil {
		mintRequest, getErr := m.MintDB.GetMintRequestByRequest(sizeCheckTx, quote.Request)
		if getErr != nil {
			return cashu.MeltRequestDB{}, fmt.Errorf("m.MintDB.GetMintRequestByRequest(sizeCheckTx, quote.Request): %w", getErr)
		}
		internalMintQuote = &mintRequest
	}

	err = m.MintDB.Commit(ctx, sizeCheckTx)
	if err != nil {
		if rollbackErr := m.MintDB.Rollback(ctx, sizeCheckTx); rollbackErr != nil {
			op.fenceLocked()
		}
		return cashu.MeltRequestDB{}, fmt.Errorf("m.MintDB.Commit(ctx, sizeCheckTx). %w", err)
	}
	op.reservedLocked()
	if m.Observer != nil {
		m.Observer.SendProofsEvent(proofs)
		m.Observer.SendMeltEvent(quote)
		if internalMintQuote != nil {
			m.Observer.SendMintEvent(*internalMintQuote)
		}
	}
	return quote, nil
}

func (m *Mint) attemptBolt11MeltPayment(ctx context.Context, meltRequest cashu.PostMeltBolt11Request, quote cashu.MeltRequestDB) (cashu.MeltRequestDB, cashu.Amount, error) { //nolint:unparam // Test entrypoint mirrors the operation-aware production helper.
	op := m.beginMeltOperation(meltRequest.Quote)
	defer m.endMeltOperation(op)
	return m.attemptMeltPaymentForOperation(ctx, meltRequest, quote, op)
}

func (m *Mint) attemptMeltPaymentForOperation(ctx context.Context, meltRequest cashu.PostMeltBolt11Request, quote cashu.MeltRequestDB, op *meltOperation) (cashu.MeltRequestDB, cashu.Amount, error) {
	// Commit all blind messages and proofs as pending before going over the network
	invoice, err := zpay32.Decode(quote.Request, m.LightningBackend.GetNetwork())
	if err != nil {
		slog.Info(fmt.Errorf("zpay32.Decode: %w", err).Error())
		return cashu.MeltRequestDB{}, cashu.Amount{}, fmt.Errorf("zpay32.Decode(quote.Request, m.LightningBackend.GetNetwork()) %w", err)
	}

	unit, err := cashu.UnitFromString(quote.Unit)
	if err != nil {
		return cashu.MeltRequestDB{}, cashu.Amount{}, fmt.Errorf("cashu.UnitFromString(quote.Unit). %w", err)
	}
	amount := cashu.NewAmount(unit, quote.Amount)
	// A new MPP quote stores the exact millisatoshi principal. Legacy MPP rows
	// (and every non-MPP row) have AmountMsat == 0, so fall back to the recorded
	// Amount in the quote unit to preserve its original meaning rather than
	// sending a zero or rounding the fraction away.
	if quote.Mpp && quote.AmountMsat > 0 {
		amount = cashu.NewAmount(cashu.Msat, quote.AmountMsat)
	}

	if quote.State != cashu.PAID {
		// Convert feeReserve to Amount for the lightning backend
		feeReserveAmount := cashu.NewAmount(unit, quote.FeeReserve)
		payment, err := m.LightningBackend.PayInvoice(quote, invoice, feeReserveAmount, quote.Mpp, amount)
		// Hardened error handling
		if err != nil || payment.PaymentState == lightning.FAILED || payment.PaymentState == lightning.UNKNOWN || payment.PaymentState == lightning.PENDING {
			slog.Warn("Possible payment failure", slog.String(utils.LogExtraInfo, fmt.Sprintf("error:  %+v. payment: %+v", err, payment)))
			var applied bool
			quote, applied, err = m.updateMeltCheckingID(ctx, quote, payment.CheckingId, meltRequest.Inputs, op)
			if err != nil {
				return cashu.MeltRequestDB{}, cashu.Amount{}, err
			}
			if !applied {
				return quote, cashu.NewAmount(unit, quote.FeePaid), nil
			}

			// if exception of lightning payment says fail do a payment status recheck.
			status, _, fee_paid, err := m.LightningBackend.CheckPayed(quote.Quote, invoice, quote.CheckingId)

			// if error on checking payement we will save as pending and returns status
			if err != nil {
				slog.Warn("Something happened while paying the invoice. Keeping proofs and quote as pending ")
				return cashu.MeltRequestDB{}, cashu.Amount{}, fmt.Errorf("m.LightningBackend.CheckPayed(quote.Quote) %w", err)
			}

			slog.Info("after check paid verification")
			// Convert fee Amount to quote's unit for storage
			convertErr := fee_paid.To(unit)
			if convertErr != nil {
				return cashu.MeltRequestDB{}, cashu.Amount{}, fmt.Errorf("fee_paid.To(quoteUnit). %w", convertErr)
			}
			m.transitionMu.Lock()
			defer m.transitionMu.Unlock()
			lnStatusTx, err := m.MintDB.GetTx(ctx)
			if err != nil {
				return cashu.MeltRequestDB{}, cashu.Amount{}, fmt.Errorf("mint.MintDB.GetTx(ctx): %w", err)
			}
			defer func() {
				rollbackErr := m.MintDB.Rollback(ctx, lnStatusTx)
				if rollbackErr != nil {
					if !errors.Is(rollbackErr, pgx.ErrTxClosed) {
						slog.Warn("rollback error", slog.Any("error", rollbackErr))
					}
				}
			}()
			current, err := m.MintDB.GetMeltRequestById(lnStatusTx, quote.Quote)
			if err != nil {
				return cashu.MeltRequestDB{}, cashu.Amount{}, fmt.Errorf("m.MintDB.GetMeltRequestById(lnStatusTx, quote.Quote): %w", err)
			}
			if !op.currentLocked() || current.State != cashu.PENDING || current.CheckingId != quote.CheckingId {
				return current, cashu.NewAmount(unit, current.FeePaid), nil
			}
			currentProofs, err := m.MintDB.GetProofsFromQuote(lnStatusTx, quote.Quote)
			if err != nil {
				return cashu.MeltRequestDB{}, cashu.Amount{}, fmt.Errorf("m.MintDB.GetProofsFromQuote(lnStatusTx, quote.Quote): %w", err)
			}
			if !sameProofYs(meltRequest.Inputs, currentProofs) {
				return current, cashu.NewAmount(unit, current.FeePaid), nil
			}
			quote = current
			quote.FeePaid = fee_paid.Amount

			switch status {
			// halt transaction and return a pending state
			case lightning.PENDING, lightning.SETTLED:
				quote.State = cashu.PENDING
				// change melt request state
				err = m.MintDB.ChangeMeltRequestState(lnStatusTx, quote.Quote, quote.State, quote.Melted, quote.FeePaid)
				if err != nil {
					return cashu.MeltRequestDB{}, cashu.Amount{}, fmt.Errorf("m.MintDB.ChangeMeltRequestState(lnStatusTx, quote.Quote, quote.State, quote.Melted, quote.FeePaid): %w", err)
				}

			// finish failure and release the proofs
			case lightning.FAILED, lightning.UNKNOWN:
				quote.State = cashu.UNPAID
				errDb := m.MintDB.ChangeMeltRequestState(lnStatusTx, quote.Quote, quote.State, quote.Melted, quote.FeePaid)
				if errDb != nil {
					return cashu.MeltRequestDB{}, cashu.Amount{}, fmt.Errorf("m.MintDB.ChangeMeltRequestState(lnStatusTx, quote.Quote, quote.State, quote.Melted, quote.FeePaid) %w", err)
				}
				errDb = m.MintDB.DeleteProofs(lnStatusTx, currentProofs)
				if errDb != nil {
					return cashu.MeltRequestDB{}, cashu.Amount{}, fmt.Errorf("m.MintDB.DeleteProofs(lnStatusTx, meltRequest.Inputs) %w", err)
				}
				errDb = m.MintDB.DeleteChangeByQuote(lnStatusTx, quote.Quote)
				if errDb != nil {
					return cashu.MeltRequestDB{}, cashu.Amount{}, fmt.Errorf("m.MintDB.DeleteChangeByQuote(lnStatusTx, quote.Quote) %w", errDb)
				}
			}
			err = m.MintDB.Commit(ctx, lnStatusTx)
			if err != nil {
				return cashu.MeltRequestDB{}, cashu.Amount{}, fmt.Errorf("m.MintDB.Commit(ctx, lnStatusTx). %w", err)
			}
			if m.Observer != nil {
				if quote.State == cashu.UNPAID {
					currentProofs.SetProofsState(cashu.PROOF_UNSPENT)
					m.Observer.SendProofsEvent(currentProofs)
				}
				m.Observer.SendMeltEvent(quote)
			}

			return quote, cashu.Amount{Amount: 0, Unit: unit}, nil
		}

		quote.PaymentPreimage = payment.Preimage
		// Convert fee Amount to quote's unit for storage
		convertErr := payment.PaidFee.To(unit)
		if convertErr != nil {
			return cashu.MeltRequestDB{}, cashu.Amount{}, fmt.Errorf("payment.PaidFee.To(quoteUnit). %w", convertErr)
		}
		quote.FeePaid = payment.PaidFee.Amount
		quote.State = cashu.PAID
		quote.Melted = true
		return quote, payment.PaidFee, nil
	}
	return quote, cashu.Amount{Amount: 0, Unit: unit}, nil
}

func (m *Mint) updateMeltCheckingID(ctx context.Context, quote cashu.MeltRequestDB, checkingID string, inputs cashu.Proofs, op *meltOperation) (cashu.MeltRequestDB, bool, error) {
	m.transitionMu.Lock()
	defer m.transitionMu.Unlock()
	tx, err := m.MintDB.GetTx(ctx)
	if err != nil {
		return quote, false, err
	}
	defer func() { _ = m.MintDB.Rollback(ctx, tx) }()
	current, err := m.MintDB.GetMeltRequestById(tx, quote.Quote)
	if err != nil {
		return quote, false, err
	}
	if !op.currentLocked() || current.State != cashu.PENDING || current.CheckingId != quote.CheckingId {
		return current, false, nil
	}
	proofs, err := m.MintDB.GetProofsFromQuote(tx, quote.Quote)
	if err != nil {
		return quote, false, err
	}
	if !sameProofYs(inputs, proofs) {
		return current, false, nil
	}
	current.CheckingId = checkingID
	if err := m.MintDB.ChangeCheckingId(tx, quote.Quote, checkingID); err != nil {
		return quote, false, err
	}
	if err := m.MintDB.Commit(ctx, tx); err != nil {
		return quote, false, err
	}
	return current, true, nil
}

func (m *Mint) finalizePaidBolt11Melt(ctx context.Context, meltData bolt11MeltData, meltRequest cashu.PostMeltBolt11Request, quote cashu.MeltRequestDB, paidLightningFeeSat cashu.Amount) (cashu.MeltRequestDB, cashu.PostMeltQuoteBolt11Response, cashu.Proofs, error) { //nolint:unparam // Test entrypoint mirrors the operation-aware production helper.
	op := m.beginMeltOperation(meltRequest.Quote)
	defer m.endMeltOperation(op)
	return m.finalizeMeltForOperation(ctx, meltData, meltRequest, quote, paidLightningFeeSat, op)
}

func (m *Mint) finishMeltChange(tx pgx.Tx, quote string, signed []cashu.RecoverSigDB) error {
	if len(signed) > 0 {
		if err := m.MintDB.SaveRestoreSigs(tx, signed); err != nil {
			return fmt.Errorf("save signed melt change: %w", err)
		}
	}
	if err := m.MintDB.FinishMeltChange(tx, quote); err != nil {
		return fmt.Errorf("finish melt change: %w", err)
	}
	return nil
}

func (m *Mint) finalizeMeltForOperation(ctx context.Context, meltData bolt11MeltData, meltRequest cashu.PostMeltBolt11Request, quote cashu.MeltRequestDB, paidLightningFeeSat cashu.Amount, op *meltOperation) (cashu.MeltRequestDB, cashu.PostMeltQuoteBolt11Response, cashu.Proofs, error) {
	err := paidLightningFeeSat.To(meltData.Unit)
	if err != nil {
		return cashu.MeltRequestDB{}, cashu.PostMeltQuoteBolt11Response{}, nil, fmt.Errorf("paidLightningFeeSat.To(meltData) %w", err)
	}
	err = meltData.Fee.To(meltData.Unit)
	if err != nil {
		return cashu.MeltRequestDB{}, cashu.PostMeltQuoteBolt11Response{}, nil, fmt.Errorf("meltData.Fee.To(meltData) %w", err)
	}

	if quote.Amount > math.MaxUint64-paidLightningFeeSat.Amount || quote.Amount+paidLightningFeeSat.Amount > math.MaxUint64-meltData.Fee.Amount {
		return cashu.MeltRequestDB{}, cashu.PostMeltQuoteBolt11Response{}, nil, cashu.ErrAmountOverflow
	}
	totalExpent := quote.Amount + paidLightningFeeSat.Amount + meltData.Fee.Amount

	var recoverySigs []cashu.RecoverSigDB
	var blindSigs []cashu.BlindSignature
	if meltData.AmountProofs.Amount > totalExpent && len(meltRequest.Outputs) > 0 {
		overpaidFees := meltData.AmountProofs.Amount - totalExpent
		change := utils.GetMessagesForChange(overpaidFees, meltRequest.Outputs)

		blindSignaturesDB, recoverySigsDb, err := m.Signer.SignBlindMessages(change)
		if err != nil {
			return cashu.MeltRequestDB{}, cashu.PostMeltQuoteBolt11Response{}, nil, fmt.Errorf("m.Signer.SignBlindMessages(change) %w", err)
		}
		recoverySigs = recoverySigsDb
		blindSigs = blindSignaturesDB
	}

	m.transitionMu.Lock()
	defer m.transitionMu.Unlock()
	paidLnxTx, err := m.MintDB.GetTx(ctx)
	if err != nil {
		return cashu.MeltRequestDB{}, cashu.PostMeltQuoteBolt11Response{}, nil, fmt.Errorf("mint.MintDB.GetTx(ctx): %w", err)
	}
	defer func() {
		rollbackErr := m.MintDB.Rollback(ctx, paidLnxTx)
		if rollbackErr != nil {
			if !errors.Is(rollbackErr, pgx.ErrTxClosed) {
				slog.Warn("rollback error", slog.Any("error", rollbackErr))
			}
		}
	}()
	current, err := m.MintDB.GetMeltRequestById(paidLnxTx, quote.Quote)
	if err != nil {
		return cashu.MeltRequestDB{}, cashu.PostMeltQuoteBolt11Response{}, nil, fmt.Errorf("m.MintDB.GetMeltRequestById(paidLnxTx, quote.Quote). %w", err)
	}
	proofs, err := m.MintDB.GetProofsFromQuote(paidLnxTx, quote.Quote)
	if err != nil {
		return cashu.MeltRequestDB{}, cashu.PostMeltQuoteBolt11Response{}, nil, fmt.Errorf("m.MintDB.GetProofsFromQuote(paidLnxTx, quote.Quote). %w", err)
	}
	// A concurrent reconciler may have completed settlement.
	completed := current.State == cashu.PAID
	for _, proof := range proofs {
		if proof.State != cashu.PROOF_SPENT {
			completed = false
		}
	}
	if !op.currentLocked() || completed || current.State != cashu.PENDING && current.State != cashu.PAID {
		if op.currentLocked() && completed && sameMeltSettlement(current, quote) {
			current.Change = blindSigs
		}
		return current, current.GetPostMeltQuoteResponse(), nil, nil
	}
	if current.CheckingId != quote.CheckingId {
		return current, current.GetPostMeltQuoteResponse(), nil, nil
	}
	if !sameProofYs(meltRequest.Inputs, proofs) {
		return current, current.GetPostMeltQuoteResponse(), nil, nil
	}
	meltRequest.Inputs = proofs
	response := quote.GetPostMeltQuoteResponse()
	if err := m.finishMeltChange(paidLnxTx, quote.Quote, recoverySigs); err != nil {
		return cashu.MeltRequestDB{}, cashu.PostMeltQuoteBolt11Response{}, nil, err
	}
	response.Change = blindSigs

	err = m.MintDB.ChangeMeltRequestState(paidLnxTx, quote.Quote, quote.State, quote.Melted, quote.FeePaid)
	if err != nil {
		return cashu.MeltRequestDB{}, cashu.PostMeltQuoteBolt11Response{}, nil, fmt.Errorf("m.MintDB.ChangeMeltRequestState(paidLnxTx, quote.Quote, quote.State, quote.Melted, quote.FeePaid) %w", err)
	}

	err = m.MintDB.AddPreimageMeltRequest(paidLnxTx, quote.Quote, quote.PaymentPreimage)
	if err != nil {
		return cashu.MeltRequestDB{}, cashu.PostMeltQuoteBolt11Response{}, nil, fmt.Errorf("m.MintDB.AddPreimageMeltRequest(paidLnxTx, quote.Quote, quote.PaymentPreimage) %w", err)
	}

	meltRequest.Inputs.SetProofsState(cashu.PROOF_SPENT)
	err = m.MintDB.SetProofsState(paidLnxTx, meltRequest.Inputs, cashu.PROOF_SPENT)
	if err != nil {
		slog.Error("Proofs", slog.Any("proofs", meltRequest.Inputs))
		return cashu.MeltRequestDB{}, cashu.PostMeltQuoteBolt11Response{}, nil, fmt.Errorf("m.MintDB.SetProofsState(tx, meltRequest.Inputs, cashu.PROOF_SPENT) %w", err)
	}

	err = m.MintDB.Commit(ctx, paidLnxTx)
	if err != nil {
		return cashu.MeltRequestDB{}, cashu.PostMeltQuoteBolt11Response{}, nil, fmt.Errorf("m.MintDB.Commit(ctx, paidLnxTx). %w", err)
	}
	quote.Change = response.Change
	if m.Observer != nil {
		m.Observer.SendProofsEvent(meltRequest.Inputs)
		m.Observer.SendMeltEvent(quote)
	}
	return quote, response, meltRequest.Inputs, nil
}

// Y membership is only a secondary consistency check. meltOperation identity,
// not this comparison, distinguishes retries reusing the exact same inputs.
func sameProofYs(left, right cashu.Proofs) bool {
	if len(left) != len(right) {
		return false
	}
	ys := make(map[string]bool, len(left))
	for _, proof := range left {
		ys[proof.Y.ToHex()] = true
	}
	for _, proof := range right {
		if !ys[proof.Y.ToHex()] {
			return false
		}
	}
	return true
}
func (m *Mint) bolt11Melt(ctx context.Context, meltRequest cashu.PostMeltBolt11Request) (cashu.MeltRequestDB, cashu.PostMeltQuoteBolt11Response, error) {
	op := m.beginMeltOperation(meltRequest.Quote)
	defer m.endMeltOperation(op)
	// Execution must not reconcile an existing pending payment on a retry.
	quote, _, _, err := m.readMeltRefreshState(ctx, meltRequest.Quote, op)
	if err != nil {
		return cashu.MeltRequestDB{}, cashu.PostMeltQuoteBolt11Response{}, fmt.Errorf("read melt quote: %w", err)
	}

	meltRequestData, err := m.validateBolt11MeltInputs(meltRequest, quote)
	if err != nil {
		return cashu.MeltRequestDB{}, cashu.PostMeltQuoteBolt11Response{}, fmt.Errorf("m.validateBolt11MeltInputs(meltRequest, quote): %w", err)
	}
	if lightning.IsBackendEndOfLife(m.LightningBackend) {
		return cashu.MeltRequestDB{}, cashu.PostMeltQuoteBolt11Response{}, lightning.ErrLNBackendEndOfLife
	}
	change, err := m.prepareInternalMeltChange(ctx, quote, meltRequest.Outputs, meltRequestData)
	if err != nil {
		return cashu.MeltRequestDB{}, cashu.PostMeltQuoteBolt11Response{}, fmt.Errorf("prepare internal melt change: %w", err)
	}
	quote, err = m.reserveMeltInputsForOperation(ctx, meltRequest, op, change)
	if err != nil {
		return cashu.MeltRequestDB{}, cashu.PostMeltQuoteBolt11Response{}, fmt.Errorf("m.reserveMeltInputsAndMarkPending(ctx, meltRequest): %w", err)
	}

	if quote.State == cashu.PAID {
		return quote, quote.GetPostMeltQuoteResponse(), nil
	}

	quote, lnFee, err := m.attemptMeltPaymentForOperation(ctx, meltRequest, quote, op)
	if err != nil {
		return cashu.MeltRequestDB{}, cashu.PostMeltQuoteBolt11Response{}, fmt.Errorf("m.attemptBolt11MeltPayment(ctx, meltRequest, quote): %w", err)
	}

	if quote.State == cashu.PAID {
		quote, response, _, err := m.finalizeMeltForOperation(ctx, meltRequestData, meltRequest, quote, lnFee, op)
		if err != nil {
			return cashu.MeltRequestDB{}, cashu.PostMeltQuoteBolt11Response{}, fmt.Errorf("m.finalizePaidBolt11Melt(ctx, meltRequestData, meltRequest, quote, lnFee): %w", err)
		}

		return quote, response, nil
	}

	return quote, quote.GetPostMeltQuoteResponse(), nil
}

func (m *Mint) ExecuteMelt(ctx context.Context, meltRequest cashu.PostMeltBolt11Request, method METHOD) (cashu.PostMeltQuoteBolt11Response, error) {
	switch method {
	case Bolt11:
		_, response, err := m.bolt11Melt(ctx, meltRequest)
		if err != nil {
			return cashu.PostMeltQuoteBolt11Response{}, fmt.Errorf("m.bolt11Melt. %w ", err)
		}
		return response, nil

	default:

		return cashu.PostMeltQuoteBolt11Response{}, cashu.ErrPaymentMethodNotSupported
	}
}
