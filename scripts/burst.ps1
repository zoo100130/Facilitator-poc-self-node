# Burst scenario: N payments arrive at once. How many blocks and seconds until all are on chain?
# Every run gets a fresh local anvil. ASCII only, so Windows PowerShell 5.1 reads it correctly.
#   .\scripts\burst.ps1                                   the quick comparison, one run each
#   .\scripts\burst.ps1 -Payments 1000 -Cases batch-4w    one case with fewer payments
param(
  [int]$Payments = 6000,
  [string[]]$Cases = @('single-20w', 'single-60w', 'batch-1w', 'batch-4w'),
  [double]$BlockTime = 2,
  [long]$GasLimit = 60000000,
  [int]$Reps = 1,
  [int]$Port = 8845,
  [string]$Out = 'results/burst',
  [string]$Anvil = ''
)
$ErrorActionPreference = 'Stop'
Set-Location (Join-Path $PSScriptRoot '..')
if (-not $Anvil) { $Anvil = Join-Path (Get-Location) '..\.foundry\bin\anvil.exe' }

# single = one transaction per payment, batch = settleBatch with 100 payments per transaction.
# w = relayer EOAs. "open" = one relayer without the limit of 16 waiting transactions.
$all = [ordered]@{
  'baseline-300w'   = '-mode baseline -wallets 300'
  'single-1w'       = '-mode pipeline -wallets 1 -max-pending 16'
  'single-1w-open'  = '-mode pipeline -wallets 1 -max-pending 100000'
  'single-20w'      = '-mode pipeline -wallets 20 -max-pending 16'
  'single-60w'      = '-mode pipeline -wallets 60 -max-pending 100'
  'batch-1w'        = '-mode batch -wallets 1 -max-pending 16'
  'batch-1w-open'   = '-mode batch -wallets 1 -max-pending 100000'
  'batch-4w'        = '-mode batch -wallets 4 -max-pending 16'
  'batch-20w'       = '-mode batch -wallets 20 -max-pending 16'
}
foreach ($c in $Cases) { if (-not $all.Contains($c)) { throw "unknown case '$c'. Known: $($all.Keys -join ', ')" } }
if (Get-NetTCPConnection -State Listen -LocalPort $Port -ErrorAction SilentlyContinue) { throw "port $Port is in use, pass another one with -Port" }

go build -C facilitator -o ..\bin\poc-facilitator.exe .
if ($LASTEXITCODE) { throw 'build failed' }
New-Item -ItemType Directory -Force $Out, logs/burst | Out-Null

$rows = foreach ($rep in 1..$Reps) {
  foreach ($case in $Cases) {
    $name = "n$Payments-b$BlockTime-$case-r$rep"
    Write-Host "$(Get-Date -Format HH:mm:ss) $name"
    $node = Start-Process $Anvil "--block-time $BlockTime --gas-limit $GasLimit --port $Port --silent" -PassThru -WindowStyle Hidden
    try {
      Start-Sleep 2
      $arg = "-artifacts contracts/out -rpc http://127.0.0.1:$Port -ws ws://127.0.0.1:$Port -burst $Payments -queue-wait 60m -timeout 60m -label $name -out $Out/$name.json $($all[$case])"
      $p = Start-Process .\bin\poc-facilitator.exe $arg -PassThru -Wait -WindowStyle Hidden -RedirectStandardOutput "logs/burst/$name.out.log" -RedirectStandardError "logs/burst/$name.log"
      if ($p.ExitCode) { Write-Warning "$name failed, see logs/burst/$name.log"; continue }
    } finally {
      Stop-Process -Id $node.Id -Force -ErrorAction SilentlyContinue
      $node.WaitForExit()
    }
    $r = Get-Content "$Out/$name.json" -Raw | ConvertFrom-Json
    [pscustomobject]@{
      case = $case; rep = $rep; ok = "$($r.success)/$($r.payments)"; onchain = $r.payee_received_payments
      blocks = $r.settle_blocks; drain_s = [math]::Round($r.drain_s, 1); tps = [math]::Round($r.throughput_tps)
      gas_each = [math]::Round($r.gas_per_payment); verify_s = [math]::Round($r.all_verified_s, 1)
      max_gas_pct = [math]::Round(($r.per_block.gas_used_pct | Measure-Object -Maximum).Maximum); bumps = $r.bumps
    }
  }
}
$rows | Format-Table -Property * -AutoSize
