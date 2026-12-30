package main

import (
	"context"
	"crypto/ecdsa"
	"errors"
	"log"
	"math/big"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
)

type Result struct {
	OK      bool
	Code    string // ok, 429, reverted, timeout, verify, send
	GasUsed uint64 // gas attributed to this payment
	Hold    time.Duration
}

type Facilitator interface {
	Verify(ctx context.Context, p *Payment) error
	Settle(ctx context.Context, p *Payment) Result
}

var errNoWallet = errors.New("no wallet available")

// ---------------------------------------------------------------- baseline
// Baseline models a lock-until-receipt design: one wallet = one in-flight settlement,
// the wallet stays locked until the receipt is found by polling, and every payment
// re-reads code, fees and nonce from the RPC.
type Baseline struct {
	c       *Chain
	poll    time.Duration
	mu      sync.Mutex
	free    []*bWallet
	timeout time.Duration
	sync    *SyncSender // nil: eth_sendRawTransaction + polling
}

type bWallet struct {
	key  *ecdsa.PrivateKey
	addr common.Address
}

func newBaseline(c *Chain, poll, timeout time.Duration, sync *SyncSender) *Baseline {
	b := &Baseline{c: c, sync: sync, poll: poll, timeout: timeout}
	for _, k := range c.relayers {
		b.free = append(b.free, &bWallet{k, crypto.PubkeyToAddress(k.PublicKey)})
	}
	return b
}

func (b *Baseline) simulate(ctx context.Context, from common.Address, p *Payment) error {
	_, err := b.c.eth.CallContract(ctx, ethereum.CallMsg{From: from, To: &b.c.usdc, Data: b.c.twaCalldata(p)}, nil)
	return err
}

func (b *Baseline) Verify(ctx context.Context, p *Payment) error {
	// three code reads + one simulation before wallet assignment
	for _, a := range []common.Address{b.c.usdc, p.From, p.To} {
		if _, err := b.c.eth.CodeAt(ctx, a, nil); err != nil {
			return err
		}
	}
	return b.simulate(ctx, crypto.PubkeyToAddress(b.c.relayers[0].PublicKey), p)
}

func (b *Baseline) acquire() *bWallet {
	deadline := time.Now().Add(5 * time.Second) // 429 after waiting 5 s for a wallet
	for time.Now().Before(deadline) {
		b.mu.Lock()
		if n := len(b.free); n > 0 {
			w := b.free[n-1]
			b.free = b.free[:n-1]
			b.mu.Unlock()
			return w
		}
		b.mu.Unlock()
		time.Sleep(20 * time.Millisecond)
	}
	return nil
}

func (b *Baseline) release(w *bWallet) {
	b.mu.Lock()
	b.free = append([]*bWallet{w}, b.free...) // FIFO-ish reuse
	b.mu.Unlock()
}

func (b *Baseline) Settle(ctx context.Context, p *Payment) Result {
	w := b.acquire()
	if w == nil {
		return Result{Code: "429"}
	}
	t0 := time.Now()
	defer b.release(w)
	c := b.c
	// repeated token code reads
	c.eth.CodeAt(ctx, c.usdc, nil)
	c.eth.CodeAt(ctx, c.usdc, nil)
	data := c.twaCalldata(p)
	gas, err := c.eth.EstimateGas(ctx, ethereum.CallMsg{From: w.addr, To: &c.usdc, Data: data})
	if err != nil {
		return Result{Code: "verify", Hold: time.Since(t0)}
	}
	gasPrice, _ := c.eth.SuggestGasPrice(ctx)
	tip, _ := c.eth.SuggestGasTipCap(ctx)
	c.eth.NonceAt(ctx, w.addr, nil)
	nonce, err := c.eth.PendingNonceAt(ctx, w.addr)
	if err != nil {
		return Result{Code: "send", Hold: time.Since(t0)}
	}
	feeCap := new(big.Int).Add(new(big.Int).Mul(gasPrice, big.NewInt(4)), tip)
	tx, _ := types.SignNewTx(w.key, c.signer, &types.DynamicFeeTx{ChainID: c.chainID, Nonce: nonce, GasTipCap: tip, GasFeeCap: feeCap, Gas: gas * 12 / 10, To: &c.usdc, Data: data})
	if b.sync != nil {
		sctx, cancel := context.WithTimeout(ctx, b.timeout)
		defer cancel()
		r, err := b.sync.Send(sctx, tx)
		switch {
		case errors.Is(err, errRejected):
			return Result{Code: "send", Hold: time.Since(t0)}
		case err != nil:
			return Result{Code: "timeout", Hold: time.Since(t0)}
		case r.Status != 1:
			return Result{Code: "reverted", Hold: time.Since(t0)}
		}
		return Result{OK: true, Code: "ok", GasUsed: r.GasUsed, Hold: time.Since(t0)}
	}
	if err := c.eth.SendTransaction(ctx, tx); err != nil {
		return Result{Code: "send", Hold: time.Since(t0)}
	}
	deadline := time.Now().Add(b.timeout)
	for time.Now().Before(deadline) {
		time.Sleep(b.poll)
		c.eth.BlockNumber(ctx) // block + receipt reads while confirming
		r, err := c.eth.TransactionReceipt(ctx, tx.Hash())
		if err == nil && r != nil {
			if r.Status != 1 {
				return Result{Code: "reverted", Hold: time.Since(t0)}
			}
			return Result{OK: true, Code: "ok", GasUsed: r.GasUsed, Hold: time.Since(t0)}
		}
	}
	return Result{Code: "timeout", Hold: time.Since(t0)}
}

