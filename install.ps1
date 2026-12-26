# sparrow Windows 安装脚本：自动检测架构，从 GitHub Releases 下载最新预编译二进制，
# 校验 SHA256 后安装到用户目录并加入用户级 PATH（不写 Zone.Identifier / MOTW）。
#
# 用法（PowerShell）：
#   powershell -c "irm https://raw.githubusercontent.com/sparrow-agent/sparrow-agent/main/install.ps1 | iex"
#
# 可用环境变量覆盖默认行为：
#   SPARROW_VERSION          指定版本（形如 v0.2.0），默认取最新 release
#   SPARROW_INSTALL_DIR      安装目录，默认 %LOCALAPPDATA%\Programs\sparrow
#   GITHUB_TOKEN             可选，用于提高 GitHub API 速率限制
#   SPARROW_RELEASE_BASE_URL 可选，覆盖 Release 下载基地址（默认 GitHub Releases）

function Install-Sparrow {
    $ErrorActionPreference = 'Stop'

    # 兼容 PowerShell 5.1：显式启用 TLS 1.2，避免连接 GitHub API/Releases 失败。
    [Net.ServicePointManager]::SecurityProtocol = [Net.ServicePointManager]::SecurityProtocol -bor [Net.SecurityProtocolType]::Tls12

    $repo = 'sparrow-agent/sparrow-agent'
    $binary = 'sparrow.exe'

    function Write-Info([string]$Message) {
        Write-Host "sparrow-install: $Message"
    }

    function Get-SparrowArch {
        try {
            $osArch = [System.Runtime.InteropServices.RuntimeInformation]::OSArchitecture.ToString().ToLowerInvariant()
            switch ($osArch) {
                'x64'   { return 'x86_64' }
                'arm64' { return 'arm64' }
            }
        } catch {
            # PowerShell 5.1 / 旧版 .NET Framework 回退到环境变量检测。
        }

        $procArch = $env:PROCESSOR_ARCHITEW6432
        if ([string]::IsNullOrWhiteSpace($procArch)) {
            $procArch = $env:PROCESSOR_ARCHITECTURE
        }
        switch ($procArch.ToUpperInvariant()) {
            'AMD64' { return 'x86_64' }
            'ARM64' { return 'arm64' }
            default { throw "不支持的架构: $procArch" }
        }
    }

    $arch = Get-SparrowArch

    $version = $env:SPARROW_VERSION
    if ([string]::IsNullOrWhiteSpace($version)) {
        Write-Info '查询最新 release ...'
        $headers = @{
            'Accept'     = 'application/vnd.github+json'
            'User-Agent' = 'sparrow-install'
        }
        if (-not [string]::IsNullOrWhiteSpace($env:GITHUB_TOKEN)) {
            $headers['Authorization'] = "Bearer $($env:GITHUB_TOKEN.Trim())"
        }
        $apiUrl = "https://api.github.com/repos/$repo/releases/latest"
        try {
            $release = Invoke-RestMethod -Uri $apiUrl -Headers $headers -UseBasicParsing
        } catch {
            throw "无法访问 GitHub API ($apiUrl): $($_.Exception.Message)。请检查网络或用 SPARROW_VERSION 指定版本。"
        }
        $version = $release.tag_name
        if ([string]::IsNullOrWhiteSpace($version)) {
            throw '无法解析最新版本号，请用 SPARROW_VERSION 指定。'
        }
    }
    $version = $version.Trim()
    if (-not $version.StartsWith('v')) {
        $version = "v$version"
    }
    $verNum = $version.TrimStart('v')

    $archive = "sparrow_${verNum}_Windows_${arch}.zip"
    $baseUrl = $env:SPARROW_RELEASE_BASE_URL
    if ([string]::IsNullOrWhiteSpace($baseUrl)) {
        $baseUrl = "https://github.com/$repo/releases/download"
    }
    $baseUrl = $baseUrl.TrimEnd('/')
    $archiveUrl = "$baseUrl/$version/$archive"
    $checksumsUrl = "$baseUrl/$version/checksums.txt"

    Write-Info "版本: $version"
    Write-Info "平台: Windows/$arch"
    Write-Info "下载: $archiveUrl"

    $tempDir = Join-Path ([System.IO.Path]::GetTempPath()) ("sparrow-install-" + [System.Guid]::NewGuid().ToString('N'))
    New-Item -ItemType Directory -Path $tempDir -Force | Out-Null

    try {
        $archivePath = Join-Path $tempDir $archive
        $checksumsPath = Join-Path $tempDir 'checksums.txt'

        $dlHeaders = @{ 'User-Agent' = 'sparrow-install' }
        Invoke-WebRequest -Uri $archiveUrl -OutFile $archivePath -Headers $dlHeaders -UseBasicParsing
        Invoke-WebRequest -Uri $checksumsUrl -OutFile $checksumsPath -Headers $dlHeaders -UseBasicParsing

        $expected = $null
        foreach ($line in (Get-Content -Path $checksumsPath)) {
            $parts = ($line.Trim() -split '\s+')
            if ($parts.Length -eq 2 -and $parts[1].TrimStart('*') -eq $archive) {
                $expected = $parts[0].ToLowerInvariant()
                break
            }
        }
        if ([string]::IsNullOrWhiteSpace($expected)) {
            throw "checksums.txt 中未找到 $archive 的校验和"
        }

        $actual = (Get-FileHash -Path $archivePath -Algorithm SHA256).Hash.ToLowerInvariant()
        if ($actual -ne $expected) {
            throw "校验和不匹配 ($archive): 期望 $expected，实际 $actual"
        }
        Write-Info 'SHA256 校验通过'

        $extractDir = Join-Path $tempDir 'extracted'
        Expand-Archive -Path $archivePath -DestinationPath $extractDir -Force

        $srcExe = Join-Path $extractDir $binary
        if (-not (Test-Path -Path $srcExe -PathType Leaf)) {
            throw "归档中未找到二进制 $binary"
        }

        $installDir = $env:SPARROW_INSTALL_DIR
        if ([string]::IsNullOrWhiteSpace($installDir)) {
            if ([string]::IsNullOrWhiteSpace($env:LOCALAPPDATA)) {
                throw '未设置 LOCALAPPDATA，请通过 SPARROW_INSTALL_DIR 指定安装目录'
            }
            $installDir = Join-Path $env:LOCALAPPDATA 'Programs\sparrow'
        }
        New-Item -ItemType Directory -Path $installDir -Force | Out-Null

        # PowerShell 的当前位置可能与 .NET 进程工作目录不同。
        $installDir = (Resolve-Path -LiteralPath $installDir).ProviderPath
        $destExe = Join-Path $installDir $binary
        $oldExe = "$destExe.old"
        if (Test-Path -Path $oldExe) {
            Remove-Item -Path $oldExe -Force -ErrorAction SilentlyContinue
        }
        if (Test-Path -Path $destExe) {
            try {
                Move-Item -Path $destExe -Destination $oldExe -Force
            } catch {
                throw "无法替换正在使用的 ${destExe}，请关闭所有 sparrow 实例后重试: $($_.Exception.Message)"
            }
        }

        try {
            Copy-Item -Path $srcExe -Destination $destExe -Force
        } catch {
            if (Test-Path -Path $oldExe) {
                Move-Item -Path $oldExe -Destination $destExe -Force -ErrorAction SilentlyContinue
            }
            throw
        }

        if (Test-Path -Path $oldExe) {
            Remove-Item -Path $oldExe -Force -ErrorAction SilentlyContinue
        }

        # 生成 spw.cmd 转发脚本，避免复制第二份 exe 导致版本漂移。
        $spwCmdPath = Join-Path $installDir 'spw.cmd'
        $spwCmdContent = "@`"%~dp0sparrow.exe`" %*`r`n"
        $utf8NoBom = New-Object System.Text.UTF8Encoding($false)
        [System.IO.File]::WriteAllText($spwCmdPath, $spwCmdContent, $utf8NoBom)

        # 清理旧版本可能遗留的 spw.exe，避免 PATH 优先命中旧副本。
        $legacySpwExe = Join-Path $installDir 'spw.exe'
        if (Test-Path -Path $legacySpwExe) {
            Remove-Item -Path $legacySpwExe -Force -ErrorAction SilentlyContinue
        }

        Write-Info "已安装: $destExe"
        Write-Info "已创建快捷命令: $spwCmdPath"

        # 将安装目录加入用户级 PATH（避免需要管理员权限）。
        $normalizedInstall = $installDir.TrimEnd('\')
        $userPath = [Environment]::GetEnvironmentVariable('Path', 'User')
        $entries = @()
        if (-not [string]::IsNullOrEmpty($userPath)) {
            $entries = $userPath -split ';' | Where-Object { -not [string]::IsNullOrWhiteSpace($_) }
        }
        $alreadyInUserPath = $false
        foreach ($entry in $entries) {
            if ($entry.Trim().TrimEnd('\').Equals($normalizedInstall, [System.StringComparison]::OrdinalIgnoreCase)) {
                $alreadyInUserPath = $true
                break
            }
        }
        if (-not $alreadyInUserPath) {
            $newUserPath = if ([string]::IsNullOrEmpty($userPath)) { $installDir } else { "$userPath;$installDir" }
            [Environment]::SetEnvironmentVariable('Path', $newUserPath, 'User')
            Write-Info "已将 $installDir 加入用户 PATH（新开终端生效）"
        }

        $sessionEntries = ($env:Path -split ';') | Where-Object { -not [string]::IsNullOrWhiteSpace($_) }
        $alreadyInSession = $false
        foreach ($entry in $sessionEntries) {
            if ($entry.Trim().TrimEnd('\').Equals($normalizedInstall, [System.StringComparison]::OrdinalIgnoreCase)) {
                $alreadyInSession = $true
                break
            }
        }
        if (-not $alreadyInSession) {
            $env:Path = "$installDir;$env:Path"
        }

        & $destExe --version
    } finally {
        if (Test-Path -Path $tempDir) {
            Remove-Item -Path $tempDir -Recurse -Force -ErrorAction SilentlyContinue
        }
    }
}

Install-Sparrow
