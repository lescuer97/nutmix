package lightning

import (
	"context"
	"encoding/hex"
	"fmt"
	"math"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/lescuer97/nutmix/api/cashu"
	cln "github.com/lescuer97/nutmix/internal/lightning/proto"
	"github.com/lightningnetwork/lnd/zpay32"
	"google.golang.org/grpc/metadata"
)

func (l CLNGRPCWallet) QueryFees(_ string, invoice *zpay32.Invoice, _ bool, amount cashu.Amount) (FeesResponse, error) {
	if invoice == nil || invoice.PaymentHash == nil || invoice.Destination == nil {
		return FeesResponse{}, fmt.Errorf("missing CLN fee quote invoice, payment hash or destination")
	}
	if !l.VerifyUnitSupport(amount.Unit) || amount.Amount == 0 {
		return FeesResponse{}, fmt.Errorf("invalid CLN fee quote amount: %v", amount)
	}
	requested, err := toCLNAmount(amount)
	if err != nil {
		return FeesResponse{}, fmt.Errorf("convert CLN quote amount: %w", err)
	}
	delta := invoice.MinFinalCLTVExpiry()
	if delta > math.MaxUint32 {
		return FeesResponse{}, fmt.Errorf("invoice final CLTV overflows uint32: %d", delta)
	}
	ctx := metadata.AppendToOutgoingContext(context.Background(), "rune", l.macaroon)
	client := cln.NewNodeClient(l.grpcClient)
	info, err := client.Getinfo(ctx, &cln.GetinfoRequest{})
	if err != nil {
		return FeesResponse{}, fmt.Errorf("CLN getinfo: %w", err)
	}
	if _, err := btcec.ParsePubKey(info.GetId()); len(info.GetId()) != btcec.PubKeyBytesLenCompressed || err != nil {
		return FeesResponse{}, fmt.Errorf("CLN getinfo: invalid compressed node ID")
	}
	// Search up to 10%, with 5 sat of headroom for base fees on small payments.
	// This is a quote search limit, not a payment authorization or reserve floor.
	capMsat := max(requested.Msat/10, 5000)
	routes, err := client.GetRoutes(ctx, &cln.GetroutesRequest{
		Source:      info.Id,
		Destination: invoice.Destination.SerializeCompressed(),
		AmountMsat:  requested,
		Layers:      []string{"auto.localchans", "auto.sourcefree"},
		MaxfeeMsat:  &cln.Amount{Msat: capMsat},
		FinalCltv:   uint32(delta),
		Maxdelay:    nil,
		Maxparts:    nil,
	})
	if err != nil {
		return FeesResponse{}, fmt.Errorf("CLN getroutes: %w", err)
	}
	fee, err := clnRouteFee(routes, requested.Msat)
	if err != nil {
		return FeesResponse{}, err
	}
	if fee > capMsat {
		return FeesResponse{}, fmt.Errorf("CLN getroutes: fee %d exceeds search budget %d msat", fee, capMsat)
	}
	if amount.Unit == cashu.Sat {
		remainder := fee % 1000
		fee /= 1000
		if remainder != 0 {
			fee++
		}
	}
	return FeesResponse{
		Fees:         cashu.NewAmount(amount.Unit, max(fee, GetFeeReserve(amount.Amount, 0))),
		AmountToSend: amount,
		CheckingId:   hex.EncodeToString(invoice.PaymentHash[:]),
	}, nil
}

func clnRouteFee(response *cln.GetroutesResponse, requested uint64) (uint64, error) {
	var sent, delivered uint64
	for i, route := range response.GetRoutes() {
		part := route.GetAmountMsat().GetMsat()
		path := route.GetPath()
		if part == 0 || len(path) == 0 || path[0].GetAmountInMsat() == nil {
			return 0, fmt.Errorf("CLN getroutes: missing amount or first hop on route %d", i)
		}
		in := path[0].GetAmountInMsat().GetMsat()
		if in < part || in > math.MaxUint64-sent || part > requested-delivered {
			return 0, fmt.Errorf("CLN getroutes: invalid amounts on route %d", i)
		}
		sent += in
		delivered += part
	}
	if delivered != requested {
		return 0, fmt.Errorf("CLN getroutes: delivered %d msat, requested %d", delivered, requested)
	}
	return sent - delivered, nil
}
