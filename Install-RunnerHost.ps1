#Requires -RunAsAdministrator
<#
.SYNOPSIS
  One-shot setup of a Windows + WSL host that runs 4 self-hosted runners for one GitHub org.

.DESCRIPTION
  Re-runnable. Each run brings the host to the same end state:
    1. The WSL distro (-Distro Debian or Ubuntu) exists; installed when missing.
    2. Linux side (runner-host-setup.sh root): packages, runner user with passwordless sudo,
       /etc/wsl.conf (systemd + default user), /tmp tmpfs ceiling, linger.
       The distro restarts once if wsl.conf changed.
    3. Scheduled task "WSL Keepalive (<distro>)": keeps the distro running at boot and logon.
    4. Linux side (runner-host-setup.sh runners): 4 org runners <HostLabel>-org-1..4 with
       their systemd units, memory slices, limits and .env. Registered runners are kept;
       a runner that is running a job is not restarted.

  The registration token comes from -RegistrationToken, or from `gh` when it is installed
  and logged in as an org admin. It only matters for runners that are not registered yet.
  .wslconfig (VM memory, swap, networking) is the operator's setting: this script prints it and
  changes it only with -WriteWslConfig.

.EXAMPLE
  # new host, token from gh on this machine
  .\Install-RunnerHost.ps1 -Org example-org -HostLabel host-a

.EXAMPLE
  # Ubuntu instead of Debian
  .\Install-RunnerHost.ps1 -Org example-org -HostLabel newbox -Distro Ubuntu

.EXAMPLE
  # token made elsewhere: gh api -X POST orgs/<org>/actions/runners/registration-token --jq .token
  .\Install-RunnerHost.ps1 -Org example-org -HostLabel host-c -RegistrationToken AAAA...
#>
[CmdletBinding()]
param(
  [Parameter(Mandatory)] [ValidatePattern('^[a-z0-9-]+$')] [string] $HostLabel,
  [ValidatePattern('^[a-z_][a-z0-9_-]*$')] [string] $LinuxUser = 'git',   # same user on every host
  [ValidateSet('Debian', 'Ubuntu')] [string] $Distro = 'Debian',
  [Parameter(Mandatory)] [ValidatePattern('^[A-Za-z0-9][A-Za-z0-9-]*$')] [string] $Org,
  [string] $RegistrationToken = '',
  [string] $RunnerGroup = 'Default',   # org runner group for new registrations
  [string] $TailscaleAuthKey = '',   # optional; without it the root phase prints a Tailscale login URL
  [string] $TmpSize = '4G',
  [switch] $WriteWslConfig,
  [string] $WslMemory = '24GB',
  [string] $WslSwap = '4GB'
)
$ErrorActionPreference = 'Stop'
$env:WSL_UTF8 = '1'   # wsl.exe prints UTF-16 otherwise
[Console]::OutputEncoding = [Text.Encoding]::UTF8   # and PowerShell must decode it as UTF-8

function Step($msg) { Write-Host "`n== $msg" -ForegroundColor Cyan }
function Invoke-Wsl {
  param([string[]] $WslArgs, [int[]] $OkCodes = @(0))
  & wsl.exe @WslArgs | Out-Host          # show output; keep it out of the return value
  if ($OkCodes -notcontains $LASTEXITCODE) { throw "wsl $($WslArgs -join ' ') failed with exit $LASTEXITCODE" }
  return $LASTEXITCODE
}

# Unattended: steps never wait for a person; what needs one is collected and printed at the end.
$followups = [System.Collections.Generic.List[string]]::new()
$followupFile = '/var/lib/runner-host/followups.txt'   # the Linux half appends its items here

