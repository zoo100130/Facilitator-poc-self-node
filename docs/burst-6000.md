# 6,000 筆付款同時湧入：batch 與 nonce 排隊的影響

2026-12-31 在本機 anvil 實測，區塊 gas 上限 6,000 萬。每組都是 6,000 筆同時送入，全部成功，並以收款地址的代幣餘額確認。

## 結論

- **可以用 batch 加速。** 2 秒出塊時，6,000 筆約 10 到 11 秒全部上鏈，用 5 到 6 個區塊。
- **用了 batch，nonce 就不是瓶頸。** 6,000 筆只剩約 60 筆交易，1 個和 4 個 relayer 一樣快，限制來自區塊 gas。
- **逐筆送出時，nonce 排隊影響很大。** 1 個 relayer、最多 16 筆等待時要約 12.5 分鐘；並行名額足夠後約 13 秒。

## 結果

2 秒出塊。除了標示 1 次的那組，其他各跑 3 次，數字是範圍。

| 做法 | 腳本中的名稱 | 區塊數 | 全部上鏈（秒） | 每筆 gas |
| --- | --- | --- | --- | --- |
| 逐筆，1 個 relayer，最多 16 筆等待（1 次） | `single-1w` | 375 | 752.5 | 65,122 |
| 逐筆，300 個 relayer，確認後才送下一筆 | `baseline-300w` | 24–26 | 47.3–51.9 | 65,122 |
| 逐筆，20 個 relayer，各最多 16 筆等待 | `single-20w` | 19 | 37.4–38.1 | 65,122 |
| 逐筆，1 個 relayer，不限等待筆數 | `single-1w-open` | 9–10 | 17.5–19.0 | 65,122 |
| 逐筆，60 個 relayer，各最多 100 筆等待 | `single-60w` | 7 | 12.8–13.5 | 65,122 |
| batch，1 個 relayer，最多 16 筆等待 | `batch-1w` | 5–6 | 9.5–11.4 | 約 48,700 |
| batch，1 個 relayer，不限等待筆數 | `batch-1w-open` | 5–6 | 9.5–11.4 | 約 48,700 |
| batch，4 個 relayer，各最多 16 筆等待 | `batch-4w` | 5–6 | 9.8–11.2 | 約 48,700 |

batch 的 5 或 6 個區塊，取決於湧入時間落在出塊週期的哪裡：最後一小批剛好趕不上，就多等一塊。

12 秒出塊（各 1 次）：

| 名稱 | 區塊數 | 全部上鏈（秒） |
| --- | --- | --- |
| `single-20w` | 19 | 227.7 |
| `single-60w` | 7 | 83.3 |
| `batch-1w` | 5 | 59.7 |
| `batch-1w-open` | 5 | 59.5 |
| `batch-4w` | 5 | 59.7 |

## 這不是 2D nonce 的實測

專案裡沒有 2D nonce，那需要 ERC-4337 之類的合約。這裡用「多個 relayer」和「不限等待筆數」觀察 nonce 排隊的影響。2D nonce 也是增加並行名額，所以推論它對 batch 幫助很小；它自己的額外 gas 沒有算進來。

## 限制

- 本機節點沒有網路延遲、沒有其他人搶區塊空間，真實鏈上會更慢。
- 「不限等待筆數」只在 anvil 上可行，真實節點通常限制每個帳號的等待筆數。
- 付款人有 200 個、收款人只有 1 個，代幣是 MockUSDC，gas 會和真的 USDC 不同。
- `X402BatchSettler` 是未審計的骨架合約，不能直接用在正式環境。
- 沒有測交易卡住的情況。只用 1 個 relayer 時，一筆卡住會擋住後面全部，所以實務上仍建議留幾個。

## 重跑

在專案根目錄執行，約 2 分鐘。腳本自己開關 anvil，使用 port 8845，不會碰 8545。

```powershell
powershell -ExecutionPolicy Bypass -File scripts\burst.ps1 -Out results/my-burst
```

自選組別、筆數、出塊時間和次數：

```powershell
powershell -ExecutionPolicy Bypass -Command ".\scripts\burst.ps1 -Out results/my-burst -Payments 6000 -BlockTime 12 -Reps 3 -Cases batch-1w,batch-4w"
```

每一輪的完整數字在 `results/burst/`，包含每個區塊裝了幾筆和 gas 使用率。
