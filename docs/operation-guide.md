# Facilitator PoC 操作指南（Windows）

在自己的電腦上開一條本機測試鏈，送模擬付款，量 TPS、延遲和 RPC 用量。
2026-12-31 在這台電腦的 PowerShell 逐一跑過，環境是 Go 1.27.5、Node 26.15.0、anvil 1.11.0。

> **只能用在本機測試鏈。** 程式用的是 anvil 公開的測試私鑰，不要連到有真錢的網路，也不要放進真的金鑰。

指令都在 PowerShell 執行，而且都從專案根目錄開始：

```powershell
cd C:\Users\haushuk\Desktop\rd\Facilitator-poc-self-node
```

`-send`、`-sync-timeout` 需要分支 `feat/eip-7966-sync-send` 或 `feat/stuck-tx-bump`；`-bump-after`、`-max-fee-gwei` 只在 `feat/stuck-tx-bump`（[PR 1](https://github.com/zoo100130/Facilitator-poc-self-node/pull/1)）。合併到 `main` 之後就不用切分支。用 `git branch --show-current` 看目前在哪個分支。

## 1. 快速開始

**第一步：編譯。** 第一次使用、換分支或改過 Go 程式後都要重做。

```powershell
go build -C facilitator -o ..\bin\poc-facilitator.exe .
```

**第二步：開測試鏈。** 開一個 PowerShell 視窗執行，讓它一直開著：

```powershell
..\.foundry\bin\anvil.exe --block-time 2 --gas-limit 60000000 --port 8645 --silent
```

這裡用 8645，因為 8545 常被 batchpass 的 Hardhat 節點占用。`--silent` 讓它不印任何訊息，畫面空白是正常的。

**第三步：送付款。** 另開一個視窗，跑 30 秒：

```powershell
.\bin\poc-facilitator.exe -artifacts contracts/out -rpc http://127.0.0.1:8645 -ws ws://127.0.0.1:8645 -mode pipeline -wallets 20 -rate 100 -duration 30s -out results/my-run.json
```

跑完會印出一段 JSON，並存到 `results/my-run.json`。`success_rate` 是 `1` 就代表全部成功。

**第四步：關掉測試鏈。** 回到第一個視窗按 `Ctrl+C`。每次測試都重開一條，結果才不會互相影響。

## 2. 選模式

把第三步的 `-mode` 和後面的參數換掉即可：

| 模式 | 參數 | 做法 |
| --- | --- | --- |
| `baseline` | `-mode baseline -wallets 300` | 一個 wallet 一次只處理一筆，確認上鏈才放開 |
| `pipeline` | `-mode pipeline -wallets 20 -max-pending 16` | wallet 只在簽署和廣播時鎖住，可同時有多筆等上鏈 |
| `batch` | `-mode batch -wallets 4 -batch-wait 250ms` | 多筆付款合成一筆交易 |

## 3. 選送出方式（EIP-7966）

`baseline` 和 `pipeline` 可以加上：

```text
-send sync -sync-timeout 6s
```

節點會等交易上鏈，直接在回應裡帶 receipt。`batch` 不支援，會直接報錯。

- 節點跟程式在同一台：用預設的 `async` 就好，實測幾乎沒差。
- 節點在遠端：可以用 `sync`，延遲約少一次網路來回。
- `-sync-timeout` 要比出塊時間長，並小於 30 秒。

實測數字在 [eip-7966-report.md](eip-7966-report.md)。

## 4. 卡單加價重送

預設開啟，三種模式都適用。wallet 超過 30 秒沒有進展時，程式會用同一個 nonce 加價重送，並暫停給它新付款，等卡住的交易上鏈再恢復。

| 參數 | 預設 | 用途 |
| --- | --- | --- |
| `-bump-after` | `30s` | 多久沒進展算卡單，要明顯大於出塊時間；`0` 是關閉 |
| `-max-fee-gwei` | `200` | 加價後手續費（`maxFeePerGas`）的上限 |

結果裡的 `bumps` 是加價次數，`wallet_pauses` 是暫停次數，正常情況都是 0。

**看到 `timeout` 不要換一筆重付。** 它只代表等太久，那筆交易之後仍可能上鏈。

## 5. 看結果

不想看整段 JSON 時，只挑重點：

```powershell
Get-Content results\my-run.json | ConvertFrom-Json | Select-Object success_rate, throughput_tps, latency_p50_s, latency_p95_s, rpc_per_payment, outcomes
```

| 欄位 | 意思 |
| --- | --- |
| `success_rate` | 成功比例，`1` 是 100% |
| `throughput_tps` | 每秒完成幾筆 |
| `latency_p50_s`、`latency_p95_s` | 一半／95% 的付款在幾秒內確認上鏈 |
| `rpc_per_payment` | 每筆付款呼叫節點幾次 |
| `avg_wallet_hold_s` | 每筆平均鎖住 wallet 幾秒 |
| `outcomes` | 各種結果的筆數，見下表 |

| 結果 | 意思 | 怎麼處理 |
| --- | --- | --- |
| `ok` | 成功 | |
| `429` | 5 秒內等不到可用的 wallet | 加大 `-wallets`；`pipeline` 也可加大 `-max-pending` |
| `timeout` | 180 秒內沒確認 | 查區塊是否滿了；不要重付 |
| `verify` | 送出前的檢查沒過，或連不到節點 | 確認 anvil 還開著 |
| `send` | 節點拒收 | 看終端機訊息 |
| `reverted` | 上鏈了但執行失敗 | 檢查合約和付款資料 |

## 6. 跑 async／sync 對照

先編譯延遲 proxy，只要做一次：

```powershell
go build -C facilitator -o ..\bin\delayproxy.exe ./cmd/delayproxy
```

先跑約 20 秒的短版，確認環境沒問題。腳本會自己開關 anvil，使用 8645 和 8646，所以要先關掉手動開的測試鏈：

```powershell
$env:ANVIL='../.foundry/bin/anvil.exe'; $env:DUR='5s'; $env:REPS='1'; $env:BLOCKS='0.2'; $env:RTTS='0'; $env:MODES='pipeline'; $env:OUT='logs/quick'
```

```powershell
& 'C:\Program Files\Git\bin\bash.exe' scripts/bench-7966.sh
```

```powershell
node scripts/summarize-7966.mjs logs/quick
```

要跑完整版，先清掉短版設定並指定新的輸出資料夾，再執行同一支腳本。共 72 組，約 1 小時，期間電腦不要睡眠：

```powershell
Remove-Item Env:DUR, Env:REPS, Env:BLOCKS, Env:RTTS, Env:MODES; $env:OUT='results/my-7966'
```

中斷後重跑同一支腳本，會跳過已有結果的組別。想重測某一組，就先刪掉它的 JSON。電腦睡眠時正在跑的那一組，數字不能用，也要刪掉重跑。

## 7. 改程式後的測試

一般測試，幾秒鐘：

```powershell
go test -C facilitator ./...
```

卡單測試會自己在 8645 開 anvil，約 4 分鐘（只在 `feat/stuck-tx-bump`）：

```powershell
$env:ANVIL=(Resolve-Path ..\.foundry\bin\anvil.exe).Path; go test -C facilitator -run Anvil -v .
```

改了合約才需要重編合約：

```powershell
cd contracts
```

```powershell
npm install --no-save solc@0.8.28
```

```powershell
node script/compile.mjs
```

```powershell
cd ..
```

成功時會印出 `MockUSDC bytes` 和 `X402BatchSettler bytes` 兩行。

## 8. 常見問題

| 狀況 | 處理 |
| --- | --- |
| `connection refused` | anvil 沒開，或 port 不同。確認 `-rpc` 和 `-ws` 都指到 8645 |
| 找不到 `MockUSDC.json` | 不在專案根目錄，或漏了 `-artifacts contracts/out` |
| `flag provided but not defined` | 分支沒有這個參數，或換分支後沒重新編譯 |
| 找不到 `make` | 這台電腦沒裝，照本指南的指令即可 |
| `make contracts` 失敗 | 腳本的路徑設定有問題，改用第 7 節的指令 |
| `npm install` 出現 `EPERM` | npm 快取資料夾寫不進去，改用 `npm install --no-save --cache "$env:TEMP\npm-cache" solc@0.8.28` |
| 直接打 `bash` 結果不對 | PowerShell 的 `bash` 是 WSL，要用第 6 節的 Git Bash 完整路徑 |
| 想跑 `scripts/bench.sh` | 它固定用 8545，會和 Hardhat 節點衝突；先確認 8545 沒人使用 |

查 8545、8645、8646 有沒有被占用：

```powershell
Get-NetTCPConnection -State Listen -LocalPort 8545,8645,8646 -ErrorAction SilentlyContinue | Select-Object LocalPort, OwningProcess
```

## 9. 接測試網之前

目前還不能直接接 Sepolia 或 Base Sepolia。要先改 `facilitator/chain.go` 的準備流程：改讀已有測試幣的 relayer 金鑰和已部署的 token 地址，並拿掉 `anvil_setBalance`。
