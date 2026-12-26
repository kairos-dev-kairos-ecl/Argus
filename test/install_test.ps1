# Tests the functions of install.ps1 that need no Docker. In Windows PowerShell and in
# PowerShell 7:
#
#   powershell -ExecutionPolicy Bypass -File test\install_test.ps1
#   pwsh -File test\install_test.ps1
$root = Split-Path $PSScriptRoot
$script = Join-Path $root 'install.ps1'
$ErrorActionPreference = 'Stop'

function Assert($What, $Condition) {
    if (-not $Condition) { Write-Host "FAILED: $What" -ForegroundColor Red; exit 1 }
    Write-Host "ok: $What"
}
function Get-Failure([scriptblock]$Block) { try { & $Block | Out-Null; '' } catch { $_.Exception.Message } }

$errors = $null
[void][Management.Automation.Language.Parser]::ParseFile($script, [ref]$null, [ref]$errors)
Assert 'it parses' ($errors.Count -eq 0)
Assert 'it is ASCII' (-not ([IO.File]::ReadAllText($script) -match '[^\x00-\x7F]'))
. $script

$work = Join-Path ([IO.Path]::GetTempPath()) ('argus-test-' + [IO.Path]::GetRandomFileName())
New-Item -ItemType Directory -Path $work | Out-Null
try {
    Copy-Item (Join-Path $root '.env.example') $work
    $file = Join-Path $work '.env'
    $env:ARGUS_PORT = '9080'
    $env:POSTGRES_PORT = "1`nEVIL=1"
    Assert 'a setting with a line break is refused' ((Get-Failure { New-EnvFile $work 3 }) -match 'POSTGRES_PORT has a character')
    $env:POSTGRES_PORT = $null
    Assert 'nothing is left of that' (-not (Get-ChildItem $work -Force -Filter '.env*' | Where-Object Name -ne '.env.example'))
    New-EnvFile $work 3
    $env:ARGUS_PORT = $null

    $bytes = [IO.File]::ReadAllBytes($file)
    Assert 'no BOM, no CR' ($bytes[0] -eq [byte][char]'#' -and $bytes -notcontains 13)
    $passwords = $PasswordNames | ForEach-Object { Get-Setting $work $_ }
    Assert 'four passwords in hex' (@($passwords -cmatch '^[0-9a-f]{64}$').Count -eq 4)
    Assert 'all different' (@($passwords | Sort-Object -Unique).Count -eq 4)
    Assert 'the hash of a known text' ((Get-TextHash 'abc') -eq 'ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad')
    Assert 'the hash of the query password' ((Get-Setting $work ARGUS_QUERY_PASSWORD_SHA256) -eq (Get-TextHash (Get-Setting $work ARGUS_QUERY_PASSWORD)))
    Assert 'given settings' ((Get-Setting $work ARGUS_PORT) -eq '9080' -and (Get-Setting $work CLICKHOUSE_CPUS) -eq '3')
    Assert 'other settings stay comments' ($null -eq (Get-Setting $work REDIS_PORT))

    function Assert-Private($When) {
        $acl = Get-Acl -LiteralPath $file
        $rules = @($acl.GetAccessRules($true, $true, [Security.Principal.SecurityIdentifier]))
        Assert "only the owner can read it $When" ($acl.AreAccessRulesProtected -and $rules.Count -eq 1 -and
            $rules[0].IdentityReference -eq [Security.Principal.WindowsIdentity]::GetCurrent().User)
    }
    Assert-Private 'when new'
    icacls $file /grant '*S-1-1-0:R' | Out-Null # Everyone
    Assert 'now it is open' (@((Get-Acl -LiteralPath $file).Access).Count -eq 2)
    $before = [IO.File]::ReadAllText($file)
    $Dir = $work
    Initialize-EnvFile
    Assert-Private 'when it was open to everyone'
    Assert 'an existing .env stays as it is' ([IO.File]::ReadAllText($file) -ceq $before)
    Assert 'it is never replaced' ((Get-Failure { New-EnvFile $work 3 }) -match 'is there already' -and [IO.File]::ReadAllText($file) -ceq $before)

    [IO.File]::WriteAllText((Join-Path $work 'a.txt'), 'abc')
    [IO.File]::WriteAllText((Join-Path $work 'xa.txt'), 'changed')
    [IO.File]::WriteAllText((Join-Path $work 'checksums.txt'),
        "$(Get-TextHash 'abc')  a.txt`n$(Get-TextHash 'original')  xa.txt`n")
    Assert 'a right checksum' ((Get-Failure { Assert-Checksum $work 'a.txt' }) -eq '')
    Assert 'a wrong checksum' ((Get-Failure { Assert-Checksum $work 'xa.txt' }) -match 'does not have the checksum')
    Assert 'no checksum' ((Get-Failure { Assert-Checksum $work '.txt' }) -match 'does not have .txt')
}
finally { Remove-Item -LiteralPath $work -Recurse -Force }
Write-Host 'All checks passed'
