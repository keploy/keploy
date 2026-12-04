# Retry wrapper and configured-mirror outage fallback for Windows Docker builds.
#
# Dot-sourced by golang-docker-windows.ps1 (and tested under both pwsh and
# Windows PowerShell 5.1 by docker-build-retry.tests.ps1).
#
# Why this exists:
#   1. `docker compose build` run bare under PowerShell 5.1 does not raise a
#      terminating error on non-zero exit, even under $ErrorActionPreference = 'Stop'.
#   2. Docker Hub meters anonymous pulls at 100 manifest requests per rolling
#      3600s window per egress IP; a transient 429 is retried with backoff.
#   3. When a self-hosted runner's configured pull-through registry mirror is
#      unreachable, Docker Desktop's local proxy returns HTTP 403 ("403
#      connecting to <mirror>: ... dial tcp ...: connectex: ...") or times out
#      awaiting response headers on the mirror URL. Because no runner address
#      belongs in this repository, configured mirror hosts are read dynamically
#      from `docker info`. When a failed BuildKit step names a configured mirror
#      and shows no answer from the registry itself, the Dockerfile's Docker Hub
#      base images are pre-pulled through mirror.gcr.io, tagged with their plain
#      names, and the build runs once more. A wrong image name or a real build
#      error still fails on attempt 1.

$script:DockerRateLimitPattern = 'toomanyrequests|too\s+many\s+requests|pull\s+rate\s+limit|rate\s+limit\s+exceeded'
$script:DockerPullTransientPattern = 'toomanyrequests|too\s+many\s+requests|pull\s+rate\s+limit|rate\s+limit\s+exceeded|tls\s+handshake\s+timeout|i/o\s+timeout|connection\s+reset\s+by\s+peer|client\.timeout|context\s+deadline\s+exceeded|connection\s+refused|temporary\s+failure|no\s+such\s+host|unexpected\s+eof|request\s+canceled'
$script:DockerMirrorRequestPattern = '/v2/|connecting to |failed to do request:|failed to resolve source metadata|error response from daemon|download failed after attempts=|received unexpected http status:'
$script:DockerMirrorNoAnswerPattern = '403 connecting to |dial tcp|connect: host is down|connect: connection refused|connect: network is unreachable|connect: no route to host|connectex:|timeout awaiting response headers|client\.timeout|i/o timeout|context deadline exceeded|connection reset by peer|tls handshake timeout|tls: |x509: |server gave HTTP response to HTTPS client|unexpected status[^:]*: 5[0-9][0-9]|: 5[0-9][0-9] [A-Z]|no such host|unexpected eof|request canceled'

function Invoke-DockerNative {
  param(
    [string]$DockerExe = 'docker',
    [string[]]$ArgsList,
    [switch]$StreamToHost
  )

  $prevEap = $ErrorActionPreference
  $ErrorActionPreference = 'Continue'
  $sb = New-Object System.Text.StringBuilder
  try {
    & $DockerExe @ArgsList 2>&1 | ForEach-Object {
      $line = if ($_ -is [System.Management.Automation.ErrorRecord]) { $_.ToString() } else { [string]$_ }
      [void]$sb.AppendLine($line)
      if ($StreamToHost) { Write-Host $line }
    }
    $rc = $LASTEXITCODE
  } finally {
    $ErrorActionPreference = $prevEap
  }
  return [pscustomobject]@{
    ExitCode = $rc
    Output   = $sb.ToString()
  }
}

function Get-DockerFallbackMirror {
  $fb = if ($env:DOCKER_BUILD_FALLBACK_MIRROR) { $env:DOCKER_BUILD_FALLBACK_MIRROR } else { 'mirror.gcr.io' }
  $fb = $fb -replace '^(?i)https?://', ''
  $fb = $fb.TrimEnd('/')
  return $fb
}

