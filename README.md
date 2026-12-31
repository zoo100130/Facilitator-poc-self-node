# poc-self-node：自架節點上的 x402 facilitator 原型

> 只在本機測試鏈（anvil）上跑。程式用的是 anvil 公開的測試私鑰與 `anvil_setBalance`，
> 不能連到任何有真錢的網路。`MockUSDC` 與 `X402BatchSettler` 都未經審查。

操作流程說明（可直接用瀏覽器開）：[`docs/index.html`](docs/index.html)

## 這個 PoC 做什麼

用 anvil 當「自架節點」，部署一個有 EIP-3009（真的驗 EIP-712 簽章）的 mock USDC 與批次結算合約，
再用 Go 寫的 facilitator 以三種設計跑同樣的付款量，量 TPS、延遲（收到付款到確認上鏈）、
每筆付款的 RPC 呼叫數與 gas。

| 模式 | 對應 | 做法 |
| --- | --- | --- |
| `baseline` | 逐筆鎖 wallet 的設計 | wallet 從取 nonce 鎖到拿到 receipt；每筆重查 code、gas、fee、nonce；每 0.5 秒 poll receipt |
| `pipeline` | 改進方案 A＋B | wallet 只鎖「分配 nonce＋簽署＋廣播」；每 wallet 多筆 pending；本地 nonce；共用 newHeads watcher＋`eth_getBlockReceipts` |
| `batch` | 改進方案 C | 同 pipeline，再把付款每 250 ms（或滿 K 筆）合成一筆 `settleBatch`；每筆仍在交付前上鏈 |

## 資料夾

```
contracts/            MockUSDC.sol、vendor/（X402BatchSettler 原檔複製，未修改）、script/compile.mjs、out/（已編好的 ABI＋bytecode）
facilitator/          Go 程式（main.go、modes.go、watcher.go、chain.go、rpccount.go）
scripts/bench.sh      整組壓測（12 s、2 s、0.2 s 區塊）
results/              每組壓測的 JSON 結果
```

## 在自己電腦上跑

1. 裝 Go 1.24 以上、Node 18 以上、Foundry（`curl -L https://foundry.paradigm.xyz | bash && foundryup`）。
2. 編合約（`contracts/out/` 已附，改了合約才要重編）：
   ```bash
   make contracts
   ```
3. 編 facilitator：
   ```bash
   make build
   ```
4. 跑一組：
   ```bash
   anvil --block-time 2 --gas-limit 60000000 &
   ./bin/poc-facilitator -artifacts contracts/out -mode pipeline -wallets 20 -max-pending 16 -rate 100 -duration 60s
   ```
5. 跑整組（約 25 分鐘）：
   ```bash
   make bench        # 或 ANVIL=/path/to/anvil bash scripts/bench.sh
   ```

## 常用參數

| 參數 | 預設 | 意思 |
| --- | --- | --- |
| `-mode` | pipeline | baseline／pipeline／batch |
| `-wallets` | 20 | relayer EOA 數 |
| `-rate` | 100 | 每秒送進幾筆付款（open loop） |
| `-duration` | 60s | 送多久 |
| `-poll` | 500ms | baseline 的 receipt polling 間隔 |
| `-send` | async | baseline／pipeline 的送出方式；`sync` 用 EIP-7966 的 `eth_sendRawTransactionSync`，見 [`docs/eip-7966-report.md`](docs/eip-7966-report.md) |
| `-sync-timeout` | 6s | `-send sync` 時節點最多等多久，要比出塊時間長 |
| `-bump-after` | 30s | wallet 這麼久沒有進展就視為卡單，用同一個 nonce 加價重送；`0` 關閉 |
| `-max-fee-gwei` | 200 | 加價後 `maxFeePerGas` 的上限；到頂後只重送原交易，不再加價 |
| `-max-pending` | 16 | 每個 wallet 最多幾筆 pending |
| `-batch-max` / `-batch-wait` | 100 / 250ms | 一批最多幾筆、最多等多久 |

輸出 JSON 欄位：`throughput_tps`（成功筆數 ÷ 從開始到最後一筆成功的秒數）、`latency_p50_s`／`p95`／`p99`、
`rpc_per_payment`（量測期間所有 JSON-RPC 呼叫與 WebSocket 通知 ÷ 成功筆數）、`rpc_by_method`、
`gas_per_payment`（batch 為整批 gasUsed 平攤）、`outcomes`（ok／429／timeout／reverted）。

