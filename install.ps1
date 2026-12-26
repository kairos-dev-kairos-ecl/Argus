#Requires -Version 5.1
<#
.SYNOPSIS
    Installs Argus with Docker Compose, on Windows.

.DESCRIPTION
    Needs Docker Desktop, and no administrator rights.

    It is safe to run again: that installs the newest version and keeps the data and
    the passwords.

    If there is no .env yet, the settings in .env.example can be given as environment
    variables, such as $env:ARGUS_PORT = 9080. After that, change them in .env.

.EXAMPLE
    irm https://raw.githubusercontent.com/kairos-dev-kairos-ecl/Argus/main/install.ps1 | iex

.PARAMETER Version
    Such as "v1.2.0". Default: the latest release.

.PARAMETER Dir
    Where the Compose files and .env go. Default: .argus in your user folder.

.PARAMETER InstallDir
    Where the program argus.exe goes.

.PARAMETER NoPath
    Do not add InstallDir to the PATH of the user.

.PARAMETER DownloadUrl
    A web folder with the files of a release, instead of GitHub.

.PARAMETER Local
    Use the clone that this script is in, and download nothing of Argus.

.PARAMETER EnvOnly
    Only write the file .env with random passwords.
#>
param(
    [string]$Version     = $env:ARGUS_VERSION,
    [string]$Dir         = $(if ($env:ARGUS_DIR) { $env:ARGUS_DIR } else { Join-Path $env:USERPROFILE '.argus' }),
    [string]$InstallDir  = (Join-Path $env:LOCALAPPDATA 'Programs\argus'),
    [switch]$NoPath,
    [string]$DownloadUrl = $env:ARGUS_DOWNLOAD_URL,
    [switch]$Local,
    [switch]$EnvOnly
)

# ASCII only: Windows PowerShell 5.1 misreads anything else in a file without a BOM

$ErrorActionPreference = 'Stop'
$ProgressPreference = 'SilentlyContinue' # it makes downloads very slow in 5.1
$Repo = 'https://github.com/kairos-dev-kairos-ecl/Argus'
$PasswordNames = 'POSTGRES_PASSWORD', 'CLICKHOUSE_PASSWORD', 'REDIS_PASSWORD', 'ARGUS_QUERY_PASSWORD'

function Write-Warn($Message) { Write-Host "Warning: $Message" -ForegroundColor Yellow }

# Hex: these become part of URLs
function New-Password {
    $bytes = New-Object byte[] 32
    $random = [Security.Cryptography.RandomNumberGenerator]::Create()
    try { $random.GetBytes($bytes) } finally { $random.Dispose() }
    -join ($bytes | ForEach-Object { $_.ToString('x2') })
}

function Get-TextHash([string]$Text) {
    $sha = [Security.Cryptography.SHA256]::Create()
    try { -join ($sha.ComputeHash([Text.Encoding]::UTF8.GetBytes($Text)) | ForEach-Object { $_.ToString('x2') }) }
    finally { $sha.Dispose() }
}

# Only the current user, with nothing inherited from the folder
function Set-OwnerOnly([string]$Path) {
    $user = [Security.Principal.WindowsIdentity]::GetCurrent().User
    $acl = New-Object Security.AccessControl.FileSecurity
    $acl.SetAccessRuleProtection($true, $false)
    $acl.AddAccessRule((New-Object Security.AccessControl.FileSystemAccessRule($user, 'FullControl', 'Allow')))
    # Not Set-Acl: on a file that has an access list already it wants to be administrator
    $file = Get-Item -LiteralPath $Path -Force
    if ($PSVersionTable.PSVersion.Major -le 5) { $file.SetAccessControl($acl) }
    else { [IO.FileSystemAclExtensions]::SetAccessControl($file, $acl) }
}

