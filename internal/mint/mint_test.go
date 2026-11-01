package mint

import (
	"context"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/decred/dcrd/dcrec/secp256k1/v4"
	"github.com/lescuer97/nutmix/api/cashu"
	mockdb "github.com/lescuer97/nutmix/internal/database/mock_db"
	pq "github.com/lescuer97/nutmix/internal/database/postgresql"
	"github.com/lescuer97/nutmix/internal/lightning"
	localsigner "github.com/lescuer97/nutmix/internal/signer/local_signer"
	"github.com/lescuer97/nutmix/internal/utils"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"
)

const MintPrivateKey string = "0000000000000000000000000000000000000000000000000000000000000001"

func TestSetUpMintLoadsLegacyStrikeAsTombstone(t *testing.T) {
	t.Setenv("MINT_PRIVATE_KEY", MintPrivateKey)
	db := &mockdb.MockDB{} //nolint:exhaustruct_v5
	sig, err := localsigner.SetupLocalSigner(db)
	if err != nil {
		t.Fatalf("localsigner.SetupLocalSigner: %v", err)
	}
	config := utils.Config{NETWORK: "regtest", MINT_LIGHTNING_BACKEND: utils.Strike} //nolint:exhaustruct_v5,staticcheck // Verify legacy Strike configuration.

	mint, err := SetUpMint(context.Background(), config, nil, db, &sig)
	if err != nil {
		t.Fatalf("SetUpMint: %v", err)
	}
	if mint.LightningBackend == nil || mint.LightningBackend.LightningType() != lightning.STRIKE { //nolint:staticcheck // Verify legacy Strike configuration.
		t.Fatal("legacy Strike config did not load the tombstone backend")
	}
	status, statusErr := mint.LightningBackend.Status(context.Background())
	if status != lightning.STOPPED_STATUS || !errors.Is(statusErr, lightning.ErrLNBackendEndOfLife) {
		t.Fatalf("Status() = %q, %v", status, statusErr)
	}
}

func setupMintPostgresDB(t *testing.T, ctx context.Context) pq.Postgresql {
	t.Helper()
	container, err := postgres.Run(ctx, "postgres:16.2",
		postgres.WithDatabase("postgres"),
		postgres.WithUsername("user"),
		postgres.WithPassword("password"),
		testcontainers.WithWaitStrategy(wait.ForLog("database system is ready to accept connections").WithOccurrence(2).WithStartupTimeout(30*time.Second)),
	)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := container.Terminate(ctx); err != nil {
			t.Errorf("terminate postgres container: %v", err)
		}
	})
	uri, err := container.ConnectionString(ctx)
	if err != nil {
		t.Fatal(fmt.Errorf("postgres connection string: %w", err))
	}
	t.Setenv("DATABASE_URL", uri)
	db, err := pq.DatabaseSetup(ctx, "../../migrations/")
	if err != nil {
		t.Fatal(fmt.Errorf("setup postgres database: %w", err))
	}
	t.Cleanup(db.Close)

	return db
}

func SetupMintWithLightningMockPostgres(t *testing.T) *Mint {
	t.Helper()
	ctx := context.Background()
	t.Setenv("MINT_PRIVATE_KEY", MintPrivateKey)
	db := setupMintPostgresDB(t, ctx)
	signer, err := localsigner.SetupLocalSigner(db)
	if err != nil {
		t.Fatalf("localsigner.SetupLocalSigner(db): %v", err)
	}

	config, nostrNotificationConfig, err := SetUpConfigDB(ctx, db)

	config.MINT_LIGHTNING_BACKEND = utils.FAKE_WALLET

	config.NETWORK = "regtest"
	config.LND_GRPC_HOST = os.Getenv(utils.LND_HOST)
	config.LND_TLS_CERT = os.Getenv(utils.LND_TLS_CERT)
	config.LND_MACAROON = os.Getenv(utils.LND_MACAROON)
	config.MINT_LNBITS_KEY = os.Getenv(utils.MINT_LNBITS_KEY)
	config.MINT_LNBITS_ENDPOINT = os.Getenv(utils.MINT_LNBITS_ENDPOINT)

	if err != nil {
		t.Fatalf("could not setup config file: %+v ", err)
	}

	mint, err := SetUpMint(ctx, config, nostrNotificationConfig, db, &signer)

	if err != nil {
		t.Fatalf("SetUpMint: %+v ", err)
	}

	return mint
}

const quoteId = "quoteid"