function Get-DockerRegistryMirrors {
  param(
    [string]$DockerExe = 'docker'
  )

  $fb = (Get-DockerFallbackMirror).Split('/')[0].ToLowerInvariant()
  $rawLines = @()

  $res = Invoke-DockerNative -DockerExe $DockerExe -ArgsList @('info', '--format', '{{range .RegistryConfig.Mirrors}}{{println .}}{{end}}')
  if ($res.ExitCode -eq 0 -and -not [string]::IsNullOrWhiteSpace($res.Output)) {
    $rawLines = @($res.Output -split "`r?`n")
  } else {
    $res2 = Invoke-DockerNative -DockerExe $DockerExe -ArgsList @('info')
    if ($res2.ExitCode -eq 0 -and -not [string]::IsNullOrWhiteSpace($res2.Output)) {
      $inMirrors = $false
      foreach ($ln in ($res2.Output -split "`r?`n")) {
        if ($ln -match '^\s*Registry Mirrors:\s*$') {
          $inMirrors = $true
          continue
        }
        if ($inMirrors) {
          if ($ln -match '^\s+(https?://\S+)') {
            $rawLines += $Matches[1]
          } else {
            $inMirrors = $false
          }
        }
      }
    }
  }

  $seen = @{}
  $mirrors = New-Object System.Collections.Generic.List[string]
  foreach ($entry in $rawLines) {
    $s = $entry.Trim()
    if ([string]::IsNullOrWhiteSpace($s)) { continue }
    $s = $s -replace '^(?i)https?://', ''
    $slashIdx = $s.IndexOf('/')
    if ($slashIdx -ge 0) { $s = $s.Substring(0, $slashIdx) }
    $s = $s.Trim()
    if ([string]::IsNullOrWhiteSpace($s)) { continue }
    $key = $s.ToLowerInvariant()
    if ($key -eq $fb) { continue }
    if (-not $seen.ContainsKey($key)) {
      $seen[$key] = $true
      $mirrors.Add($s)
    }
  }
  return ,$mirrors.ToArray()
}

function Get-DockerBuildFailureText {
  param(
    [string]$Output
  )

  if ([string]::IsNullOrEmpty($Output)) { return '' }
  $lines = @($Output -split "`r?`n")
  $failedIds = @{}
  foreach ($ln in $lines) {
    if ($ln -match '^#([0-9]+)\s+ERROR:\s') {
      $failedIds[$Matches[1]] = $true
    }
  }
  if ($failedIds.Count -eq 0) {
    return $Output
  }
  $selected = New-Object System.Collections.Generic.List[string]
  foreach ($ln in $lines) {
    if ($ln -match '^#([0-9]+)\s' -and $failedIds.ContainsKey($Matches[1])) {
      $selected.Add($ln)
    }
  }
  return ($selected.ToArray() -join "`n")
}

