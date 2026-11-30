package mint

import (
	"context"
	"fmt"
	"log"
	"log/slog"
	"sync"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/lescuer97/nutmix/api/cashu"
	"github.com/lescuer97/nutmix/internal/database"
	"github.com/lescuer97/nutmix/internal/lightning"
	"github.com/lescuer97/nutmix/internal/signer"
	"github.com/lescuer97/nutmix/internal/utils"
)

type Mint struct {
	LightningBackend        lightning.LightningBackend
	MintDB                  database.MintDB
	Signer                  signer.Signer
	OICDClient              *oidc.Provider
	Observer                *Observer
	NostrNotificationConfig *utils.NostrNotificationConfig
	meltOperations          map[string]*meltOperationEntry
	MintPubkey              string
	Config                  utils.Config
	// transitionMu orders persisted transitions and their observer enqueues with
	// subscription snapshots. Lock before opening a mutation transaction.
	// Never hold it across Lightning or signer calls.
	transitionMu sync.Mutex
}

var (
	NETWORK_ENV                = "NETWORK"
	MINT_LIGHTNING_BACKEND_ENV = "MINT_LIGHTNING_BACKEND"
)

func checkProofsAreSameUnit(proofs []cashu.Proof, keys []cashu.BasicKeysetResponse) (cashu.Unit, error) {
	units := make(map[string]bool)

	seenKeys := make(map[string]cashu.BasicKeysetResponse)

	for _, v := range keys {
		seenKeys[v.Id] = v
	}

	for _, proof := range proofs {
		val, exists := seenKeys[proof.Id]
		if !exists {
			return cashu.Sat, cashu.ErrKeysetNotKnow
		}

		units[val.Unit] = true
		if len(units) > 1 {
			return cashu.Sat, cashu.ErrMultipleUnits
		}
	}

	if len(units) == 0 {
		return cashu.Sat, cashu.ErrUnitNotSupported
	}

	var returnedUnit cashu.Unit
	for unit := range units {
		finalUnit, err := cashu.UnitFromString(unit)
		if err != nil {
			return cashu.Sat, fmt.Errorf("UnitFromString: %w", err)
		}

		returnedUnit = finalUnit
	}

	return returnedUnit, nil
}

func (m *Mint) CheckProofsAreSameUnit(proofs []cashu.Proof, keys []cashu.BasicKeysetResponse) (cashu.Unit, error) {
	return checkProofsAreSameUnit(proofs, keys)
}

func CheckChainParams(network string) (chaincfg.Params, error) {
	switch network {
	case "testnet3":
		return chaincfg.TestNet3Params, nil
	case "testnet":
		return chaincfg.TestNet3Params, nil
	case "mainnet":
		return chaincfg.MainNetParams, nil
	case "regtest":
		return chaincfg.RegressionNetParams, nil
	case "signet":
		return chaincfg.SigNetParams, nil
	default:
		return chaincfg.MainNetParams, fmt.Errorf("invalid network: %s", network)
	}
}

func SetUpMint(ctx context.Context, config utils.Config, nostrNotificationConfig *utils.NostrNotificationConfig, db database.MintDB, sig signer.Signer) (*Mint, error) {
	mint := Mint{
		Config:                  config,
		NostrNotificationConfig: nostrNotificationConfig,
		MintDB:                  db,
		Signer:                  sig,
		MintPubkey:              "",
		LightningBackend:        nil,
		OICDClient:              nil,
		Observer:                nil,
		transitionMu:            sync.Mutex{},
		meltOperations:          nil,
	}

	chainparam, err := CheckChainParams(config.NETWORK)
	if err != nil {
		return &mint, fmt.Errorf("CheckChainParams(config.NETWORK) %w", err)
	}

	switch config.MINT_LIGHTNING_BACKEND {
	case utils.FAKE_WALLET:
		fake_wallet := lightning.FakeWallet{
			Network:         chainparam,
			UnpurposeErrors: []lightning.FakeWalletError{},
			InvoiceFee:      0,
			NodeStatus:      lightning.ONLINE_STATUS,
		}

		mint.LightningBackend = fake_wallet

	case utils.LNDGRPC:
		lndWallet := lightning.LndGrpcWallet{
			Network: chainparam,
		}

		err := lndWallet.SetupGrpc(config.LND_GRPC_HOST, config.LND_MACAROON, config.LND_TLS_CERT)
		if err != nil {
			return &mint, fmt.Errorf("lndWallet.SetupGrpc %w", err)
		}
		mint.LightningBackend = lndWallet
	case utils.LNBITS: //nolint:staticcheck // LNBITS remains supported until its planned removal in v0.8.0.
		slog.Warn("LNBITS backend is deprecated and will be removed in v0.8.0")

		lnbitsWallet := lightning.LnbitsWallet{
			Network:  chainparam,
			Endpoint: config.MINT_LNBITS_ENDPOINT,
			Key:      config.MINT_LNBITS_KEY,
		}
		mint.LightningBackend = lnbitsWallet
	case utils.CLNGRPC:
		clnWallet := lightning.CLNGRPCWallet{
			Network: chainparam,
		}

		err := clnWallet.SetupGrpc(config.CLN_GRPC_HOST, config.CLN_CA_CERT, config.CLN_CLIENT_CERT, config.CLN_CLIENT_KEY, config.CLN_MACAROON)
		if err != nil {
			return &mint, fmt.Errorf("lndWallet.SetupGrpc %w", err)
		}
		mint.LightningBackend = clnWallet
	case utils.Strike: //nolint:staticcheck // Legacy configs use a stopped backend so the mint can still start.
		slog.Error("Strike lightning backend is end of life; minting and melting are unavailable until it is replaced")
		strikeWallet := lightning.Strike{
			Network: chainparam,
		}
		mint.LightningBackend = strikeWallet

	default:
		log.Fatalf("Unknown lightning backend: %s", config.MINT_LIGHTNING_BACKEND)
	}

	// parse mint private key and get hex value pubkey
	pubkey, err := sig.GetSignerPubkey()
	if err != nil {
		return &mint, fmt.Errorf("sig.GetSignerPubkey() %w", err)
	}
	mint.MintPubkey = pubkey

	observer := Observer{
		Proofs:    make(map[string][]ProofWatchChannel),
		MintQuote: make(map[string][]MintQuoteChannel),
		MeltQuote: make(map[string][]MeltQuoteChannel),
		Mutex:     sync.Mutex{},
	}
	mint.Observer = &observer

	if config.MINT_REQUIRE_AUTH {
		if config.MINT_AUTH_OICD_URL == "" {
			return nil, fmt.Errorf("there is no oidc url for stepup")
		}
		err = mint.SetupOidcService(ctx, config.MINT_AUTH_OICD_URL)
		if err != nil {
			slog.Error("Could not setup the oidc provider. This could cause problems later when trying to authenticate tokens")
		}
	}

	return &mint, nil
}