func SetupDataOnDB(mint *Mint) error {
	now := time.Now().Unix()

	melt_quote := cashu.MeltRequestDB{
		PaymentPreimage: "",
		Unit:            cashu.Sat.String(),
		Request:         "lnbcrt2u1pna2hrlpp5gv4edjsvjzflaxex5y4jcm87yhhm7s6clt6hjar50yhswan83fesdqqcqzzsxqzuysp5u3kq8etcat22w2hraktrgppltaegt3prrf5qz9z4cplreje2kzrq9qxpqysgq2ujupalzlwz9nhn55pl6nuwtv4qqkdlkn02rf835l3janjwy7w3n0tl0whh6v3frpvfcsyzud3g6dsx6gqgmw04xj2c0alz4px5hjecq0pnclr",
		State:           cashu.PENDING,
		Quote:           quoteId,
		CheckingId:      "",
		Expiry:          now,
		Amount:          2,
		AmountMsat:      0,
		FeeReserve:      2,
		FeePaid:         0,
		SeenAt:          time.Now().Unix(),
		Melted:          false,
		Mpp:             false,
		Change:          nil,
	}

	c1Priv, err := secp256k1.GeneratePrivateKey()
	if err != nil {
		return fmt.Errorf("secp256k1.GeneratePrivateKey: %w", err)
	}
	c1 := c1Priv.PubKey()
	c2Priv, err := secp256k1.GeneratePrivateKey()
	if err != nil {
		return fmt.Errorf("secp256k1.GeneratePrivateKey: %w", err)
	}

	c2 := c2Priv.PubKey()
	proofs := cashu.Proofs{
		cashu.Proof{
			C:       cashu.WrappedPublicKey{PublicKey: c1},
			Y:       cashu.WrappedPublicKey{PublicKey: nil},
			Quote:   &melt_quote.Quote,
			Id:      "0143cd3bb4a53bc6aeca481bb5ee707ea702939c83d9a86541be106c0e3dfcfe52",
			Secret:  "secret1",
			Witness: "",
			State:   cashu.PROOF_PENDING,
			Amount:  2,
			SeenAt:  now,
		},
		cashu.Proof{
			C:       cashu.WrappedPublicKey{PublicKey: c2},
			Y:       cashu.WrappedPublicKey{PublicKey: nil},
			Quote:   &melt_quote.Quote,
			Id:      "0143cd3bb4a53bc6aeca481bb5ee707ea702939c83d9a86541be106c0e3dfcfe52",
			Secret:  "secret2",
			Witness: "",
			State:   cashu.PROOF_PENDING,
			Amount:  2,
			SeenAt:  now,
		},
	}

	for i := range proofs {
		p, err := proofs[i].HashSecretToCurve()
		if err != nil {
			return fmt.Errorf("proofs[p].HashSecretToCurve()")
		}
		proofs[i] = p
	}

	// Sets proofs and quotes to pending
	ctx := context.Background()

	tx, err := mint.MintDB.GetTx(ctx)
	if err != nil {
		return fmt.Errorf("mint.MintDB.GetTx(ctx): %w", err)
	}
	defer func() {
		_ = mint.MintDB.Rollback(ctx, tx)
	}()

	err = mint.MintDB.SaveMeltRequest(tx, melt_quote)
	if err != nil {
		return fmt.Errorf("mint.MintDB.SaveMeltRequest(tx, melt_quote): %w", err)
	}

	err = mint.MintDB.SaveProof(ctx, tx, proofs)
	if err != nil {
		return fmt.Errorf("mint.MintDB.SaveProof(ctx, tx, proofs): %w", err)
	}
	//
	err = mint.MintDB.Commit(ctx, tx)
	if err != nil {
		return fmt.Errorf("mint.MintDB.Commit(ctx, tx): %w", err)
	}

	return nil
}