function Test-LineMentionsMirrorHost {
  param(
    [string]$Line,
    [string]$MirrorHost
  )

  if ([string]::IsNullOrEmpty($Line) -or [string]::IsNullOrEmpty($MirrorHost)) { return $false }
  $low = $Line.ToLowerInvariant()
  $ml = $MirrorHost.ToLowerInvariant()
  $mlen = $ml.Length
  $pos = 0
  while ($pos -lt $low.Length) {
    $idx = $low.IndexOf($ml, $pos, [System.StringComparison]::Ordinal)
    if ($idx -lt 0) { return $false }
    $before = if ($idx -gt 0) { $low.Substring($idx - 1, 1) } else { '' }
    $after = if (($idx + $mlen) -lt $low.Length) { $low.Substring($idx + $mlen, 1) } else { '' }
    $okB = ($before -eq '') -or (" `t/`"'(@".IndexOf($before) -ge 0)
    $okA = ($after -eq '') -or (" `t/:`"'?,)".IndexOf($after) -ge 0)
    if ($okB -and $okA) { return $true }
    $pos = $idx + 1
  }
  return $false
}

function Test-DockerMirrorOutageFailure {
  param(
    [string]$FailureText,
    [string[]]$Mirrors
  )

  if ([string]::IsNullOrEmpty($FailureText) -or $null -eq $Mirrors -or $Mirrors.Count -eq 0) {
    return $false
  }
  $lines = @($FailureText -split "`r?`n")
  foreach ($m in $Mirrors) {
    if ([string]::IsNullOrWhiteSpace($m)) { continue }
    foreach ($ln in $lines) {
      if (-not (Test-LineMentionsMirrorHost -Line $ln -MirrorHost $m)) { continue }
      if (($ln -imatch $script:DockerMirrorRequestPattern) -and ($ln -imatch $script:DockerMirrorNoAnswerPattern)) {
        return $true
      }
    }
  }
  return $false
}

function Get-DockerHubMirrorRef {
  param(
    [string]$PlainRef
  )

  if ([string]::IsNullOrWhiteSpace($PlainRef)) { return $null }
  $fb = Get-DockerFallbackMirror
  $stripped = $PlainRef.Trim()
  if ($stripped -match '^(?i)(?:docker\.io|registry-1\.docker\.io|index\.docker\.io)/(.+)$') {
    $stripped = $Matches[1]
  }
  $slashIdx = $stripped.IndexOf('/')
  if ($slashIdx -lt 0) {
    return "$fb/library/$stripped"
  }
  $first = $stripped.Substring(0, $slashIdx)
  if ($first -ceq 'library') {
    return "$fb/$stripped"
  }
  if ($first.Contains('.') -or $first.Contains(':') -or $first -ieq 'localhost') {
    return $null
  }
  return "$fb/$stripped"
}

function Expand-DockerfileVars {
  param(
    [string]$Text,
    [hashtable]$ArgMap
  )

  $out = [regex]::Replace($Text, '\$\{([^}]+)\}', {
    param($m)
    $body = $m.Groups[1].Value
    $idxColon = $body.IndexOf(':-', [System.StringComparison]::Ordinal)
    if ($idxColon -gt 0) {
      $name = $body.Substring(0, $idxColon)
      $def = $body.Substring($idxColon + 2)
      if ($ArgMap.ContainsKey($name) -and -not [string]::IsNullOrEmpty($ArgMap[$name])) { return [string]$ArgMap[$name] }
      return $def
    }
    $idxDash = $body.IndexOf('-', [System.StringComparison]::Ordinal)
    if ($idxDash -gt 0) {
      $name = $body.Substring(0, $idxDash)
      $def = $body.Substring($idxDash + 1)
      if ($ArgMap.ContainsKey($name)) { return [string]$ArgMap[$name] }
      return $def
    }
    if ($ArgMap.ContainsKey($body)) { return [string]$ArgMap[$body] }
    return $m.Value
  })
  $out = [regex]::Replace($out, '\$([A-Za-z_][A-Za-z0-9_]*)', {
    param($m)
    $name = $m.Groups[1].Value
    if ($ArgMap.ContainsKey($name)) { return [string]$ArgMap[$name] }
    return $m.Value
  })
  return $out
}

function Get-DockerfileBaseImages {
  param(
    [string]$DockerfilePath,
    [hashtable]$BuildArgs = @{}
  )

  if (-not (Test-Path -LiteralPath $DockerfilePath -PathType Leaf)) {
    return ,@()
  }

  $argMap = @{}
  foreach ($k in $BuildArgs.Keys) { $argMap[$k] = [string]$BuildArgs[$k] }
  $stages = @{}
  $emitted = @{}
  $images = New-Object System.Collections.Generic.List[string]
  $seenFrom = $false
  $buf = ''

  $rawLines = @(Get-Content -LiteralPath $DockerfilePath)
  $logicalLines = New-Object System.Collections.Generic.List[string]
  foreach ($raw in $rawLines) {
    $ln = [string]$raw
    if ($buf -eq '' -and $ln -match '^\s*#') { continue }
    if ($ln -match '\\\s*$') {
      $buf += ($ln -replace '\\\s*$', '') + ' '
      continue
    }
    $buf += $ln
    $logicalLines.Add($buf)
    $buf = ''
  }
  if ($buf -ne '') { $logicalLines.Add($buf) }

  foreach ($line in $logicalLines) {
    $t = $line.Trim()
    if ([string]::IsNullOrWhiteSpace($t) -or $t.StartsWith('#')) { continue }
    $parts = @($t -split '\s+')
    if ($parts.Count -lt 2) { continue }
    $cmd = $parts[0].ToLowerInvariant()
    if ($cmd -eq 'arg' -and -not $seenFrom) {
      for ($i = 1; $i -lt $parts.Count; $i++) {
        $eq = $parts[$i].IndexOf('=')
        if ($eq -gt 0) {
          $k = $parts[$i].Substring(0, $eq)
          $v = $parts[$i].Substring($eq + 1)
          if ($v.Length -ge 2 -and (($v.StartsWith('"') -and $v.EndsWith('"')) -or ($v.StartsWith("'") -and $v.EndsWith("'")))) {
            $v = $v.Substring(1, $v.Length - 2)
          }
          $v = Expand-DockerfileVars -Text $v -ArgMap $argMap
          if (-not $BuildArgs.ContainsKey($k)) { $argMap[$k] = $v }
        }
      }
      continue
    }
    if ($cmd -ne 'from') { continue }
    $seenFrom = $true
    $idx = 1
    while ($idx -lt $parts.Count -and $parts[$idx].StartsWith('--')) { $idx++ }
    if ($idx -ge $parts.Count) { continue }
    $img = Expand-DockerfileVars -Text $parts[$idx] -ArgMap $argMap
    $stg = ''
    if (($idx + 2) -lt $parts.Count -and $parts[$idx + 1] -ieq 'as') {
      $stg = $parts[$idx + 2].ToLowerInvariant()
    }
    if (-not [string]::IsNullOrWhiteSpace($img) -and
        $img -ine 'scratch' -and
        -not $stages.ContainsKey($img.ToLowerInvariant()) -and
        -not $img.Contains('$')) {
      if (-not $emitted.ContainsKey($img)) {
        $emitted[$img] = $true
        $images.Add($img)
      }
    }
    if ($stg -ne '') { $stages[$stg] = $true }
  }
  return ,$images.ToArray()
}

function Remove-YamlInlineComment {
  param([string]$Line)
  $inS = $false
  $inD = $false
  for ($i = 0; $i -lt $Line.Length; $i++) {
    $ch = $Line[$i]
    if ($ch -eq "'" -and -not $inD) { $inS = -not $inS }
    elseif ($ch -eq '"' -and -not $inS) { $inD = -not $inD }
    elseif ($ch -eq '#' -and -not $inS -and -not $inD) {
      if ($i -eq 0 -or $Line[$i - 1] -eq ' ' -or $Line[$i - 1] -eq "`t") {
        return $Line.Substring(0, $i)
      }
    }
  }
  return $Line
}

function Unquote-YamlScalar {
  param([string]$Value)
  $v = $Value.Trim()
  if ($v.Length -ge 2) {
    if (($v.StartsWith('"') -and $v.EndsWith('"')) -or ($v.StartsWith("'") -and $v.EndsWith("'"))) {
      return $v.Substring(1, $v.Length - 2)
    }
  }
  return $v
}

function Parse-YamlFlowBuild {
  param([string]$Body)
  $ctx = ''
  $df = ''
  $inS = $false
  $inD = $false
  $depth = 0
  $start = 0
  $buf = $Body + ','
  for ($i = 0; $i -lt $buf.Length; $i++) {
    $ch = $buf[$i]
    if ($ch -eq "'" -and -not $inD) { $inS = -not $inS }
    elseif ($ch -eq '"' -and -not $inS) { $inD = -not $inD }
    elseif (-not $inS -and -not $inD) {
      if ($ch -eq '{' -or $ch -eq '[') { $depth++ }
      elseif (($ch -eq '}' -or $ch -eq ']') -and $depth -gt 0) { $depth-- }
      elseif ($ch -eq ',' -and $depth -eq 0) {
        $part = $buf.Substring($start, $i - $start).Trim()
        $start = $i + 1
        $colon = $part.IndexOf(':')
        if ($colon -gt 0) {
          $k = Unquote-YamlScalar -Value $part.Substring(0, $colon)
          $v = Unquote-YamlScalar -Value $part.Substring($colon + 1)
          if ($k -ceq 'context') { $ctx = $v }
          elseif ($k -ceq 'dockerfile') { $df = $v }
        }
      }
    }
  }
  return [pscustomobject]@{ Context = $ctx; Dockerfile = $df }
}

function Get-DockerComposeBuildDockerfiles {
  param(
    [string]$ComposeFile,
    [string[]]$Services = @()
  )

  if (-not (Test-Path -LiteralPath $ComposeFile -PathType Leaf)) { return ,@() }
  $cdir = Split-Path -Parent (Resolve-Path -LiteralPath $ComposeFile).Path
  $want = @{}
  foreach ($s in $Services) { if (-not [string]::IsNullOrWhiteSpace($s)) { $want[$s] = $true } }

  $seen = @{}
  $results = New-Object System.Collections.Generic.List[string]
  $inServices = $false
  $svcIndent = -1
  $svcPropIndent = -1
  $curSvc = ''
  $inBuild = $false
  $buildIndent = -1
  $buildPropIndent = -1
  $hasBuild = $false
  $buildCtx = ''
  $buildDf = ''

  $emitSvc = {
    if (-not $hasBuild) { return }
    if ($want.Count -gt 0 -and -not $want.ContainsKey($curSvc)) { return }
    $ctxRel = if ([string]::IsNullOrWhiteSpace($buildCtx)) { '.' } else { $buildCtx }
    $ctxPath = if ([IO.Path]::IsPathRooted($ctxRel)) { $ctxRel } else { Join-Path $cdir $ctxRel }
    $dfRel = if ([string]::IsNullOrWhiteSpace($buildDf)) { 'Dockerfile' } else { $buildDf }
    $dfPath = if ([IO.Path]::IsPathRooted($dfRel)) { $dfRel } else { Join-Path $ctxPath $dfRel }
    if (-not $seen.ContainsKey($dfPath)) {
      $seen[$dfPath] = $true
      $results.Add($dfPath)
    }
  }

  foreach ($raw in @(Get-Content -LiteralPath $ComposeFile)) {
    $line = Remove-YamlInlineComment -Line ([string]$raw)
    $t = $line.Trim()
    if ([string]::IsNullOrWhiteSpace($t)) { continue }
    $ind = 0
    while ($ind -lt $line.Length -and $line[$ind] -eq ' ') { $ind++ }

    if ($ind -eq 0) {
      if ($inServices) { & $emitSvc }
      $hasBuild = $false; $inBuild = $false; $curSvc = ''
      $svcIndent = -1; $svcPropIndent = -1
      $buildIndent = -1; $buildPropIndent = -1
      $inServices = ($t -match '^services:\s*$')
      continue
    }
    if (-not $inServices) { continue }

    if ($svcIndent -lt 0 -or $ind -eq $svcIndent) {
      if ($t -match '^([A-Za-z0-9_.-]+):\s*$') {
        & $emitSvc
        $svcIndent = $ind
        $svcPropIndent = -1
        $curSvc = $Matches[1]
        $hasBuild = $false; $inBuild = $false
        $buildIndent = -1; $buildPropIndent = -1
        $buildCtx = ''; $buildDf = ''
        continue
      }
    }
    if ($curSvc -eq '' -or $ind -le $svcIndent) { continue }
    if ($svcPropIndent -lt 0) { $svcPropIndent = $ind }

    if ($inBuild -and $ind -le $buildIndent) {
      $inBuild = $false
      $buildPropIndent = -1
    }
    if ($ind -eq $svcPropIndent -and $t -match '^build:(.*)$') {
      $hasBuild = $true
      $rawVal = $Matches[1].Trim()
      if ($rawVal -eq '') {
        $inBuild = $true
        $buildIndent = $ind
        $buildPropIndent = -1
      } elseif ($rawVal.StartsWith('{') -and $rawVal.EndsWith('}')) {
        $parsed = Parse-YamlFlowBuild -Body $rawVal.Substring(1, $rawVal.Length - 2)
        $buildCtx = $parsed.Context
        $buildDf = $parsed.Dockerfile
      } else {
        $buildCtx = Unquote-YamlScalar -Value $rawVal
      }
      continue
    }
    if ($inBuild -and $ind -gt $buildIndent) {
      if ($buildPropIndent -lt 0) { $buildPropIndent = $ind }
      if ($ind -eq $buildPropIndent) {
        if ($t -match '^context:(.*)$') {
          $buildCtx = Unquote-YamlScalar -Value $Matches[1]
        } elseif ($t -match '^dockerfile:(.*)$') {
          $buildDf = Unquote-YamlScalar -Value $Matches[1]
        }
      }
    }
  }
  if ($inServices) { & $emitSvc }
  return ,$results.ToArray()
}

function Invoke-DockerFallbackPrepullForBuild {
  param(
    [string[]]$BuildArgs,
    [string]$DockerExe = 'docker',
    [string]$WorkDir = (Get-Location).Path,
    [int]$PullBackoffSec = 5
  )

  $argMap = @{}
  $dockerfiles = New-Object System.Collections.Generic.List[string]
  $mode = ''
  $idx = 0

  if ($BuildArgs.Count -gt 0 -and $BuildArgs[0] -eq 'compose') {
    $mode = 'compose'
    $idx = 1
  } elseif ($BuildArgs.Count -gt 1 -and $BuildArgs[0] -eq 'buildx' -and $BuildArgs[1] -eq 'build') {
    $mode = 'build'
    $idx = 2
  } elseif ($BuildArgs.Count -gt 0 -and $BuildArgs[0] -eq 'build') {
    $mode = 'build'
    $idx = 1
  }

  if ($mode -eq 'build') {
    $df = ''
    $ctx = '.'
    $valFlags = @('-t','--tag','--target','--platform','--network','--progress','--output','-o','--cache-from','--cache-to','--label','--secret','--ssh','--shm-size','--add-host','--ulimit','--memory','-m','--cpu-shares','-c','--cpus','--cpuset-cpus','--cpuset-mems','--iidfile','--metadata-file','--builder','--provenance','--sbom','--attest')
    for ($i = $idx; $i -lt $BuildArgs.Count; $i++) {
      $a = $BuildArgs[$i]
      if (($a -eq '-f' -or $a -eq '--file') -and ($i + 1) -lt $BuildArgs.Count) {
        $df = $BuildArgs[++$i]
      } elseif ($a -like '--file=*') {
        $df = $a.Substring(7)
      } elseif ($a -eq '--build-arg' -and ($i + 1) -lt $BuildArgs.Count) {
        $kv = $BuildArgs[++$i]
        $eq = $kv.IndexOf('=')
        if ($eq -gt 0) { $argMap[$kv.Substring(0, $eq)] = $kv.Substring($eq + 1) }
      } elseif ($a -like '--build-arg=*') {
        $kv = $a.Substring(12)
        $eq = $kv.IndexOf('=')
        if ($eq -gt 0) { $argMap[$kv.Substring(0, $eq)] = $kv.Substring($eq + 1) }
      } elseif ($valFlags -contains $a -and ($i + 1) -lt $BuildArgs.Count) {
        $i++
      } elseif ($a -eq '--') {
        if (($i + 1) -lt $BuildArgs.Count) { $ctx = $BuildArgs[$i + 1] }
        break
      } elseif (-not $a.StartsWith('-')) {
        $ctx = $a
      }
    }
    if ($df -ne '') {
      $dfPath = if ([IO.Path]::IsPathRooted($df)) { $df } else { Join-Path $WorkDir $df }
      $dockerfiles.Add($dfPath)
    } else {
      $ctxPath = if ([IO.Path]::IsPathRooted($ctx)) { $ctx } else { Join-Path $WorkDir $ctx }
      $dockerfiles.Add((Join-Path $ctxPath 'Dockerfile'))
    }
  } elseif ($mode -eq 'compose') {
    $cfiles = New-Object System.Collections.Generic.List[string]
    $svcs = New-Object System.Collections.Generic.List[string]
    $inBuild = $false
    $preValFlags = @('-p','--project-name','--project-directory','--env-file','--profile','--ansi','--progress')
    $postValFlags = @('--memory','-m','--ssh','--builder')
    for ($i = $idx; $i -lt $BuildArgs.Count; $i++) {
      $a = $BuildArgs[$i]
      if (-not $inBuild) {
        if ($a -eq 'build') { $inBuild = $true }
        elseif (($a -eq '-f' -or $a -eq '--file') -and ($i + 1) -lt $BuildArgs.Count) { $cfiles.Add($BuildArgs[++$i]) }
        elseif ($a -like '--file=*') { $cfiles.Add($a.Substring(7)) }
        elseif ($preValFlags -contains $a -and ($i + 1) -lt $BuildArgs.Count) { $i++ }
      } else {
        if ($a -eq '--build-arg' -and ($i + 1) -lt $BuildArgs.Count) {
          $kv = $BuildArgs[++$i]
          $eq = $kv.IndexOf('=')
          if ($eq -gt 0) { $argMap[$kv.Substring(0, $eq)] = $kv.Substring($eq + 1) }
        } elseif ($a -like '--build-arg=*') {
          $kv = $a.Substring(12)
          $eq = $kv.IndexOf('=')
          if ($eq -gt 0) { $argMap[$kv.Substring(0, $eq)] = $kv.Substring($eq + 1) }
        } elseif ($postValFlags -contains $a -and ($i + 1) -lt $BuildArgs.Count) {
          $i++
        } elseif (-not $a.StartsWith('-')) {
          $svcs.Add($a)
        }
      }
    }
    if ($cfiles.Count -eq 0) {
      foreach ($cand in @('compose.yaml','compose.yml','docker-compose.yml','docker-compose.yaml')) {
        $p = Join-Path $WorkDir $cand
        if (Test-Path -LiteralPath $p -PathType Leaf) {
          $cfiles.Add($p)
          break
        }
      }
    }
    foreach ($cf in $cfiles) {
      $cfPath = if ([IO.Path]::IsPathRooted($cf)) { $cf } else { Join-Path $WorkDir $cf }
      foreach ($df in (Get-DockerComposeBuildDockerfiles -ComposeFile $cfPath -Services $svcs.ToArray())) {
        $dockerfiles.Add($df)
      }
    }
  } else {
    $fallbackDf = Join-Path $WorkDir 'Dockerfile'
    if (Test-Path -LiteralPath $fallbackDf -PathType Leaf) { $dockerfiles.Add($fallbackDf) }
  }

  $seenImg = @{}
  $images = New-Object System.Collections.Generic.List[string]
  foreach ($df in $dockerfiles) {
    foreach ($img in (Get-DockerfileBaseImages -DockerfilePath $df -BuildArgs $argMap)) {
      if (-not $seenImg.ContainsKey($img)) {
        $seenImg[$img] = $true
        $images.Add($img)
      }
    }
  }

  if ($images.Count -eq 0) { return $false }

  $pulled = 0
  foreach ($plain in $images) {
    $mirrorRef = Get-DockerHubMirrorRef -PlainRef $plain
    if (-not $mirrorRef) { continue }
    $tagTarget = $plain
    $atIdx = $plain.IndexOf('@')
    if ($atIdx -ge 0) {
      $tagTarget = $plain.Substring(0, $atIdx)
      if (-not $tagTarget.Contains(':')) {
        # Digest-only refs without a tag cannot be re-tagged via `docker tag`.
        continue
      }
    }
    $pullAttempt = 1
    while ($true) {
      Write-Host "Registry mirror unreachable; pulling $plain via $mirrorRef"
      $pullRes = Invoke-DockerNative -DockerExe $DockerExe -ArgsList @('pull', $mirrorRef) -StreamToHost
      if ($pullRes.ExitCode -eq 0) { break }
      if ($pullAttempt -lt 2 -and ($pullRes.Output -imatch $script:DockerPullTransientPattern)) {
        Write-Warning "Transient failure pulling $mirrorRef (exit $($pullRes.ExitCode)); retrying fallback pull once in ${PullBackoffSec}s..."
        if ($PullBackoffSec -gt 0) { Start-Sleep -Seconds $PullBackoffSec }
        $pullAttempt++
        continue
      }
      Write-Warning "Fallback pull of $mirrorRef for $plain failed (exit $($pullRes.ExitCode))."
      return $false
    }
    $tagRes = Invoke-DockerNative -DockerExe $DockerExe -ArgsList @('tag', $mirrorRef, $tagTarget) -StreamToHost
    if ($tagRes.ExitCode -ne 0) { return $false }
    $pulled++
  }

  return ($pulled -gt 0)
}

function Invoke-DockerBuildWithRetry {
  param(
    [string[]]$BuildArgs = @('compose', 'build'),
    [int]$MaxAttempts = 4,
    [int]$InitialBackoffSec = 15,
    [string]$DockerExe = 'docker',
    [string]$WorkDir = (Get-Location).Path
  )

  $backoff = $InitialBackoffSec
  $mirrorFallbackDone = $false
  $usedMirrorFallback = $false
  $fb = Get-DockerFallbackMirror
  $attempt = 1

  while ($true) {
    Write-Host "docker $($BuildArgs -join ' ') (attempt $attempt/$MaxAttempts)…"
    $res = Invoke-DockerNative -DockerExe $DockerExe -ArgsList $BuildArgs -StreamToHost
    $rc = $res.ExitCode
    $output = $res.Output

    if ($rc -eq 0) {
      if ($usedMirrorFallback) {
        Write-Host "docker $($BuildArgs -join ' '): succeeded using base image(s) pre-pulled via $fb (tagged locally on this daemon; later jobs may reuse the local tag)."
      } else {
        $greenMirrors = Get-DockerRegistryMirrors -DockerExe $DockerExe
        if ($greenMirrors.Count -gt 0) {
          if (Test-DockerMirrorOutageFailure -FailureText $output -Mirrors $greenMirrors) {
            Write-Host "docker $($BuildArgs -join ' '): succeeded after mirror warning (via BuildKit upstream fallback or local daemon cache)."
          } else {
            Write-Host "docker $($BuildArgs -join ' '): succeeded (source: configured registry mirror or local daemon cache, which may include a prior fallback's local tag)."
          }
        } else {
          Write-Host "docker $($BuildArgs -join ' '): succeeded (source: default registry or local daemon cache)."
        }
      }
      return
    }

    $failureText = Get-DockerBuildFailureText -Output $output
    $mirrors = Get-DockerRegistryMirrors -DockerExe $DockerExe

    if (-not $mirrorFallbackDone -and (Test-DockerMirrorOutageFailure -FailureText $failureText -Mirrors $mirrors)) {
      $mirrorFallbackDone = $true
      $pullBackoff = if ($InitialBackoffSec -lt 5) { $InitialBackoffSec } else { 5 }
      if (Invoke-DockerFallbackPrepullForBuild -BuildArgs $BuildArgs -DockerExe $DockerExe -WorkDir $WorkDir -PullBackoffSec $pullBackoff) {
        $usedMirrorFallback = $true
        Write-Host "Base image(s) pre-pulled via $fb and tagged locally on this daemon; rebuilding once more…"
        $attempt++
        if ($attempt -gt $MaxAttempts) { $MaxAttempts = $attempt }
        continue
      }
      Write-Host "::warning::Configured registry mirror is unreachable and fallback pre-pull via $fb failed; falling through to standard retry handling."
      Write-Warning "Fallback pre-pull via $fb did not succeed; falling through to standard retry handling."
    }

    # Match the wording on the failed step(s), never a bare "429": those digits
    # also appear in ISO-8601 timestamps and layer byte counts.
    if ($failureText -imatch $script:DockerRateLimitPattern) {
      if ($attempt -lt $MaxAttempts) {
        Write-Warning "Docker Hub pull rate limit hit (exit $rc). Retrying in ${backoff}s…"
        if ($backoff -gt 0) { Start-Sleep -Seconds $backoff }
        $backoff = $backoff * 2
        $attempt++
        continue
      }
      throw "docker $($BuildArgs -join ' ') failed after $MaxAttempts attempts: the Docker Hub pull rate limit (HTTP 429) did not clear. This is an infrastructure limit on the runner's egress IP, not a defect in the change under test."
    }

    throw "docker $($BuildArgs -join ' ') failed with exit code $rc. The output above is the build error; this is not a Docker Hub rate limit, so it was not retried."
  }
}