# Fills in .env.example. Never replaces a .env
function New-EnvFile([string]$Folder, [string]$Cpus) {
    $target = Join-Path $Folder '.env'
    if (Test-Path -LiteralPath $target) { throw "$target is there already" }
    $query = New-Password
    $lines = foreach ($line in [IO.File]::ReadAllLines((Join-Path $Folder '.env.example'))) {
        if ($line -eq 'ARGUS_QUERY_PASSWORD=') { $line + $query }
        elseif ($line -eq 'ARGUS_QUERY_PASSWORD_SHA256=') { $line + (Get-TextHash $query) }
        elseif ($line -cmatch '^[A-Z_]+_PASSWORD=$') { $line + (New-Password) }
        elseif ($line -cmatch '^#([A-Z][A-Z0-9_]*)=') {
            # Settings that were given to this script
            $name = $Matches[1]
            $value = [Environment]::GetEnvironmentVariable($name)
            if (-not $value -and $name -eq 'CLICKHOUSE_CPUS') { $value = $Cpus }
            if (-not $value) { $line }
            elseif ($value -notmatch '\A[A-Za-z0-9.,:/@_-]+\z') { throw "$name has a character that is not allowed: $value" }
            else { "$name=$value" }
        }
        else { $line }
    }
    # Closed to others before the passwords go in
    $new = Join-Path $Folder ('.env.new.' + [IO.Path]::GetRandomFileName())
    try {
        [IO.File]::Create($new).Dispose()
        Set-OwnerOnly $new
        [IO.File]::WriteAllText($new, ($lines -join "`n") + "`n") # UTF-8 without a BOM
        [IO.File]::Move($new, $target) # fails if there is one by now
    }
    finally { if (Test-Path -LiteralPath $new) { Remove-Item -LiteralPath $new -Force } }
}

function Get-Setting([string]$Folder, [string]$Name) {
    $line = [IO.File]::ReadAllLines((Join-Path $Folder '.env')) | Where-Object { $_.StartsWith("$Name=") } | Select-Object -Last 1
    if ($line) { $line.Substring($Name.Length + 1) }
}

# The hash of a file in checksums.txt, or an error
function Assert-Checksum([string]$Folder, [string]$Name) {
    $want = Get-Content (Join-Path $Folder 'checksums.txt') |
        Where-Object { ($_ -split '\s+', 2)[1] -in $Name, "*$Name" } | ForEach-Object { ($_ -split '\s+', 2)[0] } | Select-Object -First 1
    if (-not $want) { throw "checksums.txt of the release does not have $Name. Nothing was changed" }
    if ((Get-FileHash (Join-Path $Folder $Name) -Algorithm SHA256).Hash -ne $want) {
        throw "$Name does not have the checksum in the release. Nothing was changed"
    }
}

# What docker prints, or nothing if it fails
function Get-DockerOutput {
    $ErrorActionPreference = 'Continue' # 5.1 takes everything on stderr for an error
    $output = & docker @args 2>$null
    if ($LASTEXITCODE -eq 0) { $output }
}

function Invoke-Compose {
    $ErrorActionPreference = 'Continue'
    Push-Location -LiteralPath $Dir
    try { & docker compose @args | Out-Host } finally { Pop-Location }
}

function Get-ComposeOutput {
    $ErrorActionPreference = 'Continue'
    Push-Location -LiteralPath $Dir
    try { & docker compose @args 2>&1 | ForEach-Object { "$_" } } finally { Pop-Location }
}

function Assert-Docker {
    if (-not (Get-Command docker -ErrorAction SilentlyContinue)) {
        throw 'Docker is not installed. See https://docs.docker.com/desktop/setup/install/windows-install/'
    }
    $server = Get-DockerOutput version --format '{{.Server.Version}}'
    if (-not $server) { throw 'Docker does not answer. Is Docker Desktop running? Try: docker version' }
    $major = 0
    if (-not [int]::TryParse(("$server" -split '\.')[0], [ref]$major)) {
        Write-Warn "cannot tell whether Docker $server is version 28 or later, which Argus needs"
    }
    elseif ($major -lt 28) { throw "Argus needs Docker Engine 28 or later. This is $server" }
    if (-not (Get-DockerOutput compose version)) { throw 'the Compose plugin of Docker is not installed' }
}

