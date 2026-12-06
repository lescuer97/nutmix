package lightning

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"fmt"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/google/uuid"
	"github.com/lescuer97/nutmix/api/cashu"
	cln_grpc "github.com/lescuer97/nutmix/internal/lightning/proto"
	"github.com/lightningnetwork/lnd/zpay32"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"
)

type CLNGRPCWallet struct {
	grpcClient *grpc.ClientConn
	macaroon   string
	Network    chaincfg.Params
}

func getTlsConfig(clientCert string, clientKey string, caCert string) (*tls.Config, error) {
	//nolint:exhaustruct_v5
	tlsConfig := &tls.Config{
		MinVersion: tls.VersionTLS12,
	}
	if clientCert != "" && clientKey != "" {
		cert, err := tls.X509KeyPair([]byte(clientCert), []byte(clientKey))
		if err != nil {
			return tlsConfig, fmt.Errorf("\n error loading X.509 key pair: %w", err)
		}
		tlsConfig.Certificates = append(tlsConfig.Certificates, cert)
	}
	if caCert != "" {
		pool := x509.NewCertPool()
		pool.AppendCertsFromPEM([]byte(caCert))
		tlsConfig.RootCAs = pool
	}
	return tlsConfig, nil
}

func (l *CLNGRPCWallet) SetupGrpc(host string, caCert string, clientCert string, clientKey string, macaroon string) error {
	if host == "" {
		return fmt.Errorf("CLN_HOST not available")
	}

	if caCert == "" {
		return fmt.Errorf("CLN_CA_CERT not available")
	}
	if clientCert == "" {
		return fmt.Errorf("CLN_CLIENT_CERT not available")
	}

	if clientKey == "" {
		return fmt.Errorf("CLN_CLIENT_KEY not available")
	}

	tlsConfig, err := getTlsConfig(clientCert, clientKey, caCert)
	if err != nil {
		return fmt.Errorf("getTlsConfig(clientCert, clientKey, tlsCrt) %w", err)
	}

	certFile := credentials.NewTLS(tlsConfig)

	tlsDialOption := grpc.WithTransportCredentials(certFile)

	dialOpts := []grpc.DialOption{
		tlsDialOption,
	}

	clientConn, err := grpc.NewClient(host, dialOpts...)

	if err != nil {
		return err
	}

	if macaroon == "" {
		return fmt.Errorf("LND_MACAROON_PATH not available")
	}

	l.macaroon = macaroon
	l.grpcClient = clientConn
	return nil
}

func (l CLNGRPCWallet) CheckReceived(quote cashu.MintRequestDB, invoice *zpay32.Invoice) (PaymentStatus, string, error) {
	ctx := metadata.AppendToOutgoingContext(context.Background(), "rune", l.macaroon)

	client := cln_grpc.NewNodeClient(l.grpcClient)

	//nolint:exhaustruct_v5
	invoiceReq := cln_grpc.ListinvoicesRequest{
		PaymentHash: invoice.PaymentHash[:],
	}

	invoices, err := client.ListInvoices(ctx, &invoiceReq)

	if err != nil {
		return FAILED, "", err
	}

	for _, invoice := range invoices.Invoices {
		switch invoice.Status {
		case cln_grpc.ListinvoicesInvoices_PAID:
			return SETTLED, hex.EncodeToString(invoice.PaymentHash), nil

		case cln_grpc.ListinvoicesInvoices_UNPAID:
			return PENDING, hex.EncodeToString(invoice.PaymentHash), nil
		}
	}
	return PENDING, "", nil
}

func toCLNAmount(amount cashu.Amount) (*cln_grpc.Amount, error) {
	if err := amount.To(cashu.Msat); err != nil {
		return nil, err
	}
	return &cln_grpc.Amount{Msat: amount.Amount}, nil
}

func (l CLNGRPCWallet) RequestInvoice(amount cashu.Amount, description *string) (InvoiceResponse, error) {
	var response InvoiceResponse
	supported := l.VerifyUnitSupport(amount.Unit)
	if !supported {
		return response, fmt.Errorf("l.VerifyUnitSupport(amount.Unit): %w", cashu.ErrUnitNotSupported)
	}

	ctx := metadata.AppendToOutgoingContext(context.Background(), "rune", l.macaroon)

	client := cln_grpc.NewNodeClient(l.grpcClient)

	amountCln, err := toCLNAmount(amount)
	if err != nil {
		return response, fmt.Errorf("convert CLN invoice amount: %w", err)
	}

	amountOrAllCln := cln_grpc.AmountOrAny_Amount{
		Amount: amountCln,
	}
	randUuid, err := uuid.NewRandom()

	if err != nil {
		return response, fmt.Errorf(`uuid.NewRandom() %w`, err)
	}

	amountOrAny := cln_grpc.AmountOrAny{
		Value: &amountOrAllCln,
	}
	var req cln_grpc.InvoiceRequest
	req.AmountMsat = &amountOrAny
	req.Label = randUuid.String()
	if description != nil {
		req.Description = *description
	}

	// Expiry time is 15 minutes
	res, err := client.Invoice(ctx, &req)

	if err != nil {
		return response, err
	}

	response.Rhash = hex.EncodeToString(res.PaymentHash)
	response.CheckingId = hex.EncodeToString(res.PaymentHash)
	response.PaymentRequest = res.Bolt11

	return response, nil
}

func (l CLNGRPCWallet) WalletBalance() (cashu.Amount, error) {
	ctx := metadata.AppendToOutgoingContext(context.Background(), "rune", l.macaroon)
	client := cln_grpc.NewNodeClient(l.grpcClient)

	spent := false
	channelRequest := cln_grpc.ListfundsRequest{
		Spent: &spent,
	}

	balance, err := client.ListFunds(ctx, &channelRequest)

	if err != nil {
		return cashu.Amount{}, err
	}

	fundsMSat := uint64(0)

	for _, channel := range balance.Channels {
		fundsMSat += channel.OurAmountMsat.Msat
	}

	return cashu.NewAmount(cashu.Msat, fundsMSat), nil
}

func (l CLNGRPCWallet) Status(ctx context.Context) (NodeStatus, error) {
	ctx = metadata.AppendToOutgoingContext(ctx, "rune", l.macaroon)
	client := cln_grpc.NewNodeClient(l.grpcClient)

	_, err := client.Getinfo(ctx, &cln_grpc.GetinfoRequest{})
	if err != nil {
		return OFFLINE_STATUS, err
	}
	return ONLINE_STATUS, nil
}

func (f CLNGRPCWallet) LightningType() Backend {
	return CLNGRPC
}

func (f CLNGRPCWallet) GetNetwork() *chaincfg.Params {
	return &f.Network
}
func (f CLNGRPCWallet) ActiveMPP() bool {
	return true
}
func (f CLNGRPCWallet) VerifyUnitSupport(unit cashu.Unit) bool {
	switch unit {
	case cashu.Sat, cashu.Msat:
		return true
	default:
		return false
	}
}
func (f CLNGRPCWallet) DescriptionSupport() bool {
	return true
}
