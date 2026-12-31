package main

import (
	"context"
	"log"
	"math/big"
	"strconv"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"
)

// Fault makes transactions get stuck in the middle of a run. LOCAL ANVIL ONLY.
//
//	dropped: the node forgets the lowest waiting transaction of relayer 0, so all later nonces of it wait
//	basefee: the base fee jumps above the maxFeePerGas of everything that is waiting, on every relayer
type Fault struct {
	kind string
	fee  *big.Int // basefee: the new base fee
	at   time.Time
	hash common.Hash // dropped: the transaction the node forgot
}

func (f *Fault) inject(ctx context.Context, c *Chain) {
	if f.kind == "basefee" {
		must(c.rpc.CallContext(ctx, nil, "anvil_setNextBlockBaseFeePerGas", hexutil.EncodeBig(f.fee)))
		f.at = time.Now()
		log.Printf("fault: base fee set to %s wei", f.fee)
		return
	}
	from := crypto.PubkeyToAddress(c.relayers[0].PublicKey)
	for ; ; time.Sleep(20 * time.Millisecond) {
		var pool struct {
			Pending map[common.Address]map[string]struct{ Hash common.Hash }
		}
		must(c.rpc.CallContext(ctx, &pool, "txpool_content"))
		low := uint64(1<<64 - 1)
		for s := range pool.Pending[from] {
			n, err := strconv.ParseUint(s, 10, 64)
			must(err)
			low = min(low, n)
		}
		tx, ok := pool.Pending[from][strconv.FormatUint(low, 10)]
		if !ok {
			continue // nothing is waiting right now
		}
		var gone *common.Hash
		if err := c.rpc.CallContext(ctx, &gone, "anvil_dropTransaction", tx.Hash); err != nil || gone == nil {
			continue // mined in between
		}
		f.at, f.hash = time.Now(), tx.Hash
		log.Printf("fault: dropped nonce %d of %s", low, from)
		return
	}
}

// addFaultStats compares the payments after the fault with those before it.
func addFaultStats(res map[string]any, f *Fault, t0 time.Time, recs []record) {
	var normal time.Duration
	var ends []time.Time
	for _, r := range recs {
		if !r.res.OK {
			continue
		}
		ends = append(ends, r.end)
		if r.end.Before(f.at) {
			normal = max(normal, r.end.Sub(r.start))
		}
	}
	slow := 0
	var worst time.Duration
	back := f.at
	for _, r := range recs {
		if d := r.end.Sub(r.start); r.res.OK && r.end.After(f.at) && d > normal {
			slow++
			worst = max(worst, d)
			if r.end.After(back) {
				back = r.end
			}
		}
	}
	res["fault"], res["fault_at_s"] = f.kind, f.at.Sub(t0).Seconds()
	res["normal_max_latency_s"] = normal.Seconds()
	res["slow_payments"], res["worst_latency_s"] = slow, worst.Seconds()
	res["back_to_normal_s"] = back.Sub(f.at).Seconds() // until the last slow payment was mined
}

// addTimeline counts settled payments per 2 s, and the longest time without any.
func addTimeline(res map[string]any, t0 time.Time, recs []record) {
	var last time.Duration
	for _, r := range recs {
		if r.res.OK {
			last = max(last, r.end.Sub(t0))
		}
	}
	const step = 100 * time.Millisecond
	fine := make([]int, int(last/step)+1)
	for _, r := range recs {
		if r.res.OK {
			fine[int(r.end.Sub(t0)/step)]++
		}
	}
	line := make([]int, len(fine)/20+1)
	gap, longest := 0, 0
	for i, k := range fine {
		line[i/20] += k
		if gap++; k > 0 {
			longest, gap = max(longest, gap), 0
		}
	}
	res["settled_per_2s"], res["longest_stall_s"] = line, float64(longest)*step.Seconds()
}

// addPaidCheck counts the token's own AuthorizationUsed and Transfer events for every payment.
func addPaidCheck(ctx context.Context, c *Chain, res map[string]any, from uint64, pays []*Payment, recs []record) {
	end, err := c.eth.BlockNumber(ctx)
	must(err)
	used := map[[32]byte]int{}
	transfers := 0
	for b := from + 1; b <= end; b += 5 {
		logs, err := c.eth.FilterLogs(ctx, ethereum.FilterQuery{FromBlock: new(big.Int).SetUint64(b), ToBlock: new(big.Int).SetUint64(min(b+4, end)), Addresses: []common.Address{c.usdc}})
		must(err)
		for _, l := range logs {
			switch l.Topics[0] {
			case c.usdcABI.Events["AuthorizationUsed"].ID:
				used[l.Topics[2]]++
			case c.usdcABI.Events["Transfer"].ID:
				transfers++
			}
		}
	}
	once, twice, unpaid, wrong := 0, 0, 0, 0
	for i, p := range pays {
		switch k := used[p.Nonce]; {
		case k == 1:
			once++
		case k > 1:
			twice++
		default:
			unpaid++
		}
		if (used[p.Nonce] > 0) != recs[i].res.OK {
			wrong++
		}
	}
	res["paid_once"], res["paid_twice"], res["unpaid"] = once, twice, unpaid
	res["token_transfers"] = transfers
	res["reported_wrong"] = wrong // reported as failed but paid, or the other way round
}

// droppedStillGone reports whether the forgotten transaction itself was not mined after all.
func (f *Fault) droppedStillGone(ctx context.Context, c *Chain) bool {
	rc, err := c.eth.TransactionReceipt(ctx, f.hash)
	return err != nil || rc == nil
}
