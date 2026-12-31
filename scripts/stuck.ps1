# Stuck-transaction scenario: batch mode with 1 or 2 relayer EOAs under steady load, and a
# transaction gets stuck in the middle. Every run gets a fresh local anvil. ASCII only.
#   .\scripts\stuck.ps1
#   .\scripts\stuck.ps1 -Wallets 1 -Faults dropped -BumpAfter 6s
param(
  [int[]]$Wallets = @(1, 2),
  [string[]]$Faults = @('none', 'dropped', 'basefee'),   # see facilitator/fault.go
  [string[]]$BumpAfter = @('6s', '30s'),                 # 0s = never replace
  [int]$Rate = 200,
  [string]$Duration = '60s',
  [string]$FaultAt = '21s',
  [int]$Burst = 0,                                       # e.g. 6000: all at once instead of -Rate
  [string]$QueueWait = '120s',
  [string]$Timeout = '180s',
  [double]$BlockTime = 2,
  [long]$GasLimit = 60000000,
  [int]$Reps = 1,
  [int]$Port = 8845,
  [string]$Out = 'results/stuck',
  [string]$Anvil = ''
)
$ErrorActionPreference = 'Stop'
Set-Location (Join-Path $PSScriptRoot '..')
if (-not $Anvil) { $Anvil = Join-Path (Get-Location) '..\.foundry\bin\anvil.exe' }
if (Get-NetTCPConnection -State Listen -LocalPort $Port -ErrorAction SilentlyContinue) { throw "port $Port is in use, pass another one with -Port" }

go build -C facilitator -o ..\bin\poc-facilitator.exe .
if ($LASTEXITCODE) { throw 'build failed' }
New-Item -ItemType Directory -Force $Out, logs/stuck | Out-Null
$load = if ($Burst) { "-burst $Burst" } else { "-rate $Rate -duration $Duration" }
$tag = if ($Burst) { "n$Burst" } else { "tps$Rate" }

$rows = foreach ($rep in 1..$Reps) { foreach ($w in $Wallets) { foreach ($fault in $Faults) {
  $bumps = if ($fault -eq 'none') { , '30s' } else { $BumpAfter }
  foreach ($bump in $bumps) {
    $name = "$tag-w$w-$fault-bump$bump-q$QueueWait-r$rep"
    Write-Host "$(Get-Date -Format HH:mm:ss) $name"
    $node = Start-Process $Anvil "--block-time $BlockTime --gas-limit $GasLimit --port $Port --silent" -PassThru -WindowStyle Hidden
    try {
      Start-Sleep 2
      $f = if ($fault -eq 'none') { '' } else { "-fault $fault -fault-at $FaultAt" }
      $arg = "-artifacts contracts/out -rpc http://127.0.0.1:$Port -ws ws://127.0.0.1:$Port -mode batch -wallets $w -max-pending 16 $load $f -bump-after $bump -queue-wait $QueueWait -timeout $Timeout -label $name -out $Out/$name.json"
      $p = Start-Process .\bin\poc-facilitator.exe $arg -PassThru -Wait -WindowStyle Hidden -RedirectStandardOutput "logs/stuck/$name.out.log" -RedirectStandardError "logs/stuck/$name.log"
      if ($p.ExitCode) { Write-Warning "$name failed, see logs/stuck/$name.log"; continue }
    } finally {
      Stop-Process -Id $node.Id -Force -ErrorAction SilentlyContinue
      $node.WaitForExit()
    }
    $r = Get-Content "$Out/$name.json" -Raw | ConvertFrom-Json
    # The fault can race with a block being mined. Then nothing got stuck: ignore the run and repeat it.
    $hit = switch ($fault) { 'none' { '-' } 'dropped' { $r.dropped_tx_never_mined } 'basefee' { if ($bump -eq '0s') { '?' } else { $r.bumps -gt 0 } } }
    [pscustomobject]@{
      w = $w; fault = $fault; hit = $hit; bump = $bump; rep = $rep; ok = "$($r.success)/$($r.payments)"
      once = $r.paid_once; twice = $r.paid_twice; wrong = $r.reported_wrong
      p50 = '{0:n1}' -f $r.latency_p50_s; p95 = '{0:n1}' -f $r.latency_p95_s; worst = '{0:n1}' -f $r.worst_latency_s
      stall = '{0:n1}' -f $r.longest_stall_s; slow = $r.slow_payments; bumps = $r.bumps; pauses = $r.wallet_pauses; refused = $r.fee_retries
    }
  }
} } }
$rows | Format-Table -Property * -AutoSize | Out-String -Width 200
