package mockdb

import (
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/lescuer97/nutmix/api/cashu"
)

type reservationState string

const (
	pending           reservationState = "PENDING"
	reservationSigned reservationState = "SIGNED"
	unused            reservationState = "UNUSED"
)

type blindReservation struct {
	state         reservationState
	output        cashu.BlindedMessage
	createdAt     int64
	unknownAmount bool
}

func outputRefs(outputs []cashu.BlindedMessage) []string {
	refs := make([]string, len(outputs))
	for i, out := range outputs {
		refs[i] = out.B_.ToHex()
	}
	return refs
}

func (m *MockDB) ReserveBlindMessages(tx pgx.Tx, outputs []cashu.BlindedMessage) error {
	m.outputsMu.Lock()
	defer m.outputsMu.Unlock()
	return m.reserveBlindMessages(outputs, outputRefs(outputs), false)
}

func (m *MockDB) reserveBlindMessages(outputs []cashu.BlindedMessage, refs []string, meltBlanks bool) error {
	seen := make(map[string]bool, len(outputs))
	// Recovery records can also be preloaded directly into the mock.
	for _, sig := range m.RecoverSigDB {
		seen[sig.B_.ToHex()] = true
	}
	for _, key := range refs {
		if r, ok := m.blindMessages[key]; (ok && r.state != unused) || seen[key] {
			return databaseError(fmt.Errorf("output %s already reserved: %w", key, cashu.ErrBlindMessageAlreadySigned))
		}
		seen[key] = true
	}
	if m.blindMessages == nil {
		m.blindMessages = make(map[string]blindReservation)
	}
	now := time.Now().Unix()
	for i, key := range refs {
		m.blindMessages[key] = blindReservation{output: outputs[i], unknownAmount: meltBlanks, createdAt: now, state: pending}
	}
	return nil
}

func (m *MockDB) releasePending(refs []string) {
	for _, key := range refs {
		if m.blindMessages[key].state == pending {
			delete(m.blindMessages, key)
		}
	}
}

func (m *MockDB) ReleaseBlindMessages(tx pgx.Tx, outputs []cashu.BlindedMessage) error {
	m.outputsMu.Lock()
	defer m.outputsMu.Unlock()
	m.releasePending(outputRefs(outputs))
	return nil
}

func validateRefs(saved map[string][]string, quote string, refs []string) error {
	if prev, ok := saved[quote]; ok && !slices.Equal(prev, refs) {
		return databaseError(fmt.Errorf("conflicting output references for %s", quote))
	}
	return nil
}

func (m *MockDB) SaveMintOutputRefs(tx pgx.Tx, quote string, outputs []cashu.BlindedMessage) error {
	m.outputsMu.Lock()
	defer m.outputsMu.Unlock()
	if _, err := m.GetMintRequestById(tx, quote); err != nil {
		return databaseError(err)
	}
	refs := outputRefs(outputs)
	if err := validateRefs(m.mintOutputRefs, quote, refs); err != nil {
		return err
	}
	if m.mintOutputRefs == nil {
		m.mintOutputRefs = make(map[string][]string)
	}
	m.mintOutputRefs[quote] = refs
	return nil
}

func (m *MockDB) SaveMeltChange(tx pgx.Tx, change []cashu.BlindedMessage, quote string) error {
	m.outputsMu.Lock()
	defer m.outputsMu.Unlock()
	if _, err := m.GetMeltRequestById(tx, quote); err != nil {
		return databaseError(err)
	}
	refs := outputRefs(change)
	if err := validateRefs(m.meltOutputRefs, quote, refs); err != nil {
		return err
	}
	if err := m.reserveBlindMessages(change, refs, true); err != nil {
		return err
	}
	if m.meltOutputRefs == nil {
		m.meltOutputRefs = make(map[string][]string)
	}
	m.meltOutputRefs[quote] = refs
	return nil
}

func (m *MockDB) GetMeltChangeByQuote(tx pgx.Tx, quote string) ([]cashu.MeltChange, error) {
	m.outputsMu.Lock()
	defer m.outputsMu.Unlock()
	var change []cashu.MeltChange
	for _, key := range m.meltOutputRefs[quote] {
		if r, ok := m.blindMessages[key]; ok {
			change = append(change, cashu.MeltChange{B_: r.output.B_, Id: r.output.Id, Quote: quote, CreatedAt: r.createdAt})
		}
	}
	return change, nil
}

func (m *MockDB) DeleteChangeByQuote(tx pgx.Tx, quote string) error {
	m.outputsMu.Lock()
	defer m.outputsMu.Unlock()
	m.releasePending(m.meltOutputRefs[quote])
	delete(m.meltOutputRefs, quote)
	return nil
}

func (m *MockDB) FinishMeltChange(tx pgx.Tx, quote string) error {
	m.outputsMu.Lock()
	defer m.outputsMu.Unlock()
	for _, key := range m.meltOutputRefs[quote] {
		if r := m.blindMessages[key]; r.state == pending {
			r.state = unused
			m.blindMessages[key] = r
		}
	}
	return nil
}