function Install-Release([string]$Temp) {
    [Net.ServicePointManager]::SecurityProtocol = [Net.ServicePointManager]::SecurityProtocol -bor [Net.SecurityProtocolType]::Tls12
    if ($DownloadUrl) { $url = $DownloadUrl.TrimEnd('/') }
    elseif ($Version -and $Version -ne 'latest') { $url = "$Repo/releases/download/$Version" }
    else { $url = "$Repo/releases/latest/download" }

    # All of it, before anything is changed
    $package = 'argus-compose.tar.gz'
    $binary = 'argus-windows-amd64.exe'
    foreach ($name in 'checksums.txt', $package, $binary) {
        Write-Host "Downloading $name"
        try { Invoke-WebRequest -Uri "$url/$name" -OutFile (Join-Path $Temp $name) -UseBasicParsing }
        catch { throw "cannot download $url/${name}: $($_.Exception.Message). Nothing was changed" }
        if ($name -ne 'checksums.txt') { Assert-Checksum $Temp $name }
        elseif (-not (Select-String -Path (Join-Path $Temp $name) -Pattern $package -SimpleMatch -Quiet)) {
            throw 'this release is older than this installer and does not work with it'
        }
    }
    $files = Join-Path $Temp 'files'
    New-Item -ItemType Directory -Path $files | Out-Null
    # The one of Windows: others in the PATH do not know drive letters
    & (Join-Path $env:SystemRoot 'System32\tar.exe') -xzf (Join-Path $Temp $package) -C $files
    if ($LASTEXITCODE -ne 0) { throw "cannot unpack $package" }

    New-Item -ItemType Directory -Path $Dir -Force | Out-Null
    Get-ChildItem -LiteralPath $files -Force | Copy-Item -Destination $Dir -Recurse -Force
    New-Item -ItemType Directory -Path $InstallDir -Force | Out-Null
    try { Copy-Item (Join-Path $Temp $binary) (Join-Path $InstallDir 'argus.exe') -Force }
    catch { throw "cannot replace argus.exe in $InstallDir. Is it running? $($_.Exception.Message)" }
    Write-Host "Installed the program argus to $InstallDir"

    $path = [Environment]::GetEnvironmentVariable('PATH', 'User')
    if (-not $NoPath -and ($path -split ';') -notcontains $InstallDir) {
        [Environment]::SetEnvironmentVariable('PATH', (@($path, $InstallDir) -ne '' -join ';'), 'User')
        $env:PATH += ";$InstallDir"
        Write-Host 'Added it to your PATH. Other terminals see that after a restart'
    }
}

function Initialize-EnvFile {
    $file = Join-Path $Dir '.env'
    if (Test-Path -LiteralPath $file) {
        Write-Host "Using the passwords and settings in $file"
        Set-OwnerOnly $file
        return
    }
    # PostgreSQL keeps the password with which its volume was created
    $project = if ($env:COMPOSE_PROJECT_NAME) { $env:COMPOSE_PROJECT_NAME } else { 'argus' }
    $volume = "${project}_postgres_data"
    if ((Get-DockerOutput volume ls --quiet) -contains $volume) {
        throw @"
there is a database from an earlier install (Docker volume $volume), but no
$file with its password. Nothing was started. Either

- put the .env of that install there. If it had none, copy
  $file.example to .env and fill it in. The
  POSTGRES_PASSWORD of version 1.0.0 was: argus
- or delete the old data, which cannot be undone. In the folder of the old install:
  docker compose down -v

and run this again
"@
    }
    # Leave one to the rest
    $cpus = 0
    [void][int]::TryParse("$(Get-DockerOutput info --format '{{.NCPU}}')", [ref]$cpus)
    New-EnvFile $Dir $(if ($cpus -gt 1) { $cpus - 1 } elseif ($cpus -eq 1) { 1 })
    Write-Host "Wrote new random passwords to $file"
}

function Stop-Failed([string]$Message) {
    Write-Host "`nThe last lines of the logs:"
    # The setup code stays out of what people paste into bug reports
    Get-ComposeOutput logs --tail 25 | Where-Object { $_ -notmatch 'setup_code' } | Out-Host
    if (Get-ComposeOutput logs argus-server | Where-Object { $_ -match 'password authentication failed' }) {
        [void](Get-ComposeOutput stop argus-server) # or it tries forever
        throw @"
PostgreSQL does not accept the password in $(Join-Path $Dir '.env'). It keeps the one with
which its volume was created. Put that one into .env as POSTGRES_PASSWORD, and run this
again. To change it, see docs/configuration.md
"@
    }
    throw $Message
}

