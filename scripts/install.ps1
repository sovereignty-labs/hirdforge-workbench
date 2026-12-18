# Hirdforge Workbench — one-line installer (Windows).
#
#   irm https://raw.githubusercontent.com/sovereignty-labs/hirdforge-workbench/main/scripts/install.ps1 | iex
#
# Installs workbench-server.exe into $env:LOCALAPPDATA\Hirdforge\bin with a
# verified SHA-256 download from the latest GitHub release (or $env:VERSION).
# Idempotently prepends the install dir to the User PATH. PowerShell 5.1+ or 7+.

$ErrorActionPreference = "Stop"

$Repo = "sovereignty-labs/hirdforge-workbench"
$Bin = "workbench-server.exe"
$InstallDir = Join-Path $env:LOCALAPPDATA "Hirdforge\bin"
$Version = $env:VERSION

function Write-Err([string]$msg) {
    Write-Error "install: $msg"
    exit 1
}
function Write-Info([string]$msg) {
    Write-Host "install: $msg"
}

# --- arch detection -----------------------------------------------------------------

switch ($env:PROCESSOR_ARCHITECTURE) {
    "AMD64" { $Arch = "amd64" }
    "ARM64" {
        # Reject before downloading: releases ship a windows/amd64 binary
        # only; an ARM64 build awaits multi-arch binaries in the release.
        Write-Err "Windows ARM64 is not supported yet: releases only ship a windows/amd64 binary. (An x64 emulator can run amd64 binaries; or build from source: go build ./cmd/workbench-server)"
    }
    default { Write-Err "unsupported architecture: $($env:PROCESSOR_ARCHITECTURE)" }
}

# --- fetch a release ----------------------------------------------------------------

$Headers = @{ "User-Agent" = "workbench-installer" }
if (-not $Version) {
    Write-Info "resolving latest release tag for $Repo ..."
    $Version = $null
    try {
        # /releases/latest only returns stable releases and 404s when the
        # newest release is a prerelease (e.g. v0.1.0-alpha), so fall back to
        # the tag list and take the first non-draft release.
        $Rel = Invoke-RestMethod -Uri "https://api.github.com/repos/$Repo/releases/latest" -Headers $Headers
        $Version = $Rel.tag_name
    } catch {
        Write-Info "latest stable release not available (set `$env:VERSION to pin); falling back to recent releases ..."
    }
    if (-not $Version) {
        try {
            $All = Invoke-RestMethod -Uri "https://api.github.com/repos/$Repo/releases?per_page=10" -Headers $Headers
            $First = $All | Where-Object { $_.draft -eq $false } | Select-Object -First 1
            $Version = $First.tag_name
        } catch {
            Write-Err "could not reach the GitHub API (set `$env:VERSION=vX.Y.Z manually): $_"
        }
    }
    if (-not $Version) { Write-Err "could not determine latest release (set `$env:VERSION manually)" }
}
$V = $Version -replace "^v", ""
Write-Info "installing $Bin $Version (windows/$Arch)"

$Base = "https://github.com/$Repo/releases/download/$Version"
$Zip = "hirdforge-workbench_${V}_windows_${Arch}.zip"

$Tmp = Join-Path ([System.IO.Path]::GetTempPath()) ("workbench-install-" + [Guid]::NewGuid().ToString("N"))
New-Item -ItemType Directory -Path $Tmp -Force | Out-Null
try {
    $ZipPath = Join-Path $Tmp $Zip
    $SumPath = Join-Path $Tmp "checksums.txt"

    Invoke-WebRequest -Uri "$Base/$Zip" -OutFile $ZipPath -Headers $Headers -UseBasicParsing
    Invoke-WebRequest -Uri "$Base/checksums.txt" -OutFile $SumPath -Headers $Headers -UseBasicParsing

    # --- checksum verification ----------------------------------------------------
    $Expected = ""
    foreach ($line in Get-Content $SumPath) {
        $parts = $line -split "\s+" | Where-Object { $_ }
        if ($parts.Count -ge 2 -and ($parts[1] -eq $Zip -or $parts[1] -eq "*$Zip")) {
            $Expected = $parts[0]
            break
        }
    }
    if (-not $Expected) { Write-Err "no checksum found for $Zip in checksums.txt" }

    $Actual = (Get-FileHash -Path $ZipPath -Algorithm SHA256).Hash.ToLower()
    if ($Actual -ne $Expected.ToLower()) {
        Write-Err "SHA-256 mismatch: expected $Expected, got $Actual"
    }
    Write-Info "checksum OK ($Actual)"

    # --- extract & install ----------------------------------------------------------
    Expand-Archive -LiteralPath $ZipPath -DestinationPath $Tmp -Force
    $Found = Get-ChildItem -Path $Tmp -Recurse -Filter $Bin -File | Select-Object -First 1
    if (-not $Found) { Write-Err "archive does not contain $Bin" }

    New-Item -ItemType Directory -Path $InstallDir -Force | Out-Null
    Copy-Item -LiteralPath $Found.FullName -Destination (Join-Path $InstallDir $Bin) -Force
    Write-Info "installed $(Join-Path $InstallDir $Bin)"

    # --- idempotent User PATH entry + current-process PATH ---------------------------
    $UserPath = [Environment]::GetEnvironmentVariable("Path", "User")
    $segments = @($UserPath -split ";" | Where-Object { $_ })
    if ($segments -notcontains $InstallDir) {
        $newPath = (@($InstallDir) + $segments) -join ";"
        [Environment]::SetEnvironmentVariable("Path", $newPath, "User")
        Write-Info "added $InstallDir to your User PATH (new shells pick it up)"
    } else {
        Write-Info "$InstallDir already on your User PATH"
    }
    # Also add it to THIS process so `workbench-server --open` works in the
    # same window right now, without opening a new shell.
    $procPath = @($env:Path -split ";" | Where-Object { $_ })
    if ($procPath -notcontains $InstallDir) {
        $env:Path = (@($InstallDir) + $procPath) -join ";"
        Write-Info "added $InstallDir to this window's PATH"
    }

    $ExePath = Join-Path $InstallDir $Bin
    Write-Host ""
    Write-Host "  workbench-server --open"
    Write-Host "  (or run it directly: $ExePath --open)"
    Write-Host ""
} finally {
    Remove-Item -LiteralPath $Tmp -Recurse -Force -ErrorAction SilentlyContinue
}