package mockdb

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/jackc/pgx/v5"
	"github.com/lescuer97/nutmix/api/cashu"
	"github.com/lescuer97/nutmix/internal/database"
	"github.com/lescuer97/nutmix/internal/utils"
)

var ErrDB = errors.New("ERROR DATABASE")

var DATABASE_URL_ENV = "DATABASE_URL"

type MockDB struct {
	GetSeedsByUnitErr                error
	UpdateNostrNotificationConfigErr error
	GetConfigErr                     error
	meltOutputRefs                   map[string][]string
	NostrNotificationConfig          *utils.NostrNotificationConfig
	LastLightningSearch              *string
	blindMessages                    map[string]blindReservation
	mintOutputRefs                   map[string][]string
	NostrAuth                        []database.NostrLoginAuth
	MintRequest                      []cashu.MintRequestDB
	Stats                            []database.StatsSnapshot
	RecoverSigDB                     []cashu.RecoverSigDB
	Proofs                           []cashu.Proof
	LiquiditySwap                    []utils.LiquiditySwap
	MeltRequest                      []cashu.MeltRequestDB
	Seeds                            []cashu.Seed
	AuthUser                         []database.AuthUser
	Config                           utils.Config
	LastStatsSince                   int64
	LastMintSince                    int64
	LastMeltSince                    int64
	ReturnError                      int64
	LastSearchSince                  int64
	LastSearchLimit                  int
	proofsMu                         sync.Mutex
	outputsMu                        sync.Mutex
}

func databaseError(err error) error {
	return errors.Join(ErrDB, err)
}

func (m *MockDB) GetAllSeeds() ([]cashu.Seed, error) {
	return m.Seeds, nil
}
func (m *MockDB) GetTx(ctx context.Context) (pgx.Tx, error) {
	return &pgxpool.Tx{}, nil
}
func (m *MockDB) Commit(ctx context.Context, tx pgx.Tx) error {
	return nil
}
func (m *MockDB) Rollback(ctx context.Context, tx pgx.Tx) error {
	return nil
}

func (m *MockDB) GetSeedsByUnit(tx pgx.Tx, unit cashu.Unit) ([]cashu.Seed, error) {
	if m.GetSeedsByUnitErr != nil {
		return nil, m.GetSeedsByUnitErr
	}
	seeds := []cashu.Seed{}
	for i := 0; i < len(m.Seeds); i++ {
		if m.Seeds[i].Unit == unit.String() {
			seeds = append(seeds, m.Seeds[i])
		}
	}
	return seeds, nil
}

func (m *MockDB) SaveNewSeed(tx pgx.Tx, seed cashu.Seed) error {
	m.Seeds = append(m.Seeds, seed)
	return nil
}

func (m *MockDB) SaveNewSeeds(seeds []cashu.Seed) error {
	m.Seeds = append(m.Seeds, seeds...)
	return nil
}

func (m *MockDB) UpdateSeedsActiveStatus(tx pgx.Tx, seeds []cashu.Seed) error {
	for i := 0; i < len(m.Seeds); i++ {
		for j := 0; j < len(seeds); j++ {
			if m.Seeds[i].Id == seeds[j].Id {
				m.Seeds[i].Active = seeds[j].Active
				break
			}
		}
	}

	return nil
}

func (m *MockDB) SaveMintRequest(tx pgx.Tx, request cashu.MintRequestDB) error {
	m.MintRequest = append(m.MintRequest, request)
	return nil
}

func (m *MockDB) ChangeMintRequestState(tx pgx.Tx, quote string, state cashu.ACTION_STATE, minted bool) error {
	for i := 0; i < len(m.MintRequest); i++ {
		if m.MintRequest[i].Quote == quote {
			m.MintRequest[i].State = state
			m.MintRequest[i].Minted = minted
		}
	}
	return nil
}

