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
	Block   uint64 // block that settled this payment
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
	queue   time.Duration // 429 after waiting this long for a wallet
	sync    *SyncSender   // nil: eth_sendRawTransaction + polling
	resend  *Resender
}

type bWallet struct {
	key  *ecdsa.PrivateKey
	addr common.Address
}

func newBaseline(c *Chain, poll, timeout, queue time.Duration, sync *SyncSender, resend *Resender) *Baseline {
	b := &Baseline{c: c, sync: sync, resend: resend, poll: poll, timeout: timeout, queue: queue}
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
	deadline := time.Now().Add(b.queue)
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
	fail := func(code string) Result {
		b.release(w)
		return Result{Code: code, Hold: time.Since(t0)}
	}
	c := b.c
	// repeated token code reads
	c.eth.CodeAt(ctx, c.usdc, nil)
	c.eth.CodeAt(ctx, c.usdc, nil)
	data := c.twaCalldata(p)
	gas, err := c.eth.EstimateGas(ctx, ethereum.CallMsg{From: w.addr, To: &c.usdc, Data: data})
	if err != nil {
		return fail("verify")
	}
	tip, feeCap := b.fees(ctx)
	c.eth.NonceAt(ctx, w.addr, nil)
	nonce, err := c.eth.PendingNonceAt(ctx, w.addr)
	if err != nil {
		return fail("send")
	}
	tx, _ := types.SignNewTx(w.key, c.signer, &types.DynamicFeeTx{ChainID: c.chainID, Nonce: nonce, GasTipCap: tip, GasFeeCap: feeCap, Gas: gas * 12 / 10, To: &c.usdc, Data: data})
	if b.sync == nil {
		if sent, unsure, _ := c.broadcast(ctx, tx); !sent && !unsure {
			return fail("send")
		}
	}
	// The wallet goes back to the pool when its nonce is mined, even if the payment timed out before.
	ch := make(chan Result, 1)
	go func() {
		defer b.release(w)
		r, err := b.confirm(ctx, w, tx)
		switch {
		case errors.Is(err, errRejected):
			ch <- Result{Code: "send", Hold: time.Since(t0)}
		case err != nil: // shutting down
		case r.Status != 1:
			ch <- Result{Code: "reverted", Hold: time.Since(t0)}
		default:
			ch <- Result{OK: true, Code: "ok", GasUsed: r.GasUsed, Hold: time.Since(t0), Block: r.BlockNumber.Uint64()}
		}
	}()
	select {
	case r := <-ch:
		return r
	case <-time.After(b.timeout):
		return Result{Code: "timeout", Hold: time.Since(t0)}
	}
}

func (b *Baseline) fees(ctx context.Context) (tip, feeCap *big.Int) {
	gasPrice, err := b.c.eth.SuggestGasPrice(ctx)
	if err != nil {
		gasPrice = new(big.Int)
	}
	if tip, err = b.c.eth.SuggestGasTipCap(ctx); err != nil {
		tip = new(big.Int)
	}
	return tip, new(big.Int).Add(new(big.Int).Mul(gasPrice, big.NewInt(4)), tip)
}

// confirm waits until the nonce of tx is mined and replaces the transaction whenever it is stuck.
func (b *Baseline) confirm(ctx context.Context, w *bWallet, tx *types.Transaction) (*types.Receipt, error) {
	sentAt := time.Now()
	if b.sync != nil {
		sctx, cancel := ctx, context.CancelFunc(func() {})
		if b.resend.on() {
			sctx, cancel = context.WithTimeout(ctx, b.resend.after)
		}
		r, err := b.sync.Send(sctx, tx)
		cancel()
		if err == nil || errors.Is(err, errRejected) {
			return r, err
		}
	}
	txs := []*types.Transaction{tx}
	for {
		if err := sleepCtx(ctx, b.poll); err != nil {
			return nil, err
		}
		b.c.eth.BlockNumber(ctx) // block + receipt reads while confirming
		r, err := b.c.findReceipt(ctx, txs)
		if r != nil {
			return r, nil
		}
		if err != nil || !b.resend.on() || time.Since(sentAt) < b.resend.after {
			continue
		}
		if len(txs) == 1 {
			b.resend.pauses.Add(1)
		}
		sentAt = time.Now()
		last := txs[len(txs)-1]
		tip, feeCap := b.fees(ctx)
		if next, err := b.resend.replace(b.c.signer, w.key, last, tip, feeCap); err != nil {
			log.Printf("nonce %d of %s not replaced: %v", last.Nonce(), w.addr, err)
		} else {
			txs = append(txs, next)
			last = next
		}
		if _, _, err := b.c.broadcast(ctx, last); err != nil {
			log.Printf("replace nonce %d of %s: %v", last.Nonce(), w.addr, err)
		}
	}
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
	queue      time.Duration // 429 after waiting this long for a wallet with a free slot
	codeOK     bool          // token code cached at startup
	sync       *SyncSender   // nil: eth_sendRawTransaction + Watcher
	resend     *Resender
	feeRetries atomic.Int64 // sends the node refused because the base fee had just risen
}

type pWallet struct {
	mu      sync.Mutex
	key     *ecdsa.PrivateKey
	addr    common.Address
	nonce   uint64
	pending atomic.Int32
	peak    atomic.Int32
	used    atomic.Bool
	paused  atomic.Bool // has a stuck nonce: gets no new payments

	fmu      sync.Mutex // not mu, which is held during a broadcast
	flights  map[uint64]*flight
	progress time.Time // when a nonce was last mined
}