function Start-Argus {
    $file = Join-Path $Dir '.env'
    $memory = 0L
    [void][long]::TryParse("$(Get-DockerOutput info --format '{{.MemTotal}}')", [ref]$memory)
    if ($memory -lt 7500000000 -and -not (Get-Setting $Dir 'CLICKHOUSE_MEMORY')) {
        Write-Warn ("Docker has $([math]::Floor($memory / 1000000)) MB of memory, and Argus should have 8 GB. Costly queries on`n" +
            "the SQL page can take up to 5 GB, and so stop other programs. CLICKHOUSE_MEMORY in`n$file limits that")
    }

    if ($Local -and -not $env:ARGUS_IMAGE -and -not (Get-Setting $Dir 'ARGUS_IMAGE')) {
        Write-Host 'Building Argus'
        Invoke-Compose build argus-server
        if ($LASTEXITCODE -ne 0) { throw 'the build failed' }
        Invoke-Compose pull --policy missing --ignore-buildable
    }
    else {
        Write-Host 'Downloading the images'
        Invoke-Compose pull --policy missing
    }
    if ($LASTEXITCODE -ne 0) { throw 'cannot download the images' }

    Write-Host 'Starting Argus. The first time can take a minute'
    Invoke-Compose up -d --no-build --wait --wait-timeout 300
    if ($LASTEXITCODE -ne 0) {
        Stop-Failed "Argus did not start. If a port is taken, set ARGUS_PORT, POSTGRES_PORT or REDIS_PORT`nin $file, and run this again"
    }

    # Also through the published port
    $address = "$(Get-ComposeOutput port argus-server 8080)" -replace '^(0\.0\.0\.0|\[::\]):', '127.0.0.1:'
    $port = ($address -split ':')[-1]
    for ($try = 1; ; $try++) {
        try { $health = Invoke-RestMethod "http://$address/health" -TimeoutSec 15; break }
        catch {
            if ($try -ge 15) { Stop-Failed "Argus runs, but http://$address/health does not answer" }
            Start-Sleep 2
        }
    }
    if ($health.status -ne 'healthy') {
        Write-Warn 'Argus runs, but cannot reach one of its databases. See: docker compose logs argus-server'
    }
    $needsSetup = $true
    try { $needsSetup = (Invoke-RestMethod "http://$address/api/v1/setup/status" -TimeoutSec 15).needs_setup } catch { }

    $public = Get-Setting $Dir 'ARGUS_PUBLIC_URL'
    if (-not $public) { $public = "http://localhost:$port" }
    Write-Host "`nArgus is running: $public" -ForegroundColor Green
    if ($needsSetup) {
        Write-Host "`nTo create the first admin, open $public/setup"
        Write-Host "and enter the setup code. This command shows it:`n"
        Write-Host "  cd '$Dir'; docker compose logs argus-server | Select-String setup_code | Select-Object -Last 1"
    }
    Write-Host "`nSettings and passwords: $file"
    Write-Host "Stop it:                cd '$Dir'; docker compose stop"
}

function Install-Argus {
    # Compose would prefer these to what is in .env
    foreach ($name in $PasswordNames + 'ARGUS_QUERY_PASSWORD_SHA256') { [Environment]::SetEnvironmentVariable($name, $null) }
    Assert-Docker
    if ($Local) {
        $script:Dir = $PSScriptRoot
        if (-not $Dir -or -not (Test-Path (Join-Path $Dir 'Dockerfile'))) { throw "-Local works only in a clone of $Repo" }
    }
    else {
        $script:Dir = $ExecutionContext.SessionState.Path.GetUnresolvedProviderPathFromPSPath($Dir)
        $temp = Join-Path ([IO.Path]::GetTempPath()) ('argus-install-' + [IO.Path]::GetRandomFileName())
        New-Item -ItemType Directory -Path $temp | Out-Null
        try { Install-Release $temp } finally { Remove-Item -LiteralPath $temp -Recurse -Force -ErrorAction SilentlyContinue }
    }
    Initialize-EnvFile
    if (-not $EnvOnly) { Start-Argus }
}

# Not when a test loads the functions with ". ./install.ps1"
if ($MyInvocation.InvocationName -ne '.') {
    try { Install-Argus }
    catch {
        Write-Host "`nError: $($_.Exception.Message)" -ForegroundColor Red
        # "exit" would close the window of somebody who ran "irm ... | iex"
        if ($PSCommandPath) { exit 1 }
    }
}
