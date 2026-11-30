package mint

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"sync"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/gorilla/websocket"
	"github.com/lescuer97/nutmix/api/cashu"
)

// SubscriptionSnapshot contains the initial persisted state and only events
// committed after that state was read. The caller owns forwarding and removal.
type SubscriptionSnapshot struct {
	Proofs   chan cashu.Proof
	Mint     chan cashu.MintRequestDB
	Melt     chan cashu.MeltRequestDB
	Payloads []any
}

// SnapshotAndWatch takes the route's normalized, deduplicated filters. It
// installs no watchers unless every fresh persisted snapshot succeeds.
func (m *Mint) SnapshotAndWatch(ctx context.Context, kind cashu.SubscriptionKind, filters []string, owner string) (SubscriptionSnapshot, error) {
	var snapshot SubscriptionSnapshot
	refreshedMelts := make(map[string]cashu.MeltRequestDB)
	meltOps := make(map[string]*meltOperation)
	defer func() {
		for _, op := range meltOps {
			m.endMeltOperation(op)
		}
	}()
	keys := make([]cashu.WrappedPublicKey, 0, len(filters))
	for _, filter := range filters {
		if filter == "" {
			return snapshot, fmt.Errorf("empty filter")
		}
		switch kind {
		case cashu.ProofStateWs:
			b, err := hex.DecodeString(filter)
			if err != nil {
				return snapshot, err
			}
			key, err := btcec.ParsePubKey(b)
			if err != nil {
				return snapshot, err
			}
			keys = append(keys, cashu.WrappedPublicKey{PublicKey: key})
		case cashu.Bolt11MintQuote, cashu.Bolt11MeltQuote:
		default:
			return snapshot, fmt.Errorf("invalid subscription kind")
		}
	}
	// Network refreshes may publish to existing subscribers, but never to this
	// new subscription. Their return values may be stale by lock acquisition.
	for _, filter := range filters {
		switch kind {
		case cashu.Bolt11MintQuote:
			if _, err := m.RefreshMintQuoteStatus(ctx, filter, Bolt11); err != nil {
				return snapshot, err
			}
		case cashu.Bolt11MeltQuote:
			if _, exists := meltOps[filter]; exists {
				continue
			}
			op := m.beginMeltOperation(filter)
			meltOps[filter] = op
			quote, err := m.refreshMeltQuoteStateForOperation(ctx, filter, op)
			if err != nil {
				return snapshot, err
			}
			refreshedMelts[filter] = quote
		}
	}
	m.transitionMu.Lock()
	defer m.transitionMu.Unlock()
	if m.Observer == nil {
		return snapshot, fmt.Errorf("observer unavailable")
	}
	if kind == cashu.ProofStateWs {
		states, err := CheckProofState(ctx, m, keys)
		if err != nil {
			return snapshot, err
		}
		for _, state := range states {
			snapshot.Payloads = append(snapshot.Payloads, state)
		}
	} else {
		tx, err := m.MintDB.GetTx(ctx)
		if err != nil {
			return snapshot, err
		}
		defer func() { _ = m.MintDB.Rollback(ctx, tx) }()
		for _, filter := range filters {
			if kind == cashu.Bolt11MintQuote {
				quote, err := m.MintDB.GetMintRequestById(tx, filter)
				if err != nil {
					return snapshot, err
				}
				snapshot.Payloads = append(snapshot.Payloads, quote.PostMintQuoteBolt11Response())
			} else {
				quote, err := m.MintDB.GetMeltRequestById(tx, filter)
				if err != nil {
					return snapshot, err
				}
				if refreshed := refreshedMelts[filter]; meltOps[filter].currentLocked() &&
					quote.State == cashu.PAID && sameMeltSettlement(quote, refreshed) {
					quote.Change = refreshed.Change
				}
				snapshot.Payloads = append(snapshot.Payloads, quote.GetPostMeltQuoteResponse())
			}
		}
		if err := m.MintDB.Commit(ctx, tx); err != nil {
			return snapshot, err
		}
	}
	switch kind {
	case cashu.ProofStateWs:
		snapshot.Proofs = make(chan cashu.Proof, 64)
		for _, filter := range filters {
			m.Observer.AddProofWatch(filter, ProofWatchChannel{Channel: snapshot.Proofs, SubId: owner})
		}
	case cashu.Bolt11MintQuote:
		snapshot.Mint = make(chan cashu.MintRequestDB, 64)
		for _, filter := range filters {
			m.Observer.AddMintWatch(filter, MintQuoteChannel{Channel: snapshot.Mint, SubId: owner})
		}
	case cashu.Bolt11MeltQuote:
		snapshot.Melt = make(chan cashu.MeltRequestDB, 64)
		for _, filter := range filters {
			m.Observer.AddMeltWatch(filter, MeltQuoteChannel{Channel: snapshot.Melt, SubId: owner})
		}
	}
	return snapshot, nil
}

