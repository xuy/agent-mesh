# Install the mesh binary on Windows.
#
#   irm https://raw.githubusercontent.com/xuy/agent-mesh/main/install.ps1 | iex
#
# Downloads the latest release for this architecture, verifies its checksum
# (when published) and that it runs, puts it in %LOCALAPPDATA%\Programs\mesh
# and on the user PATH.
#
# Saved to a file, it also takes -Join, which joins a mesh and registers it with
# the agents installed here:
#
#   .\install.ps1 -Join '--name windows --lan --code M5TQ6692'
#
# Set MESH_INSTALL_DIR to install somewhere else.

param([string]$Join = '')

$ErrorActionPreference = 'Stop'

$repo = 'xuy/agent-mesh'
$dir = if ($env:MESH_INSTALL_DIR) { $env:MESH_INSTALL_DIR } else { "$env:LOCALAPPDATA\Programs\mesh" }

$arch = switch ($env:PROCESSOR_ARCHITECTURE) {
    'AMD64' { 'amd64' }
    'ARM64' { 'arm64' }
    default { throw "mesh: no build for $env:PROCESSOR_ARCHITECTURE -- build from source with: go install github.com/$repo/cmd/mesh@latest" }
}

[Net.ServicePointManager]::SecurityProtocol = [Net.SecurityProtocolType]::Tls12

# Resolve latest tag via redirect to avoid the unauthenticated GitHub API limit.
$tag = $null
try {
    $req = [Net.HttpWebRequest]::Create("https://github.com/$repo/releases/latest")
    $req.AllowAutoRedirect = $true
    $resp = $req.GetResponse()
    $finalUri = $resp.ResponseUri.AbsoluteUri
    $resp.Close()
    if ($finalUri -match '/releases/tag/([^/?#]+)$') { $tag = $Matches[1] }
} catch { }
if (-not $tag) {
    $tag = (Invoke-RestMethod "https://api.github.com/repos/$repo/releases/latest").tag_name
}
if (-not $tag) { throw 'mesh: could not find the latest release' }

$asset = "mesh-windows-$arch.exe"
$url = "https://github.com/$repo/releases/download/$tag/$asset"
$sumsUrl = "https://github.com/$repo/releases/download/$tag/SHA256SUMS"
$tmp = Join-Path ([IO.Path]::GetTempPath()) ("mesh-" + [Guid]::NewGuid().ToString('N') + ".exe")

try {
    Write-Host "downloading mesh $tag for windows/$arch"
    try {
        Invoke-WebRequest -Uri $url -OutFile $tmp -UseBasicParsing
    } catch {
        throw "mesh: $url is not available"
    }

    try {
        $sums = (Invoke-WebRequest -Uri $sumsUrl -UseBasicParsing).Content
        $line = ($sums -split "`r?`n") | Where-Object { $_ -match "\s+\*?$([regex]::Escape($asset))$" } | Select-Object -First 1
        if ($line) {
            $want = ($line -split '\s+')[0].ToLowerInvariant()
            $got = (Get-FileHash -Path $tmp -Algorithm SHA256).Hash.ToLowerInvariant()
            if ($got -ne $want) {
                throw "mesh: checksum mismatch for $asset (got $got, want $want)"
            }
        }
    } catch {
        if ($_.Exception.Message -like 'mesh: checksum mismatch*') { throw }
    }

    # Prove it runs before putting it on PATH, and clear the mark-of-the-web so
    # SmartScreen does not silently block the first run.
    Unblock-File -Path $tmp -ErrorAction SilentlyContinue
    & $tmp version *>$null
    if ($LASTEXITCODE -ne 0) { throw 'mesh: the downloaded binary does not run' }

    New-Item -ItemType Directory -Force -Path $dir | Out-Null
    $exe = Join-Path $dir 'mesh.exe'
    $old = "$exe.old"

    # Windows lets you rename a running binary even while it holds its own
    # image open, so rename-then-move upgrades cleanly without killing running
    # or service-managed daemons mid-install.
    if (Test-Path $old) { Remove-Item $old -Force -ErrorAction SilentlyContinue }
    if (Test-Path $exe) {
        try {
            Move-Item -Path $exe -Destination $old -Force
        } catch {
            throw "mesh: could not replace $exe (stop any running mesh daemon with 'mesh down' and retry): $_"
        }
    }
    Move-Item -Path $tmp -Destination $exe -Force
    $tmp = $null
    Remove-Item $old -Force -ErrorAction SilentlyContinue
    Write-Host "installed $exe"
} finally {
    if ($tmp -and (Test-Path $tmp)) {
        Remove-Item $tmp -Force -ErrorAction SilentlyContinue
    }
}

$userPath = [Environment]::GetEnvironmentVariable('Path', 'User')
$parts = @()
if ($userPath) { $parts = $userPath -split ';' | Where-Object { $_ -ne '' } }
if ($parts -notcontains $dir) {
    $newPath = ($parts + $dir) -join ';'
    [Environment]::SetEnvironmentVariable('Path', $newPath, 'User')
    Write-Host "added $dir to your PATH (open a new terminal to pick it up)"
}
$env:Path = "$env:Path;$dir"

if ($Join) {
    Write-Host ''
    $joinArgs = @([regex]::Matches($Join, '("([^"]|"")*"|\S+)') | ForEach-Object {
        $v = $_.Value
        if ($v.StartsWith('"') -and $v.EndsWith('"') -and $v.Length -ge 2) {
            $v.Substring(1, $v.Length - 2).Replace('""', '"')
        } else {
            $v
        }
    })
    & $exe join @joinArgs
    Write-Host ''
    & $exe connect
    Write-Host ''
    Write-Host 'Next:  mesh service install    # keep this node up across reboots'
} else {
    Write-Host ''
    Write-Host "Next:  mesh join --name $env:COMPUTERNAME"
}
