package lightning

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"math"
	"sync/atomic"
	"testing"
	"time"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/decred/dcrd/dcrec/secp256k1/v4"
	"github.com/decred/dcrd/dcrec/secp256k1/v4/ecdsa"

	"github.com/lescuer97/nutmix/api/cashu"
	cln "github.com/lescuer97/nutmix/internal/lightning/proto"
	"github.com/lightningnetwork/lnd/zpay32"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type clnPaymentNode struct {
	cln.UnimplementedNodeServer
	t        *testing.T
	invoice  *zpay32.Invoice
	pays     func() []*cln.ListpaysPays
	send     func(*cln.XpayRequest) (*cln.XpayResponse, error)
	preimage []byte
	quote    cashu.MeltRequestDB
	sends    atomic.Int32
}

func newCLNPaymentTest(t *testing.T) (CLNGRPCWallet, *clnPaymentNode) {
	t.Helper()
	preimage := bytes.Repeat([]byte{0xab}, 32)
	hash := sha256.Sum256(preimage)
	invoice, err := zpay32.NewInvoice(&chaincfg.MainNetParams, hash, time.Now(), zpay32.Amount(100000), zpay32.Description("CLN payment test"))
	if err != nil {
		t.Fatal(err)
	}
	key, err := secp256k1.GeneratePrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	request, err := invoice.Encode(zpay32.MessageSigner{SignCompact: func(msg []byte) ([]byte, error) {
		digest := sha256.Sum256(msg)
		return ecdsa.SignCompact(key, digest[:], true), nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	var quote cashu.MeltRequestDB
	quote.Request, quote.Quote, quote.CheckingId = request, "test-quote", hex.EncodeToString(hash[:])
	node := &clnPaymentNode{UnimplementedNodeServer: cln.UnimplementedNodeServer{}, t: t, invoice: invoice, quote: quote, preimage: preimage, pays: nil, send: nil, sends: atomic.Int32{}}
	conn := newStatusTestConn(t, func(s *grpc.Server) { cln.RegisterNodeServer(s, node) })
	return CLNGRPCWallet{grpcClient: conn, macaroon: "test", Network: chaincfg.MainNetParams}, node
}

func (n *clnPaymentNode) ListPays(_ context.Context, r *cln.ListpaysRequest) (*cln.ListpaysResponse, error) {
	if !bytes.Equal(r.PaymentHash, n.invoice.PaymentHash[:]) {
		n.t.Errorf("ListPays hash = %x, want %x", r.PaymentHash, n.invoice.PaymentHash[:])
	}
	var pays []*cln.ListpaysPays
	if n.pays != nil {
		pays = n.pays()
	}
	return &cln.ListpaysResponse{Pays: pays}, nil
}
func (n *clnPaymentNode) Xpay(_ context.Context, r *cln.XpayRequest) (*cln.XpayResponse, error) {
	n.sends.Add(1)
	if n.send == nil {
		n.t.Error("unexpected Xpay")
		return nil, status.Error(codes.Internal, "unexpected Xpay")
	}
	return n.send(r)
}
func (n *clnPaymentNode) attempt(state cln.ListpaysPays_ListpaysPaysStatus) *cln.ListpaysPays {
	var pay cln.ListpaysPays
	pay.Status, pay.PaymentHash = state, n.invoice.PaymentHash[:]
	return &pay
}

func (n *clnPaymentNode) completed(amount, sent *cln.Amount) *cln.ListpaysPays {
	pay := n.attempt(cln.ListpaysPays_COMPLETE)
	pay.Preimage, pay.AmountMsat, pay.AmountSentMsat = n.preimage, amount, sent
	return pay
}

func clnXpayResult(preimage []byte, amount, sent *cln.Amount) *cln.XpayResponse {
	return &cln.XpayResponse{PaymentPreimage: preimage, AmountMsat: amount, AmountSentMsat: sent, FailedParts: 0, SuccessfulParts: 1}
}
func TestCLNPayInvoiceXpay(t *testing.T) {
	for _, tc := range []struct {
		name             string
		principal, cap   cashu.Amount
		partial, capMsat uint64
		fee              cashu.Amount
	}{
		{"full", cashu.NewAmount(cashu.Sat, 100), cashu.NewAmount(cashu.Sat, 3), 0, 3000, cashu.NewAmount(cashu.Sat, 1)},
		{"partial sat", cashu.NewAmount(cashu.Sat, 12), cashu.NewAmount(cashu.Sat, 3), 12000, 3000, cashu.NewAmount(cashu.Sat, 1)},
		{"partial msat", cashu.NewAmount(cashu.Msat, 12003), cashu.NewAmount(cashu.Msat, 2001), 12003, 2001, cashu.NewAmount(cashu.Msat, 1007)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wallet, n := newCLNPaymentTest(t)
			n.send = func(r *cln.XpayRequest) (*cln.XpayResponse, error) {
				if r.Invstring != n.quote.Request || r.AmountMsat != nil || r.Maxfee.GetMsat() != tc.capMsat || (r.PartialMsat != nil) != (tc.partial != 0) || r.PartialMsat.GetMsat() != tc.partial {
					t.Errorf("unexpected Xpay request: %v", r)
				}
				principal := tc.partial
				if principal == 0 {
					principal = uint64(*n.invoice.MilliSat)
				}
				feeMsat := tc.fee.Amount
				if tc.fee.Unit == cashu.Sat {
					feeMsat *= 1000
				}
				return clnXpayResult(n.preimage, &cln.Amount{Msat: principal}, &cln.Amount{Msat: principal + feeMsat}), nil
			}
			got, err := wallet.PayInvoice(n.quote, n.invoice, tc.cap, tc.partial != 0, tc.principal)
			if err != nil || got.PaymentState != SETTLED || got.Preimage != hex.EncodeToString(n.preimage) || got.PaidFee != tc.fee || got.CheckingId != n.quote.CheckingId || n.sends.Load() != 1 {
				t.Fatalf("PayInvoice = %+v, %v; Xpay calls = %d", got, err, n.sends.Load())
			}
		})
	}
}

func TestCLNPaymentHistory(t *testing.T) {
	for _, complete := range []bool{false, true} {
		name := "failed then pending"
		if complete {
			name = "failed then complete"
		}
		t.Run(name, func(t *testing.T) {
			wallet, n := newCLNPaymentTest(t)
			active := n.attempt(cln.ListpaysPays_PENDING)
			wantState, wantPreimage := PENDING, ""
			if complete {
				active = n.completed(&cln.Amount{Msat: 12003}, &cln.Amount{Msat: 12401})
				wantState, wantPreimage = SETTLED, hex.EncodeToString(n.preimage)
			}
			n.pays = func() []*cln.ListpaysPays {
				return []*cln.ListpaysPays{n.attempt(cln.ListpaysPays_FAILED), active}
			}
			state, preimage, fee, err := wallet.CheckPayed(n.quote.Quote, n.invoice, n.quote.CheckingId)
			if err != nil || state != wantState || preimage != wantPreimage || (complete && fee != cashu.NewAmount(cashu.Msat, 398)) {
				t.Errorf("CheckPayed = %v, %q, %+v, %v", state, preimage, fee, err)
			}
			got, err := wallet.PayInvoice(n.quote, n.invoice, cashu.NewAmount(cashu.Sat, 2), false, cashu.NewAmount(cashu.Sat, 100))
			if complete && !errors.Is(err, ErrAlreadyPaid) || !complete && (err != nil || got.PaymentState != PENDING) || n.sends.Load() != 0 {
				t.Errorf("PayInvoice = %+v, %v; Xpay calls = %d", got, err, n.sends.Load())
			}
		})
	}
}

func TestCLNPaymentTimeoutThenSettled(t *testing.T) {
	wallet, n := newCLNPaymentTest(t)
	var settled atomic.Bool
	n.pays = func() []*cln.ListpaysPays {
		if settled.Load() {
			return []*cln.ListpaysPays{n.completed(&cln.Amount{Msat: 100000}, &cln.Amount{Msat: 100321})}
		}
		return nil
	}
	n.send = func(*cln.XpayRequest) (*cln.XpayResponse, error) {
		return nil, status.Error(codes.DeadlineExceeded, "payment result unavailable")
	}
	got, err := wallet.PayInvoice(n.quote, n.invoice, cashu.NewAmount(cashu.Sat, 2), false, cashu.NewAmount(cashu.Sat, 100))
	if got.PaymentState == SETTLED || got.PaymentState == FAILED || (err == nil && got.PaymentState != PENDING && got.PaymentState != UNKNOWN) {
		t.Fatalf("timeout reported as %+v, %v", got, err)
	}
	if got.CheckingId != n.quote.CheckingId {
		t.Fatalf("timeout CheckingId = %q, want %q", got.CheckingId, n.quote.CheckingId)
	}
	settled.Store(true)
	state, preimage, fee, err := wallet.CheckPayed(n.quote.Quote, n.invoice, got.CheckingId)
	if err != nil || state != SETTLED || preimage != hex.EncodeToString(n.preimage) || fee != cashu.NewAmount(cashu.Msat, 321) || n.sends.Load() != 1 {
		t.Fatalf("CheckPayed = %v, %q, %+v, %v; Xpay calls = %d", state, preimage, fee, err, n.sends.Load())
	}
}

func TestCLNPaymentInvalidAmounts(t *testing.T) {
	for _, tc := range []struct {
		name        string
		amount, cap cashu.Amount
	}{
		{"unsupported principal unit", cashu.NewAmount(cashu.USD, 5), cashu.NewAmount(cashu.Sat, 2)},
		{"unsupported cap unit", cashu.NewAmount(cashu.Sat, 5), cashu.NewAmount(cashu.EUR, 2)},
		{"principal conversion overflow", cashu.NewAmount(cashu.Sat, math.MaxUint64), cashu.NewAmount(cashu.Sat, 2)},
		{"cap conversion overflow", cashu.NewAmount(cashu.Sat, 5), cashu.NewAmount(cashu.Sat, math.MaxUint64)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wallet, n := newCLNPaymentTest(t)
			if _, err := wallet.PayInvoice(n.quote, n.invoice, tc.cap, true, tc.amount); err == nil {
				t.Error("PayInvoice accepted invalid amount")
			}
		})
	}
}

func TestCLNPaymentInvalidPreimage(t *testing.T) {
	for _, tc := range []struct {
		name     string
		preimage []byte
	}{
		{"missing", nil},
		{"wrong hash", bytes.Repeat([]byte{0xcd}, sha256.Size)},
	} {
		amount, sent := &cln.Amount{Msat: 100000}, &cln.Amount{Msat: 100321}
		t.Run(tc.name+"/Xpay", func(t *testing.T) {
			wallet, n := newCLNPaymentTest(t)
			n.send = func(*cln.XpayRequest) (*cln.XpayResponse, error) {
				return clnXpayResult(tc.preimage, amount, sent), nil
			}
			got, err := wallet.PayInvoice(n.quote, n.invoice, cashu.NewAmount(cashu.Sat, 2), false, cashu.NewAmount(cashu.Sat, 100))
			if err == nil || got.PaymentState == SETTLED || got.Preimage != "" || n.sends.Load() != 1 {
				t.Errorf("PayInvoice state = %v, preimage = %q, error = %v; Xpay calls = %d", got.PaymentState, got.Preimage, err, n.sends.Load())
			}
		})
		t.Run(tc.name+"/ListPays", func(t *testing.T) {
			wallet, n := newCLNPaymentTest(t)
			pay := n.completed(amount, sent)
			pay.Preimage = tc.preimage
			n.pays = func() []*cln.ListpaysPays { return []*cln.ListpaysPays{pay} }
			state, preimage, _, err := wallet.CheckPayed(n.quote.Quote, n.invoice, n.quote.CheckingId)
			if err == nil || state == SETTLED || preimage != "" {
				t.Errorf("CheckPayed state = %v, preimage = %q, error = %v", state, preimage, err)
			}
		})
	}
}

func TestCLNPaymentInvalidFee(t *testing.T) {
	for _, tc := range []struct {
		amount, sent *cln.Amount
		name         string
	}{
		{&cln.Amount{Msat: 100000}, &cln.Amount{Msat: 99999}, "underflow"},
		{nil, &cln.Amount{Msat: 100001}, "missing amount"},
		{&cln.Amount{Msat: 100000}, nil, "missing amount sent"},
	} {
		t.Run(tc.name+"/Xpay", func(t *testing.T) {
			wallet, n := newCLNPaymentTest(t)
			n.send = func(*cln.XpayRequest) (*cln.XpayResponse, error) {
				return clnXpayResult(n.preimage, tc.amount, tc.sent), nil
			}
			got, err := wallet.PayInvoice(n.quote, n.invoice, cashu.NewAmount(cashu.Sat, 2), false, cashu.NewAmount(cashu.Sat, 100))
			if err == nil || got.PaidFee.Amount != 0 || n.sends.Load() != 1 {
				t.Errorf("PayInvoice = %+v, %v; Xpay calls = %d", got, err, n.sends.Load())
			}
		})
		t.Run(tc.name+"/ListPays", func(t *testing.T) {
			wallet, n := newCLNPaymentTest(t)
			n.pays = func() []*cln.ListpaysPays { return []*cln.ListpaysPays{n.completed(tc.amount, tc.sent)} }
			_, _, fee, err := wallet.CheckPayed(n.quote.Quote, n.invoice, n.quote.CheckingId)
			if err == nil || fee.Amount != 0 {
				t.Errorf("CheckPayed fee = %+v, error = %v", fee, err)
			}
		})
	}
}
