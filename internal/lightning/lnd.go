package lightning

import (
	"context"
	"encoding/hex"
	"fmt"
	"log"
	"log/slog"
	"strings"
	"time"

	"crypto/x509"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/lescuer97/nutmix/api/cashu"
	"github.com/lightningnetwork/lnd/lnrpc"
	"github.com/lightningnetwork/lnd/lnrpc/routerrpc"
	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/lightningnetwork/lnd/zpay32"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

type LndGrpcWallet struct {
	grpcClient *grpc.ClientConn
	macaroon   string
	Network    chaincfg.Params
}

func isLndNoRouteError(err error) bool {
	if err == nil {
		return false
	}
	message := err.Error()
	if statusErr, ok := status.FromError(err); ok {
		message = statusErr.Message()
	}
	return strings.Contains(message, "unable to find a path to destination")
}

func (l *LndGrpcWallet) SetupGrpc(host string, macaroon string, tlsCrt string) error {
	if host == "" {
		return fmt.Errorf("LND_HOST not available")
	}

	if tlsCrt == "" {
		return fmt.Errorf("LND_CERT_PATH not available")
	}

	certPool := x509.NewCertPool()
	appendOk := certPool.AppendCertsFromPEM([]byte(tlsCrt))

	if !appendOk {
		return fmt.Errorf("x509.AppendCertsFromPEM(): failed")
	}

	certFile := credentials.NewClientTLSFromCert(certPool, "")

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

func (l *LndGrpcWallet) lndGrpcPayInvoice(routerrpcClient routerrpc.RouterClient, invoiceString string, decodedInvoice *zpay32.Invoice, feeReserve cashu.Amount, lightningResponse *PaymentResponse) error {
	ctx := metadata.AppendToOutgoingContext(context.Background(), "macaroon", l.macaroon)

	if decodedInvoice.MilliSat == nil {
		return fmt.Errorf("amount is not available for the invoice")
	}
	err := feeReserve.To(cashu.Msat)
	if err != nil {
		return fmt.Errorf(`feeReserve.To(cashu.Sat) %w`, err)
	}
	sendRequest := routerrpc.SendPaymentRequest{PaymentRequest: invoiceString, FeeLimitMsat: int64(feeReserve.Amount), AllowSelfPayment: true} //nolint:exhaustruct_v5
	res, err := routerrpcClient.SendPaymentV2(ctx, &sendRequest)
	if err != nil {
		lightningResponse.PaymentState = FAILED
		return err
	}

	for {
		time.Sleep(50 * time.Millisecond)
		payment, err := res.Recv()
		if err != nil {
			return fmt.Errorf("res.Recv(). %w", err)
		}
		switch payment.Status {
		case lnrpc.Payment_IN_FLIGHT:
			lightningResponse.PaymentState = PENDING
		case lnrpc.Payment_INITIATED:
			lightningResponse.PaymentState = PENDING
		case lnrpc.Payment_FAILED:
			if payment.GetFailureReason() == lnrpc.PaymentFailureReason_FAILURE_REASON_NONE {
				continue
			}
			lightningResponse.PaymentState = FAILED
			if payment.GetFailureReason() == lnrpc.PaymentFailureReason_FAILURE_REASON_NO_ROUTE {
				return fmt.Errorf("payment failed: %w", cashu.ErrPaymentNoRoute)
			}
			return fmt.Errorf("PaymentFailed  %+v", payment.GetFailureReason().String())
		case lnrpc.Payment_SUCCEEDED:
			lightningResponse.PaymentRequest = invoiceString
			lightningResponse.PaymentState = SETTLED
			lightningResponse.Preimage = payment.GetPaymentPreimage()

			lightningResponse.PaidFee = cashu.Amount{Unit: cashu.Msat, Amount: uint64(payment.FeeMsat)}
			lightningResponse.PaymentState = SETTLED
			return nil
		default:
			continue
		}
	}
}

const MAX_AMOUNT_RETRIES = 50

func (l *LndGrpcWallet) lndGrpcPayPartialInvoice(
	routerrpcClient routerrpc.RouterClient,
	invoice string,
	zpayInvoice *zpay32.Invoice,
	feeReserve cashu.Amount,
	amount cashu.Amount,
	lightningResponse *PaymentResponse) error {
	// A partial MPP payment has to know the invoice total before it can build
	// the MPPRecord. Validate the invoice before constructing any client or
	// issuing a route query so a missing invoice or a nil MilliSat can never
	// be dereferenced and no RPC is sent for a payment we cannot build.
	if zpayInvoice == nil {
		return fmt.Errorf("invalid invoice: nil invoice")
	}
	if zpayInvoice.MilliSat == nil {
		return cashu.ErrAmountlessInvoiceNotSupported
	}

	ctx := metadata.AppendToOutgoingContext(context.Background(), "macaroon", l.macaroon)

	client := lnrpc.NewLightningClient(l.grpcClient)

	// Convert the fee reserve to Sat for LND's fixed fee limit.
	feeSat := cashu.Amount{Unit: feeReserve.Unit, Amount: feeReserve.Amount}
	err := feeSat.To(cashu.Sat)
	if err != nil {
		return fmt.Errorf(`feeReserve.To(cashu.Sat) %w`, err)
	}

	amountMilisat := cashu.Amount{Unit: amount.Unit, Amount: amount.Amount}
	err = amountMilisat.To(cashu.Msat)
	if err != nil {
		return fmt.Errorf(`amount.To(cashu.Msat) %w`, err)
	}

	fixedLimit := lnrpc.FeeLimit_Fixed{
		Fixed: int64(feeSat.Amount),
	}

	feeLimit := lnrpc.FeeLimit{
		Limit: &fixedLimit,
	}
	totalAttempts := 50
	var routes []*lnrpc.Route
	for i := 0; i < totalAttempts; i++ {
		//nolint:exhaustruct_v5
		queryRoutes := lnrpc.QueryRoutesRequest{
			PubKey:            hex.EncodeToString(zpayInvoice.Destination.SerializeCompressed()),
			UseMissionControl: true,
			AmtMsat:           int64(amountMilisat.Amount),
			FeeLimit:          &feeLimit,
		}

		// check for query hops
		queryResponse, err := client.QueryRoutes(ctx, &queryRoutes)
		if err != nil {
			return fmt.Errorf("client.QueryRoutes(ctx, &queryRoutes) %w", err)
		}

		routes = queryResponse.Routes

		// Guard against an empty route list, a nil route and a route with no
		// hops before any hop is dereferenced below. QueryRoutes can return any
		// of these shapes, so keep retrying within the bounded attempt loop.
		if len(routes) == 0 || routes[0] == nil || len(routes[0].Hops) == 0 {
			log.Printf("No route found for lnd partial payment. Retrying")
			continue
		}

		totalMilisats := int64(*zpayInvoice.MilliSat)

		if zpayInvoice.PaymentAddr.IsNone() {
			return fmt.Errorf("could not find payment address in invoice")
		}
		paymentAddress := zpayInvoice.PaymentAddr.UnsafeFromSome()
		mppRecord := lnrpc.MPPRecord{
			TotalAmtMsat: totalMilisats,
			PaymentAddr:  paymentAddress[:],
		}

		routes[0].Hops[len(routes[0].Hops)-1].MppRecord = &mppRecord

		sendRequest := routerrpc.SendToRouteRequest{PaymentHash: zpayInvoice.PaymentHash[:], Route: routes[0], SkipTempErr: true} //nolint:exhaustruct_v5

		res, err := routerrpcClient.SendToRouteV2(ctx, &sendRequest)

		if err != nil {
			return fmt.Errorf("client.SendPaymentV2(ctx, &sendRequest) %w", err)
		}

		// SendToRouteV2 is unary: this single HTLCAttempt is the only
		// response for the attempt. Handle it with one switch so every
		// branch either returns or, for a retryable failure, continues
		// the bounded outer attempt loop instead of re-reading the same
		// fixed status forever.
		switch res.Status {
		case lnrpc.HTLCAttempt_IN_FLIGHT:
			// The HTLC has been accepted by the network and may still
			// settle. Return promptly in an ambiguous PENDING state so the
			// caller keeps the proofs reserved and re-checks the payment
			// status. Never retry here: sending the same payment hash again
			// risks a duplicate payment.
			lightningResponse.PaymentRequest = invoice
			lightningResponse.PaymentState = PENDING
			lightningResponse.PaidFee = cashu.NewAmount(feeReserve.Unit, 0)
			return nil
		case lnrpc.HTLCAttempt_FAILED:
			if res.Failure.GetCode() == lnrpc.Failure_TEMPORARY_CHANNEL_FAILURE {
				failedSource, failedDestination := routeFailureHops(routes[0], res.Failure.GetFailureSourceIndex())

				slog.Info("partial payment attempt failed", slog.Any("failedSource", failedSource), slog.Any("failedDestination", failedDestination))
				continue
			}
			lightningResponse.PaymentState = FAILED
			return fmt.Errorf("PaymentFailed  %+v", res.GetFailure())
		case lnrpc.HTLCAttempt_SUCCEEDED:
			lightningResponse.PaymentRequest = invoice
			lightningResponse.PaymentState = SETTLED
			lightningResponse.Preimage = hex.EncodeToString(res.Preimage)
			// LND returns fee in msat, convert to Amount
			lightningResponse.PaidFee = cashu.Amount{Unit: cashu.Msat, Amount: uint64(res.Route.TotalFeesMsat)}
			err := lightningResponse.PaidFee.To(feeReserve.Unit)
			if err != nil {
				return fmt.Errorf(`feePaidMsat.To(feeReserve.Unit) %w`, err)
			}
			return nil
		default:
			// An unrecognized status means we cannot tell whether the
			// HTLC was dispatched. Keep ownership with a conservative
			// PENDING state and surface an explicit error so the caller
			// re-checks instead of freeing proofs for an ambiguous
			// payment.
			lightningResponse.PaymentRequest = invoice
			lightningResponse.PaymentState = PENDING
			lightningResponse.PaidFee = cashu.NewAmount(feeReserve.Unit, 0)
			return fmt.Errorf("unknown HTLC attempt status: %s", res.Status.String())
		}
	}
	return fmt.Errorf("multi nut no route. %w", cashu.ErrPaymentNoRoute)
}

// routeFailureHops resolves the route hops that surround the node LND blamed
// for a TEMPORARY_CHANNEL_FAILURE. LND reports that node position in
// FailureSourceIndex, where position zero is the sending node and a failure at
// the final node is reported as len(route.Hops) (see the lnrpc.Failure field
// comment and routerrpc/router_server.go). The value is an unsigned 32-bit
// index, so it can be zero or one past the end of the hop slice; callers must
// not subtract from it or index the slice directly. This helper bounds-checks
// the index and any nil hop entries and returns the pubkeys it could resolve,
// using the empty string for endpoints that do not exist, instead of panicking.
func routeFailureHops(route *lnrpc.Route, failureSourceIndex uint32) (sourcePubKey string, destinationPubKey string) {
	if route == nil || len(route.Hops) == 0 {
		return "", ""
	}

	if failureSourceIndex > 0 && int64(failureSourceIndex) <= int64(len(route.Hops)) {
		if hop := route.Hops[failureSourceIndex-1]; hop != nil {
			sourcePubKey = hop.PubKey
		}
	}

	if int64(failureSourceIndex) < int64(len(route.Hops)) {
		if hop := route.Hops[failureSourceIndex]; hop != nil {
			destinationPubKey = hop.PubKey
		}
	}

	return sourcePubKey, destinationPubKey
}

func (l LndGrpcWallet) PayInvoice(melt_quote cashu.MeltRequestDB, zpayInvoice *zpay32.Invoice, feeReserve cashu.Amount, mpp bool, amount cashu.Amount) (PaymentResponse, error) {
	var invoiceRes PaymentResponse

	routerClient := routerrpc.NewRouterClient(l.grpcClient)
	if mpp {
		err := l.lndGrpcPayPartialInvoice(routerClient, melt_quote.Request, zpayInvoice, feeReserve, amount, &invoiceRes)
		if err != nil {
			return invoiceRes, fmt.Errorf(`l.lndGrpcPayPartialInvoice(invoice, zpayInvoice, feeReserve, amount_sat, &invoiceRes) %w`, err)
		}
	} else {
		err := l.lndGrpcPayInvoice(routerClient, melt_quote.Request, zpayInvoice, feeReserve, &invoiceRes)
		if err != nil {
			return invoiceRes, fmt.Errorf(`l.lndGrpcPayInvoice(routerClient, melt_quote.Request, zpayInvoice, feeReserve, &invoiceRes) %w`, err)
		}
	}
	invoiceRes.CheckingId = melt_quote.CheckingId

	return invoiceRes, nil
}

type LndPayStatus struct {
	Preimage string
	Fee      cashu.Amount
	Status   PaymentStatus
}

func (l LndGrpcWallet) getPaymentStatus(ctx context.Context, invoice *zpay32.Invoice) (LndPayStatus, error) {
	ctx = metadata.AppendToOutgoingContext(ctx, "macaroon", l.macaroon)

	routerClient := routerrpc.NewRouterClient(l.grpcClient)

	var payStatus LndPayStatus
	hash := invoice.PaymentHash[:]

	paymentstatusRequest := routerrpc.TrackPaymentRequest{PaymentHash: hash} //nolint:exhaustruct_v5

	res, err := routerClient.TrackPaymentV2(ctx, &paymentstatusRequest)

	if err != nil {
		return payStatus, err
	}

	for {
		payment, err := res.Recv()
		if err != nil {
			return payStatus, err
		}
		switch payment.Status {
		case lnrpc.Payment_IN_FLIGHT:
			payStatus.Status = PENDING
			return payStatus, nil
		case lnrpc.Payment_FAILED:
			payStatus.Status = FAILED
			return payStatus, nil
		case lnrpc.Payment_SUCCEEDED:
			payStatus.Status = SETTLED
			payStatus.Preimage = payment.PaymentPreimage
			payStatus.Fee = cashu.Amount{Unit: cashu.Msat, Amount: uint64(payment.FeeMsat)}
			return payStatus, nil
		case lnrpc.Payment_INITIATED:
			payStatus.Status = PENDING
			return payStatus, nil
		default:
			continue
		}
	}
}

func (l LndGrpcWallet) CheckPayed(ctx context.Context, quote string, invoice *zpay32.Invoice, checkingId string) (PaymentStatus, string, cashu.Amount, error) {
	payStatus, err := l.getPaymentStatus(ctx, invoice)
	if err != nil {
		return FAILED, "", cashu.Amount{Unit: cashu.Sat, Amount: 0}, fmt.Errorf(`l.getPaymentStatus(quote) %w`, err)
	}

	return payStatus.Status, payStatus.Preimage, payStatus.Fee, nil
}

func (l LndGrpcWallet) getInvoiceStatus(invoice *zpay32.Invoice) (*lnrpc.Invoice, error) {
	ctx := metadata.AppendToOutgoingContext(context.Background(), "macaroon", l.macaroon)

	client := lnrpc.NewLightningClient(l.grpcClient)

	hash := invoice.PaymentHash[:]

	//nolint:exhaustruct_v5
	rhash := lnrpc.PaymentHash{
		RHash: hash,
	}

	invoiceStat, err := client.LookupInvoice(ctx, &rhash)

	if err != nil {
		return nil, err
	}

	return invoiceStat, nil
}

func (l LndGrpcWallet) CheckReceived(quote cashu.MintRequestDB, invoice *zpay32.Invoice) (PaymentStatus, string, error) {
	invoiceStatus, err := l.getInvoiceStatus(invoice)

	if err != nil {
		return FAILED, "", fmt.Errorf(`l.getInvoiceStatus(quote) %w`, err)
	}

	switch invoiceStatus.State {
	case lnrpc.Invoice_SETTLED:
		return SETTLED, hex.EncodeToString(invoiceStatus.RPreimage), nil
	case lnrpc.Invoice_CANCELED:
		return FAILED, hex.EncodeToString(invoiceStatus.RPreimage), nil

	case lnrpc.Invoice_OPEN:
		return PENDING, hex.EncodeToString(invoiceStatus.RPreimage), nil
	}
	return PENDING, "", nil
}

func convert_route_hints(routes [][]zpay32.HopHint) []*lnrpc.RouteHint {
	routehints := make([]*lnrpc.RouteHint, 0, len(routes))
	for _, route := range routes {
		hopHints := make([]*lnrpc.HopHint, 0, len(route))
		for _, hint := range route {
			hophint := lnrpc.HopHint{
				NodeId:                    hex.EncodeToString(hint.NodeID.SerializeCompressed()),
				ChanId:                    hint.ChannelID,
				FeeBaseMsat:               hint.FeeBaseMSat,
				FeeProportionalMillionths: hint.FeeProportionalMillionths,
				CltvExpiryDelta:           uint32(hint.CLTVExpiryDelta),
			}
			hopHints = append(hopHints, &hophint)
		}

		routehints = append(routehints, &lnrpc.RouteHint{
			HopHints: hopHints,
		})
	}
	return routehints
}

func getFeatureBits(features *lnwire.FeatureVector) []lnrpc.FeatureBit {
	invoiceFeatures := features.Features()
	featureBits := make([]lnrpc.FeatureBit, 0, len(invoiceFeatures))

	for k := range invoiceFeatures {
		feature := lnrpc.FeatureBit(int32(k))
		featureBits = append(featureBits, feature)
	}
	return featureBits
}

func (l LndGrpcWallet) QueryFees(invoice string, zpayInvoice *zpay32.Invoice, mpp bool, amount cashu.Amount) (FeesResponse, error) {
	ctx := metadata.AppendToOutgoingContext(context.Background(), "macaroon", l.macaroon)

	client := lnrpc.NewLightningClient(l.grpcClient)

	routeHints := convert_route_hints(zpayInvoice.RouteHints)

	featureBits := getFeatureBits(zpayInvoice.Features)

	queryAmount := amount
	err := queryAmount.To(cashu.Msat)
	if err != nil {
		return FeesResponse{}, fmt.Errorf("amount.To(cashu.Msat). %w", err)
	}

	//nolint:exhaustruct_v5
	queryRoutes := lnrpc.QueryRoutesRequest{
		PubKey:            hex.EncodeToString(zpayInvoice.Destination.SerializeCompressed()),
		RouteHints:        routeHints,
		DestFeatures:      featureBits,
		UseMissionControl: true,
		AmtMsat:           int64(queryAmount.Amount),
	}

	res, err := client.QueryRoutes(ctx, &queryRoutes)

	if err != nil {
		if isLndNoRouteError(err) {
			return FeesResponse{}, fmt.Errorf("client.QueryRoutes(ctx, &queryRoutes) %w", cashu.ErrPaymentNoRoute)
		}
		return FeesResponse{}, err
	}
	if res == nil {
		return FeesResponse{}, fmt.Errorf("no routes found")
	}

	// LND returns route fees in msats
	feeMsat := GetAverageRouteFee(res.Routes)
	feeAmount := cashu.Amount{Unit: cashu.Msat, Amount: feeMsat}
	convertErr := feeAmount.To(amount.Unit)
	if convertErr != nil {
		return FeesResponse{}, fmt.Errorf("feeAmount.To(amount.Unit): %w", convertErr)
	}

	feeAmount.Amount = GetFeeReserve(amount.Amount, feeAmount.Amount)

	hash := zpayInvoice.PaymentHash[:]

	feesResponse := FeesResponse{
		Fees:         feeAmount,
		AmountToSend: amount,
		CheckingId:   hex.EncodeToString(hash),
	}
	return feesResponse, nil
}

func (l LndGrpcWallet) RequestInvoice(amount cashu.Amount, description *string) (InvoiceResponse, error) {
	var response InvoiceResponse
	supported := l.VerifyUnitSupport(amount.Unit)
	if !supported {
		return response, fmt.Errorf("l.VerifyUnitSupport(amount.Unit): %w", cashu.ErrUnitNotSupported)
	}

	ctx := metadata.AppendToOutgoingContext(context.Background(), "macaroon", l.macaroon)

	client := lnrpc.NewLightningClient(l.grpcClient)

	err := amount.To(cashu.Msat)
	if err != nil {
		return response, fmt.Errorf(`amount.To(cashu.Sat) %w`, err)
	}

	var lndInvoice lnrpc.Invoice
	lndInvoice.ValueMsat = int64(amount.Amount)
	lndInvoice.Expiry = 900
	if description != nil {
		lndInvoice.Memo = *description
	}

	// Expiry time is 15 minutes
	res, err := client.AddInvoice(ctx, &lndInvoice)

	if err != nil {
		return response, err
	}

	response.Rhash = hex.EncodeToString(res.RHash)
	response.PaymentRequest = res.PaymentRequest
	response.CheckingId = hex.EncodeToString(res.RHash)

	return response, nil
}

func (l LndGrpcWallet) WalletBalance() (cashu.Amount, error) {
	ctx := metadata.AppendToOutgoingContext(context.Background(), "macaroon", l.macaroon)

	client := lnrpc.NewLightningClient(l.grpcClient)

	channelRequest := lnrpc.ChannelBalanceRequest{}

	balance, err := client.ChannelBalance(ctx, &channelRequest)

	if err != nil {
		return cashu.Amount{}, err
	}
	return cashu.Amount{Unit: cashu.Msat, Amount: balance.LocalBalance.GetMsat()}, nil
}

func (l LndGrpcWallet) Status(ctx context.Context) (NodeStatus, error) {
	ctx = metadata.AppendToOutgoingContext(ctx, "macaroon", l.macaroon)
	client := lnrpc.NewLightningClient(l.grpcClient)

	_, err := client.GetInfo(ctx, &lnrpc.GetInfoRequest{})
	if err != nil {
		return OFFLINE_STATUS, err
	}
	return ONLINE_STATUS, nil
}

func (f LndGrpcWallet) LightningType() Backend {
	return LNDGRPC
}

func (f LndGrpcWallet) GetNetwork() *chaincfg.Params {
	return &f.Network
}
func (f LndGrpcWallet) ActiveMPP() bool {
	return true
}
func (f LndGrpcWallet) VerifyUnitSupport(unit cashu.Unit) bool {
	switch unit {
	case cashu.Sat, cashu.Msat:
		return true
	default:
		return false
	}
}

func (f LndGrpcWallet) DescriptionSupport() bool {
	return true
}
