package main

import (
	"context"
	"log"
	"math/big"
	"sync"
	"sync/atomic"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
)

// Watcher is the shared block watcher (plan B): ONE newHeads subscription and ONE
// eth_getBlockReceipts call per block, no matter how many payments are waiting.
type Watcher struct {
	c       *Chain
	mu      sync.Mutex
	waiters map[common.Hash]func(*types.Receipt)
	baseFee atomic.Pointer[big.Int]
	last    uint64
	blocks  atomic.Int64
	// headsOnly: only track the base fee; receipts come from eth_sendRawTransactionSync.
	headsOnly bool
}

func startWatcher(ctx context.Context, c *Chain, headsOnly bool) *Watcher {
	w := &Watcher{c: c, headsOnly: headsOnly, waiters: map[common.Hash]func(*types.Receipt){}}
	h, err := c.eth.HeaderByNumber(ctx, nil)
	must(err)
	w.baseFee.Store(h.BaseFee)
	w.last = h.Number.Uint64()
	ch := make(chan *types.Header, 1024)
	_, err = c.ws.EthSubscribe(ctx, ch, "newHeads")
	must(err)
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case h := <-ch:
				w.c.counter.add("ws:newHeads notification", 1)
				w.onHead(ctx, h)
			}
		}
	}()
	return w
}

func (w *Watcher) Register(h common.Hash, f func(*types.Receipt)) {
	w.mu.Lock()
	w.waiters[h] = f
	w.mu.Unlock()
}

func (w *Watcher) Unregister(h common.Hash) {
	w.mu.Lock()
	delete(w.waiters, h)
	w.mu.Unlock()
}

func (w *Watcher) BaseFee() *big.Int { return w.baseFee.Load() }

func (w *Watcher) onHead(ctx context.Context, h *types.Header) {
	if h.BaseFee != nil {
		w.baseFee.Store(h.BaseFee)
	}
	if w.headsOnly {
		w.blocks.Add(1)
		return
	}
	n := h.Number.Uint64()
	for b := w.last + 1; b <= n; b++ { // also covers missed notifications
		var rs []*types.Receipt
		if err := w.c.rpc.CallContext(ctx, &rs, "eth_getBlockReceipts", hexutil.EncodeUint64(b)); err != nil {
			log.Printf("watcher: block %d: %v", b, err)
			return
		}
		w.blocks.Add(1)
		for _, r := range rs {
			w.mu.Lock()
			f, ok := w.waiters[r.TxHash]
			if ok {
				delete(w.waiters, r.TxHash)
			}
			w.mu.Unlock()
			if ok {
				go f(r)
			}
		}
		w.last = b
	}
}
