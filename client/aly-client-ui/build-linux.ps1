# Build Linux updater (aly-client) + MyGo native UI (aly-client-linuxui) for
# amd64/arm64 — dockerized: everything runs INSIDE the golang:1.27.4-bookworm
# container (use-once, --rm), driven through WSL by the bash twin script.
#
# Requirements: WSL with docker (image present; override with ALY_GO_IMAGE);
# the Windows module cache is mounted read-write into the container so the
# build can run offline. Artifact names and dist/ layout are unchanged:
#   dist/linux-<arch>/aly-client + dist/linux-<arch>/aly-client-ui
#
# Optional env:
#   ALY_GO_IMAGE     build image (default golang:1.27.4-bookworm)
#   ALY_GOMODCACHE   module cache to mount (default <GOPATH>/pkg/mod)

$ErrorActionPreference = "Stop"
$ClientRoot = $PSScriptRoot

# Locate the bash twin script and translate the path for WSL (WSL reads the
# Windows path directly under /mnt/<drive>).
$sh = Join-Path $ClientRoot "build-linux.sh"
if (-not (Test-Path $sh)) { throw "missing build-linux.sh next to this script" }

# C:\path -> /mnt/c/path (WSL/docker mount form).
function ToWslPath([string]$p) {
    "/mnt/" + $p.Substring(0,1).ToLower() + $p.Substring(2).Replace("\", "/")
}

# Resolve the module cache. ALY_GOMODCACHE may already be in /mnt/... form
# (as documented for direct WSL use) — pass it through untouched; otherwise
# treat it as a Windows path and translate.
if ($env:ALY_GOMODCACHE) {
    if ($env:ALY_GOMODCACHE -like "/mnt/*") {
        $wslCache = $env:ALY_GOMODCACHE
    } else {
        $wslCache = ToWslPath $env:ALY_GOMODCACHE
        if (-not (Test-Path $env:ALY_GOMODCACHE)) {
            throw "ALY_GOMODCACHE not found: $env:ALY_GOMODCACHE"
        }
    }
} else {
    $gp = if ($env:GOPATH) { $env:GOPATH } else { Join-Path $env:USERPROFILE "go" }
    $modCache = Join-Path $gp "pkg\mod"
    if (-not (Test-Path $modCache)) {
        throw "module cache not found: $modCache (run 'go mod download' once, or set ALY_GOMODCACHE)"
    }
    $wslCache = ToWslPath $modCache
}

# CRLF safety: build-linux.sh is checked out with CRLF on Windows; the script
# rewrites itself to LF inside WSL on demand, so just invoke it via bash.
$wslSh = ToWslPath (Join-Path $ClientRoot "build-linux.sh")

$env:ALY_GOMODCACHE = $wslCache
if ($env:ALY_GO_IMAGE) { $img = $env:ALY_GO_IMAGE } else { $img = "golang:1.27.4-bookworm" }

# wsl.exe writes the build's native stderr as ErrorRecords; keep
# ErrorActionPreference=Continue around the call or Stop turns it terminating.
$oldEap = $ErrorActionPreference
$ErrorActionPreference = "Continue"
& wsl bash -c "ALY_GOMODCACHE='$wslCache' ALY_GO_IMAGE='$img' bash '$wslSh'"
$code = $LASTEXITCODE
$ErrorActionPreference = $oldEap
if ($code -ne 0) {
    throw "build-linux.sh failed (exit $code)"
}

Write-Host "Built:"
Get-ChildItem (Join-Path $ClientRoot "dist") -Recurse -File | Select-Object FullName, Length