// should succeed and quote should be success and proofs as spent
func TestPendingQuotesAndProofsWithPostgresAndMockLNSuccess(t *testing.T) {
	mint := SetupMintWithLightningMockPostgres(t)
	err := SetupDataOnDB(mint)
	if err != nil {
		t.Fatalf("SetupDataOnDB(mint): %+v ", err)
	}

	meltRequest, err := mint.RefreshMeltQuoteState(context.Background(), quoteId)
	if err != nil {
		t.Fatalf("mint.RefreshMeltQuoteState(quoteId): %+v ", err)
	}

	if meltRequest.Quote != quoteId {
		t.Errorf("melt quote id: %+v ", meltRequest.Quote)
	}
	if meltRequest.State != cashu.PAID {
		t.Errorf("State should be paid: %+v ", meltRequest.State)
	}
	if !meltRequest.Melted {
		t.Errorf("melt request should be marked melted: %+v ", meltRequest)
	}

	ctx := context.Background()
	tx, err := mint.MintDB.GetTx(ctx)
	if err != nil {
		t.Fatalf("mint.MintDB.GetTx(ctx): %+v ", err)
	}
	defer func() {
		_ = mint.MintDB.Rollback(ctx, tx)
	}()

	savedQuote, err := mint.MintDB.GetMeltRequestById(ctx, tx, meltRequest.Quote)
	if err != nil {
		t.Fatalf("mint.MintDB.LoadPendingMeltChangeForUpdate(ctx, tx, meltRequest.Quote): %+v ", err)
	}
	if savedQuote.Quote != quoteId {
		t.Errorf("melt quote id: %+v ", meltRequest.Quote)
	}
	if savedQuote.State != cashu.PAID {
		t.Errorf("melt quote id: %+v ", meltRequest.Quote)
	}
	if !savedQuote.Melted {
		t.Errorf("saved quote should be marked melted: %+v ", savedQuote)
	}

	meltChange, err := mint.MintDB.LoadPendingMeltChangeForUpdate(ctx, tx, meltRequest.Quote)
	if err != nil {
		t.Fatalf("mint.MintDB.LoadPendingMeltChangeForUpdate(ctx, tx, meltRequest.Quote): %+v ", err)
	}

	if len(meltChange) > 0 {
		t.Errorf("\n There should be 0 change.  %+v \n ", len(meltChange))
	}

	savedProofs, err := mint.MintDB.GetProofsFromQuote(ctx, tx, meltRequest.Quote)
	if err != nil {
		t.Fatalf("mint.MintDB.LoadPendingMeltChangeForUpdate(ctx, tx, meltRequest.Quote): %+v ", err)
	}

	totalProof := 0
	for _, proof := range savedProofs {
		totalProof += int(proof.Amount)
		if proof.State != cashu.PROOF_SPENT {
			t.Errorf("\n Proof should be spent. %+v\n", proof)
		}
	}
	if totalProof != 4 {
		t.Errorf("\n Proof amount are not correc. %+v\n", totalProof)
	}

	err = mint.MintDB.Commit(ctx, tx)
	if err != nil {
		t.Fatalf("mint.MintDB.Commit(ctx, tx): %+v ", err)
	}
}
func TestPendingQuotesAndProofsWithPostgresAndMockLNFail(t *testing.T) {
	mint := SetupMintWithLightningMockPostgres(t)

	ln := lightning.FakeWallet{
		UnpurposeErrors: nil,
		Network:         *mint.LightningBackend.GetNetwork(),
		InvoiceFee:      0,
		NodeStatus:      lightning.ONLINE_STATUS,
	}
	ln.UnpurposeErrors = []lightning.FakeWalletError{
		lightning.FailQueryFailed,
	}
	mint.LightningBackend = ln

	err := SetupDataOnDB(mint)
	if err != nil {
		t.Fatalf("SetupDataOnDB(mint): %+v ", err)
	}

	meltRequest, err := mint.RefreshMeltQuoteState(context.Background(), quoteId)
	if err != nil {
		t.Fatalf("mint.RefreshMeltQuoteState(quoteId): %+v ", err)
	}

	if meltRequest.Quote != quoteId {
		t.Errorf("melt quote id: %+v ", meltRequest.Quote)
	}
	if meltRequest.State != cashu.UNPAID {
		t.Errorf("State should be paid: %+v ", meltRequest.State)
	}

	ctx := context.Background()
	tx, err := mint.MintDB.GetTx(ctx)
	if err != nil {
		t.Fatalf("mint.MintDB.GetTx(ctx): %+v ", err)
	}
	defer func() {
		_ = mint.MintDB.Rollback(ctx, tx)
	}()

	savedQuote, err := mint.MintDB.GetMeltRequestById(ctx, tx, meltRequest.Quote)
	if err != nil {
		t.Fatalf("mint.MintDB.LoadPendingMeltChangeForUpdate(ctx, tx, meltRequest.Quote): %+v ", err)
	}
	if savedQuote.Quote != quoteId {
		t.Errorf("melt quote id: %+v ", meltRequest.Quote)
	}
	if savedQuote.State != cashu.UNPAID {
		t.Errorf("melt quote id: %+v ", meltRequest.Quote)
	}

	meltChange, err := mint.MintDB.LoadPendingMeltChangeForUpdate(ctx, tx, meltRequest.Quote)
	if err != nil {
		t.Fatalf("mint.MintDB.LoadPendingMeltChangeForUpdate(ctx, tx, meltRequest.Quote): %+v ", err)
	}

	if len(meltChange) != 0 {
		t.Errorf("\n There should be 0 change.  %+v \n ", len(meltChange))
	}

	savedProofs, err := mint.MintDB.GetProofsFromQuote(ctx, tx, meltRequest.Quote)
	if err != nil {
		t.Fatalf("mint.MintDB.LoadPendingMeltChangeForUpdate(ctx, tx, meltRequest.Quote): %+v ", err)
	}

	if len(savedProofs) > 0 {
		t.Errorf("\n There should not be any proofs. %+v\n", savedProofs)
	}
	err = mint.MintDB.Commit(ctx, tx)
	if err != nil {
		t.Fatalf("mint.MintDB.Commit(ctx, tx): %+v ", err)
	}
}

