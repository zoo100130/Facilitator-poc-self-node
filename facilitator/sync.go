package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/rpc"
)

// EIP-7966: https://eips.ethereum.org/EIPS/eip-7966
const (
	methodSendSync     = "eth_sendRawTransactionSync"
	codeSyncTimeout    = 4 // in the mempool, but no receipt within the timeout
	codeSyncQueued     = 5 // not ready for execution
	codeSyncNonceGap   = 6 // nonce too high, NOT added to the mempool
	codeMethodNotFound = -32601
)

// errRejected means the node definitely did not accept the transaction, so its nonce is free.
var errRejected = errors.New("transaction rejected")

// SyncSender broadcasts with eth_sendRawTransactionSync and takes the receipt from the response.
// It only ever re-sends the same signed bytes (same hash), so a retry can never pay twice.
type SyncSender struct {
	c       *Chain
	timeout time.Duration // passed to the node, in milliseconds
	poll    time.Duration // receipt polling interval after a timeout

	timeouts   atomic.Int64
	gapRetries atomic.Int64
	resends    atomic.Int64
}

// checkSupport asks for the method with an empty transaction: any error but "method not found" will do.
func (s *SyncSender) checkSupport(ctx context.Context) error {
	var r *types.Receipt
	err := s.c.rpc.CallContext(ctx, &r, methodSendSync, "0x")
	var re rpc.Error
	if err == nil || (errors.As(err, &re) && re.ErrorCode() != codeMethodNotFound) {
		return nil
	}
	return fmt.Errorf("node does not support %s: %w", methodSendSync, err)
}

// Send returns the receipt, errRejected, or ctx's error when the outcome is still unknown.
func (s *SyncSender) Send(ctx context.Context, tx *types.Transaction) (*types.Receipt, error) {
	raw, err := tx.MarshalBinary()
	if err != nil {
		return nil, fmt.Errorf("%w: %v", errRejected, err)
	}
	maybeSent := false // an earlier attempt ended without an answer from the node
	for {
		var r *types.Receipt
		err := s.c.rpc.CallContext(ctx, &r, methodSendSync, hexutil.Encode(raw), s.timeout.Milliseconds())
		if err == nil && r != nil {
			return r, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		var re rpc.Error
		if !errors.As(err, &re) {
			// Connection lost, HTTP error or empty answer: it may or may not be in the mempool.
			maybeSent = true
			s.resends.Add(1)
			if err := sleepCtx(ctx, s.poll); err != nil {
				return nil, err
			}
			continue
		}
		switch re.ErrorCode() {
		case codeSyncTimeout:
			s.timeouts.Add(1)
			return s.waitByHash(ctx, tx.Hash())
		case codeSyncNonceGap:
			// A lower nonce of this wallet is still on its way to the node.
			s.gapRetries.Add(1)
			if err := sleepCtx(ctx, 20*time.Millisecond); err != nil {
				return nil, err
			}
			continue
		case codeSyncQueued:
			// The EIP is not consistent on whether the node keeps the transaction, so look.
			if _, _, err := s.c.eth.TransactionByHash(ctx, tx.Hash()); err == nil {
				return s.waitByHash(ctx, tx.Hash())
			}
		}
		if maybeSent || alreadyKnown(re.Error()) {
			return s.waitByHash(ctx, tx.Hash())
		}
		return nil, fmt.Errorf("%w: %v", errRejected, re)
	}
}

func (s *SyncSender) waitByHash(ctx context.Context, h common.Hash) (*types.Receipt, error) {
	for {
		if r, err := s.c.eth.TransactionReceipt(ctx, h); err == nil && r != nil {
			return r, nil
		}
		if err := sleepCtx(ctx, s.poll); err != nil {
			return nil, err
		}
	}
}

func alreadyKnown(msg string) bool {
	msg = strings.ToLower(msg)
	return strings.Contains(msg, "already known") || strings.Contains(msg, "already imported")
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}
