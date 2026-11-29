package mint

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/lescuer97/nutmix/api/cashu"
	"github.com/lescuer97/nutmix/internal/lightning"
	"github.com/lightningnetwork/lnd/invoices"
	"github.com/lightningnetwork/lnd/zpay32"
)

func CheckMintRequest(mint *Mint, quote cashu.MintRequestDB, invoice *zpay32.Invoice) (cashu.MintRequestDB, error) {
	status, _, err := mint.LightningBackend.CheckReceived(quote, invoice)
	if err != nil {
		return quote, fmt.Errorf("mint.VerifyLightingPaymentHappened(pool). %w", err)
	}
	switch status {
	case lightning.SETTLED:
		quote.State = cashu.PAID
	// case lightning.PENDING:
	// 	quote.State = cashu.PENDING
	case lightning.FAILED:
		quote.State = cashu.UNPAID
	}
	return quote, nil
}

func CheckMeltRequest(ctx context.Context, mint *Mint, quoteId string) (cashu.PostMeltQuoteBolt11Response, error) {
	op := mint.beginMeltOperation(quoteId)
	defer mint.endMeltOperation(op)
	quote, err := mint.readLegacyMeltQuote(ctx, quoteId, op)
	if err != nil {
		return quote.GetPostMeltQuoteResponse(), err
	}
	if quote.State == cashu.PAID || quote.State == cashu.ISSUED {
		return quote.GetPostMeltQuoteResponse(), nil
	}

	invoice, err := zpay32.Decode(quote.Request, mint.LightningBackend.GetNetwork())
	if err != nil {
		return quote.GetPostMeltQuoteResponse(), fmt.Errorf("zpay32.Decode(quote.Request, mint.LightningBackend.GetNetwork()). %w", err)
	}

	status, preimage, feesAmount, err := mint.LightningBackend.CheckPayed(quote.Quote, invoice, quote.CheckingId)
	if err != nil {
		if errors.Is(err, invoices.ErrInvoiceNotFound) || strings.Contains(err.Error(), "NotFound") {
			return quote.GetPostMeltQuoteResponse(), nil
		}
		return quote.GetPostMeltQuoteResponse(), fmt.Errorf("mint.LightningBackend.CheckPayed(quote.Quote). %w", err)
	}
	mint.transitionMu.Lock()
	defer mint.transitionMu.Unlock()
	resultTx, err := mint.MintDB.GetTx(ctx)
	if err != nil {
		return quote.GetPostMeltQuoteResponse(), err
	}
	defer func() { _ = mint.MintDB.Rollback(ctx, resultTx) }()
	current, err := mint.MintDB.GetMeltRequestById(resultTx, quoteId)
	if err != nil {
		return quote.GetPostMeltQuoteResponse(), err
	}
	if !op.currentLocked() || current.State != quote.State || current.CheckingId != quote.CheckingId {
		return current.GetPostMeltQuoteResponse(), nil
	}
	quote = current

	switch status {
	case lightning.SETTLED:
		quote.PaymentPreimage = preimage
		quote.State = cashu.PAID
		// Convert fee Amount to quote's unit for storage
		quoteUnit, err := cashu.UnitFromString(quote.Unit)
		if err != nil {
			return quote.GetPostMeltQuoteResponse(), fmt.Errorf("cashu.UnitFromString(quote.Unit). %w", err)
		}
		convertErr := feesAmount.To(quoteUnit)
		if convertErr != nil {
			return quote.GetPostMeltQuoteResponse(), fmt.Errorf("feesAmount.To(quoteUnit). %w", convertErr)
		}
		quote.FeePaid = feesAmount.Amount

	case lightning.PENDING:
		quote.State = cashu.PENDING
	case lightning.FAILED:
		quote.State = cashu.UNPAID
	}

	err = mint.MintDB.AddPreimageMeltRequest(resultTx, quote.Quote, preimage)
	if err != nil {
		return quote.GetPostMeltQuoteResponse(), fmt.Errorf("database.AddPaymentPreimageToMeltRequest(pool, preimage, quote.Quote) %w", err)
	}

	err = mint.MintDB.Commit(ctx, resultTx)
	if err != nil {
		return quote.GetPostMeltQuoteResponse(), fmt.Errorf("mint.MintDB.Commit(ctx, tx). %w", err)
	}

	return quote.GetPostMeltQuoteResponse(), nil
}

func (mint *Mint) readLegacyMeltQuote(ctx context.Context, quoteId string, op *meltOperation) (cashu.MeltRequestDB, error) {
	mint.transitionMu.Lock()
	defer mint.transitionMu.Unlock()
	op.captureLocked()
	tx, err := mint.MintDB.GetTx(ctx)
	if err != nil {
		return cashu.MeltRequestDB{}, fmt.Errorf("m.MintDB.GetTx(ctx). %w", err)
	}

	defer func() {
		rollbackErr := mint.MintDB.Rollback(ctx, tx)
		if rollbackErr != nil && !errors.Is(rollbackErr, pgx.ErrTxClosed) {
			slog.Warn("rollback error", slog.Any("error", rollbackErr))
		}
	}()

	quote, err := mint.MintDB.GetMeltRequestById(tx, quoteId)
	if err != nil {
		return quote, fmt.Errorf("database.GetMintQuoteById(pool, quoteId). %w", err)
	}

	if quote.State == cashu.PAID || quote.State == cashu.ISSUED {
		return quote, nil
	}
	// Release the read transaction before contacting Lightning or taking the
	// transition mutex; all writers take the mutex before their transaction.
	if err := mint.MintDB.Commit(ctx, tx); err != nil {
		return quote, err
	}
	return quote, nil
}