func TestPendingQuotesAndProofsWithPostgresAndMockLNPending(t *testing.T) {
	mint := SetupMintWithLightningMockPostgres(t)

	ln := lightning.FakeWallet{
		UnpurposeErrors: nil,
		Network:         *mint.LightningBackend.GetNetwork(),
		InvoiceFee:      0,
		NodeStatus:      lightning.ONLINE_STATUS,
	}
	ln.UnpurposeErrors = []lightning.FakeWalletError{
		lightning.FailQueryPending,
	}
	mint.LightningBackend = ln

	err := SetupDataOnDB(mint)
	if err != nil {
		t.Fatalf("SetupDataOnDB(mint): %+v ", err)
	}

	meltRequest, err := mint.RefreshMeltQuoteState(context.Background(), quoteId)
	if err != nil {
		t.Fatalf("mint.RefreshMeltQuoteState(quoteId): %+v ", err)
	}

	if meltRequest.Quote != quoteId {
		t.Errorf("melt quote id: %+v ", meltRequest.Quote)
	}
	if meltRequest.State != cashu.PENDING {
		t.Errorf("State should be paid: %+v ", meltRequest.State)
	}

	ctx := context.Background()
	tx, err := mint.MintDB.GetTx(ctx)
	if err != nil {
		t.Fatalf("mint.MintDB.GetTx(ctx): %+v ", err)
	}
	defer func() {
		_ = mint.MintDB.Rollback(ctx, tx)
	}()

	savedQuote, err := mint.MintDB.GetMeltRequestById(ctx, tx, meltRequest.Quote)
	if err != nil {
		t.Fatalf("mint.MintDB.LoadPendingMeltChangeForUpdate(ctx, tx, meltRequest.Quote): %+v ", err)
	}
	if savedQuote.Quote != quoteId {
		t.Errorf("melt quote id: %+v ", meltRequest.Quote)
	}
	if savedQuote.State != cashu.PENDING {
		t.Errorf("melt quote id: %+v ", meltRequest.Quote)
	}

	meltChange, err := mint.MintDB.LoadPendingMeltChangeForUpdate(ctx, tx, meltRequest.Quote)
	if err != nil {
		t.Fatalf("mint.MintDB.LoadPendingMeltChangeForUpdate(ctx, tx, meltRequest.Quote): %+v ", err)
	}

	if len(meltChange) > 0 {
		t.Errorf("\n There should be 0 change.  %+v \n ", len(meltChange))
	}

	savedProofs, err := mint.MintDB.GetProofsFromQuote(ctx, tx, meltRequest.Quote)
	if err != nil {
		t.Fatalf("mint.MintDB.LoadPendingMeltChangeForUpdate(ctx, tx, meltRequest.Quote): %+v ", err)
	}

	totalProof := 0
	for _, proof := range savedProofs {
		totalProof += int(proof.Amount)
		if proof.State != cashu.PROOF_PENDING {
			t.Errorf("\n Proof should be spent. %+v\n", proof)
		}
	}
	if totalProof != 4 {
		t.Errorf("\n Proof amount are not correc. %+v\n", totalProof)
	}

	err = mint.MintDB.Commit(ctx, tx)
	if err != nil {
		t.Fatalf("mint.MintDB.Commit(ctx, tx): %+v ", err)
	}
}