type ProofWatchChannel struct {
	Channel chan cashu.Proof
	SubId   string
}

type MintQuoteChannel struct {
	Channel chan cashu.MintRequestDB
	SubId   string
}

type MeltQuoteChannel struct {
	Channel chan cashu.MeltRequestDB
	SubId   string
}

type Observer struct {
	Proofs    map[string][]ProofWatchChannel
	MintQuote map[string][]MintQuoteChannel
	MeltQuote map[string][]MeltQuoteChannel
	sync.Mutex
}

func (o *Observer) AddProofWatch(y string, proofChan ProofWatchChannel) {
	o.Lock()
	defer o.Unlock()
	val, exists := o.Proofs[y]

	if exists {
		val = append(val, proofChan)
		o.Proofs[y] = val
	} else {
		o.Proofs[y] = []ProofWatchChannel{proofChan}
	}
}
func (o *Observer) AddMintWatch(quote string, mintChan MintQuoteChannel) {
	o.Lock()
	defer o.Unlock()
	val, exists := o.MintQuote[quote]

	if exists {
		val = append(val, mintChan)
		o.MintQuote[quote] = val
	} else {
		o.MintQuote[quote] = []MintQuoteChannel{mintChan}
	}
}
func (o *Observer) AddMeltWatch(quote string, meltChan MeltQuoteChannel) {
	o.Lock()
	defer o.Unlock()
	val, exists := o.MeltQuote[quote]

	if exists {
		val = append(val, meltChan)
		o.MeltQuote[quote] = val
	} else {
		o.MeltQuote[quote] = []MeltQuoteChannel{meltChan}
	}
}

func (o *Observer) RemoveWatch(subId string) {
	o.Lock()
	defer o.Unlock()

	for key, proofWatchArray := range o.Proofs {
		kept := slices.DeleteFunc(proofWatchArray, func(w ProofWatchChannel) bool { return w.SubId == subId })
		if len(kept) == 0 {
			delete(o.Proofs, key)
		} else {
			o.Proofs[key] = kept
		}
	}

	for key, mintWatchArray := range o.MintQuote {
		kept := slices.DeleteFunc(mintWatchArray, func(w MintQuoteChannel) bool { return w.SubId == subId })
		if len(kept) == 0 {
			delete(o.MintQuote, key)
		} else {
			o.MintQuote[key] = kept
		}
	}

	for key, meltWatchArray := range o.MeltQuote {
		kept := slices.DeleteFunc(meltWatchArray, func(w MeltQuoteChannel) bool { return w.SubId == subId })
		if len(kept) == 0 {
			delete(o.MeltQuote, key)
		} else {
			o.MeltQuote[key] = kept
		}
	}
}

func (o *Observer) SendProofsEvent(proofs cashu.Proofs) {
	o.Lock()
	defer o.Unlock()

	for _, proof := range proofs {
		watchArray, exists := o.Proofs[proof.Y.ToHex()]
		if exists {
			for _, v := range watchArray {
				// ponytail: drop events for slow subscribers; clients can refresh state.
				select {
				case v.Channel <- proof:
				default:
				}
			}
		}
	}
}

func (o *Observer) SendMeltEvent(melt cashu.MeltRequestDB) {
	o.Lock()
	defer o.Unlock()

	watchArray, exists := o.MeltQuote[melt.Quote]
	if exists {
		for _, v := range watchArray {
			select {
			case v.Channel <- melt:
			default:
			}
		}
	}
}

func (o *Observer) SendMintEvent(mint cashu.MintRequestDB) {
	o.Lock()
	defer o.Unlock()

	watchArray, exists := o.MintQuote[mint.Quote]
	if exists {
		for _, v := range watchArray {
			select {
			case v.Channel <- mint:
			default:
			}
		}
	}
}

func SendJson(conn *websocket.Conn, content any) error {
	contentToSend, err := json.Marshal(content)
	if err != nil {
		return err
	}

	err = conn.WriteMessage(websocket.TextMessage, contentToSend)
	if err != nil {
		return err
	}

	return nil
}
