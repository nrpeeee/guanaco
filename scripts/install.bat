@echo off
setlocal EnableExtensions

set "NO_PAUSE="
set "BUILD_MODE=desktop"
for %%A in (%*) do (
    if /i "%%~A"=="--no-pause" set "NO_PAUSE=1"
    if /i "%%~A"=="--browser" set "BUILD_MODE=browser"
)

rem This header is the same in install.bat and llama-server.bat, apart from when it pauses: change both.
set "OLD_CP="
for /f "tokens=2 delims=:." %%a in ('chcp') do set /a OLD_CP=%%a >nul 2>&1
chcp 65001 >nul
pushd "%~dp0.."

rem Use PowerShell 7 (pwsh) if it is installed, otherwise Windows PowerShell 5
set "PS_EXE="
where pwsh.exe >nul 2>&1 && set "PS_EXE=pwsh.exe"
if not defined PS_EXE where powershell.exe >nul 2>&1 && set "PS_EXE=powershell.exe"
if not defined PS_EXE (
    echo [ERROR] PowerShell was not found on PATH.
    popd
    if defined OLD_CP chcp %OLD_CP% >nul
    if not defined NO_PAUSE pause
    exit /b 1
)

set "SCRIPT_SELF=%~f0"
%PS_EXE% -NoLogo -NoProfile -ExecutionPolicy Bypass -Command "$s = Get-Content -LiteralPath $env:SCRIPT_SELF -Encoding UTF8 -Raw; $m = [regex]::Match($s, '(?m)^#:PSSTART\r?$'); if (-not $m.Success) { [Console]::Error.WriteLine('PowerShell section not found'); exit 1 }; Invoke-Expression $s.Substring($m.Index)"
set "RC=%ERRORLEVEL%"

popd
if defined OLD_CP chcp %OLD_CP% >nul
if not defined NO_PAUSE if not "%RC%"=="0" pause
exit /b %RC%

#:PSSTART

$IsDesktop = ($env:BUILD_MODE -ne 'browser')
$Binary    = if ($IsDesktop) { 'Guanaco' } else { 'Guanaco-Web' }
$Edition   = if ($IsDesktop) { 'desktop' } else { 'browser' }

$Version = $null
if (Get-Command git -ErrorAction SilentlyContinue) { $Version = (git describe --tags --always --dirty 2>$null) }
if (-not $Version) { $Version = 'dev' }
$Version = $Version -replace '^v', ''
$LdFlags = "-s -w -H=windowsgui -X main.version=$Version"

$Root = (Get-Location).Path

$Palette = @{
    Info    = 'Blue'
    Success = 'Green'
    Error   = 'Red'
    Section = 'Cyan'
    Elapsed = 'Blue'
}

$Rule = [string]([char]0x2550) * 40      # U+2550 BOX DRAWINGS DOUBLE HORIZONTAL

function Write-Log {
    param(
        [Parameter(Mandatory)]
        [ValidateSet('INFO', 'SUCCESS', 'ERROR')]
        [string] $Level,
        [Parameter(Mandatory)]
        [string] $Message
    )

    switch ($Level) {
        'INFO'    { Write-Host "[INFO] $Message"    -ForegroundColor $Palette.Info }
        'SUCCESS' { Write-Host "[SUCCESS] $Message" -ForegroundColor $Palette.Success }
        'ERROR'   { Write-Host "[ERROR] $Message"   -ForegroundColor $Palette.Error }
    }
}

function Write-Info { param([string] $Message) Write-Log INFO $Message }
function Write-Ok   { param([string] $Message) Write-Log SUCCESS $Message }

function Die {
    param([string] $Message)
    Write-Log ERROR $Message
    exit 1
}

function Write-Section {
    param(
        [Parameter(Mandatory)]
        [string] $Title
    )

    Write-Host ''
    Write-Host $Rule -ForegroundColor $Palette.Section
    Write-Host "  $Title" -ForegroundColor $Palette.Section
    Write-Host $Rule -ForegroundColor $Palette.Section
}