# ---------- 0. .wslconfig ----------
Step '.wslconfig'
$wslConfig = Join-Path $env:USERPROFILE '.wslconfig'
if ($WriteWslConfig) {
  if (Test-Path $wslConfig) { Copy-Item $wslConfig "$wslConfig.bak-$(Get-Date -Format yyyyMMddHHmmss)" }
  Set-Content -Path $wslConfig -Encoding ascii -Value @"
[wsl2]
networkingMode=mirrored
memory=$WslMemory
swap=$WslSwap
"@
  Write-Host "wrote $wslConfig (takes effect after wsl --shutdown)"
  $followups.Add('.wslconfig was rewritten: run wsl --shutdown when all runners are idle to apply it (it stops every distro on this machine, and any job running in them)')
}
if (Test-Path $wslConfig) { Get-Content $wslConfig } else { Write-Host '(none: WSL defaults, half of RAM)' }

# ---------- 1. distro ----------
Step "WSL distro $Distro"
$distros = (& wsl.exe -l -q) | ForEach-Object { $_.Trim() } | Where-Object { $_ }
$freshDistro = $distros -notcontains $Distro
if ($freshDistro) {
  Write-Host "installing $Distro"
  $followups.Add("The new distro has a new SSH host key: on each admin machine run ssh-keygen -R wsl-$HostLabel (and the full tailnet name). If the Tailscale admin console still lists an old wsl-$HostLabel node, delete it, or the new node gets a -1 suffix")
  & wsl.exe --install -d $Distro --no-launch
  if ($LASTEXITCODE -ne 0) { throw "wsl --install -d $Distro failed ($LASTEXITCODE)" }
}
Invoke-Wsl @('-d', $Distro, '-u', 'root', '--', 'true') | Out-Null

# copy the Linux half into the distro with LF line endings
$src = Join-Path $PSScriptRoot 'runner-host-setup.sh'
$tmp = Join-Path $env:TEMP 'runner-host-setup.sh'
# read and write as UTF-8 explicitly: Windows PowerShell 5.1 would read a BOM-less file in the ANSI code page
$utf8 = New-Object Text.UTF8Encoding($false)
[IO.File]::WriteAllText($tmp, ([IO.File]::ReadAllText($src, $utf8) -replace "`r`n", "`n"), $utf8)
$tmpLinux = (& wsl.exe -d $Distro -u root -- wslpath -a ($tmp -replace '\\', '/')).Trim()
Invoke-Wsl @('-d', $Distro, '-u', 'root', '--', 'install', '-m', '0755', $tmpLinux, '/usr/local/sbin/runner-host-setup.sh') | Out-Null
Remove-Item $tmp

# inputs reach Linux through WSLENV, so the token is never on a command line
$env:RUNNER_USER = $LinuxUser
$env:HOST_LABEL = $HostLabel
$env:RUNNER_ORG = $Org
$env:TMP_SIZE = $TmpSize
$env:RUNNER_REG_TOKEN = ''
$env:TS_AUTHKEY = $TailscaleAuthKey
$env:RUNNER_GROUP = $RunnerGroup
$env:WSLENV = 'RUNNER_USER/u:HOST_LABEL/u:RUNNER_ORG/u:TMP_SIZE/u:RUNNER_REG_TOKEN/u:TS_AUTHKEY/u:RUNNER_GROUP/u'

