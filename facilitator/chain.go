package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"
)

// anvil / hardhat default account #0. A PUBLIC test key: only ever use it on a local devnet.
const devDeployerKey = "ac0974bec39a17e36ba4a6b4d238ff944bacb478cbed5efcae784d7bf4f2ff80"

var permit2Addr = common.HexToAddress("0x000000000022D473030F116dDEE9F6B43aC78BA3")

type artifact struct {
	ABI      json.RawMessage `json:"abi"`
	Bytecode string          `json:"bytecode"`
}

func loadArtifact(dir, name string) (abi.ABI, []byte) {
	b, err := os.ReadFile(filepath.Join(dir, name+".json"))
	must(err)
	var a artifact
	must(json.Unmarshal(b, &a))
	parsed, err := abi.JSON(strings.NewReader(string(a.ABI)))
	must(err)
	return parsed, common.FromHex(a.Bytecode)
}

// Chain holds everything shared by the facilitator modes.
type Chain struct {
	rpc      *rpc.Client       // HTTP, counted
	eth      *ethclient.Client // wraps rpc
	ws       *rpc.Client       // WebSocket for newHeads (notifications counted manually)
	counter  *countingTransport
	chainID  *big.Int
	signer   types.Signer
	usdcABI  abi.ABI
	setABI   abi.ABI
	usdc     common.Address
	settler  common.Address
	domain   [32]byte
	payee    common.Address
	payers   []*ecdsa.PrivateKey
	relayers []*ecdsa.PrivateKey
}

func deriveKey(label string, i int) *ecdsa.PrivateKey {
	k, err := crypto.ToECDSA(crypto.Keccak256([]byte(fmt.Sprintf("%s-%d", label, i))))
	must(err)
	return k
}

func setupChain(ctx context.Context, httpURL, wsURL, artDir string, nPayers, nRelayers int) *Chain {
	ct := newCountingTransport()
	rc, err := rpc.DialOptions(ctx, httpURL, rpc.WithHTTPClient(httpClient(ct)))
	must(err)
	c := &Chain{rpc: rc, eth: ethclient.NewClient(rc), counter: ct}
	if wsURL != "" {
		c.ws, err = rpc.DialContext(ctx, wsURL)
		must(err)
	}
	c.chainID, err = c.eth.ChainID(ctx)
	must(err)
	c.signer = types.LatestSignerForChainID(c.chainID)
	var usdcCode, setCode []byte
	c.usdcABI, usdcCode = loadArtifact(artDir, "MockUSDC")
	c.setABI, setCode = loadArtifact(artDir, "X402BatchSettler")

	dk, _ := crypto.HexToECDSA(devDeployerKey)
	c.usdc = c.deploy(ctx, dk, usdcCode)
	ctorArgs, err := c.setABI.Pack("", permit2Addr)
	must(err)
	c.settler = c.deploy(ctx, dk, append(setCode, ctorArgs...))

	out := c.call(ctx, c.usdc, c.usdcABI, "DOMAIN_SEPARATOR")
	copy(c.domain[:], out)

	c.payee = crypto.PubkeyToAddress(deriveKey("poc-payee", 0).PublicKey)
	addrs := []common.Address{}
	for i := 0; i < nPayers; i++ {
		k := deriveKey("poc-payer", i)
		c.payers = append(c.payers, k)
		addrs = append(addrs, crypto.PubkeyToAddress(k.PublicKey))
	}
	for i := 0; i < len(addrs); i += 200 {
		j := min(i+200, len(addrs))
		data, err := c.usdcABI.Pack("mintBatch", addrs[i:j], big.NewInt(1e15))
		must(err)
		c.sendAndWait(ctx, dk, &c.usdc, data, 0)
	}
	for i := 0; i < nRelayers; i++ {
		k := deriveKey("poc-relayer", i)
		c.relayers = append(c.relayers, k)
		a := crypto.PubkeyToAddress(k.PublicKey)
		// local devnet cheat: give each relayer 100 ETH for gas
		must(c.rpc.CallContext(ctx, nil, "anvil_setBalance", a, hexutil.EncodeBig(new(big.Int).Mul(big.NewInt(100), big.NewInt(1e18)))))
	}
	return c
}

// connect points the measured traffic at another URL (e.g. a delay proxy) after a direct setup.
func (c *Chain) connect(ctx context.Context, httpURL string) {
	rc, err := rpc.DialOptions(ctx, httpURL, rpc.WithHTTPClient(httpClient(c.counter)))
	must(err)
	c.rpc, c.eth = rc, ethclient.NewClient(rc)
}

func (c *Chain) call(ctx context.Context, to common.Address, a abi.ABI, method string, args ...any) []byte {
	data, err := a.Pack(method, args...)
	must(err)
	out, err := c.eth.CallContract(ctx, ethereum.CallMsg{To: &to, Data: data}, nil)
	must(err)
	return out
}

func (c *Chain) deploy(ctx context.Context, k *ecdsa.PrivateKey, code []byte) common.Address {
	r := c.sendAndWait(ctx, k, nil, code, 0)
	if r.Status != 1 {
		panic("deploy failed")
	}
	return r.ContractAddress
}