func (m *MockDB) GetMintRequestById(tx pgx.Tx, id string) (cashu.MintRequestDB, error) {
	var mintRequests []cashu.MintRequestDB
	for i := 0; i < len(m.MintRequest); i++ {
		if m.MintRequest[i].Quote == id {
			mintRequests = append(mintRequests, m.MintRequest[i])
		}
	}
	if len(mintRequests) == 0 {
		return cashu.MintRequestDB{}, pgx.ErrNoRows
	}

	return mintRequests[0], nil
}
func (m *MockDB) GetMintRequestByRequest(tx pgx.Tx, request string) (cashu.MintRequestDB, error) {
	var mintRequests []cashu.MintRequestDB
	for i := 0; i < len(m.MintRequest); i++ {
		if m.MintRequest[i].Request == request {
			mintRequests = append(mintRequests, m.MintRequest[i])
		}
	}

	if len(mintRequests) == 0 {
		return cashu.MintRequestDB{}, pgx.ErrNoRows
	}

	return mintRequests[0], nil
}

func (m *MockDB) GetMeltRequestById(tx pgx.Tx, id string) (cashu.MeltRequestDB, error) {
	var meltRequests []cashu.MeltRequestDB
	for i := 0; i < len(m.MeltRequest); i++ {
		if m.MeltRequest[i].Quote == id {
			meltRequests = append(meltRequests, m.MeltRequest[i])
		}
	}
	if len(meltRequests) == 0 {
		return cashu.MeltRequestDB{}, pgx.ErrNoRows
	}

	return meltRequests[0], nil
}
func (m *MockDB) GetMeltQuotesByState(state cashu.ACTION_STATE) ([]cashu.MeltRequestDB, error) {
	var meltRequests []cashu.MeltRequestDB
	for i := 0; i < len(m.MeltRequest); i++ {
		if m.MeltRequest[i].State == state {
			meltRequests = append(meltRequests, m.MeltRequest[i])
		}
	}
	if len(meltRequests) == 0 {
		return meltRequests, pgx.ErrNoRows
	}

	return meltRequests, nil
}

func (m *MockDB) SaveMeltRequest(tx pgx.Tx, request cashu.MeltRequestDB) error {
	m.MeltRequest = append(m.MeltRequest, request)

	return nil
}

func (m *MockDB) AddPreimageMeltRequest(tx pgx.Tx, preimage string, quote string) error {
	for i := 0; i < len(m.MeltRequest); i++ {
		if m.MeltRequest[i].Quote == quote {
			m.MeltRequest[i].PaymentPreimage = preimage
		}
	}
	return nil
}
func (m *MockDB) ChangeMeltRequestState(tx pgx.Tx, quote string, state cashu.ACTION_STATE, melted bool, paid_fee uint64) error {
	for i := 0; i < len(m.MeltRequest); i++ {
		if m.MeltRequest[i].Quote == quote {
			m.MeltRequest[i].State = state
			m.MeltRequest[i].Melted = melted
			m.MeltRequest[i].FeePaid = paid_fee
		}
	}
	return nil
}
func (m *MockDB) ChangeCheckingId(tx pgx.Tx, quote string, checking_id string) error {
	for i := 0; i < len(m.MeltRequest); i++ {
		if m.MeltRequest[i].Quote == quote {
			m.MeltRequest[i].CheckingId = checking_id
		}
	}
	return nil
}

func (m *MockDB) GetProofsFromSecret(tx pgx.Tx, SecretList []string) (cashu.Proofs, error) {
	m.proofsMu.Lock()
	defer m.proofsMu.Unlock()
	var proofs cashu.Proofs
	for i := 0; i < len(SecretList); i++ {
		secret := SecretList[i]

		for j := 0; j < len(m.Proofs); j++ {
			if secret == m.Proofs[j].Secret {
				proofs = append(proofs, m.Proofs[j])
			}
		}
	}

	return proofs, nil
}
func (m *MockDB) GetProofsFromQuote(tx pgx.Tx, quote string) (cashu.Proofs, error) {
	m.proofsMu.Lock()
	defer m.proofsMu.Unlock()
	var proofs cashu.Proofs

	for j := 0; j < len(m.Proofs); j++ {
		if m.Proofs[j].Quote != nil {
			if quote == *m.Proofs[j].Quote {
				proofs = append(proofs, m.Proofs[j])
			}
		}
	}

	return proofs, nil
}