// ---------------------------------------------------------------- pipeline (plan A + B)
// Wallet is locked only for nonce allocation + signing + broadcast. Nonces are local.
// Up to maxPending transactions per wallet wait on-chain at once. Confirmation comes
// from the shared Watcher, fees from the cached baseFee, gas limit from one startup estimate.
type Pipeline struct {
	c          *Chain
	w          *Watcher
	wallets    []*pWallet
	maxPending int32
	gasSingle  uint64
	rr         atomic.Uint64
	timeout    time.Duration
	codeOK     bool        // token code cached at startup
	sync       *SyncSender // nil: eth_sendRawTransaction + Watcher
}

type pWallet struct {
	mu      sync.Mutex
	key     *ecdsa.PrivateKey
	addr    common.Address
	nonce   uint64
	pending atomic.Int32
	peak    atomic.Int32
	used    atomic.Bool
}

func newPipeline(ctx context.Context, c *Chain, w *Watcher, maxPending int, timeout time.Duration, sample *Payment, sync *SyncSender) *Pipeline {
	p := &Pipeline{c: c, sync: sync, w: w, maxPending: int32(maxPending), timeout: timeout}
	for _, k := range c.relayers {
		a := crypto.PubkeyToAddress(k.PublicKey)
		n, err := c.eth.PendingNonceAt(ctx, a) // once at startup / recovery only
		must(err)
		p.wallets = append(p.wallets, &pWallet{key: k, addr: a, nonce: n})
	}
	code, err := c.eth.CodeAt(ctx, c.usdc, nil)
	must(err)
	p.codeOK = len(code) > 0
	g, err := c.eth.EstimateGas(ctx, ethereum.CallMsg{From: p.wallets[0].addr, To: &c.usdc, Data: c.twaCalldata(sample)})
	must(err)
	p.gasSingle = g*12/10 + 5000
	return p
}

func (p *Pipeline) Verify(ctx context.Context, pay *Payment) error {
	if !p.codeOK {
		return errors.New("token has no code")
	}
	if !pay.verifySigLocally() {
		return errors.New("bad signature")
	}
	if time.Now().Unix() >= pay.ValidBefore.Int64() {
		return errors.New("expired")
	}
	// one simulation (balance, nonce-used, signature all checked by the token)
	_, err := p.c.eth.CallContract(ctx, ethereum.CallMsg{From: p.wallets[0].addr, To: &p.c.usdc, Data: p.c.twaCalldata(pay)}, nil)
	return err
}

func (p *Pipeline) fees() (tip, cap *big.Int) {
	tip = big.NewInt(1e9)
	cap = new(big.Int).Add(new(big.Int).Mul(p.w.BaseFee(), big.NewInt(4)), tip)
	return
}