// sendAndWait is used for setup only (not measured).
func (c *Chain) sendAndWait(ctx context.Context, k *ecdsa.PrivateKey, to *common.Address, data []byte, gas uint64) *types.Receipt {
	from := crypto.PubkeyToAddress(k.PublicKey)
	nonce, err := c.eth.PendingNonceAt(ctx, from)
	must(err)
	if gas == 0 {
		gas, err = c.eth.EstimateGas(ctx, ethereum.CallMsg{From: from, To: to, Data: data})
		must(err)
		gas = gas * 13 / 10
	}
	h, err := c.eth.HeaderByNumber(ctx, nil)
	must(err)
	tip := big.NewInt(1e9)
	feeCap := new(big.Int).Add(new(big.Int).Mul(h.BaseFee, big.NewInt(4)), tip)
	tx, err := types.SignNewTx(k, c.signer, &types.DynamicFeeTx{ChainID: c.chainID, Nonce: nonce, GasTipCap: tip, GasFeeCap: feeCap, Gas: gas, To: to, Data: data})
	must(err)
	must(c.eth.SendTransaction(ctx, tx))
	for {
		r, err := c.eth.TransactionReceipt(ctx, tx.Hash())
		if err == nil {
			return r
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// Payment is one x402 "exact" EIP-3009 authorization signed by the payer.
type Payment struct {
	ID          [32]byte
	From        common.Address
	To          common.Address
	Value       *big.Int
	ValidAfter  *big.Int
	ValidBefore *big.Int
	Nonce       [32]byte
	V           uint8
	R, S        [32]byte
	digest      [32]byte
}

var twaTypehash = crypto.Keccak256Hash([]byte("TransferWithAuthorization(address from,address to,uint256 value,uint256 validAfter,uint256 validBefore,bytes32 nonce)"))

func (c *Chain) signPayment(k *ecdsa.PrivateKey, value int64) *Payment {
	p := &Payment{From: crypto.PubkeyToAddress(k.PublicKey), To: c.payee, Value: big.NewInt(value),
		ValidAfter: big.NewInt(0), ValidBefore: big.NewInt(time.Now().Add(24 * time.Hour).Unix())}
	rand.Read(p.Nonce[:])
	rand.Read(p.ID[:])
	enc := make([]byte, 0, 7*32)
	enc = append(enc, twaTypehash.Bytes()...)
	enc = append(enc, common.LeftPadBytes(p.From.Bytes(), 32)...)
	enc = append(enc, common.LeftPadBytes(p.To.Bytes(), 32)...)
	enc = append(enc, common.LeftPadBytes(p.Value.Bytes(), 32)...)
	enc = append(enc, common.LeftPadBytes(p.ValidAfter.Bytes(), 32)...)
	enc = append(enc, common.LeftPadBytes(p.ValidBefore.Bytes(), 32)...)
	enc = append(enc, p.Nonce[:]...)
	structHash := crypto.Keccak256(enc)
	copy(p.digest[:], crypto.Keccak256([]byte{0x19, 0x01}, c.domain[:], structHash))
	sig, err := crypto.Sign(p.digest[:], k)
	must(err)
	copy(p.R[:], sig[:32])
	copy(p.S[:], sig[32:64])
	p.V = sig[64] + 27
	return p
}

// verifySigLocally is the facilitator's local EIP-712 check (no RPC).
func (p *Payment) verifySigLocally() bool {
	sig := append(append(append([]byte{}, p.R[:]...), p.S[:]...), p.V-27)
	pub, err := crypto.SigToPub(p.digest[:], sig)
	return err == nil && crypto.PubkeyToAddress(*pub) == p.From
}

func (c *Chain) twaCalldata(p *Payment) []byte {
	data, err := c.usdcABI.Pack("transferWithAuthorization", p.From, p.To, p.Value, p.ValidAfter, p.ValidBefore, p.Nonce, p.V, p.R, p.S)
	must(err)
	return data
}

// settler Item tuple
type settlerItem struct {
	PaymentId   [32]byte
	Kind        uint8
	Token       common.Address
	From        common.Address
	To          common.Address
	Value       *big.Int
	ValidAfter  *big.Int
	ValidBefore *big.Int
	Nonce       [32]byte
	Signature   []byte
}

func (c *Chain) batchCalldata(ps []*Payment) []byte {
	items := make([]settlerItem, len(ps))
	for i, p := range ps {
		sig := append(append(append([]byte{}, p.R[:]...), p.S[:]...), p.V)
		items[i] = settlerItem{p.ID, 0, c.usdc, p.From, p.To, p.Value, p.ValidAfter, p.ValidBefore, p.Nonce, sig}
	}
	data, err := c.setABI.Pack("settleBatch", items)
	must(err)
	return data
}

func (c *Chain) payeeBalance(ctx context.Context) *big.Int {
	return new(big.Int).SetBytes(c.call(ctx, c.usdc, c.usdcABI, "balanceOf", c.payee))
}

func must(err error) {
	if err != nil {
		panic(err)
	}
}
