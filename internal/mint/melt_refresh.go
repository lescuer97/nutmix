package mint

import (
	"fmt"
	"math"

	"github.com/lescuer97/nutmix/api/cashu"
)

// Preparation may contact a remote signer. The caller has already closed its
// read transaction and must revalidate the captured reservation before writing.
func (m *Mint) prepareMeltRefreshSettlement(quote cashu.MeltRequestDB, proofs cashu.Proofs, change []cashu.MeltChange, preimage string, fee cashu.Amount) (cashu.MeltRequestDB, []cashu.RecoverSigDB, error) {
	unit, err := cashu.UnitFromString(quote.Unit)
	if err != nil {
		return quote, nil, err
	}
	if err := fee.To(unit); err != nil {
		return quote, nil, err
	}
	quote.State, quote.Melted = cashu.PAID, true
	quote.PaymentPreimage, quote.FeePaid = preimage, fee.Amount
	keysets, err := m.Signer.GetKeysets()
	if err != nil {
		return quote, nil, err
	}
	inputFee, err := cashu.Fees(proofs, keysets.Keysets)
	if err != nil {
		return quote, nil, err
	}
	amount, err := proofs.Amount()
	if err != nil {
		return quote, nil, err
	}
	if quote.Amount > math.MaxUint64-quote.FeePaid || quote.Amount+quote.FeePaid > math.MaxUint64-inputFee {
		return quote, nil, cashu.ErrAmountOverflow
	}
	total := quote.Amount + quote.FeePaid + inputFee
	if len(change) == 0 || amount <= total {
		return quote, nil, nil
	}
	messages := make([]cashu.BlindedMessage, 0, len(change))
	for _, output := range change {
		messages = append(messages, cashu.BlindedMessage{Id: output.Id, B_: output.B_, Amount: 0, Witness: ""})
	}
	signatures, recovery, err := m.GetChangeOutput(messages, amount-total, quote.Unit)
	if err != nil {
		return quote, nil, fmt.Errorf("m.GetChangeOutput: %w", err)
	}
	quote.Change = signatures
	return quote, recovery, nil
}

// Change is transient. Every persisted field must still describe the same
// settlement before attaching signatures prepared from a prior read.
func sameMeltSettlement(left, right cashu.MeltRequestDB) bool {
	return sameMeltReservationDetails(left, right) && left.State == right.State &&
		left.PaymentPreimage == right.PaymentPreimage && left.Melted == right.Melted && left.FeePaid == right.FeePaid
}

func sameMeltReservationDetails(left, right cashu.MeltRequestDB) bool {
	return left.Quote == right.Quote && left.CheckingId == right.CheckingId &&
		left.Request == right.Request && left.Unit == right.Unit &&
		left.Amount == right.Amount && left.AmountMsat == right.AmountMsat &&
		left.FeeReserve == right.FeeReserve && left.Expiry == right.Expiry &&
		left.SeenAt == right.SeenAt && left.Mpp == right.Mpp
}

func sameMeltChange(left, right []cashu.MeltChange) bool {
	if len(left) != len(right) {
		return false
	}
	outputs := make(map[string]string, len(left))
	for _, output := range left {
		outputs[output.B_.ToHex()] = output.Id
	}
	for _, output := range right {
		if id, ok := outputs[output.B_.ToHex()]; !ok || id != output.Id {
			return false
		}
	}
	return true
}