func (m *MockDB) SaveProof(ctx context.Context, tx pgx.Tx, proofs []cashu.Proof) error {
	m.proofsMu.Lock()
	defer m.proofsMu.Unlock()
	type key struct{ secret, y string }
	indices := make(map[key]int, len(m.Proofs))
	updated := slices.Clone(m.Proofs)
	for i, proof := range updated {
		indices[key{proof.Secret, proof.Y.ToHex()}] = i
	}
	for _, proof := range proofs {
		k := key{proof.Secret, proof.Y.ToHex()}
		if i, ok := indices[k]; ok {
			if updated[i].State == cashu.PROOF_PENDING {
				return cashu.ErrProofPending
			}
			if updated[i].State != cashu.PROOF_UNSPENT || proof.State != cashu.PROOF_PENDING {
				return cashu.ErrProofSpent
			}
			updated[i] = proof
		} else {
			indices[k] = len(updated)
			updated = append(updated, proof)
		}
	}
	m.Proofs = updated
	return nil
}

func (m *MockDB) GetProofsFromSecretCurve(tx pgx.Tx, Ys []cashu.WrappedPublicKey) (cashu.Proofs, error) {
	m.proofsMu.Lock()
	defer m.proofsMu.Unlock()
	var proofs cashu.Proofs
	for i := 0; i < len(Ys); i++ {
		secretCurve := Ys[i]

		for j := 0; j < len(m.Proofs); j++ {
			if secretCurve.ToHex() == m.Proofs[j].Y.ToHex() {
				proofs = append(proofs, m.Proofs[j])
			}
		}
	}

	return proofs, nil
}

func (m *MockDB) DeleteProofs(tx pgx.Tx, proofs cashu.Proofs) error {
	m.proofsMu.Lock()
	defer m.proofsMu.Unlock()
	for i := len(m.Proofs) - 1; i >= 0; i-- {
		for j := 0; j < len(proofs); j++ {
			if proofs[j].Y.ToHex() == m.Proofs[i].Y.ToHex() {
				m.Proofs = append(m.Proofs[:i], m.Proofs[i+1:]...)
				break
			}
		}
	}

	return nil
}

func (m *MockDB) SetProofsState(tx pgx.Tx, proofs cashu.Proofs, state cashu.ProofState) error {
	m.proofsMu.Lock()
	defer m.proofsMu.Unlock()
	for i := 0; i < len(m.Proofs); i++ {
		for j := 0; j < len(proofs); j++ {
			if proofs[j].Y.ToHex() == m.Proofs[i].Y.ToHex() {
				m.Proofs[i].State = state
			}
		}
	}

	return nil
}

func (m *MockDB) GetRestoreSigsFromBlindedMessages(tx pgx.Tx, B_ []cashu.WrappedPublicKey) ([]cashu.RecoverSigDB, error) {
	m.outputsMu.Lock()
	defer m.outputsMu.Unlock()
	wanted := make(map[string]bool, len(B_))
	for _, key := range B_ {
		wanted[key.ToHex()] = true
	}
	var restore []cashu.RecoverSigDB
	for _, sig := range m.RecoverSigDB {
		if wanted[sig.B_.ToHex()] {
			restore = append(restore, sig)
		}
	}
	return restore, nil
}

func (m *MockDB) SaveRestoreSigs(tx pgx.Tx, recover_sigs []cashu.RecoverSigDB) error {
	m.outputsMu.Lock()
	defer m.outputsMu.Unlock()
	signed := make(map[string]bool, len(recover_sigs))
	signatures := make(map[string]bool, len(m.RecoverSigDB)+len(recover_sigs))
	for _, sig := range m.RecoverSigDB {
		signatures[sig.C_.ToHex()] = true
	}
	for _, sig := range recover_sigs {
		b, c := sig.B_.ToHex(), sig.C_.ToHex()
		r := m.blindMessages[b]
		if r.state != pending || r.output.Id != sig.Id || signed[b] {
			return databaseError(fmt.Errorf("no pending reservation for %s in keyset %s", b, sig.Id))
		}
		if !r.unknownAmount && r.output.Amount != sig.Amount {
			return databaseError(fmt.Errorf("reservation amount mismatch for %s", b))
		}
		if signatures[c] {
			return databaseError(fmt.Errorf("duplicate blind signature %s", c))
		}
		signed[b], signatures[c] = true, true
	}
	for _, sig := range recover_sigs {
		key := sig.B_.ToHex()
		r := m.blindMessages[key]
		r.output.Amount = sig.Amount
		r.unknownAmount = false
		r.state = reservationSigned
		m.blindMessages[key] = r
	}
	m.RecoverSigDB = append(m.RecoverSigDB, recover_sigs...)
	return nil
}
