package routes

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/lescuer97/nutmix/api/cashu"
	m "github.com/lescuer97/nutmix/internal/mint"
)

var ErrAlreadySubscribed = errors.New("filter already subscribed")

const (
	maxSubscriptionsPerConnection = 32
	maxFiltersPerConnection       = 128
)

type subscription struct {
	done    chan struct{}
	stopped chan struct{}
	owner   string
	filters int
}

func checkOrigin(r *http.Request) bool { return true }

func v1WebSocketRoute(r *gin.Engine, mint *m.Mint) {
	v1 := r.Group("/v1")
	//nolint:exhaustruct_v5
	upgrader := websocket.Upgrader{ReadBufferSize: 4096, WriteBufferSize: 4096, CheckOrigin: checkOrigin}
	v1.GET("/ws", func(c *gin.Context) {
		conn, err := upgrader.Upgrade(c.Writer, c.Request, nil)
		if err != nil {
			slog.Warn("websocket upgrade failed", slog.Any("error", err))
			return
		}
		connContext, cancelConn := context.WithCancel(context.WithoutCancel(c.Request.Context()))
		conn.SetReadLimit(1024)
		var writeMu sync.Mutex
		send := func(v any) error {
			writeMu.Lock()
			defer writeMu.Unlock()
			_ = conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
			return m.SendJson(conn, v)
		}
		notify := func(id string, payload any) error {
			err := send(cashu.WsNotification{JsonRpc: "2.0", Method: cashu.Subcribe, Params: cashu.WebRequestParams{Payload: payload, Kind: "", SubId: id, Filters: nil}, Id: 0})
			if err != nil {
				_ = conn.Close()
			}
			return err
		}
		subs := make(map[string]*subscription)
		filterCount := 0
		stop := func(id string) {
			s, ok := subs[id]
			if !ok {
				return
			}
			mint.Observer.RemoveWatch(s.owner)
			close(s.done)
			<-s.stopped
			delete(subs, id)
			filterCount -= s.filters
		}
		defer func() {
			cancelConn()
			_ = conn.Close()
			for id := range subs {
				stop(id)
			}
		}()
		for {
			var req cashu.WsRequest
			if err := conn.ReadJSON(&req); err != nil {
				return
			}
			if req.JsonRpc != "2.0" {
				if send(cashu.WsError{JsonRpc: "2.0", Error: cashu.ErrorMsg{Code: -32600, Message: "Invalid Request"}, Id: req.Id}) != nil {
					return
				}
				continue
			}
			if req.Method == cashu.Unsubcribe {
				stop(req.Params.SubId)
				if send(cashu.WsResponse{JsonRpc: "2.0", Id: req.Id, Result: cashu.WsResponseResult{Status: "OK", SubId: req.Params.SubId}}) != nil {
					return
				}
				continue
			}
			if req.Method != cashu.Subcribe {
				if send(cashu.WsError{JsonRpc: "2.0", Error: cashu.ErrorMsg{Code: -32601, Message: "Method not found"}, Id: req.Id}) != nil {
					return
				}
				continue
			}
			id := req.Params.SubId
			if id == "" || len(req.Params.Filters) == 0 {
				if send(cashu.WsError{JsonRpc: "2.0", Error: cashu.ErrorMsg{Code: -32602, Message: "Invalid params"}, Id: req.Id}) != nil {
					return
				}
				continue
			}
			if _, ok := subs[id]; ok || len(subs) >= maxSubscriptionsPerConnection {
				if send(cashu.WsError{JsonRpc: "2.0", Error: cashu.ErrorMsg{Code: -32602, Message: "Subscription limit exceeded"}, Id: req.Id}) != nil {
					return
				}
				continue
			}
			switch req.Params.Kind {
			case cashu.ProofStateWs, cashu.Bolt11MintQuote, cashu.Bolt11MeltQuote:
			default:
				if send(cashu.WsError{JsonRpc: "2.0", Error: cashu.ErrorMsg{Code: -32602, Message: "Invalid params"}, Id: req.Id}) != nil {
					return
				}
				continue
			}
			filters := make([]string, 0, len(req.Params.Filters))
			seen := make(map[string]bool, len(req.Params.Filters))
			invalid := false
			for _, f := range req.Params.Filters {
				if f == "" {
					invalid = true
					continue
				}
				if req.Params.Kind == cashu.ProofStateWs {
					f = strings.ToLower(f)
				}
				if !seen[f] {
					seen[f] = true
					filters = append(filters, f)
				}
			}
			if invalid || len(filters) == 0 || len(filters) > maxFiltersPerConnection-filterCount {
				if send(cashu.WsError{JsonRpc: "2.0", Error: cashu.ErrorMsg{Code: -32602, Message: "Invalid params or filter limit exceeded"}, Id: req.Id}) != nil {
					return
				}
				continue
			}
			req.Params.Filters = filters
			owner := fmt.Sprintf("%p:%s", conn, id)
			ctx, cancel := context.WithTimeout(connContext, 15*time.Second)
			snapshot, err := mint.SnapshotAndWatch(ctx, req.Params.Kind, filters, owner)
			cancel()
			if err != nil {
				if send(cashu.WsError{JsonRpc: "2.0", Error: cashu.ErrorMsg{Code: -32602, Message: "Invalid params"}, Id: req.Id}) != nil {
					return
				}
				continue
			}
			s := &subscription{owner: owner, done: make(chan struct{}), stopped: make(chan struct{}), filters: len(filters)}
			subs[id] = s
			filterCount += len(filters)
			ready := make(chan struct{})
			go func(id string, s *subscription) {
				defer close(s.stopped)
				select {
				case <-s.done:
					return
				case <-ready:
				}
				for {
					select {
					case <-s.done:
						return
					case v := <-snapshot.Proofs:
						if notify(id, cashu.CheckState{Y: v.Y, State: v.State, Witness: &v.Witness}) != nil {
							return
						}
					case v := <-snapshot.Mint:
						if notify(id, v.PostMintQuoteBolt11Response()) != nil {
							return
						}
					case v := <-snapshot.Melt:
						if notify(id, v.GetPostMeltQuoteResponse()) != nil {
							return
						}
					}
				}
			}(id, s)
			if send(cashu.WsResponse{JsonRpc: "2.0", Id: req.Id, Result: cashu.WsResponseResult{Status: "OK", SubId: id}}) != nil {
				return
			}
			for _, payload := range snapshot.Payloads {
				if notify(id, payload) != nil {
					return
				}
			}
			close(ready)
		}
	})
}
