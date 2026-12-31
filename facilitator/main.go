// Command poc-facilitator is a minimal x402 "exact" (EIP-3009) facilitator prototype that runs
// against a self-hosted devnet node (anvil) and measures TPS, latency and RPC calls per payment
// for three designs: baseline (lock wallet until receipt), pipeline (plan A+B) and batch (plan C).
// LOCAL DEVNET ONLY: it uses anvil's public test key and anvil_setBalance.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"math/big"
	"os"
	"sort"
	"sync"
	"time"
)

type record struct {
	start, end time.Time
	res        Result
}

func main() {
	httpURL := flag.String("rpc", "http://127.0.0.1:8545", "node HTTP JSON-RPC")
	wsURL := flag.String("ws", "ws://127.0.0.1:8545", "node WebSocket (for newHeads)")
	art := flag.String("artifacts", "../contracts/out", "compiled contract JSON dir")
	mode := flag.String("mode", "pipeline", "baseline | pipeline | batch")
	wallets := flag.Int("wallets", 20, "relayer (facilitator) EOAs in the pool")
	payers := flag.Int("payers", 200, "simulated paying clients")
	rate := flag.Float64("rate", 100, "offered load, payments per second (open loop)")
	dur := flag.Duration("duration", 60*time.Second, "load duration")
	poll := flag.Duration("poll", 500*time.Millisecond, "baseline: receipt polling interval")
	maxPending := flag.Int("max-pending", 16, "pipeline/batch: max in-flight txs per wallet")
	maxBatch := flag.Int("batch-max", 100, "batch: max payments per settleBatch tx (contract cap 200)")
	batchWait := flag.Duration("batch-wait", 250*time.Millisecond, "batch: max time a payment waits to join a batch")
	timeout := flag.Duration("timeout", 180*time.Second, "per-payment settle timeout")
	send := flag.String("send", "async", "async (eth_sendRawTransaction) | sync (EIP-7966 eth_sendRawTransactionSync); baseline and pipeline only")
	syncTimeout := flag.Duration("sync-timeout", 6*time.Second, "send=sync: how long the node may wait for the receipt; keep it above the block time")
	bumpAfter := flag.Duration("bump-after", 30*time.Second, "replace a transaction with a higher fee when its wallet made no progress for this long, and pause the wallet until then; 0 = never")
	maxFeeGwei := flag.Int64("max-fee-gwei", 200, "highest maxFeePerGas a replacement may use")
	setupRPC := flag.String("setup-rpc", "", "node HTTP URL for the unmeasured setup (default: same as -rpc)")
	label := flag.String("label", "", "free text label stored in the JSON result")
	out := flag.String("out", "", "write JSON result here")
	flag.Parse()

	if *send != "async" && *send != "sync" {
		log.Fatalf("unknown send %q", *send)
	}
	if *send == "sync" && *mode == "batch" {
		log.Fatal("-send sync supports baseline and pipeline only")
	}
	if *syncTimeout < time.Millisecond || *syncTimeout >= httpTimeout {
		log.Fatalf("-sync-timeout must be between 1ms and the HTTP timeout (%s)", httpTimeout)
	}

	if *bumpAfter < 0 || *maxFeeGwei < 1 {
		log.Fatal("-bump-after must not be negative and -max-fee-gwei must be at least 1")
	}
	resend := &Resender{after: *bumpAfter, maxFee: new(big.Int).Mul(big.NewInt(*maxFeeGwei), big.NewInt(1e9))}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	log.Printf("setup: deploying MockUSDC + X402BatchSettler, funding %d wallets, %d payers", *wallets, *payers)
	ws := *wsURL
	if *mode == "baseline" {
		ws = ""
	}
	setupURL := *setupRPC
	if setupURL == "" {
		setupURL = *httpURL
	}
	c := setupChain(ctx, setupURL, ws, *art, *payers, *wallets)
	if setupURL != *httpURL {
		c.connect(ctx, *httpURL)
	}
	var ss *SyncSender
	if *send == "sync" {
		ss = &SyncSender{c: c, timeout: *syncTimeout, poll: *poll}
		if err := ss.checkSupport(ctx); err != nil {
			log.Fatal(err)
		}
	}

	n := int(*rate * dur.Seconds())
	pays := make([]*Payment, n)
	for i := range pays {
		pays[i] = c.signPayment(c.payers[i%len(c.payers)], 1000) // 0.001 mUSDC
	}
	samples := make([]*Payment, 21)
	for i := range samples {
		samples[i] = c.signPayment(c.payers[i%len(c.payers)], 1)
	}

	var f Facilitator
	var pl *Pipeline
	var bt *Batch
	var watcher *Watcher
	switch *mode {
	case "baseline":
		f = newBaseline(c, *poll, *timeout, ss, resend)
	case "pipeline", "batch":
		watcher = startWatcher(ctx, c, ss != nil)
		pl = newPipeline(ctx, c, watcher, *maxPending, *timeout, samples[0], ss, resend)
		f = pl
		if *mode == "batch" {
			bt = newBatch(ctx, pl, *maxBatch, *batchWait, samples)
			f = bt
		}
	default:
		log.Fatalf("unknown mode %q", *mode)
	}
	c.counter.reset() // count only the measured run
	if watcher != nil {
		watcher.blocks.Store(0)
	}
	startBlock, _ := c.eth.BlockNumber(ctx)
	c.counter.reset()

	log.Printf("run: mode=%s send=%s rate=%.0f/s duration=%s wallets=%d payments=%d", *mode, *send, *rate, *dur, *wallets, n)
	recs := make([]record, n)
	var wg sync.WaitGroup
	interval := time.Duration(float64(time.Second) / *rate)
	t0 := time.Now()
	for i := 0; i < n; i++ {
		target := t0.Add(time.Duration(i) * interval)
		if d := time.Until(target); d > 0 {
			time.Sleep(d)
		}
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			s := time.Now()
			if err := f.Verify(ctx, pays[i]); err != nil {
				recs[i] = record{s, time.Now(), Result{Code: "verify"}}
				return
			}
			r := f.Settle(ctx, pays[i])
			recs[i] = record{s, time.Now(), r}
		}(i)
	}
	sendEnd := time.Since(t0)
	wg.Wait()
	total := time.Since(t0)
	rpcTotal, perMethod := c.counter.snapshot()
	endBlock, _ := c.eth.BlockNumber(ctx)

	// ---- stats
	codes := map[string]int{}
	var lat []float64
	var gasSum uint64
	var lastOK time.Time
	var holdSum time.Duration
	for _, r := range recs {
		codes[r.res.Code]++
		holdSum += r.res.Hold
		if r.res.OK {
			lat = append(lat, r.end.Sub(r.start).Seconds())
			gasSum += r.res.GasUsed
			if r.end.After(lastOK) {
				lastOK = r.end
			}
		}
	}
	sort.Float64s(lat)
	pct := func(q float64) float64 {
		if len(lat) == 0 {
			return 0
		}
		return lat[min(len(lat)-1, int(q*float64(len(lat))))]
	}
	ok := len(lat)
	res := map[string]any{
		"label": *label, "mode": *mode, "send": *send, "offered_tps": *rate, "duration_s": dur.Seconds(),
		"wallets": *wallets, "payments": n, "outcomes": codes,
		"success": ok, "success_rate": float64(ok) / float64(n),
		"throughput_tps":    float64(ok) / lastOK.Sub(t0).Seconds(),
		"send_window_s":     sendEnd.Seconds(),
		"wall_s":            total.Seconds(),
		"latency_p50_s":     pct(0.50),
		"latency_p95_s":     pct(0.95),
		"latency_p99_s":     pct(0.99),
		"rpc_total":         rpcTotal,
		"rpc_per_payment":   float64(rpcTotal) / float64(max(ok, 1)),
		"rpc_per_second":    float64(rpcTotal) / total.Seconds(),
		"rpc_by_method":     perMethod,
		"gas_per_payment":   float64(gasSum) / float64(max(ok, 1)),
		"blocks":            endBlock - startBlock,
		"avg_wallet_hold_s": holdSum.Seconds() / float64(max(n, 1)),
	}
	res["peak_open_http"] = c.counter.peakOpen()
	if resend.on() {
		res["bump_after_s"] = bumpAfter.Seconds()
		res["bumps"] = resend.bumps.Load()
		res["wallet_pauses"] = resend.pauses.Load()
	}
	if ss != nil {
		res["sync_timeout_s"] = syncTimeout.Seconds()
		res["sync_timeouts"] = ss.timeouts.Load()
		res["sync_nonce_gap_retries"] = ss.gapRetries.Load()
		res["sync_resends"] = ss.resends.Load()
	}
	if pl != nil {
		used, peak := pl.walletStats()
		res["wallets_used"], res["peak_pending_per_wallet"] = used, peak
		res["max_pending"] = *maxPending
	}
	if bt != nil {
		res["batches"] = bt.batches.Load()
		res["avg_batch_size"] = float64(bt.items.Load()) / float64(max(bt.batches.Load(), 1))
		res["batch_wait_s"] = batchWait.Seconds()
	}
	if *mode == "baseline" {
		res["poll_s"] = poll.Seconds()
	}
	b, _ := json.MarshalIndent(res, "", "  ")
	fmt.Println(string(b))
	if *out != "" {
		must(os.WriteFile(*out, b, 0o644))
	}
}