$ErrorActionPreference = 'Stop'

try {
    [Console]::OutputEncoding = [System.Text.Encoding]::UTF8
    $OutputEncoding           = [System.Text.Encoding]::UTF8
} catch { }

Write-Section "Building & Installing $Binary ($Edition)"

if (-not (Test-Path -LiteralPath (Join-Path $Root 'go.mod'))) {
    Die "go.mod not found in $Root - run this script from the repository's scripts folder."
}

$goExe = $null
$go = Get-Command go -ErrorAction SilentlyContinue
if ($go) {
    $goExe = $go.Source
} else {
    $defaultGo = Join-Path $env:ProgramFiles 'Go\bin\go.exe'
    if (Test-Path -LiteralPath $defaultGo) { $goExe = $defaultGo }
}
if (-not $goExe) {
    [Console]::Error.WriteLine('go: command not found in PATH')
    Die 'Compilation failed'
}

$exePath = Join-Path $Root "$Binary.exe"
$running = Get-Process -Name $Binary -ErrorAction SilentlyContinue | Where-Object {
    -not $_.Path -or $_.Path -eq $exePath
}
if ($running) {
    Die "$Binary is already running - quit it first (right-click the tray icon and choose Quit Guanaco, or close the browser tab). Windows locks a running .exe, so the build cannot replace it."
}

$buildArgs = @('build', '-v', '-trimpath')
if ($IsDesktop) {
    $buildArgs += @('-tags', 'desktop')
}
$buildArgs += @("-ldflags=$LdFlags", '-o', $exePath, './cmd/guanaco')

Write-Info "Compiling $Binary ($Edition, version $Version)..."
Write-Host ''
$clock = [System.Diagnostics.Stopwatch]::StartNew()
try {
    & $goExe @buildArgs
    $buildExit = $LASTEXITCODE
} catch {
    [Console]::Error.WriteLine($_.Exception.Message)
    $buildExit = 1
}
$clock.Stop()
$e = $clock.Elapsed
Write-Host ''
Write-Host ('[{0:00}:{1:00}:{2:00} elapsed]' -f [int]$e.TotalHours, $e.Minutes, $e.Seconds) -ForegroundColor $Palette.Elapsed

if ($buildExit -ne 0) {
    Die 'Compilation failed'
}

Write-Ok "Successfully compiled $Binary ($Edition)"

Write-Info 'Configuring desktop shortcut...'

$shortcutError = $null
$wsh = $null
try {
    $desktop  = [Environment]::GetFolderPath('Desktop')
    $iconPath = Join-Path $Root 'assets\guanaco.ico'
    $lnkPath  = Join-Path $desktop "$Binary.lnk"
    $hasSyso  = @(Get-ChildItem -LiteralPath (Join-Path $Root 'cmd\guanaco') -Filter '*.syso' -ErrorAction SilentlyContinue).Count -gt 0

    $wsh      = New-Object -ComObject WScript.Shell
    $shortcut = $wsh.CreateShortcut($lnkPath)

    $shortcut.TargetPath       = $exePath
    $shortcut.WorkingDirectory = $Root
    if (Test-Path -LiteralPath $iconPath) {
        $shortcut.IconLocation = "$iconPath,0"
    } elseif ($hasSyso -and (Test-Path -LiteralPath $exePath)) {
        $shortcut.IconLocation = "$exePath,0"
    } else {
        $shortcut.IconLocation = "$exePath,0"
    }
    $shortcut.Save()
} catch {
    $shortcutError = $_.Exception.Message
} finally {
    if ($wsh) {
        [void][System.Runtime.InteropServices.Marshal]::ReleaseComObject($wsh)
    }
}


if ($shortcutError) {
    Die "Failed to create desktop shortcut: $shortcutError"
}

Write-Section 'Setup Complete'
Write-Ok "$Binary ($Edition) is ready and installed on your Desktop!"
exit 0