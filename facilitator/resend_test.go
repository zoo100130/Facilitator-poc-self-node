package main

import (
	"context"
	"math/big"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
)

func gwei(n int64) *big.Int { return new(big.Int).Mul(big.NewInt(n), big.NewInt(1e9)) }

func TestReplace(t *testing.T) {
	signer := types.LatestSignerForChainID(big.NewInt(1))
	key := deriveKey("t", 0)
	old, err := types.SignNewTx(key, signer, &types.DynamicFeeTx{ChainID: big.NewInt(1), Nonce: 7, Gas: 90000, To: &common.Address{1}, Data: []byte{1, 2}, GasTipCap: gwei(1), GasFeeCap: gwei(8)})
	must(err)
	for _, tc := range []struct {
		name                   string
		tip, feeCap, max       int64 // gwei
		wantTipMin, wantCapMin *big.Int
		blocked                bool
	}{
		{"market did not move: +12.5%", 1, 8, 200, bumped(gwei(1)), bumped(gwei(8)), false},
		{"market is higher", 2, 50, 200, gwei(2), gwei(50), false},
		{"market is above the limit", 1, 500, 200, bumped(gwei(1)), gwei(200), false},
		{"even +12.5% is above the limit", 1, 8, 8, nil, nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := &Resender{after: time.Second, maxFee: gwei(tc.max)}
			tx, err := r.replace(signer, key, old, gwei(tc.tip), gwei(tc.feeCap))
			if tc.blocked {
				if err != errMaxFee {
					t.Fatalf("err %v", err)
				}
				return
			}
			must(err)
			if tx.Nonce() != 7 || *tx.To() != *old.To() || string(tx.Data()) != string(old.Data()) || tx.Gas() != old.Gas() {
				t.Fatal("a replacement must be the same call with the same nonce")
			}
			if tx.GasTipCap().Cmp(tc.wantTipMin) != 0 || tx.GasFeeCap().Cmp(tc.wantCapMin) != 0 {
				t.Fatalf("tip %s cap %s", tx.GasTipCap(), tx.GasFeeCap())
			}
		})
	}
}

func testPipeline(t *testing.T, f *fakeNode) (*Pipeline, *pWallet) {
	s, _ := setup(t, f)
	bw := &Watcher{waiters: map[common.Hash]func(*types.Receipt){}}
	bw.baseFee.Store(gwei(1))
	k := deriveKey("t", 0)
	w := &pWallet{key: k, addr: crypto.PubkeyToAddress(k.PublicKey), flights: map[uint64]*flight{}}
	p := &Pipeline{c: s.c, w: bw, maxPending: 16, queue: 5 * time.Second, wallets: []*pWallet{w}, resend: &Resender{after: 20 * time.Millisecond, maxFee: gwei(200)}}
	return p, w
}

func TestStuckWallet(t *testing.T) {
	f := &fakeNode{noReceipt: true}
	p, w := testPipeline(t, f)
	ctx := context.Background()
	got := make(chan int, 10)
	for i := range 3 {
		_, err := p.sendVia(ctx, common.Address{1}, nil, 21000, func(*types.Receipt) { got <- i })
		must(err)
	}
	p.checkWallet(ctx, w)
	if w.paused.Load() || p.resend.bumps.Load() != 0 {
		t.Fatal("replaced too early")
	}
	time.Sleep(30 * time.Millisecond)
	p.checkWallet(ctx, w)
	head := w.flights[0]
	if !w.paused.Load() || len(head.txs) != 2 || len(w.flights[1].txs) != 1 || len(w.flights[2].txs) != 1 {
		t.Fatal("only the lowest nonce should be replaced, and the wallet paused")
	}
	// The base fee jumps: the ones behind are now too cheap as well.
	p.w.baseFee.Store(gwei(20))
	time.Sleep(30 * time.Millisecond)
	p.checkWallet(ctx, w)
	if len(head.txs) != 3 || len(w.flights[1].txs) != 2 || len(w.flights[2].txs) != 2 {
		t.Fatal("transactions below the base fee should be replaced too")
	}
	// The FIRST version is mined after all: the payment is reported once, the others are forgotten.
	r := &types.Receipt{Status: 1}
	p.resolve(w, head, r)
	p.resolve(w, head, r)
	if len(got) != 1 || !w.paused.Load() || w.pending.Load() != 2 {
		t.Fatalf("reported %d, paused %v, pending %d", len(got), w.paused.Load(), w.pending.Load())
	}
	p.resolve(w, w.flights[1], r)
	p.resolve(w, w.flights[2], r)
	if len(got) != 3 || w.paused.Load() || w.pending.Load() != 0 || len(p.w.waiters) != 0 {
		t.Fatalf("not resumed: reported %d, paused %v, pending %d, waiters %d", len(got), w.paused.Load(), w.pending.Load(), len(p.w.waiters))
	}
}