// sendVia picks a wallet with spare pending slots, signs and broadcasts, and registers
// onReceipt with the watcher. Returns the time the wallet lock was held.
// With sync sending, broadcast and receipt are one call made after the wallet is unlocked, and
// onReceipt gets nil if the node rejected the transaction.
func (p *Pipeline) sendVia(ctx context.Context, to common.Address, data []byte, gas uint64, onReceipt func(*types.Receipt)) (time.Duration, error) {
	deadline := time.Now().Add(5 * time.Second)
	n := uint64(len(p.wallets))
	for time.Now().Before(deadline) {
		start := p.rr.Add(1)
		for i := uint64(0); i < n; i++ {
			w := p.wallets[(start+i)%n]
			if w.pending.Load() >= p.maxPending {
				continue
			}
			if !w.mu.TryLock() {
				continue
			}
			t0 := time.Now()
			if w.pending.Load() >= p.maxPending {
				w.mu.Unlock()
				continue
			}
			tip, feeCap := p.fees()
			tx, err := types.SignNewTx(w.key, p.c.signer, &types.DynamicFeeTx{ChainID: p.c.chainID, Nonce: w.nonce, GasTipCap: tip, GasFeeCap: feeCap, Gas: gas, To: &to, Data: data})
			if err != nil {
				w.mu.Unlock()
				return 0, err
			}
			pend := w.pending.Add(1)
			if pend > w.peak.Load() {
				w.peak.Store(pend)
			}
			w.used.Store(true)
			if p.sync != nil {
				w.nonce++
				w.mu.Unlock()
				hold := time.Since(t0)
				go p.finishSync(ctx, w, tx, onReceipt)
				return hold, nil
			}
			p.w.Register(tx.Hash(), func(r *types.Receipt) { w.pending.Add(-1); onReceipt(r) })
			if err := p.c.eth.SendTransaction(ctx, tx); err != nil {
				p.w.Unregister(tx.Hash())
				w.pending.Add(-1)
				// nonce may now be out of sync: re-read from chain (recovery path only)
				if nn, e2 := p.c.eth.PendingNonceAt(ctx, w.addr); e2 == nil {
					w.nonce = nn
				}
				w.mu.Unlock()
				return time.Since(t0), err
			}
			w.nonce++
			w.mu.Unlock()
			return time.Since(t0), nil
		}
		time.Sleep(5 * time.Millisecond)
	}
	return 0, errNoWallet
}

func (p *Pipeline) finishSync(ctx context.Context, w *pWallet, tx *types.Transaction, onReceipt func(*types.Receipt)) {
	r, err := p.sync.Send(ctx, tx)
	if err != nil && !errors.Is(err, errRejected) {
		return // shutting down, outcome unknown
	}
	if err != nil {
		log.Printf("sync send: %v", err)
		p.freeNonce(ctx, w, tx.Nonce())
	}
	w.pending.Add(-1)
	onReceipt(r)
}

// freeNonce reuses the nonce of a rejected transaction. If later nonces are already signed they
// would wait behind the hole forever, so it is filled with an empty transfer to the wallet itself.
func (p *Pipeline) freeNonce(ctx context.Context, w *pWallet, nonce uint64) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.nonce == nonce+1 {
		w.nonce = nonce
		return
	}
	tip, feeCap := p.fees()
	tx, err := types.SignNewTx(w.key, p.c.signer, &types.DynamicFeeTx{ChainID: p.c.chainID, Nonce: nonce, GasTipCap: tip, GasFeeCap: feeCap, Gas: 21000, To: &w.addr})
	if err == nil {
		err = p.c.eth.SendTransaction(ctx, tx)
	}
	if err != nil {
		log.Printf("fill nonce %d of %s: %v", nonce, w.addr, err)
	}
}

func (p *Pipeline) Settle(ctx context.Context, pay *Payment) Result {
	ch := make(chan *types.Receipt, 1)
	hold, err := p.sendVia(ctx, p.c.usdc, p.c.twaCalldata(pay), p.gasSingle, func(r *types.Receipt) { ch <- r })
	if err == errNoWallet {
		return Result{Code: "429"}
	} else if err != nil {
		return Result{Code: "send", Hold: hold}
	}
	select {
	case r := <-ch:
		if r == nil {
			return Result{Code: "send", Hold: hold}
		}
		if r.Status != 1 {
			return Result{Code: "reverted", Hold: hold}
		}
		return Result{OK: true, Code: "ok", GasUsed: r.GasUsed, Hold: hold}
	case <-time.After(p.timeout):
		return Result{Code: "timeout", Hold: hold}
	}
}

