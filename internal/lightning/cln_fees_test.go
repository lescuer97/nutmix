package lightning

import (
	"bytes"
	"context"
	"encoding/hex"
	"math"
	"net"
	"slices"
	"testing"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/lescuer97/nutmix/api/cashu"
	cln "github.com/lescuer97/nutmix/internal/lightning/proto"
	"github.com/lightningnetwork/lnd/zpay32"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
)

type feeNode struct {
	cln.UnimplementedNodeServer
	routes  func(*cln.GetroutesRequest) (*cln.GetroutesResponse, error)
	infoErr error
	source  []byte
}

func (n *feeNode) Getinfo(ctx context.Context, _ *cln.GetinfoRequest) (*cln.GetinfoResponse, error) {
	if !slices.Equal(metadata.ValueFromIncomingContext(ctx, "rune"), []string{"fee-rune"}) {
		return nil, status.Error(codes.Unauthenticated, "missing rune")
	}
	//nolint:exhaustruct_v5 // Only the source ID is used by the quote.
	return &cln.GetinfoResponse{Id: n.source}, n.infoErr
}
func (n *feeNode) GetRoutes(ctx context.Context, r *cln.GetroutesRequest) (*cln.GetroutesResponse, error) {
	if !slices.Equal(metadata.ValueFromIncomingContext(ctx, "rune"), []string{"fee-rune"}) {
		return nil, status.Error(codes.Unauthenticated, "missing rune")
	}
	return n.routes(r)
}
func feeWallet(t *testing.T, n *feeNode) CLNGRPCWallet {
	t.Helper()
	listener := bufconn.Listen(1 << 20)
	server := grpc.NewServer()
	cln.RegisterNodeServer(server, n)
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
	conn, err := grpc.NewClient("passthrough:///fee-test", grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return listener.DialContext(ctx) }))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := conn.Close(); err != nil {
			t.Error(err)
		}
	})
	//nolint:exhaustruct_v5 // No chain configuration needed.
	return CLNGRPCWallet{grpcClient: conn, macaroon: "fee-rune"}
}
func feePart(delivered, in uint64) *cln.GetroutesRoutes {
	//nolint:exhaustruct_v5 // Only include fee-relevant fields; the last hop is not the source amount.
	return &cln.GetroutesRoutes{AmountMsat: &cln.Amount{Msat: delivered}, Path: []*cln.GetroutesRoutesPath{{AmountInMsat: &cln.Amount{Msat: in}}, {AmountInMsat: &cln.Amount{Msat: delivered}}}}
}
func TestCLNQueryFees(t *testing.T) {
	_, source := btcec.PrivKeyFromBytes([]byte{1})
	_, dest := btcec.PrivKeyFromBytes([]byte{2})
	hash := [32]byte{0xac, 0x01}
	//nolint:exhaustruct_v5 // The caller supplies the amount, including for partial payments.
	invoice := &zpay32.Invoice{Destination: dest, PaymentHash: &hash}
	zpay32.CLTVExpiry(73)(invoice)
	for _, tc := range []struct {
		name            string
		amount          cashu.Amount
		msat, fee, want uint64
		partial         bool
	}{
		{"sat split rounded once", cashu.NewAmount(cashu.Sat, 100), 100000, 2002, 3, false},
		{"msat exact partial", cashu.NewAmount(cashu.Msat, 100003), 100003, 1501, 1501, true},
		{"minimum reserve", cashu.NewAmount(cashu.Sat, 300), 300000, 0, 3, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			node := &feeNode{UnimplementedNodeServer: cln.UnimplementedNodeServer{}, source: source.SerializeCompressed(), infoErr: nil, routes: func(r *cln.GetroutesRequest) (*cln.GetroutesResponse, error) {
				if !bytes.Equal(r.Source, source.SerializeCompressed()) || !bytes.Equal(r.Destination, dest.SerializeCompressed()) || r.AmountMsat.GetMsat() != tc.msat || r.FinalCltv != 73 || !slices.Equal(r.Layers, []string{"auto.localchans", "auto.sourcefree"}) || r.MaxfeeMsat.GetMsat() <= tc.msat/100 {
					return nil, status.Error(codes.InvalidArgument, "incorrect getroutes parameters")
				}
				part := tc.msat / 2
				return &cln.GetroutesResponse{ProbabilityPpm: 0, Routes: []*cln.GetroutesRoutes{feePart(part, part+tc.fee/2), feePart(tc.msat-part, tc.msat-part+tc.fee-tc.fee/2)}}, nil
			}}
			got, err := feeWallet(t, node).QueryFees("", invoice, tc.partial, tc.amount)
			if err != nil || got.AmountToSend != tc.amount || got.Fees != cashu.NewAmount(tc.amount.Unit, tc.want) || got.CheckingId != hex.EncodeToString(hash[:]) {
				t.Fatalf("quote = %+v, err = %v", got, err)
			}
		})
	}
}

