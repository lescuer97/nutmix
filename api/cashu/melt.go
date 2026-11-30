package cashu

import (
	"fmt"
	"strconv"
)

type ACTION_STATE string

const (
	UNPAID  ACTION_STATE = "UNPAID"
	PAID    ACTION_STATE = "PAID"
	PENDING ACTION_STATE = "PENDING"
	ISSUED  ACTION_STATE = "ISSUED"
)

type MeltRequestDB struct {
	PaymentPreimage string       `json:"payment_preimage"`
	Unit            string       `json:"unit"`
	Request         string       `json:"request"`
	State           ACTION_STATE `json:"state"`
	Quote           string       `json:"quote"`
	CheckingId      string       `json:"checking_id"`
	// Change carries signed change (NUT-08) only when a PENDING quote settles
	// during RefreshMeltQuoteState. Never persisted or serialized directly.
	Change []BlindSignature `json:"-" db:"-"`
	Expiry int64            `json:"expiry"`
	SeenAt int64            `json:"seen_at"`
	Amount uint64           `json:"amount"`
	// AmountMsat carries the exact NUT-15 partial amount in millisatoshis. It
	// is only set for MPP quotes; 0 is a sentinel meaning "legacy or non-MPP",
	// because a real MPP request always has an amount greater than zero. When
	// it is 0 the melt execution falls back to Amount in the quote's Unit so
	// previously recorded quotes keep their original principal meaning.
	AmountMsat uint64 `json:"amount_msat,omitempty" db:"amount_msat"`
	FeeReserve uint64 `json:"fee_reserve" db:"fee_reserve"`
	FeePaid    uint64 `json:"paid_fee" db:"fee_paid"`
	Melted     bool   `json:"melted"`
	Mpp        bool   `json:"mpp"`
}

func (meltRequest *MeltRequestDB) GetPostMeltQuoteResponse() PostMeltQuoteBolt11Response {
	change := meltRequest.Change
	if change == nil {
		change = []BlindSignature{}
	}
	return PostMeltQuoteBolt11Response{
		Quote:           meltRequest.Quote,
		Amount:          meltRequest.Amount,
		FeeReserve:      meltRequest.FeeReserve,
		Expiry:          meltRequest.Expiry,
		State:           meltRequest.State,
		PaymentPreimage: meltRequest.PaymentPreimage,
		Request:         meltRequest.Request,
		Unit:            meltRequest.Unit,
		Change:          change,
	}
}

type PostMeltQuoteBolt11Options struct {
	Mpp map[string]uint64 `json:"mpp"`
}

type PostMeltQuoteBolt11Request struct {
	Options PostMeltQuoteBolt11Options `json:"options"`
	Request string                     `json:"request"`
	Unit    string                     `json:"unit"`
}

// MppAmountMsat returns the NUT-15 partial amount in the unit the protocol
// defines for options.mpp.amount: millisatoshis, independent of the quote Unit.
// supplied reports whether the request carried an options.mpp object at all, so
// a missing amount can be rejected instead of being confused with "no partial
// payment". A present object with a missing or zero amount returns (0, true) and
// must be rejected by the caller.
func (p PostMeltQuoteBolt11Request) MppAmountMsat() (uint64, bool) {
	if p.Options.Mpp == nil {
		return 0, false
	}
	return p.Options.Mpp["amount"], true
}

type PostMeltQuoteBolt11Response struct {
	Quote           string           `json:"quote"`
	State           ACTION_STATE     `json:"state"`
	Unit            string           `json:"unit"`
	Request         string           `json:"request"`
	PaymentPreimage string           `json:"payment_preimage"`
	Change          []BlindSignature `json:"change"`
	Amount          uint64           `json:"amount"`
	FeeReserve      uint64           `json:"fee_reserve"`
	Expiry          int64            `json:"expiry"`
}

type PostMeltBolt11Request struct {
	Quote   string          `json:"quote"`
	Inputs  Proofs          `json:"inputs"`
	Outputs BlindedMessages `json:"outputs"`
}

func (p *PostMeltBolt11Request) ValidateSigflag() error {
	sigAllCheck, err := checkForSigAll(p.Inputs)
	if err != nil {
		return fmt.Errorf("checkForSigAll(p.Inputs). %w", err)
	}
	if sigAllCheck.sigFlag == SigAll {
		firstProof := p.Inputs[0]

		// check the conditions are met
		err = p.verifySigAllRepetition()
		if err != nil {
			return fmt.Errorf("p.verifyConditions(). %w", err)
		}

		// makes message
		msg := p.makeSigAllMsg()

		err = checkSigAllProofValid(msg, sigAllCheck, firstProof)
		if err != nil {
			return fmt.Errorf("checkSigAllProofValid(msg, sigAllCheck, firstProof). %w", err)
		}
	}
	return nil
}

func (p *PostMeltBolt11Request) verifySigAllRepetition() error {
	firstProof := p.Inputs[0]
	firstSpendCondition, err := firstProof.parseSpendCondition()
	if err != nil {
		return fmt.Errorf("firstProof.parseSpendCondition(). %w", err)
	}
	if !firstSpendCondition.Type.IsSpendConditioned() || !firstSpendCondition.HasSigAll() {
		return ErrInvalidSpendCondition
	}

	for _, proof := range p.Inputs {
		spendCondition, err := proof.parseSpendCondition()
		if err != nil {
			return fmt.Errorf("could not parseSpendCondition. This should not happen as we are inside sig all. %w", err)
		}
		if spendCondition.Type != firstSpendCondition.Type || !spendCondition.HasSigAll() {
			return ErrInvalidSpendCondition
		}

		if spendCondition.Data.Data != firstSpendCondition.Data.Data {
			return fmt.Errorf("not same data field %w", ErrInvalidSpendCondition)
		}

		if spendCondition.Data.Tags.originalTag != firstSpendCondition.Data.Tags.originalTag {
			return fmt.Errorf("not same tags %w", ErrInvalidSpendCondition)
		}
	}
	return nil
}

// makeSigAllMsg creates the message for SIG_ALL signature verification
// Format: secret_0 || C_0 || ... || secret_n || C_n || amount_0 || B_0 || ... || amount_m || B_m || quote_id
func (p *PostMeltBolt11Request) makeSigAllMsg() string {
	message := ""
	for _, proof := range p.Inputs {
		message = message + proof.Secret + proof.C.String()
	}
	for _, blindMessage := range p.Outputs {
		message = message + strconv.FormatUint(blindMessage.Amount, 10) + blindMessage.B_.String()
	}
	message = message + p.Quote
	return message
}