func (p *Pipeline) walletStats() (used int, peak int32) {
	for _, w := range p.wallets {
		if w.used.Load() {
			used++
		}
		if pk := w.peak.Load(); pk > peak {
			peak = pk
		}
	}
	return
}

// ---------------------------------------------------------------- batch (plan C)
// Verified payments are queued; every maxWait (or when maxBatch is reached) they go out
// as ONE X402BatchSettler.settleBatch transaction, still on-chain before delivery.
type Batch struct {
	*Pipeline
	in       chan *batchReq
	maxBatch int
	maxWait  time.Duration
	gasBase  uint64
	gasItem  uint64
	topicOK  common.Hash
	topicSk  common.Hash
	batches  atomic.Int64
	items    atomic.Int64
}

type batchReq struct {
	p   *Payment
	res chan Result
}

func newBatch(ctx context.Context, pl *Pipeline, maxBatch int, maxWait time.Duration, samples []*Payment) *Batch {
	b := &Batch{Pipeline: pl, in: make(chan *batchReq, 100000), maxBatch: maxBatch, maxWait: maxWait,
		topicOK: pl.c.setABI.Events["ItemSettled"].ID, topicSk: pl.c.setABI.Events["ItemSkipped"].ID}
	est := func(ps []*Payment) uint64 {
		g, err := pl.c.eth.EstimateGas(ctx, ethereum.CallMsg{From: pl.wallets[0].addr, To: &pl.c.settler, Data: pl.c.batchCalldata(ps)})
		must(err)
		return g
	}
	g1, g21 := est(samples[:1]), est(samples[:21])
	b.gasItem = (g21 - g1) / 20
	b.gasBase = g1 - b.gasItem
	go b.loop(ctx)
	return b
}

func (b *Batch) Settle(ctx context.Context, p *Payment) Result {
	r := &batchReq{p, make(chan Result, 1)}
	b.in <- r
	select {
	case res := <-r.res:
		return res
	case <-time.After(b.timeout):
		return Result{Code: "timeout"}
	}
}

func (b *Batch) loop(ctx context.Context) {
	var buf []*batchReq
	timer := time.NewTimer(time.Hour)
	timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case r := <-b.in:
			if len(buf) == 0 {
				timer.Reset(b.maxWait)
			}
			buf = append(buf, r)
			if len(buf) >= b.maxBatch {
				timer.Stop()
				go b.flush(ctx, buf)
				buf = nil
			}
		case <-timer.C:
			if len(buf) > 0 {
				go b.flush(ctx, buf)
				buf = nil
			}
		}
	}
}

func (b *Batch) flush(ctx context.Context, reqs []*batchReq) {
	ps := make([]*Payment, len(reqs))
	byID := map[[32]byte]*batchReq{}
	for i, r := range reqs {
		ps[i] = r.p
		byID[r.p.ID] = r
	}
	gas := b.gasBase + b.gasItem*uint64(len(ps)) + 250_000
	n := uint64(len(ps))
	b.batches.Add(1)
	b.items.Add(int64(n))
	hold, err := b.sendVia(ctx, b.c.settler, b.c.batchCalldata(ps), gas, func(rc *types.Receipt) {
		per := rc.GasUsed / n
		if rc.Status != 1 {
			for _, r := range reqs {
				r.res <- Result{Code: "reverted"}
			}
			return
		}
		for _, l := range rc.Logs {
			if l.Address != b.c.settler || len(l.Topics) < 2 {
				continue
			}
			var id [32]byte
			copy(id[:], l.Topics[1].Bytes())
			r, ok := byID[id]
			if !ok {
				continue
			}
			delete(byID, id)
			if l.Topics[0] == b.topicOK {
				r.res <- Result{OK: true, Code: "ok", GasUsed: per}
			} else {
				r.res <- Result{Code: "reverted"}
			}
		}
		for _, r := range byID {
			r.res <- Result{Code: "reverted"}
		}
	})
	if err != nil {
		code := "send"
		if err == errNoWallet {
			code = "429"
		}
		for _, r := range reqs {
			r.res <- Result{Code: code, Hold: hold}
		}
	}
}