## 卡單加價重送

三種模式都適用，`-send async` 和 `sync` 也都適用（batch 沿用 pipeline 的機制，沒有單獨測過）。

1. wallet 最低的未上鏈 nonce 超過 `-bump-after` 沒有進展時，先用 hash 查所有版本的 receipt，確定還沒上鏈才處理。
2. 暫停分派新付款給這個 wallet，用同一個 nonce、同一份 calldata 重簽，tip 和 fee cap 至少加 12.5%（節點一般要求 10%），並跟上目前行情。
   後面的 nonce 若出價低於目前 base fee 也一起加價，其餘用原本的內容重新廣播。
3. 任何一個版本上鏈都算這筆付款的結果，只回報一次。同一個 nonce 只會有一個版本上鏈，所以不會重複付款。
4. 卡住的 nonce 都上鏈後，wallet 恢復接單。

廣播時連線中斷不再當成失敗：nonce 保留，並重送同一筆已簽名的交易。
付款回報 `timeout` 只代表等太久，之後仍可能上鏈，不可當成失敗重付。
`-bump-after` 要明顯大於出塊時間。結果 JSON 的 `bumps` 是加價次數，`wallet_pauses` 是暫停次數。

限制：in-flight 紀錄只在記憶體，程式重啟後不會接手舊的卡單；若 relayer 金鑰在別處也被使用、nonce 被外部交易用掉，
該 wallet 會一直暫停到重啟。

```bash
cd facilitator
ANVIL=/path/to/anvil go test -run Anvil -v .   # 在 8645 port 開 anvil，製造「交易被節點丟掉」和「base fee 暴漲」兩種卡單
```

## 接到真的節點或測試網

`-rpc` 與 `-ws` 可以指到自架的 Sepolia／Base Sepolia 節點，但目前的 setup 會呼叫 `anvil_setBalance`
並用 anvil 測試私鑰部署合約，**要改 `chain.go` 的 setup**：改成讀入事先準備好、已有測試幣的 relayer 金鑰，
並用已部署的 token 地址。不要把任何 mainnet 金鑰放進這支程式。

## 已知限制

- anvil 沒有 P2P、沒有 builder 競價，也沒有 geth 的 txpool 每帳號 16 slot 限制；真鏈上多筆 pending 的行為要再測。
- MockUSDC 的 gas 與正式 USDC（proxy＋FiatToken）不同，正式 gas 要用測試網 receipt 重量。
- 延遲不含 HTTP 進出、Redis 等共用狀態；baseline 是依常見的逐筆鎖 wallet 做法模擬，不是任何正式系統的程式。

## 2026-12-24 實測摘要（4 vCPU 雲端容器、anvil、每組 60 秒）

| 區塊 | 模式 | Wallet | 送入 TPS | 成功率 | P95（秒） | RPC／筆 | gas／筆 |
| --- | --- | --- | --- | --- | --- | --- | --- |
| 12 s | baseline | 600 | 100 | 58% | 16.7 | 57.4 | 65,124 |
| 12 s | pipeline | 50 | 100 | 96% | 46.3 | 2.0 | 65,123 |
| 12 s | batch | 4 | 100 | 100% | 12.1 | 1.0 | 48,966 |
| 2 s | baseline | 50 | 100 | 28% | 6.5 | 30.5 | 65,130 |
| 2 s | baseline | 300 | 100 | 100% | 2.0 | 17.1 | 65,122 |
| 2 s | pipeline | 20 | 100 | 100% | 1.9 | 2.0 | 65,122 |
| 2 s | batch | 4 | 100 | 100% | 2.1 | 1.1 | 49,821 |
| 2 s | pipeline | 20 | 300 | 100% | 2.0 | 2.0 | 65,120 |
| 2 s | batch | 4 | 300 | 100% | 2.1 | 1.0 | 49,059 |
| 0.2 s | baseline | 50 | 100 | 99.5% | 2.16 | 14.0 | 65,122 |
| 0.2 s | pipeline | 10 | 100 | 100% | 0.20 | 2.1 | 65,122 |
| 0.2 s | batch | 2 | 100 | 100% | 0.35 | 1.2 | 50,101 |

完整數字在 `results/*.json`。分析與成本估算在 Claude Doc「Facilitator 自架節點 PoC：實測與成本估算」。