func TestMinedButUnnoticed(t *testing.T) {
	f := &fakeNode{lookups: 1} // the first lookup already finds the receipt
	p, w := testPipeline(t, f)
	got := make(chan *types.Receipt, 1)
	_, err := p.sendVia(context.Background(), common.Address{1}, nil, 21000, func(r *types.Receipt) { got <- r })
	must(err)
	time.Sleep(30 * time.Millisecond)
	p.checkWallet(context.Background(), w)
	if len(got) != 1 || p.resend.bumps.Load() != 0 || w.paused.Load() {
		t.Fatal("a mined transaction must not be replaced")
	}
}

func TestLostAnswerKeepsNonce(t *testing.T) {
	f := &fakeNode{noReceipt: true, dropPlain: 1}
	p, w := testPipeline(t, f)
	ctx := context.Background()
	_, err := p.sendVia(ctx, common.Address{1}, nil, 21000, func(*types.Receipt) {})
	if err != nil || w.nonce != 1 || len(w.flights) != 1 {
		t.Fatalf("the nonce may be used: err %v, nonce %d", err, w.nonce)
	}
	p.checkWallet(ctx, w)
	if len(f.plainRaws) != 2 || f.plainRaws[0] != f.plainRaws[1] {
		t.Fatalf("the same bytes should be sent again: %d sends", len(f.plainRaws))
	}
}

func TestRefusedFeeIsRetried(t *testing.T) {
	low := &rpcErr{-32000, "max fee per gas less than block base fee"}
	f := &fakeNode{noReceipt: true, refuse: []*rpcErr{low, low}}
	p, w := testPipeline(t, f)
	time.AfterFunc(50*time.Millisecond, func() { p.w.baseFee.Store(gwei(100)) }) // the next block
	_, err := p.sendVia(context.Background(), common.Address{1}, nil, 21000, func(*types.Receipt) {})
	if err != nil || f.plain != 3 || p.feeRetries.Load() != 2 {
		t.Fatalf("err %v, sends %d", err, f.plain)
	}
	tx := w.flights[0].txs[0]
	if w.nonce != 1 || len(w.flights) != 1 || w.pending.Load() != 1 || len(p.w.waiters) != 1 || tx.Nonce() != 0 || tx.GasFeeCap().Cmp(gwei(100)) < 0 {
		t.Fatalf("one transaction with nonce 0 and the new fee expected: nonce %d, flights %d, cap %s", w.nonce, len(w.flights), tx.GasFeeCap())
	}
}

func TestOtherRefusalIsNotRetried(t *testing.T) {
	f := &fakeNode{noReceipt: true, refuse: []*rpcErr{{-32000, "insufficient funds"}}}
	p, w := testPipeline(t, f)
	_, err := p.sendVia(context.Background(), common.Address{1}, nil, 21000, func(*types.Receipt) {})
	if err == nil || f.plain != 1 || len(w.flights) != 0 {
		t.Fatalf("err %v, sends %d, flights %d", err, f.plain, len(w.flights))
	}
}

func TestRefusedFeeGivesUp(t *testing.T) {
	low := &rpcErr{-32000, "max fee per gas less than block base fee"}
	f := &fakeNode{noReceipt: true, refuse: []*rpcErr{low, low, low, low, low, low, low, low}}
	p, w := testPipeline(t, f)
	p.queue = 250 * time.Millisecond
	_, err := p.sendVia(context.Background(), common.Address{1}, nil, 21000, func(*types.Receipt) {})
	if !feeTooLow(err) || len(w.flights) != 0 || w.pending.Load() != 0 {
		t.Fatalf("err %v, flights %d", err, len(w.flights))
	}
}