Invoke-Wsl @('-d', $Distro, '-u', 'root', '--', 'rm', '-f', $followupFile) | Out-Null
try {
# ---------- 2. Linux base (root phase) ----------
Step 'Linux base setup'
$rc = Invoke-Wsl @('-d', $Distro, '-u', 'root', '--', 'bash', '/usr/local/sbin/runner-host-setup.sh', 'root') -OkCodes @(0, 10)
if ($rc -eq 10) {
  Write-Host "restarting $Distro so systemd / wsl.conf take effect"
  & wsl.exe --terminate $Distro | Out-Null
  Invoke-Wsl @('-d', $Distro, '-u', 'root', '--', 'bash', '/usr/local/sbin/runner-host-setup.sh', 'root') | Out-Null
}

# ---------- 3. keepalive task ----------
Step "scheduled task WSL Keepalive ($Distro)"
$taskName = "WSL Keepalive ($Distro)"
# Full path: no PATH lookup. No conhost --headless: an S4U task runs in session 0, where no window
# can appear, so the wrapper would only add an undocumented flag and a second process to supervise.
$action = New-ScheduledTaskAction -Execute "$env:SystemRoot\System32\wsl.exe" -Argument "-d $Distro --exec /bin/sleep infinity"
# At system startup (30 s delay, so networking and the WSL service are up) and at logon.
# The startup trigger brings the runners back after a reboot even when nobody logs on.
$startup = New-ScheduledTaskTrigger -AtStartup
$startup.Delay = 'PT30S'
$triggers = @(
  $startup,
  (New-ScheduledTaskTrigger -AtLogOn -User $env:USERNAME)
)
$settings = New-ScheduledTaskSettingsSet `
  -ExecutionTimeLimit ([TimeSpan]::Zero) `
  -AllowStartIfOnBatteries -DontStopIfGoingOnBatteries `
  -RestartCount 999 -RestartInterval (New-TimeSpan -Minutes 1) `
  -MultipleInstances IgnoreNew
$principal = New-ScheduledTaskPrincipal -UserId $env:USERNAME -LogonType S4U
if (Get-ScheduledTask -TaskName $taskName -ErrorAction SilentlyContinue) {
  Set-ScheduledTask -TaskName $taskName -Action $action -Trigger $triggers -Settings $settings -Principal $principal | Out-Null
} else {
  Register-ScheduledTask -TaskName $taskName -Action $action -Trigger $triggers -Settings $settings -Principal $principal | Out-Null
}
Enable-ScheduledTask -TaskName $taskName | Out-Null
Start-ScheduledTask -TaskName $taskName
Get-ScheduledTask -TaskName $taskName | Select-Object TaskName, State | Format-Table -AutoSize

# ---------- 4. runners ----------
Step "org runners $HostLabel-org-1..4"
if (-not $RegistrationToken -and (Get-Command gh -ErrorAction SilentlyContinue)) {
  $RegistrationToken = (& gh api -X POST "orgs/$Org/actions/runners/registration-token" --jq .token 2>$null)
  if ($LASTEXITCODE -ne 0) { $RegistrationToken = '' }
}
if (-not $RegistrationToken) { Write-Host 'no registration token: runners not registered yet are skipped (see follow-ups)' -ForegroundColor Yellow }
$env:RUNNER_REG_TOKEN = $RegistrationToken
try {
  Invoke-Wsl @('-d', $Distro, '-u', 'root', '--', 'bash', '/usr/local/sbin/runner-host-setup.sh', 'runners') | Out-Null
} finally {
  $env:RUNNER_REG_TOKEN = ''
}

# ---------- 5. summary ----------
Step 'summary'
& wsl.exe -l -v
& wsl.exe -d $Distro -u root -- findmnt -no OPTIONS /
Write-Host "Check on GitHub: https://github.com/organizations/$Org/settings/actions/runners  (expect $HostLabel-org-1..4 Idle)"
} catch {
  $followups.Insert(0, "The script stopped on an error: $($_.Exception.Message). Fix the cause and re-run the script (it is safe to re-run)")
  throw
} finally {
  # ---------- 6. follow-up action items ----------
  Step 'follow-up action items'
  # the file may not exist; read it inside Linux so no native stderr reaches PowerShell
  $linux = & wsl.exe -d $Distro -u root -- sh -c "cat $followupFile 2>/dev/null; true"
  $items = @($linux | Where-Object { $_ }) + @($followups)
  if ($items.Count -eq 0) { Write-Host '(none)' -ForegroundColor Green }
  else { $i = 0; foreach ($it in $items) { $i++; Write-Host ("{0,2}. {1}" -f $i, $it) -ForegroundColor Yellow } }
}
