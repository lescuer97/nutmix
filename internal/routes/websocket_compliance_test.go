package routes

import (
	"context"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/jackc/pgx/v5"
	"github.com/lescuer97/nutmix/api/cashu"
	"github.com/lescuer97/nutmix/internal/database"
	m "github.com/lescuer97/nutmix/internal/mint"
)

type websocketComplianceDB struct{ database.MintDB }

func (websocketComplianceDB) GetTx(context.Context) (pgx.Tx, error)  { return nil, nil }
func (websocketComplianceDB) Commit(context.Context, pgx.Tx) error   { return nil }
func (websocketComplianceDB) Rollback(context.Context, pgx.Tx) error { return nil }
func (websocketComplianceDB) GetProofsFromSecretCurve(context.Context, pgx.Tx, []cashu.WrappedPublicKey) (cashu.Proofs, error) {
	return nil, nil
}

func newWebsocketComplianceServer(t *testing.T) (func() *websocket.Conn, *m.Mint) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	observer := &m.Observer{Proofs: map[string][]m.ProofWatchChannel{}, MintQuote: map[string][]m.MintQuoteChannel{}, MeltQuote: map[string][]m.MeltQuoteChannel{}} //nolint:exhaustruct_v5 // Other observer maps are unrelated to websocket subscriptions.
	mint := &m.Mint{MintDB: websocketComplianceDB{}, Observer: observer}                                                                                            //nolint:exhaustruct_v5 // Only the database and observer are used by these route tests.
	router := gin.New()
	v1WebSocketRoute(router, mint)
	server := httptest.NewServer(router)
	t.Cleanup(server.Close)
	url := "ws" + strings.TrimPrefix(server.URL, "http") + "/v1/ws"
	dial := func() *websocket.Conn {
		conn, response, err := websocket.DefaultDialer.Dial(url, nil)
		if response != nil && response.Body != nil {
			_ = response.Body.Close()
		}
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		return conn
	}
	return dial, mint
}

func wsRequest(id int, sub string, filters []string) cashu.WsRequest {
	return cashu.WsRequest{JsonRpc: "2.0", Method: cashu.Subcribe, Id: id, Params: cashu.WebRequestParams{Payload: nil, Kind: cashu.ProofStateWs, SubId: sub, Filters: filters}}
}

func subscribeProof(t *testing.T, conn *websocket.Conn, id int, sub, filter string) {
	t.Helper()
	writeWSRequest(t, conn, wsRequest(id, sub, []string{filter}))
	if got := readWSMessage(t, conn); got["error"] != nil {
		t.Fatalf("subscribe %q: %#v", sub, got)
	}
	readWSMessage(t, conn) // initial snapshot
}

func writeWSRequest(t *testing.T, conn *websocket.Conn, req cashu.WsRequest) {
	t.Helper()
	if err := conn.WriteJSON(req); err != nil {
		t.Fatal(err)
	}
}

func readWSMessage(t *testing.T, conn *websocket.Conn) map[string]any {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	var msg map[string]any
	if err := conn.ReadJSON(&msg); err != nil {
		t.Fatalf("reading websocket message: %v", err)
	}
	return msg
}

func proofFilter() string {
	_, pub := btcec.PrivKeyFromBytes([]byte{1})
	return (cashu.WrappedPublicKey{PublicKey: pub}).ToHex()
}

func TestWebsocketMultipleSubscriptionsAndUnsubscribe(t *testing.T) {
	dial, mint := newWebsocketComplianceServer(t)
	conn := dial()
	filter := proofFilter()
	for i, id := range []string{"one", "two"} {
		subscribeProof(t, conn, i+1, id, filter)
	}
	// Identically filtered subscriptions each receive their own update.
	_, pub := btcec.PrivKeyFromBytes([]byte{1})
	mint.Observer.SendProofsEvent(cashu.Proofs{{Y: cashu.WrappedPublicKey{PublicKey: pub}, C: cashu.WrappedPublicKey{PublicKey: nil}, Quote: nil, Id: "", Secret: "", Witness: "", State: "", Amount: 0, SeenAt: 0}})
	ids := map[string]bool{}
	for i := 0; i < 2; i++ {
		msg := readWSMessage(t, conn)
		params, ok := msg["params"].(map[string]any)
		if !ok {
			t.Fatalf("event params have unexpected type: %#v", msg["params"])
		}
		subID, ok := params["subId"].(string)
		if !ok {
			t.Fatalf("event subscription ID has unexpected type: %#v", params["subId"])
		}
		ids[subID] = true
	}
	if !ids["one"] || !ids["two"] {
		t.Fatalf("events missing subscriptions: %#v", ids)
	}
	writeWSRequest(t, conn, cashu.WsRequest{JsonRpc: "2.0", Method: cashu.Unsubcribe, Id: 3, Params: cashu.WebRequestParams{Payload: nil, Kind: "", SubId: "one", Filters: nil}})
	if readWSMessage(t, conn)["id"] != float64(3) {
		t.Fatal("unsubscribe not acknowledged")
	}
	mint.Observer.Lock()
	remaining := len(mint.Observer.Proofs[filter])
	mint.Observer.Unlock()
	if remaining != 1 {
		t.Fatalf("unsubscribe did not detach its watch: %d remain", remaining)
	}
}

