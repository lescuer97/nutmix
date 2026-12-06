package lightning

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"

	"github.com/lescuer97/nutmix/api/cashu"
	cln "github.com/lescuer97/nutmix/internal/lightning/proto"
	"github.com/lightningnetwork/lnd/zpay32"
	"google.golang.org/grpc/metadata"
)

func clnSettlement(hash [32]byte, preimage []byte, amount, sent *cln.Amount) (string, cashu.Amount, error) {
	if len(preimage) != sha256.Size || sha256.Sum256(preimage) != hash {
		return "", cashu.Amount{}, fmt.Errorf("CLN returned an invalid payment preimage")
	}
	if amount == nil || sent == nil || sent.Msat < amount.Msat {
		return "", cashu.Amount{}, fmt.Errorf("CLN returned invalid settlement amounts")
	}
	return hex.EncodeToString(preimage), cashu.NewAmount(cashu.Msat, sent.Msat-amount.Msat), nil
}

// UNKNOWN with no error means there is no matching attempt. This permits an
// initial send, but is not evidence of failure after a lost Xpay response.
func (l CLNGRPCWallet) lookupPayment(invoice *zpay32.Invoice, quote string) (PaymentStatus, string, cashu.Amount, error) {
	zero := cashu.NewAmount(cashu.Msat, 0)
	if invoice == nil || invoice.PaymentHash == nil {
		return UNKNOWN, "", zero, fmt.Errorf("missing CLN invoice payment hash")
	}
	ctx := metadata.AppendToOutgoingContext(context.Background(), "rune", l.macaroon)
	var req cln.ListpaysRequest
	req.PaymentHash = invoice.PaymentHash[:]
	res, err := cln.NewNodeClient(l.grpcClient).ListPays(ctx, &req)
	if err != nil {
		return UNKNOWN, "", zero, fmt.Errorf("CLN listpays: %w", err)
	}
	state := UNKNOWN
	for _, pay := range res.Pays {
		switch pay.GetStatus() {
		case cln.ListpaysPays_COMPLETE:
			preimage, fee, err := clnSettlement(*invoice.PaymentHash, pay.Preimage, pay.AmountMsat, pay.AmountSentMsat)
			if err != nil {
				return UNKNOWN, "", zero, err
			}
			return SETTLED, preimage, fee, nil
		case cln.ListpaysPays_PENDING:
			state = PENDING
		case cln.ListpaysPays_FAILED:
			// A failed attempt from a different quote does not prove ours failed.
			if state != PENDING && (pay.Label == nil || pay.GetLabel() == quote) {
				state = FAILED
			}
		default:
			return UNKNOWN, "", zero, fmt.Errorf("unexpected CLN payment status: %v", pay.Status)
		}
	}
	return state, "", zero, nil
}

func (l CLNGRPCWallet) CheckPayed(quote string, invoice *zpay32.Invoice, _ string) (PaymentStatus, string, cashu.Amount, error) {
	state, preimage, fee, err := l.lookupPayment(invoice, quote)
	if state == UNKNOWN {
		state = PENDING
	}
	return state, preimage, fee, err
}

func (l CLNGRPCWallet) PayInvoice(quote cashu.MeltRequestDB, invoice *zpay32.Invoice, feeReserve cashu.Amount, mpp bool, amount cashu.Amount) (PaymentResponse, error) {
	var payment PaymentResponse
	payment.PaymentRequest = quote.Request
	payment.CheckingId = quote.CheckingId
	payment.PaymentState = PENDING
	state, _, _, err := l.lookupPayment(invoice, quote.Quote)
	if err != nil {
		return payment, err
	}
	switch state {
	case SETTLED:
		return payment, ErrAlreadyPaid
	case PENDING:
		return payment, nil
	}
	if !l.VerifyUnitSupport(amount.Unit) || !l.VerifyUnitSupport(feeReserve.Unit) {
		return payment, fmt.Errorf("CLN payment amount or fee: %w", cashu.ErrUnitNotSupported)
	}
	maxFee, err := toCLNAmount(feeReserve)
	if err != nil {
		return payment, fmt.Errorf("convert CLN fee limit: %w", err)
	}
	var req cln.XpayRequest
	req.Invstring = quote.Request
	req.Maxfee = maxFee
	req.Label = &quote.Quote
	if mpp || invoice.MilliSat == nil {
		principal, err := toCLNAmount(amount)
		if err != nil {
			return payment, fmt.Errorf("convert CLN payment amount: %w", err)
		}
		if invoice.MilliSat == nil {
			req.AmountMsat = principal
		}
		if mpp {
			req.PartialMsat = principal
		}
	}
	ctx := metadata.AppendToOutgoingContext(context.Background(), "rune", l.macaroon)
	res, err := cln.NewNodeClient(l.grpcClient).Xpay(ctx, &req)
	if err != nil {
		return payment, fmt.Errorf("CLN xpay: %w", err)
	}
	preimage, fee, err := clnSettlement(*invoice.PaymentHash, res.PaymentPreimage, res.AmountMsat, res.AmountSentMsat)
	if err != nil {
		return payment, err
	}
	if err := fee.To(feeReserve.Unit); err != nil {
		return payment, fmt.Errorf("convert CLN paid fee: %w", err)
	}
	payment.PaymentState = SETTLED
	payment.Preimage = preimage
	payment.PaidFee = fee
	return payment, nil
}
