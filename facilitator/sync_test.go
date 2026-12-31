package main

import (
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"
)

type rpcErr struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// fakeNode answers the nth eth_sendRawTransactionSync call with sync[n] (nil = receipt, code 0 =
// drop the connection). A lookup by hash finds the receipt from the second try on.
type fakeNode struct {
	mu      sync.Mutex
	sync    []*rpcErr
	raws    []string
	lookups int
	plain   int

	noReceipt bool // a lookup never finds a receipt
	dropPlain int  // drop the connection of this many eth_sendRawTransaction calls
	plainRaws []string
	refuse    []*rpcErr // the nth eth_sendRawTransaction call is refused with refuse[n]
}

func (f *fakeNode) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var q struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Params []any           `json:"params"`
	}
	json.NewDecoder(r.Body).Decode(&q)
	f.mu.Lock()
	defer f.mu.Unlock()
	out := map[string]any{"jsonrpc": "2.0", "id": q.ID}
	receipt := &types.Receipt{Status: 1, Logs: []*types.Log{}, GasUsed: 21000, BlockNumber: big.NewInt(1)}
	switch q.Method {
	case methodSendSync:
		e := f.sync[len(f.raws)]
		f.raws = append(f.raws, q.Params[0].(string))
		if e != nil && e.Code == 0 {
			panic(http.ErrAbortHandler)
		}
		if e != nil {
			out["error"] = e
		} else {
			out["result"] = receipt
		}
	case "eth_getTransactionReceipt":
		f.lookups++
		out["result"] = nil
		if f.lookups > 1 && !f.noReceipt {
			out["result"] = receipt
		}
	case "eth_sendRawTransaction":
		f.plain++
		f.plainRaws = append(f.plainRaws, q.Params[0].(string))
		if f.plain <= f.dropPlain {
			panic(http.ErrAbortHandler)
		}
		if f.plain <= len(f.refuse) && f.refuse[f.plain-1] != nil {
			out["error"] = f.refuse[f.plain-1]
		} else {
			out["result"] = common.Hash{}
		}
	default:
		out["result"] = nil
	}
	w.Header().Set("content-type", "application/json")
	json.NewEncoder(w).Encode(out)
}

func setup(t *testing.T, f *fakeNode) (*SyncSender, *types.Transaction) {
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	rc, err := rpc.Dial(srv.URL)
	must(err)
	c := &Chain{rpc: rc, eth: ethclient.NewClient(rc), chainID: big.NewInt(1), signer: types.LatestSignerForChainID(big.NewInt(1))}
	tx, err := types.SignNewTx(deriveKey("t", 0), c.signer, &types.DynamicFeeTx{ChainID: c.chainID, Gas: 21000, To: &common.Address{}, GasFeeCap: big.NewInt(1), GasTipCap: big.NewInt(1)})
	must(err)
	return &SyncSender{c: c, timeout: time.Second, poll: time.Millisecond}, tx
}

func TestSyncSend(t *testing.T) {
	for _, tc := range []struct {
		name     string
		sync     []*rpcErr
		rejected bool
		sends    int
		lookups  int
	}{
		{"receipt", []*rpcErr{nil}, false, 1, 0},
		{"timeout is followed by hash", []*rpcErr{{4, "timeout"}}, false, 1, 2},
		{"nonce gap re-sends", []*rpcErr{{6, "gap"}, {6, "gap"}, nil}, false, 3, 0},
		{"rejected", []*rpcErr{{-32000, "insufficient funds"}}, true, 1, 0},
		{"queued and unknown to the node", []*rpcErr{{5, "queued"}}, true, 1, 0},
		{"already known", []*rpcErr{{-32000, "already known"}}, false, 1, 2},
		{"lost answer, mined meanwhile", []*rpcErr{{}, {-32000, "nonce too low"}}, false, 2, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeNode{sync: tc.sync}
			s, tx := setup(t, f)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			r, err := s.Send(ctx, tx)
			if errors.Is(err, errRejected) != tc.rejected || (!tc.rejected && (err != nil || r == nil)) {
				t.Fatalf("receipt %v, err %v", r, err)
			}
			if len(f.raws) != tc.sends || f.lookups != tc.lookups {
				t.Fatalf("sends %d lookups %d", len(f.raws), f.lookups)
			}
			for _, raw := range f.raws {
				if raw != f.raws[0] {
					t.Fatal("re-sent different bytes")
				}
			}
		})
	}
}

func TestFreeNonce(t *testing.T) {
	f := &fakeNode{}
	s, _ := setup(t, f)
	w := &Watcher{}
	w.baseFee.Store(big.NewInt(1))
	k := deriveKey("t", 0)
	p := &Pipeline{c: s.c, w: w}
	pw := &pWallet{key: k, addr: crypto.PubkeyToAddress(k.PublicKey), nonce: 5, flights: map[uint64]*flight{}}
	p.freeNonce(context.Background(), pw, 4)
	if pw.nonce != 4 || f.plain != 0 {
		t.Fatalf("last nonce should be reused: nonce %d, fills %d", pw.nonce, f.plain)
	}
	p.freeNonce(context.Background(), pw, 2)
	if pw.nonce != 4 || f.plain != 1 {
		t.Fatalf("hole should be filled: nonce %d, fills %d", pw.nonce, f.plain)
	}
}