func TestWebsocketConnectionScopedIDsAndLimits(t *testing.T) {
	dial, _ := newWebsocketComplianceServer(t)
	first, second := dial(), dial()
	filter := proofFilter()
	for _, c := range []*websocket.Conn{first, second} {
		subscribeProof(t, c, 1, "same", filter)
	}
	// Fill to the per-connection subscription cap, verify rejection does not
	// close the socket, then release a slot and accept a replacement.
	for i := 1; i < maxSubscriptionsPerConnection; i++ {
		subscribeProof(t, first, i+1, fmt.Sprintf("s%d", i), filter)
	}
	writeWSRequest(t, first, wsRequest(40, "overflow", []string{filter}))
	if readWSMessage(t, first)["error"] == nil {
		t.Fatal("subscription limit not enforced")
	}
	writeWSRequest(t, first, cashu.WsRequest{JsonRpc: "2.0", Method: cashu.Unsubcribe, Id: 41, Params: cashu.WebRequestParams{Payload: nil, Kind: "", SubId: "same", Filters: nil}})
	readWSMessage(t, first)
	subscribeProof(t, first, 42, "replacement", filter)
}

func TestWebsocketFailedSnapshotReleasesSubscription(t *testing.T) {
	dial, _ := newWebsocketComplianceServer(t)
	conn := dial()
	writeWSRequest(t, conn, wsRequest(1, "retry", []string{"not-a-public-key"}))
	if got := readWSMessage(t, conn); got["error"] == nil {
		t.Fatalf("invalid snapshot filter was accepted: %#v", got)
	}
	subscribeProof(t, conn, 2, "retry", proofFilter())
}

func TestWebsocketFilterLimitAndUnsubscribeRelease(t *testing.T) {
	dial, _ := newWebsocketComplianceServer(t)
	conn := dial()
	filters := make([]string, 0, maxFiltersPerConnection)
	for i := 1; i <= maxFiltersPerConnection; i++ {
		priv := make([]byte, 32)
		priv[30], priv[31] = byte(i>>8), byte(i)
		_, pub := btcec.PrivKeyFromBytes(priv)
		filters = append(filters, (cashu.WrappedPublicKey{PublicKey: pub}).ToHex())
	}
	for i := 0; i < len(filters); i += 6 {
		end := min(i+6, len(filters))
		batch := append([]string(nil), filters[i:end]...)
		if i == 0 {
			batch = append(batch, batch[0])
		}
		writeWSRequest(t, conn, wsRequest(i+1, fmt.Sprintf("batch-%d", i), batch))
		if got := readWSMessage(t, conn); got["error"] != nil {
			t.Fatalf("valid filter batch rejected: %#v", got)
		}
		for range filters[i:end] {
			readWSMessage(t, conn)
		}
	}
	writeWSRequest(t, conn, wsRequest(90, "overflow", []string{filters[0]}))
	if got := readWSMessage(t, conn); got["error"] == nil {
		t.Fatal("filter limit was not enforced")
	}
	writeWSRequest(t, conn, cashu.WsRequest{JsonRpc: "2.0", Method: cashu.Unsubcribe, Id: 91, Params: cashu.WebRequestParams{Payload: nil, Kind: "", SubId: "batch-0", Filters: nil}})
	readWSMessage(t, conn)
	subscribeProof(t, conn, 90, "replacement", filters[0])
}

func TestWebsocketDisconnectDetachesOnlyThatConnection(t *testing.T) {
	dial, mint := newWebsocketComplianceServer(t)
	first, second := dial(), dial()
	filter := proofFilter()
	for _, conn := range []*websocket.Conn{first, second} {
		subscribeProof(t, conn, 1, "same", filter)
	}
	_ = first.Close()
	deadline := time.Now().Add(2 * time.Second)
	for {
		mint.Observer.Lock()
		remaining := len(mint.Observer.Proofs[filter])
		mint.Observer.Unlock()
		if remaining == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("disconnect left stale watch: %d remain", remaining)
		}
		time.Sleep(time.Millisecond)
	}
	_, pub := btcec.PrivKeyFromBytes([]byte{1})
	mint.Observer.SendProofsEvent(cashu.Proofs{{Y: cashu.WrappedPublicKey{PublicKey: pub}, C: cashu.WrappedPublicKey{PublicKey: nil}, Quote: nil, Id: "", Secret: "", Witness: "", State: "", Amount: 0, SeenAt: 0}})
	msg := readWSMessage(t, second)
	params, ok := msg["params"].(map[string]any)
	if !ok {
		t.Fatalf("event params have unexpected type: %#v", msg["params"])
	}
	got, ok := params["subId"].(string)
	if !ok || got != "same" {
		t.Fatalf("other connection lost subscription: %v", got)
	}
}
