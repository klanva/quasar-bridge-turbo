<#
.SYNOPSIS
Cross-compile a static Linux ARM64 Go test binary, push it to an ADB device, run it, and clean up.

.DESCRIPTION
Reusable Windows PowerShell 5.1 runner for executing Go package tests directly on an ARM64
Yandex Station connected over ADB. Builds a static CGO_ENABLED=0 linux/arm64 .test binary,
gzips it with .NET GZipStream, pushes it to /tmp on the device (including optional testdata/),
runs `-test.v -test.count=1`, and always removes /tmp/*.test* artifacts in `finally`.

.EXAMPLE
powershell -NoProfile -ExecutionPolicy Bypass -File scripts/test-on-device.ps1 -Package ./internal/bridge -Tags "noairplay,nomcp"
#>
param(
    [Parameter(Mandatory = $false)]
    [string]$Package = "./internal/bridge",

    [Parameter(Mandatory = $false)]
    [string]$Run = "",

    [Parameter(Mandatory = $false)]
    [string]$Tags = "",

    [Parameter(Mandatory = $false)]
    [string]$Adb = "adb",

    [Parameter(Mandatory = $false)]
    [string]$Serial = "",

    [Parameter(Mandatory = $false)]
    [string]$GoExe = "go",

    [Parameter(Mandatory = $false)]
    [switch]$IncludeTestData
)

$ErrorActionPreference = "Stop"

function Invoke-Adb {
    param([string[]]$Arguments)
    $allArgs = @()
    if ($Serial -ne "") {
        $allArgs += @("-s", $Serial)
    }
    $allArgs += $Arguments
    & $Adb @allArgs
    return $LASTEXITCODE
}

function Compress-GzipFile {
    param(
        [string]$SourcePath,
        [string]$DestinationPath
    )
    $inStream = [System.IO.File]::OpenRead($SourcePath)
    try {
        $outStream = [System.IO.File]::Create($DestinationPath)
        try {
            $gzip = New-Object System.IO.Compression.GZipStream($outStream, [System.IO.Compression.CompressionLevel]::Optimal)
            try {
                $inStream.CopyTo($gzip)
            } finally {
                $gzip.Dispose()
            }
        } finally {
            $outStream.Dispose()
        }
    } finally {
        $inStream.Dispose()
    }
}

$repoRoot = (Resolve-Path (Join-Path $PSScriptRoot "..")).Path
$runId = [System.Guid]::NewGuid().ToString("N").Substring(0, 8)
$safePkg = ($Package -replace '[^A-Za-z0-9_.-]', '_').Trim('_')
if ($safePkg -eq "") {
    $safePkg = "pkg"
}

$localStage = Join-Path ([System.IO.Path]::GetTempPath()) ("qbt-device-test-" + $runId)
$localBin = Join-Path $localStage ($safePkg + ".test")
$localGz = $localBin + ".gz"

$remoteBin = "/tmp/" + $safePkg + "-" + $runId + ".test"
$remoteGz = $remoteBin + ".gz"
$remoteWork = "/tmp/" + $safePkg + "-" + $runId + ".testdata"

$origGOOS = $env:GOOS
$origGOARCH = $env:GOARCH
$origCGO = $env:CGO_ENABLED
$exitCode = 1

try {
    New-Item -ItemType Directory -Force -Path $localStage | Out-Null

    Push-Location $repoRoot
    try {
        $pkgDir = (& $GoExe list -f "{{.Dir}}" $Package)
        if ($LASTEXITCODE -ne 0 -or [string]::IsNullOrWhiteSpace($pkgDir)) {
            throw "Failed to resolve Go package directory for '$Package'."
        }
        $pkgDir = $pkgDir.Trim()

        $env:GOOS = "linux"
        $env:GOARCH = "arm64"
        $env:CGO_ENABLED = "0"

        $buildArgs = @("test", "-c", "-trimpath")
        if ($Tags -ne "") {
            $buildArgs += @("-tags", $Tags)
        }
        $buildArgs += @("-o", $localBin, $Package)

        Write-Host ("[1/4] Building static linux/arm64 test binary for {0}..." -f $Package)
        & $GoExe @buildArgs
        if ($LASTEXITCODE -ne 0) {
            throw "go test -c failed with exit code $LASTEXITCODE"
        }
        if (-not (Test-Path $localBin)) {
            throw "Package '$Package' has no test files to compile."
        }
    } finally {
        Pop-Location
    }

    Write-Host "[2/4] Compressing test binary with gzip..."
    Compress-GzipFile -SourcePath $localBin -DestinationPath $localGz

    Write-Host ("[3/4] Pushing {0} via ADB..." -f (Split-Path -Leaf $localGz))
    $rc = Invoke-Adb @("push", $localGz, $remoteGz)
    if ($rc -ne 0) {
        throw "adb push failed with exit code $rc"
    }

    $testdataLocal = Join-Path $pkgDir "testdata"
    $hasTestData = ($IncludeTestData.IsPresent -or (Test-Path $testdataLocal))
    if ($hasTestData -and (Test-Path $testdataLocal)) {
        Write-Host "[3/4] Pushing package testdata/ directory..."
        $rc = Invoke-Adb @("shell", "mkdir -p '$remoteWork'")
        if ($rc -ne 0) {
            throw "Failed to create remote testdata dir (exit $rc)"
        }
        $rc = Invoke-Adb @("push", $testdataLocal, "$remoteWork/testdata")
        if ($rc -ne 0) {
            throw "adb push testdata failed with exit code $rc"
        }
    }

    $testArgs = "-test.v -test.count=1"
    if ($Run -ne "") {
        $escapedRun = $Run.Replace("'", "'\\''")
        $testArgs = "$testArgs -test.run='$escapedRun'"
    }

    $remoteCmd = "gzip -dc '$remoteGz' > '$remoteBin' && chmod 755 '$remoteBin'"
    if ($hasTestData -and (Test-Path $testdataLocal)) {
        $remoteCmd = "$remoteCmd && cd '$remoteWork' && '$remoteBin' $testArgs"
    } else {
        $remoteCmd = "$remoteCmd && '$remoteBin' $testArgs"
    }

    Write-Host ("[4/4] Running tests on device ({0})..." -f $Package)
    $exitCode = Invoke-Adb @("shell", $remoteCmd)
} finally {
    $env:GOOS = $origGOOS
    $env:GOARCH = $origGOARCH
    $env:CGO_ENABLED = $origCGO

    try {
        [void](Invoke-Adb @("shell", "rm -rf /tmp/*.test* '$remoteWork'"))
    } catch {
        Write-Warning "Failed to clean remote /tmp/*.test* artifacts: $_"
    }

    if (Test-Path $localStage) {
        Remove-Item -Recurse -Force $localStage -ErrorAction SilentlyContinue
    }
}

exit $exitCode
