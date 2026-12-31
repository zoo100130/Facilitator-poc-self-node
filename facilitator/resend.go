package main

import (
	"context"
	"crypto/ecdsa"
	"errors"
	"log"
	"math/big"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/rpc"
)

var errMaxFee = errors.New("max fee reached")

// Resender replaces stuck transactions. A replacement has the same wallet, nonce and calldata and
// only pays more, so at most one version can ever be mined and a payment can never go out twice.
type Resender struct {
	after  time.Duration // no progress for this long = stuck; 0 = never replace
	maxFee *big.Int      // upper limit for maxFeePerGas of a replacement

	bumps  atomic.Int64 // replacements signed
	pauses atomic.Int64 // times a wallet was taken out of dispatch
}

func (r *Resender) on() bool { return r != nil && r.after > 0 }

// bumped is x + 12.5%, above the 10% that nodes ask for before they accept a replacement.
func bumped(x *big.Int) *big.Int {
	d := new(big.Int).Rsh(x, 3)
	return d.Add(d, x).Add(d, big.NewInt(1))
}

func maxBig(a, b *big.Int) *big.Int {
	if a.Cmp(b) >= 0 {
		return a
	}
	return b
}

// replace signs old again with higher fees: at least 12.5% more, and at least the current tip and feeCap.
func (r *Resender) replace(signer types.Signer, key *ecdsa.PrivateKey, old *types.Transaction, tip, feeCap *big.Int) (*types.Transaction, error) {
	low := bumped(old.GasFeeCap())
	if low.Cmp(r.maxFee) > 0 {
		return nil, errMaxFee
	}
	feeCap = maxBig(low, feeCap)
	if feeCap.Cmp(r.maxFee) > 0 {
		feeCap = r.maxFee
	}
	lowTip := bumped(old.GasTipCap())
	if tip = maxBig(lowTip, tip); tip.Cmp(feeCap) > 0 {
		tip = lowTip // never above low, so never above feeCap
	}
	tx, err := types.SignNewTx(key, signer, &types.DynamicFeeTx{ChainID: old.ChainId(), Nonce: old.Nonce(), GasTipCap: tip, GasFeeCap: feeCap, Gas: old.Gas(), To: old.To(), Value: old.Value(), Data: old.Data()})
	if err == nil {
		r.bumps.Add(1)
	}
	return tx, err
}

// broadcast sends tx. sent: the node has it. unsure: no answer from the node, so it may have it.
func (c *Chain) broadcast(ctx context.Context, tx *types.Transaction) (sent, unsure bool, err error) {
	err = c.eth.SendTransaction(ctx, tx)
	var re rpc.Error
	if err == nil || (errors.As(err, &re) && alreadyKnown(re.Error())) {
		return true, false, nil
	}
	return false, re == nil, err
}

// feeTooLow: the node refused a transaction because its maxFeePerGas is below the current base fee.
func feeTooLow(err error) bool {
	var re rpc.Error
	return errors.As(err, &re) && strings.Contains(strings.ToLower(re.Error()), "max fee per gas less than block base fee")
}

// findReceipt looks for the one version of a transaction that was mined. nil, nil: none yet.
func (c *Chain) findReceipt(ctx context.Context, txs []*types.Transaction) (*types.Receipt, error) {
	for _, tx := range txs {
		r, err := c.eth.TransactionReceipt(ctx, tx.Hash())
		if err == nil && r != nil {
			return r, nil
		}
		if err != nil && !errors.Is(err, ethereum.NotFound) {
			return nil, err
		}
	}
	return nil, nil
}

// flight is one used nonce of a pipeline wallet that is not mined yet. Guarded by pWallet.fmu.
type flight struct {
	txs       []*types.Transaction // every version sent, newest last
	sentAt    time.Time            // when the newest version was sent
	sending   bool                 // SyncSender is still working on it
	unsure    bool                 // broadcast ended without an answer: send the same bytes again
	poll      bool                 // nobody else is waiting for the receipt
	stuck     bool                 // keeps the wallet paused until this nonce is mined
	onReceipt func(*types.Receipt)
}

func (f *flight) last() *types.Transaction { return f.txs[len(f.txs)-1] }

// track records a signed transaction before it is broadcast.
func (p *Pipeline) track(w *pWallet, tx *types.Transaction, onReceipt func(*types.Receipt)) *flight {
	f := &flight{txs: []*types.Transaction{tx}, sentAt: time.Now(), sending: p.sync != nil, onReceipt: onReceipt}
	w.fmu.Lock()
	w.flights[tx.Nonce()] = f
	w.fmu.Unlock()
	p.watch(w, f, tx)
	pend := w.pending.Add(1)
	if pend > w.peak.Load() {
		w.peak.Store(pend)
	}
	return f
}

func (p *Pipeline) watch(w *pWallet, f *flight, tx *types.Transaction) {
	if p.sync == nil {
		p.w.Register(tx.Hash(), func(r *types.Receipt) { p.resolve(w, f, r) })
	}
}

// drop forgets a transaction that the node rejected, so nothing with this nonce is on its way.
func (p *Pipeline) drop(w *pWallet, f *flight) {
	w.fmu.Lock()
	delete(w.flights, f.txs[0].Nonce())
	w.fmu.Unlock()
	if p.sync == nil {
		p.w.Unregister(f.txs[0].Hash())
	}
	w.pending.Add(-1)
}

