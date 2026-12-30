$ErrorActionPreference = 'Stop'
$work = Join-Path $env:RUNNER_TEMP 'sparrow-install-smoke'
$serveRoot = Join-Path $work 'serve'
$releaseDir = Join-Path $serveRoot 'v0.9.9'
$installDir = Join-Path $work 'install'
New-Item -ItemType Directory -Path $releaseDir -Force | Out-Null

$exeBuild = Join-Path $work 'sparrow.exe'
go build -ldflags "-X main.version=v0.9.9" -o $exeBuild ./cmd/sparrow
if ($LASTEXITCODE -ne 0) {
  throw "go build failed with exit code $LASTEXITCODE"
}
$zipPath = Join-Path $releaseDir 'sparrow_0.9.9_Windows_x86_64.zip'
Compress-Archive -Path $exeBuild -DestinationPath $zipPath -Force
$hash = (Get-FileHash -Path $zipPath -Algorithm SHA256).Hash.ToLowerInvariant()
[System.IO.File]::WriteAllText((Join-Path $releaseDir 'checksums.txt'), "$hash  sparrow_0.9.9_Windows_x86_64.zip`n")

$tcp = New-Object System.Net.Sockets.TcpListener([System.Net.IPAddress]::Loopback, 0)
$tcp.Start()
$port = $tcp.LocalEndpoint.Port
$tcp.Stop()

$job = Start-Job -ScriptBlock {
  param($root, $p)
  $l = New-Object System.Net.HttpListener
  $l.Prefixes.Add("http://127.0.0.1:$p/")
  $l.Start()
  while ($l.IsListening) {
    $ctx = $l.GetContext()
    $rel = $ctx.Request.Url.AbsolutePath.TrimStart('/').Replace('/', '\')
    $file = Join-Path $root $rel
    if (Test-Path -Path $file -PathType Leaf) {
      $bytes = [System.IO.File]::ReadAllBytes($file)
      $ctx.Response.StatusCode = 200
      $ctx.Response.ContentLength64 = $bytes.Length
      $ctx.Response.OutputStream.Write($bytes, 0, $bytes.Length)
    } else {
      $ctx.Response.StatusCode = 404
    }
    $ctx.Response.Close()
  }
} -ArgumentList $serveRoot, $port

# Wait briefly until the job's HttpListener is accepting requests.
$ready = $false
for ($i = 0; $i -lt 50; $i++) {
  try {
    $c = New-Object System.Net.Sockets.TcpClient('127.0.0.1', $port)
    $c.Close()
    $ready = $true
    break
  } catch {
    Start-Sleep -Milliseconds 100
  }
}
if (-not $ready) {
  $jobOut = Receive-Job -Job $job -ErrorAction SilentlyContinue | Out-String
  throw "local HTTP server did not start on port ${port}: $jobOut"
}

try {
  $env:SPARROW_VERSION = 'v0.9.9'
  $env:SPARROW_RELEASE_BASE_URL = "http://127.0.0.1:$port"
  $installer = Get-Content -Path 'install.ps1' -Raw
  $env:SPARROW_INSTALL_DIR = '.\install'
  Push-Location -LiteralPath $work
  try {
    Invoke-Expression $installer
  } finally {
    Pop-Location
  }
  $userPaths = [Environment]::GetEnvironmentVariable('Path', 'User') -split ';'
  $sessionPaths = $env:Path -split ';'
  foreach ($paths in @($userPaths, $sessionPaths)) {
    if ($paths -notcontains $installDir -or $paths -contains $env:SPARROW_INSTALL_DIR) {
      throw "expected absolute install directory on PATH: $installDir"
    }
  }

  $verOut = & (Join-Path $installDir 'sparrow.exe') --version | Out-String
  if ($verOut -notmatch 'v0\.9\.9') {
    throw "sparrow.exe --version output mismatch: $verOut"
  }

  $spwOut = & cmd.exe /c "`"$(Join-Path $installDir 'spw.cmd')`" --version" | Out-String
  if ($spwOut -notmatch 'v0\.9\.9') {
    throw "spw.cmd --version output mismatch: $spwOut"
  }

  $motw = Get-Item -Path (Join-Path $installDir 'sparrow.exe') -Stream Zone.Identifier -ErrorAction SilentlyContinue
  if ($null -ne $motw) {
    throw "unexpected Zone.Identifier stream on sparrow.exe"
  }
} finally {
  Stop-Job -Job $job -ErrorAction SilentlyContinue
  Remove-Job -Job $job -Force -ErrorAction SilentlyContinue
}