func newPipeline(ctx context.Context, c *Chain, w *Watcher, maxPending int, timeout, queue time.Duration, sample *Payment, sync *SyncSender, resend *Resender) *Pipeline {
	p := &Pipeline{c: c, sync: sync, resend: resend, w: w, maxPending: int32(maxPending), timeout: timeout, queue: queue}
	for _, k := range c.relayers {
		a := crypto.PubkeyToAddress(k.PublicKey)
		n, err := c.eth.PendingNonceAt(ctx, a) // once at startup / recovery only
		must(err)
		p.wallets = append(p.wallets, &pWallet{key: k, addr: a, nonce: n, flights: map[uint64]*flight{}})
	}
	code, err := c.eth.CodeAt(ctx, c.usdc, nil)
	must(err)
	p.codeOK = len(code) > 0
	g, err := c.eth.EstimateGas(ctx, ethereum.CallMsg{From: p.wallets[0].addr, To: &c.usdc, Data: c.twaCalldata(sample)})
	must(err)
	p.gasSingle = g*12/10 + 5000
	if resend.on() {
		p.watchStuck(ctx)
	}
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
	deadline := time.Now().Add(p.queue)
	n := uint64(len(p.wallets))
	var feeErr error
retry:
	for time.Now().Before(deadline) {
		start := p.rr.Add(1)
		for i := uint64(0); i < n; i++ {
			w := p.wallets[(start+i)%n]
			if w.paused.Load() || w.pending.Load() >= p.maxPending {
				continue
			}
			if !w.mu.TryLock() {
				continue
			}
			t0 := time.Now()
			if w.paused.Load() || w.pending.Load() >= p.maxPending {
				w.mu.Unlock()
				continue
			}
			tip, feeCap := p.fees()
			tx, err := types.SignNewTx(w.key, p.c.signer, &types.DynamicFeeTx{ChainID: p.c.chainID, Nonce: w.nonce, GasTipCap: tip, GasFeeCap: feeCap, Gas: gas, To: &to, Data: data})
			if err != nil {
				w.mu.Unlock()
				return 0, err
			}
			f := p.track(w, tx, onReceipt)
			w.used.Store(true)
			if p.sync != nil {
				w.nonce++
				w.mu.Unlock()
				hold := time.Since(t0)
				go p.finishSync(ctx, w, f)
				return hold, nil
			}
			sent, unsure, err := p.c.broadcast(ctx, tx)
			if !sent && !(unsure && p.resend.on()) {
				p.drop(w, f)
				// nonce may now be out of sync: re-read from chain (recovery path only)
				if nn, e2 := p.c.eth.PendingNonceAt(ctx, w.addr); e2 == nil {
					w.nonce = w.nextNonce(nn)
				}
				w.mu.Unlock()
				if feeTooLow(err) {
					// The base fee jumped and the node refused the transaction, so it is not on its
					// way and its nonce is free again. Sign anew once the next block brings the new fee.
					p.feeRetries.Add(1)
					feeErr = err
					if err := sleepCtx(ctx, 100*time.Millisecond); err != nil {
						return 0, err
					}
					continue retry
				}
				return time.Since(t0), err
			}
			if unsure { // it may be in the mempool, so the nonce is used; watchStuck sends it again
				w.fmu.Lock()
				f.unsure = true
				w.fmu.Unlock()
			}
			w.nonce++
			w.mu.Unlock()
			return time.Since(t0), nil
		}
		time.Sleep(5 * time.Millisecond)
	}
	if feeErr != nil {
		return 0, feeErr
	}
	return 0, errNoWallet
}

// finishSync leaves a transaction that is not mined in time to watchStuck.
func (p *Pipeline) finishSync(ctx context.Context, w *pWallet, f *flight) {
	sctx, cancel := ctx, context.CancelFunc(func() {})
	if p.resend.on() {
		sctx, cancel = context.WithTimeout(ctx, p.resend.after)
	}
	defer cancel()
	tx := f.txs[0]
	r, err := p.sync.Send(sctx, tx)
	if err != nil && !errors.Is(err, errRejected) {
		w.fmu.Lock()
		f.sending, f.poll, f.unsure = false, true, true
		w.fmu.Unlock()
		return // outcome unknown
	}
	if err != nil {
		log.Printf("sync send: %v", err)
		p.drop(w, f)
		p.freeNonce(ctx, w, tx.Nonce())
		f.onReceipt(nil)
		return
	}
	p.resolve(w, f, r)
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
	if err != nil {
		log.Printf("fill nonce %d of %s: %v", nonce, w.addr, err)
		return
	}
	var fill *flight
	if p.resend.on() {
		fill = p.track(w, tx, nil) // the filler can get stuck too
	}
	_, unsure, err := p.c.broadcast(ctx, tx)
	if err != nil {
		log.Printf("fill nonce %d of %s: %v", nonce, w.addr, err)
	}
	if fill != nil {
		w.fmu.Lock()
		fill.sending, fill.unsure, fill.poll = false, unsure, true
		w.fmu.Unlock()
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
		return Result{OK: true, Code: "ok", GasUsed: r.GasUsed, Hold: hold, Block: r.BlockNumber.Uint64()}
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
				r.res <- Result{OK: true, Code: "ok", GasUsed: per, Block: rc.BlockNumber.Uint64()}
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
		} else {
			log.Printf("batch of %d not sent: %v", len(reqs), err)
		}
		for _, r := range reqs {
			r.res <- Result{Code: code, Hold: hold}
		}
	}
}
