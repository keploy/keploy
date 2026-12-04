# Unit tests for .github/scripts/windows/docker-build-retry.ps1.
#
# Runs under both pwsh (Linux/macOS/Windows) and Windows PowerShell 5.1.
# Uses a fake docker executable in a temp dir and an RFC 5737 TEST-NET-1 mirror
# address (192.0.2.50:5000) returned dynamically by `docker info` — no real
# runner address is ever embedded in this repository.

$ErrorActionPreference = 'Stop'

. (Join-Path $PSScriptRoot 'docker-build-retry.ps1')

$failures = 0
function Assert-True {
  param([bool]$Cond, [string]$Name, [string]$Detail = '')
  if ($Cond) {
    Write-Host "ok   - $Name"
  } else {
    Write-Host "FAIL - $Name$(if ($Detail) { ": $Detail" })"
    $script:failures++
  }
}

$work = Join-Path ([IO.Path]::GetTempPath()) ("docker-build-retry-ps-tests-" + [guid]::NewGuid().ToString('N'))
New-Item -ItemType Directory -Path $work -Force | Out-Null

try {
  $isWin = ($env:OS -eq 'Windows_NT')
  $binDir = Join-Path $work 'bin'
  New-Item -ItemType Directory -Path $binDir -Force | Out-Null

  # Cross-platform fake docker stub: .cmd on Windows, POSIX sh on Linux/macOS.
  $stubPs = Join-Path $binDir 'fake-docker.ps1'
  Set-Content -LiteralPath $stubPs -Encoding UTF8 -Value @'
param([Parameter(ValueFromRemainingArguments = $true)][string[]]$DockerArgs)
$state = $env:FAKE_DOCKER_STATE
if (-not $state) { [Console]::Error.WriteLine('FAKE_DOCKER_STATE unset'); exit 98 }

if ($DockerArgs.Count -ge 1 -and $DockerArgs[0] -eq 'info') {
  if ($DockerArgs.Count -ge 2 -and $DockerArgs[1] -eq '--format') {
    if ($env:FAKE_DOCKER_INFO_FMT) { Write-Output $env:FAKE_DOCKER_INFO_FMT }
    exit 0
  }
  if ($env:FAKE_DOCKER_INFO_PLAIN) { Write-Output $env:FAKE_DOCKER_INFO_PLAIN }
  exit 0
}

$opsFile = Join-Path $state 'ops'
if ($DockerArgs.Count -ge 2 -and $DockerArgs[0] -eq 'pull') {
  Add-Content -LiteralPath $opsFile -Value ("pull " + $DockerArgs[1])
  $onceFlag = Join-Path $state 'pull_failed_once'
  if ($env:FAKE_DOCKER_PULL_FAIL_ONCE_PATTERN -and $DockerArgs[1] -like "*$($env:FAKE_DOCKER_PULL_FAIL_ONCE_PATTERN)*" -and (-not (Test-Path -LiteralPath $onceFlag))) {
    Set-Content -LiteralPath $onceFlag -Value '1' -NoNewline
    [Console]::Error.WriteLine('Error response from daemon: Get "https://mirror.gcr.io/v2/": net/http: request canceled while waiting for connection (Client.Timeout exceeded while awaiting headers)')
    exit 1
  }
  if ($env:FAKE_DOCKER_PULL_FAIL_PATTERN -and $DockerArgs[1] -like "*$($env:FAKE_DOCKER_PULL_FAIL_PATTERN)*") {
    $msg = if ($env:FAKE_DOCKER_PULL_FAIL_MSG) { $env:FAKE_DOCKER_PULL_FAIL_MSG } else { "Error response from daemon: manifest for $($DockerArgs[1]) not found: manifest unknown" }
    [Console]::Error.WriteLine($msg)
    exit 1
  }
  exit 0
}
if ($DockerArgs.Count -ge 3 -and $DockerArgs[0] -eq 'tag') {
  Add-Content -LiteralPath $opsFile -Value ("tag " + $DockerArgs[1] + " -> " + $DockerArgs[2])
  exit 0
}

$attFile = Join-Path $state 'attempts'
$n = ([int](Get-Content -LiteralPath $attFile -Raw).Trim()) + 1
Set-Content -LiteralPath $attFile -Value "$n" -NoNewline
Add-Content -LiteralPath $opsFile -Value ("cmd " + ($DockerArgs -join ' '))

$outs = @(Get-Content -LiteralPath (Join-Path $state 'outputs'))
$codes = @(Get-Content -LiteralPath (Join-Path $state 'codes'))
if ($n -gt $codes.Count) {
  [Console]::Error.WriteLine("fake docker: unexpected attempt $n")
  exit 99
}
$logPath = $outs[$n - 1]
$code = [int]$codes[$n - 1]
if ($logPath -and $logPath -ne '-' -and (Test-Path -LiteralPath $logPath)) {
  foreach ($ln in @(Get-Content -LiteralPath $logPath)) {
    [Console]::Error.WriteLine($ln)
  }
}
exit $code
'@

  if ($isWin) {
    $fakeDocker = Join-Path $binDir 'docker.cmd'
    $psExe = if ($PSVersionTable.PSEdition -eq 'Core') { 'pwsh' } else { 'powershell' }
    Set-Content -LiteralPath $fakeDocker -Encoding ASCII -Value "@echo off`r`n$psExe -NoProfile -ExecutionPolicy Bypass -File `"$stubPs`" %*`r`n"
  } else {
    $fakeDocker = Join-Path $binDir 'docker'
    Set-Content -LiteralPath $fakeDocker -Encoding UTF8 -Value "#!/bin/sh`nexec pwsh -NoProfile -File '$stubPs' `"`$@`"`n"
    & chmod +x $fakeDocker
  }

  function Invoke-Case {
    param(
      [string]$WorkDir,
      [string]$InfoFmt,
      [string]$InfoPlain,
      [string]$PullFail,
      [string[]]$BuildArgs,
      [string[]]$AttemptSpecs,
      [string]$PullFailOnce = '',
      [string]$PullFailMsg = ''
    )
    $state = Join-Path $work 'state'
    if (Test-Path -LiteralPath $state) { Remove-Item -LiteralPath $state -Recurse -Force }
    New-Item -ItemType Directory -Path $state -Force | Out-Null
    Set-Content -LiteralPath (Join-Path $state 'attempts') -Value '0' -NoNewline
    Set-Content -LiteralPath (Join-Path $state 'ops') -Value '' -NoNewline
    $outs = New-Object System.Collections.Generic.List[string]
    $codes = New-Object System.Collections.Generic.List[string]
    foreach ($sp in $AttemptSpecs) {
      $sep = $sp.LastIndexOf(':')
      $outs.Add($sp.Substring(0, $sep))
      $codes.Add($sp.Substring($sep + 1))
    }
    Set-Content -LiteralPath (Join-Path $state 'outputs') -Value $outs.ToArray()
    Set-Content -LiteralPath (Join-Path $state 'codes') -Value $codes.ToArray()

    $env:FAKE_DOCKER_STATE = $state
    $env:FAKE_DOCKER_INFO_FMT = $InfoFmt
    $env:FAKE_DOCKER_INFO_PLAIN = $InfoPlain
    $env:FAKE_DOCKER_PULL_FAIL_PATTERN = $PullFail
    $env:FAKE_DOCKER_PULL_FAIL_ONCE_PATTERN = $PullFailOnce
    $env:FAKE_DOCKER_PULL_FAIL_MSG = $PullFailMsg

    $errRef = @{ Msg = ''; Ok = $false }
    $captured = @(& {
      try {
        Invoke-DockerBuildWithRetry -BuildArgs $BuildArgs -MaxAttempts 2 -InitialBackoffSec 0 -DockerExe $fakeDocker -WorkDir $WorkDir
        $errRef.Ok = $true
      } catch {
        $errRef.Msg = $_.Exception.Message
      }
    } 6>&1)
    $ok = $errRef.Ok
    $errMsg = $errRef.Msg
    $hostOut = ($captured | ForEach-Object { [string]$_ }) -join "`n"
    $tries = [int](Get-Content -LiteralPath (Join-Path $state 'attempts') -Raw).Trim()
    $ops = if (Test-Path -LiteralPath (Join-Path $state 'ops')) { Get-Content -LiteralPath (Join-Path $state 'ops') -Raw } else { '' }
    return [pscustomobject]@{
      Succeeded = $ok
      Error     = $errMsg
      Tries     = $tries
      Ops       = $ops
      HostOut   = $hostOut
    }
  }

  # Case W1: Windows `docker compose build` multi-stage mirror outage (jobs 145119829787 & 145162023205).
  $w1 = Join-Path $work 'w1'
  New-Item -ItemType Directory -Path $w1 -Force | Out-Null
  Set-Content -LiteralPath (Join-Path $w1 'docker-compose.yml') -Value @"
services:
  app:
    build: .
"@
  Set-Content -LiteralPath (Join-Path $w1 'Dockerfile') -Value @"
FROM golang:1.25 AS builder
FROM builder AS mid
FROM golang:1.25-alpine
FROM ghcr.io/example/helper:1.0 AS helper
FROM scratch
"@
  $w1Log = Join-Path $w1 'mirror-down.log'
  Set-Content -LiteralPath $w1Log -Value @"
#3 [internal] load metadata for docker.io/library/golang:1.25
#3 ERROR: unexpected status from HEAD request to http://192.0.2.50:5000/v2/library/golang/manifests/1.25?ns=docker.io: 403 connecting to 192.0.2.50:5000: connecting to 192.0.2.50:5000: dial tcp 192.0.2.50:5000: connectex: A connection attempt failed because the connected party did not properly respond after a period of time.
#4 [internal] load metadata for docker.io/library/golang:1.25-alpine
#4 ERROR: failed to copy: httpReadSeeker: failed open: unexpected status from GET request to http://192.0.2.50:5000/v2/library/golang/manifests/sha256:1ae0735f00daffa3aaf1363a5184c0d2dc55c78e3db4ec70241cdac97bf84b59?ns=docker.io: 403 connecting to 192.0.2.50:5000: dial tcp 192.0.2.50:5000: connectex: A connection attempt failed.
"@
  $r = Invoke-Case -WorkDir $w1 -InfoFmt 'http://192.0.2.50:5000/' -InfoPlain '' -PullFail '' -BuildArgs @('compose','build') -AttemptSpecs @("${w1Log}:1", '-:0')
  Assert-True ($r.Succeeded -and $r.Tries -eq 2 -and
    $r.Ops -match 'pull mirror\.gcr\.io/library/golang:1\.25(\r?\n|$)' -and
    $r.Ops -match 'tag mirror\.gcr\.io/library/golang:1\.25 -> golang:1\.25(\r?\n|$)' -and
    $r.Ops -match 'pull mirror\.gcr\.io/library/golang:1\.25-alpine(\r?\n|$)' -and
    $r.Ops -match 'tag mirror\.gcr\.io/library/golang:1\.25-alpine -> golang:1\.25-alpine(\r?\n|$)' -and
    -not ($r.Ops -match 'pull .*(builder|scratch|ghcr\.io)')) `
    'W1: Windows multi-stage mirror outage pulls Docker Hub bases via mirror.gcr.io and rebuilds green' `
    "ok=$($r.Succeeded) tries=$($r.Tries) err=$($r.Error) ops=$($r.Ops)"

  # Case W2: plain `docker info` fallback when --format output is empty.
  $plainInfo = "Client:`nServer:`n Registry Mirrors:`n  http://192.0.2.50:5000/`n Live Restore Enabled: false"
  $r = Invoke-Case -WorkDir $w1 -InfoFmt '' -InfoPlain $plainInfo -PullFail '' -BuildArgs @('compose','build') -AttemptSpecs @("${w1Log}:1", '-:0')
  Assert-True ($r.Succeeded -and $r.Tries -eq 2 -and $r.Ops -match 'pull mirror\.gcr\.io/library/golang:1\.25') `
    'W2: plain docker info Registry Mirrors parsing works when --format is empty' `
    "ok=$($r.Succeeded) tries=$($r.Tries) err=$($r.Error)"

  # Case W3: wrong image name (404 Not Found from configured mirror) fails on attempt 1 without fallback.
  $w3 = Join-Path $work 'w3'
  New-Item -ItemType Directory -Path $w3 -Force | Out-Null
  Set-Content -LiteralPath (Join-Path $w3 'docker-compose.yml') -Value "services:`n  app:`n    build: .`n"
  Set-Content -LiteralPath (Join-Path $w3 'Dockerfile') -Value "FROM no-such-image:999`n"
  $w3Log = Join-Path $w3 'not-found.log'
  Set-Content -LiteralPath $w3Log -Value @"
#2 [internal] load metadata for docker.io/library/no-such-image:999
#2 ERROR: unexpected status from HEAD request to http://192.0.2.50:5000/v2/library/no-such-image/manifests/999?ns=docker.io: 404 Not Found
"@
  $r = Invoke-Case -WorkDir $w3 -InfoFmt 'http://192.0.2.50:5000/' -InfoPlain '' -PullFail '' -BuildArgs @('compose','build') -AttemptSpecs @("${w3Log}:1", '-:0')
  Assert-True ((-not $r.Succeeded) -and $r.Tries -eq 1 -and ($r.Error -match 'not retried') -and (-not ($r.Ops -match 'pull '))) `
    'W3: wrong image name (404 from mirror) fails on attempt 1 without fallback' `
    "ok=$($r.Succeeded) tries=$($r.Tries) err=$($r.Error) ops=$($r.Ops)"

  # Case W3b: real registry 403 Forbidden (not proxy "403 connecting to") fails on attempt 1 without fallback.
  $w3bLog = Join-Path $w3 'forbidden.log'
  Set-Content -LiteralPath $w3bLog -Value @"
#2 [internal] load metadata for docker.io/library/private-img:1.0
#2 ERROR: unexpected status from HEAD request to http://192.0.2.50:5000/v2/library/private-img/manifests/1.0?ns=docker.io: 403 Forbidden
"@
  $r = Invoke-Case -WorkDir $w3 -InfoFmt 'http://192.0.2.50:5000/' -InfoPlain '' -PullFail '' -BuildArgs @('compose','build') -AttemptSpecs @("${w3bLog}:1", '-:0')
  Assert-True ((-not $r.Succeeded) -and $r.Tries -eq 1 -and ($r.Error -match 'not retried') -and (-not ($r.Ops -match 'pull '))) `
    'W3b: real registry 403 Forbidden fails on attempt 1 without fallback' `
    "ok=$($r.Succeeded) tries=$($r.Tries) err=$($r.Error) ops=$($r.Ops)"

  # Case W4: wrong image name while mirror is also down — fallback pull fails cleanly with no second build.
  $w4Log = Join-Path $w3 'down-bad-img.log'
  Set-Content -LiteralPath $w4Log -Value @"
#2 [internal] load metadata for docker.io/library/no-such-image:999
#2 ERROR: unexpected status from HEAD request to http://192.0.2.50:5000/v2/library/no-such-image/manifests/999?ns=docker.io: 403 connecting to 192.0.2.50:5000: dial tcp 192.0.2.50:5000: connectex: timeout
"@
  $r = Invoke-Case -WorkDir $w3 -InfoFmt 'http://192.0.2.50:5000/' -InfoPlain '' -PullFail 'no-such-image' -BuildArgs @('compose','build') -AttemptSpecs @("${w4Log}:1", '-:0')
  $nPullW4 = ([regex]::Matches([string]$r.Ops, 'pull mirror\.gcr\.io/library/no-such-image:999(\r?\n|$)')).Count
  Assert-True ((-not $r.Succeeded) -and $r.Tries -eq 1 -and $nPullW4 -eq 1 -and
    ($r.HostOut -match '::warning::Configured registry mirror is unreachable and fallback pre-pull via mirror\.gcr\.io failed')) `
    'W4: wrong image name during mirror outage makes 1 fallback pull, emits ::warning::, and aborts without a second build' `
    "ok=$($r.Succeeded) tries=$($r.Tries) nPull=$nPullW4 err=$($r.Error) out=$($r.HostOut)"

  # Case W5: real build/compile error while mirror IS configured fails on attempt 1 without fallback.
  $w5Log = Join-Path $w1 'compile-error.log'
  Set-Content -LiteralPath $w5Log -Value @"
#8 [builder 4/4] RUN go build -o app .
#8 0.412 ./main.go:17:2: syntax error: unexpected EOF, expecting }
#8 ERROR: process "/bin/sh -c go build -o app ." did not complete successfully: exit code: 1
"@
  $r = Invoke-Case -WorkDir $w1 -InfoFmt 'http://192.0.2.50:5000/' -InfoPlain '' -PullFail '' -BuildArgs @('compose','build') -AttemptSpecs @("${w5Log}:1", '-:0')
  Assert-True ((-not $r.Succeeded) -and $r.Tries -eq 1 -and ($r.Error -match 'not retried') -and (-not ($r.Ops -match 'pull '))) `
    'W5: real compile error with configured mirror fails on attempt 1 without fallback' `
    "ok=$($r.Succeeded) tries=$($r.Tries) err=$($r.Error) ops=$($r.Ops)"

  # Case W6: earlier recovered step mentions mirror, later step fails with real compile error -> attempt 1 fail.
  $w6Log = Join-Path $w1 'recovered-then-compile.log'
  Set-Content -LiteralPath $w6Log -Value @"
#2 [internal] load metadata for docker.io/library/golang:1.25
#2 0.100 warning: Head "http://192.0.2.50:5000/v2/library/golang/manifests/1.25": dial tcp 192.0.2.50:5000: connectex: timeout
#2 DONE 1.2s
#8 [builder 4/4] RUN go build -o app .
#8 0.412 ./main.go:17:2: undefined: missingSymbol
#8 ERROR: process "/bin/sh -c go build -o app ." did not complete successfully: exit code: 1
"@
  $r = Invoke-Case -WorkDir $w1 -InfoFmt 'http://192.0.2.50:5000/' -InfoPlain '' -PullFail '' -BuildArgs @('compose','build') -AttemptSpecs @("${w6Log}:1", '-:0')
  Assert-True ((-not $r.Succeeded) -and $r.Tries -eq 1 -and ($r.Error -match 'not retried') -and (-not ($r.Ops -match 'pull '))) `
    'W6: recovered mirror warning in earlier step does not mask later compile error' `
    "ok=$($r.Succeeded) tries=$($r.Tries) err=$($r.Error)"

  # Case W7: mirror outage on attempt 1 -> fallback succeeds -> real compile error on attempt 2 -> stops on attempt 2.
  $r = Invoke-Case -WorkDir $w1 -InfoFmt 'http://192.0.2.50:5000/' -InfoPlain '' -PullFail '' -BuildArgs @('compose','build') -AttemptSpecs @("${w1Log}:1", "${w5Log}:1", '-:0')
  Assert-True ((-not $r.Succeeded) -and $r.Tries -eq 2 -and ($r.Error -match 'not retried')) `
    'W7: mirror outage then real compile error stops on attempt 2 without looping' `
    "ok=$($r.Succeeded) tries=$($r.Tries) err=$($r.Error)"

  # Case W8: Docker Hub 429 rate limit still retries and succeeds on attempt 2.
  $w8Log = Join-Path $w1 'rate-limit.log'
  Set-Content -LiteralPath $w8Log -Value @"
#2 [internal] load metadata for docker.io/library/golang:1.25
#2 ERROR: unexpected status from HEAD request to https://registry-1.docker.io/v2/library/golang/manifests/1.25: 429 Too Many Requests
"@
  $r = Invoke-Case -WorkDir $w1 -InfoFmt 'http://192.0.2.50:5000/' -InfoPlain '' -PullFail '' -BuildArgs @('compose','build') -AttemptSpecs @("${w8Log}:1", '-:0')
  Assert-True ($r.Succeeded -and $r.Tries -eq 2 -and (-not ($r.Ops -match 'pull '))) `
    'W8: plain Docker Hub 429 retries as before without false mirror fallback' `
    "ok=$($r.Succeeded) tries=$($r.Tries) err=$($r.Error)"

  # Case W9: inline flow mapping `build: { context: ..., dockerfile: ... }`, nested decoy keys, and chained global ARGs.
  $w9 = Join-Path $work 'w9'
  $w9Svc = Join-Path $w9 'svc'
  New-Item -ItemType Directory -Path $w9Svc -Force | Out-Null
  Set-Content -LiteralPath (Join-Path $w9 'docker-compose.yml') -Value @"
services:
  app:
    labels:
      build: ./wrong
    build: { context: './svc', dockerfile: "Dockerfile.flow" }
  worker:
    build:
      context: ./svc
      args:
        context: ./wrong-arg
        dockerfile: Dockerfile.wrong
      dockerfile: Dockerfile.worker
"@
  Set-Content -LiteralPath (Join-Path $w9Svc 'Dockerfile.flow') -Value @"
ARG GO_VER=1.25
ARG BASE_IMG=golang:`${GO_VER}-alpine
FROM `${BASE_IMG}
"@
  Set-Content -LiteralPath (Join-Path $w9Svc 'Dockerfile.worker') -Value @"
FROM alpine:3.20
"@
  $r = Invoke-Case -WorkDir $w9 -InfoFmt 'http://192.0.2.50:5000/' -InfoPlain '' -PullFail '' -BuildArgs @('compose','build') -AttemptSpecs @("${w1Log}:1", '-:0')
  Assert-True ($r.Succeeded -and $r.Tries -eq 2 -and
    $r.Ops -match 'pull mirror\.gcr\.io/library/golang:1\.25-alpine(\r?\n|$)' -and
    $r.Ops -match 'tag mirror\.gcr\.io/library/golang:1\.25-alpine -> golang:1\.25-alpine(\r?\n|$)' -and
    $r.Ops -match 'pull mirror\.gcr\.io/library/alpine:3\.20(\r?\n|$)' -and
    $r.Ops -match 'tag mirror\.gcr\.io/library/alpine:3\.20 -> alpine:3\.20(\r?\n|$)') `
    'W9: inline flow build mapping, nested decoy keys, and chained global ARGs parse accurately' `
    "ok=$($r.Succeeded) tries=$($r.Tries) err=$($r.Error) ops=$($r.Ops)"

  # Cases W10a-e: mirror answers HTTP 5xx (503, 502, blob 500) or TLS/x509 errors -> fallback via mirror.gcr.io.
  $w10 = Join-Path $work 'w10'
  New-Item -ItemType Directory -Path $w10 -Force | Out-Null
  Set-Content -LiteralPath (Join-Path $w10 'docker-compose.yml') -Value "services:`n  app:`n    build: .`n"
  Set-Content -LiteralPath (Join-Path $w10 'Dockerfile') -Value "FROM golang:1.25`n"
  $w10Cases = @(
    @{ Name = '503'; Log = "#2 [internal] load metadata for docker.io/library/golang:1.25`n#2 ERROR: unexpected status from HEAD request to http://192.0.2.50:5000/v2/library/golang/manifests/1.25?ns=docker.io: 503 Service Unavailable" },
    @{ Name = '502'; Log = "#2 [internal] load metadata for docker.io/library/golang:1.25`n#2 ERROR: unexpected status from HEAD request to http://192.0.2.50:5000/v2/library/golang/manifests/1.25?ns=docker.io: 502 Bad Gateway" },
    @{ Name = 'tls-x509'; Log = "#2 [internal] load metadata for docker.io/library/golang:1.25`n#2 ERROR: failed to do request: Head `"https://192.0.2.50:5000/v2/library/golang/manifests/1.25?ns=docker.io`": tls: failed to verify certificate: x509: certificate has expired or is not yet valid" },
    @{ Name = 'http-on-https'; Log = "#2 [internal] load metadata for docker.io/library/golang:1.25`n#2 ERROR: failed to do request: Head `"https://192.0.2.50:5000/v2/library/golang/manifests/1.25?ns=docker.io`": http: server gave HTTP response to HTTPS client" },
    @{ Name = 'blob-500'; Log = "#2 [internal] load metadata for docker.io/library/golang:1.25`n#2 DONE 0.1s`n#5 ERROR: failed to copy: httpReadSeeker: failed open: unexpected status code http://192.0.2.50:5000/v2/library/golang/blobs/sha256:2222222222222222222222222222222222222222222222222222222222222222?ns=docker.io: 500 Internal Server Error" }
  )
  foreach ($c in $w10Cases) {
    $lp = Join-Path $w10 ($c.Name + '.log')
    Set-Content -LiteralPath $lp -Value $c.Log
    $r = Invoke-Case -WorkDir $w10 -InfoFmt 'http://192.0.2.50:5000/' -InfoPlain '' -PullFail '' -BuildArgs @('compose','build') -AttemptSpecs @("${lp}:1", '-:0')
    Assert-True ($r.Succeeded -and $r.Tries -eq 2 -and
      $r.Ops -match 'pull mirror\.gcr\.io/library/golang:1\.25(\r?\n|$)' -and
      $r.HostOut -match 'pre-pulled via mirror\.gcr\.io') `
      "W10 ($($c.Name)): mirror 5xx/TLS error falls back via mirror.gcr.io and rebuilds green" `
      "ok=$($r.Succeeded) tries=$($r.Tries) err=$($r.Error) ops=$($r.Ops)"
  }

  # Case W11: persistent mirror outage -> single-shot bound stops at attempt 2 with 1 fallback pull.
  $r = Invoke-Case -WorkDir $w1 -InfoFmt 'http://192.0.2.50:5000/' -InfoPlain '' -PullFail '' -BuildArgs @('compose','build') -AttemptSpecs @("${w1Log}:1", "${w1Log}:1", "${w1Log}:1", "${w1Log}:1", '-:0')
  $nPull = ([regex]::Matches([string]$r.Ops, 'pull mirror\.gcr\.io/library/golang:1\.25(\r?\n|$)')).Count
  Assert-True ((-not $r.Succeeded) -and $r.Tries -eq 2 -and $nPull -eq 1) `
    'W11: persistent mirror outage is bounded to 1 fallback pull and stops at attempt 2' `
    "ok=$($r.Succeeded) tries=$($r.Tries) nPull=$nPull err=$($r.Error)"

  # Case W12a: host-boundary guard — configured mirror 192.0.2.5 does not match 192.0.2.50:5000.
  $r = Invoke-Case -WorkDir $w1 -InfoFmt 'http://192.0.2.5/' -InfoPlain '' -PullFail '' -BuildArgs @('compose','build') -AttemptSpecs @("${w1Log}:1", '-:0')
  Assert-True ((-not $r.Succeeded) -and $r.Tries -eq 1 -and (-not ($r.Ops -match 'pull '))) `
    'W12a: host-boundary guard refuses prefix mirror host match' `
    "ok=$($r.Succeeded) tries=$($r.Tries) err=$($r.Error) ops=$($r.Ops)"

  # Case W12b: request-line guard — RUN step output naming mirror + dial tcp does not trigger fallback.
  $w12bLog = Join-Path $w10 'run-decoy.log'
  Set-Content -LiteralPath $w12bLog -Value @"
#7 [2/3] RUN curl -fsS http://192.0.2.50:5000/healthz
#7 0.512 dial tcp 192.0.2.50:5000: connect: connection refused
#7 ERROR: process "/bin/sh -c curl -fsS http://192.0.2.50:5000/healthz" did not complete successfully: exit code: 7
"@
  $r = Invoke-Case -WorkDir $w10 -InfoFmt 'http://192.0.2.50:5000/' -InfoPlain '' -PullFail '' -BuildArgs @('compose','build') -AttemptSpecs @("${w12bLog}:1", '-:0')
  Assert-True ((-not $r.Succeeded) -and $r.Tries -eq 1 -and (-not ($r.Ops -match 'pull '))) `
    'W12b: request-line guard refuses RUN-step failure naming mirror' `
    "ok=$($r.Succeeded) tries=$($r.Tries) err=$($r.Error) ops=$($r.Ops)"

  # Case W13a: failed fallback pull on mirror timeout + Docker Hub 429 falls through to rate-limit retry.
  $w13aLog = Join-Path $w10 'mirror-plus-429.log'
  Set-Content -LiteralPath $w13aLog -Value @"
#3 [internal] load metadata for docker.io/library/golang:1.25-alpine
#3 ERROR: unexpected status from HEAD request to https://registry-1.docker.io/v2/library/golang/manifests/1.25-alpine: 429 Too Many Requests
#2 [internal] load metadata for docker.io/library/golang:1.25
#2 ERROR: failed to do request: Head "http://192.0.2.50:5000/v2/library/golang/manifests/1.25?ns=docker.io": net/http: timeout awaiting response headers
"@
  $r = Invoke-Case -WorkDir $w1 -InfoFmt 'http://192.0.2.50:5000/' -InfoPlain '' -PullFail '1.25-alpine' -BuildArgs @('compose','build') -AttemptSpecs @("${w13aLog}:1", '-:0')
  Assert-True ($r.Succeeded -and $r.Tries -eq 2) `
    'W13a: failed fallback pull falls through to standard 429 retry and succeeds on attempt 2' `
    "ok=$($r.Succeeded) tries=$($r.Tries) err=$($r.Error) ops=$($r.Ops)"

  # Case W13b: transient timeout on fallback pull from mirror.gcr.io retries pull once and rebuilds green.
  $r = Invoke-Case -WorkDir $w10 -InfoFmt 'http://192.0.2.50:5000/' -InfoPlain '' -PullFail '' -PullFailOnce 'golang:1.25' -BuildArgs @('compose','build') -AttemptSpecs @("${w1Log}:1", '-:0')
  $nPull = ([regex]::Matches([string]$r.Ops, 'pull mirror\.gcr\.io/library/golang:1\.25(\r?\n|$)')).Count
  Assert-True ($r.Succeeded -and $r.Tries -eq 2 -and $nPull -eq 2) `
    'W13b: transient fallback pull timeout retries mirror.gcr.io pull once and rebuilds green' `
    "ok=$($r.Succeeded) tries=$($r.Tries) nPull=$nPull err=$($r.Error) ops=$($r.Ops)"

  # Case W13c: persistent transient timeout on fallback pull from mirror.gcr.io stops at 2 pulls (bounded) and emits ::warning::.
  $r = Invoke-Case -WorkDir $w10 -InfoFmt 'http://192.0.2.50:5000/' -InfoPlain '' -PullFail 'golang:1.25' -PullFailMsg 'Error response from daemon: Get "https://mirror.gcr.io/v2/": net/http: request canceled while waiting for connection (Client.Timeout exceeded while awaiting headers)' -BuildArgs @('compose','build') -AttemptSpecs @("${w1Log}:1", '-:0')
  $nPull = ([regex]::Matches([string]$r.Ops, 'pull mirror\.gcr\.io/library/golang:1\.25(\r?\n|$)')).Count
  Assert-True ((-not $r.Succeeded) -and $r.Tries -eq 1 -and $nPull -eq 2 -and
    ($r.HostOut -match '::warning::Configured registry mirror is unreachable and fallback pre-pull via mirror\.gcr\.io failed')) `
    'W13c: persistent transient fallback pull is bounded at 2 pulls and emits ::warning::' `
    "ok=$($r.Succeeded) tries=$($r.Tries) nPull=$nPull err=$($r.Error) out=$($r.HostOut)"

  # Case W14: normal green builds report which image source was used.
  $r = Invoke-Case -WorkDir $w10 -InfoFmt 'http://192.0.2.50:5000/' -InfoPlain '' -PullFail '' -BuildArgs @('compose','build') -AttemptSpecs @('-:0')
  Assert-True ($r.Succeeded -and $r.HostOut -match 'source: configured registry mirror or local daemon cache') `
    'W14a: green build with mirror reports configured mirror / local daemon cache source' `
    "ok=$($r.Succeeded) out=$($r.HostOut)"
  $r = Invoke-Case -WorkDir $w10 -InfoFmt '' -InfoPlain '' -PullFail '' -BuildArgs @('compose','build') -AttemptSpecs @('-:0')
  Assert-True ($r.Succeeded -and $r.HostOut -match 'source: default registry or local daemon cache') `
    'W14b: green build without mirror reports default registry / local daemon cache source' `
    "ok=$($r.Succeeded) out=$($r.HostOut)"

} finally {
  if (Test-Path -LiteralPath $work) { Remove-Item -LiteralPath $work -Recurse -Force -ErrorAction SilentlyContinue }
}

if ($failures -gt 0) {
  Write-Host "$failures case(s) failed"
  exit 1
}
Write-Host 'all Windows docker-build-retry cases passed'