func TestCLNQueryFeesRejectsBadResponses(t *testing.T) {
	_, key := btcec.PrivKeyFromBytes([]byte{1})
	//nolint:exhaustruct_v5
	invoice := &zpay32.Invoice{Destination: key, PaymentHash: new([32]byte)}
	rpcErr := status.Error(codes.Unavailable, "node unavailable")
	noAmount := feePart(1, 1)
	noAmount.AmountMsat = nil
	noPath := feePart(1, 1)
	noPath.Path = nil
	noIn := feePart(1, 1)
	noIn.Path[0].AmountInMsat = nil
	for _, tc := range []struct {
		name              string
		parts             []*cln.GetroutesRoutes
		infoErr, routeErr error
		source            []byte
	}{
		{"getinfo error", nil, rpcErr, nil, nil}, {"invalid source", nil, nil, nil, []byte{2}},
		{"getroutes error", nil, nil, rpcErr, key.SerializeCompressed()},
		{"empty", nil, nil, nil, key.SerializeCompressed()},
		{"missing amount", []*cln.GetroutesRoutes{noAmount}, nil, nil, key.SerializeCompressed()},
		{"missing path", []*cln.GetroutesRoutes{noPath}, nil, nil, key.SerializeCompressed()},
		{"missing input", []*cln.GetroutesRoutes{noIn}, nil, nil, key.SerializeCompressed()},
		{"negative fee", []*cln.GetroutesRoutes{feePart(100, 99)}, nil, nil, key.SerializeCompressed()},
		{"short delivery", []*cln.GetroutesRoutes{feePart(99, 99)}, nil, nil, key.SerializeCompressed()},
		{"excess delivery", []*cln.GetroutesRoutes{feePart(101, 101)}, nil, nil, key.SerializeCompressed()},
		{"sent overflow", []*cln.GetroutesRoutes{feePart(1, math.MaxUint64), feePart(99, 100)}, nil, nil, key.SerializeCompressed()},
		{"over budget", []*cln.GetroutesRoutes{feePart(100, 10000)}, nil, nil, key.SerializeCompressed()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			node := &feeNode{UnimplementedNodeServer: cln.UnimplementedNodeServer{}, source: tc.source, infoErr: tc.infoErr, routes: func(*cln.GetroutesRequest) (*cln.GetroutesResponse, error) {
				if tc.source == nil || len(tc.source) != 33 {
					t.Error("unexpected GetRoutes after invalid Getinfo")
				}
				return &cln.GetroutesResponse{ProbabilityPpm: 0, Routes: tc.parts}, tc.routeErr
			}}
			got, err := feeWallet(t, node).QueryFees("", invoice, false, cashu.NewAmount(cashu.Msat, 100))
			var empty FeesResponse
			if err == nil || got != empty {
				t.Fatalf("unexpected quote %+v, err = %v", got, err)
			}
			if (tc.infoErr != nil || tc.routeErr != nil) && status.Code(err) != codes.Unavailable {
				t.Fatalf("lost RPC error: %v", err)
			}
		})
	}
}