// TestStuckOnAnvil runs real payments on a real node. ANVIL=/path/to/anvil go test -run Anvil -v
func TestStuckOnAnvil(t *testing.T) {
	bin := os.Getenv("ANVIL")
	if bin == "" {
		t.Skip("ANVIL not set")
	}
	const url, ws = "http://127.0.0.1:8645", "ws://127.0.0.1:8645"
	for _, mode := range []string{"pipeline-async", "pipeline-sync", "baseline-async", "baseline-sync"} {
		for _, cause := range []string{"dropped", "base fee"} {
			for _, after := range []time.Duration{0, 3 * time.Second} {
				name := mode + "/" + cause + "/bump"
				if after == 0 {
					name = mode + "/" + cause + "/off"
				}
				t.Run(name, func(t *testing.T) {
					cmd := exec.Command(bin, "--block-time", "1", "--port", "8645", "--silent")
					must(cmd.Start())
					defer func() { cmd.Process.Kill(); cmd.Wait(); time.Sleep(500 * time.Millisecond) }()
					time.Sleep(2 * time.Second)
					ctx, cancel := context.WithCancel(context.Background())
					defer cancel()
					c := setupChain(ctx, url, ws, "../contracts/out", 5, 1)
					resend := &Resender{after: after, maxFee: gwei(5000)}
					var ss *SyncSender
					if mode == "pipeline-sync" || mode == "baseline-sync" {
						ss = &SyncSender{c: c, timeout: 2 * time.Second, poll: 200 * time.Millisecond}
					}
					const wait = 12 * time.Second
					var f Facilitator
					n := 5
					if mode == "baseline-async" || mode == "baseline-sync" {
						f, n = newBaseline(c, 200*time.Millisecond, wait, wait, ss, resend), 1
					} else {
						f = newPipeline(ctx, c, startWatcher(ctx, c, ss != nil), 16, wait, wait, c.signPayment(c.payers[0], 1), ss, resend)
					}
					must(c.rpc.CallContext(ctx, nil, "evm_setIntervalMining", 0)) // hold blocks while we cause the trouble
					from := crypto.PubkeyToAddress(c.relayers[0].PublicKey)
					first, err := c.eth.NonceAt(ctx, from, nil)
					must(err)
					balance := func() *big.Int {
						return new(big.Int).SetBytes(c.call(ctx, c.usdc, c.usdcABI, "balanceOf", c.payee))
					}
					before := balance()
					res := make(chan Result, n)
					for i := range n {
						go func() { res <- f.Settle(ctx, c.signPayment(c.payers[i], 1000)) }()
					}
					time.Sleep(time.Second)
					if cause == "dropped" {
						var pool struct {
							Pending map[common.Address]map[string]struct{ Hash common.Hash }
						}
						must(c.rpc.CallContext(ctx, &pool, "txpool_content"))
						dropped := false
						for a, m := range pool.Pending {
							if a == from {
								for nonce, tx := range m {
									if nonce == new(big.Int).SetUint64(first).String() {
										must(c.rpc.CallContext(ctx, nil, "anvil_dropTransaction", tx.Hash))
										dropped = true
									}
								}
							}
						}
						if !dropped {
							t.Fatalf("nonce %d not in the pool: %v", first, pool)
						}
					} else {
						must(c.rpc.CallContext(ctx, nil, "anvil_setNextBlockBaseFeePerGas", hexutil.EncodeBig(gwei(300))))
					}
					must(c.rpc.CallContext(ctx, nil, "evm_setIntervalMining", 1))
					codes := map[string]int{}
					for range n {
						codes[(<-res).Code]++
					}
					paid := new(big.Int).Sub(balance(), before).Int64() / 1000
					t.Logf("results %v, paid on chain %d/%d, bumps %d, pauses %d", codes, paid, n, resend.bumps.Load(), resend.pauses.Load())
					if after > 0 && (codes["ok"] != n || paid != int64(n)) {
						t.Fatal("every payment should be mined exactly once")
					}
					if after > 0 {
						if r := f.Settle(ctx, c.signPayment(c.payers[0], 1000)); !r.OK {
							t.Fatalf("wallet did not come back: %s", r.Code)
						}
					}
				})
			}
		}
	}
}