// resolve ends a flight exactly once, with the receipt of whichever version was mined.
// The wallet gets new payments again once none of its nonces is stuck.
func (p *Pipeline) resolve(w *pWallet, f *flight, r *types.Receipt) {
	nonce := f.txs[0].Nonce() // txs[0] never changes
	w.fmu.Lock()
	if w.flights[nonce] != f {
		w.fmu.Unlock()
		return
	}
	delete(w.flights, nonce)
	w.progress = time.Now()
	resume := w.paused.Load()
	for _, o := range w.flights {
		resume = resume && !o.stuck
	}
	if resume {
		w.paused.Store(false)
	}
	txs := f.txs
	w.fmu.Unlock()
	if resume {
		log.Printf("wallet %s resumed after nonce %d", w.addr, nonce)
	}
	if p.sync == nil {
		for _, tx := range txs {
			p.w.Unregister(tx.Hash())
		}
	}
	w.pending.Add(-1)
	if f.onReceipt != nil {
		f.onReceipt(r)
	}
}

// inFlight returns the wallet's flights, lowest nonce first.
func (w *pWallet) inFlight() []*flight {
	w.fmu.Lock()
	defer w.fmu.Unlock()
	fs := make([]*flight, 0, len(w.flights))
	for _, f := range w.flights {
		fs = append(fs, f)
	}
	sort.Slice(fs, func(i, j int) bool { return fs[i].txs[0].Nonce() < fs[j].txs[0].Nonce() })
	return fs
}

// watchStuck checks every wallet on its own timer, so a slow call for one does not delay the others.
func (p *Pipeline) watchStuck(ctx context.Context) {
	tick := min(max(p.resend.after/10, 50*time.Millisecond), time.Second)
	for _, w := range p.wallets {
		go func() {
			for sleepCtx(ctx, tick) == nil {
				p.checkWallet(ctx, w)
			}
		}()
	}
}

// checkWallet handles a wallet that stopped making progress. Only the lowest nonce can block the
// others, so it alone decides; the ones behind it are sent again, and replaced only if too cheap.
func (p *Pipeline) checkWallet(ctx context.Context, w *pWallet) {
	for _, f := range w.inFlight() {
		w.fmu.Lock()
		poll, unsure, txs := f.poll, f.unsure, f.txs
		w.fmu.Unlock()
		if poll {
			if r, _ := p.c.findReceipt(ctx, txs); r != nil {
				p.resolve(w, f, r)
			}
		}
		if unsure {
			_, unsure, _ = p.c.broadcast(ctx, txs[len(txs)-1])
			w.fmu.Lock()
			f.unsure = unsure
			w.fmu.Unlock()
		}
	}
	fs := w.inFlight()
	if len(fs) == 0 {
		return
	}
	head := fs[0]
	w.fmu.Lock()
	since := head.sentAt
	if w.progress.After(since) {
		since = w.progress // it only became the lowest nonce then
	}
	wait := head.sending || time.Since(since) < p.resend.after
	txs := head.txs
	w.fmu.Unlock()
	if wait {
		return
	}
	// No news does not mean not mined: look before replacing.
	r, err := p.c.findReceipt(ctx, txs)
	if r != nil {
		p.resolve(w, head, r)
	}
	if r != nil || err != nil {
		return
	}
	tip, feeCap := p.fees()
	need := new(big.Int).Add(p.w.BaseFee(), tip)
	for i, f := range fs {
		w.fmu.Lock()
		last, sending := f.last(), f.sending
		w.fmu.Unlock()
		switch {
		case sending:
		case i == 0 || last.GasFeeCap().Cmp(need) < 0:
			p.bump(ctx, w, f, tip, feeCap)
		default:
			// A node that dropped the lowest nonce may have dropped these with it.
			p.c.broadcast(ctx, last)
		}
	}
}

func (p *Pipeline) bump(ctx context.Context, w *pWallet, f *flight, tip, feeCap *big.Int) {
	w.fmu.Lock()
	old := f.last()
	if w.flights[old.Nonce()] != f { // mined meanwhile
		w.fmu.Unlock()
		return
	}
	f.stuck = true
	if !w.paused.Swap(true) {
		p.resend.pauses.Add(1)
		log.Printf("wallet %s paused: nonce %d is stuck", w.addr, old.Nonce())
	}
	f.sentAt = time.Now()
	tx, err := p.resend.replace(p.c.signer, w.key, old, tip, feeCap)
	if err != nil {
		log.Printf("nonce %d of %s not replaced: %v", old.Nonce(), w.addr, err)
		tx = old // still send it again, the node may have dropped it
	} else {
		f.txs = append(f.txs[:len(f.txs):len(f.txs)], tx)
		p.watch(w, f, tx) // before the lock is released: resolve must find it to unregister it
	}
	w.fmu.Unlock()
	// Whatever the answer is, all versions stay watched: any of them may still be mined.
	_, unsure, err := p.c.broadcast(ctx, tx)
	if err != nil {
		log.Printf("replace nonce %d of %s: %v", tx.Nonce(), w.addr, err)
	}
	w.fmu.Lock()
	f.unsure = unsure
	w.fmu.Unlock()
}

// nextNonce is the first nonce after everything the wallet still has in flight, or chain if higher.
func (w *pWallet) nextNonce(chain uint64) uint64 {
	w.fmu.Lock()
	defer w.fmu.Unlock()
	for n := range w.flights {
		chain = max(chain, n+1)
	}
	return chain
}
