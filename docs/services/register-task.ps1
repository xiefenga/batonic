# Review first. Registration requires an explicit switch and never updates a task.
[CmdletBinding(PositionalBinding=$false)]
param([switch]$Install)
$ErrorActionPreference = 'Stop'
$identity = [Security.Principal.WindowsIdentity]::GetCurrent()
$sid = $identity.User.Value
if (![Environment]::UserInteractive -or ([Security.Principal.WindowsPrincipal]::new($identity)).IsInRole(
    [Security.Principal.WindowsBuiltInRole]::Administrator) -or $identity.IsSystem) {
    throw 'Run from a non-elevated interactive user session.'
}
$profilePath = [Environment]::GetFolderPath('UserProfile')
if (!$profilePath -or $profilePath -ne $env:USERPROFILE -or
    !$env:LOCALAPPDATA -or $env:LOCALAPPDATA -ne [Environment]::GetFolderPath('LocalApplicationData')) {
    throw 'Check the current account and profile.'
}
foreach ($scope in 'Process','User','Machine') {
    if ([Environment]::GetEnvironmentVariable('BATONIC_HOME', $scope)) {
        throw 'This example requires the default state directory in every scope.'
    }
}
if (!$env:Path) { throw 'Check the login PATH.' }
$exe = Join-Path $env:LOCALAPPDATA 'Tools & Agents\batonic.exe'
if ($exe -match '[%"]' -or !(Test-Path -LiteralPath $exe -PathType Leaf)) {
    throw 'Check the executable path. Percent signs and quotes are unsupported.'
}
$name = "Batonic-$sid"
if (!$Install) {
    Write-Output "Task $name, executable [$exe], argument [daemon --supervised]"
    return
}
$scheduler = New-Object -ComObject Schedule.Service
$scheduler.Connect()
$folder = $scheduler.GetFolder('\')
$task = $scheduler.NewTask(0)
$task.Principal.UserId = $sid
$task.Principal.LogonType = 3 # Interactive token
$task.Principal.RunLevel = 0 # Least privilege
$trigger = $task.Triggers.Create(9) # At logon
$trigger.UserId = $sid
$action = $task.Actions.Create(0) # Exec
$action.Path = $exe
$action.Arguments = 'daemon --supervised'
$task.Settings.RestartInterval = 'PT1M'
$task.Settings.RestartCount = 2
$task.Settings.ExecutionTimeLimit = 'PT0S'
$task.Settings.MultipleInstances = 2 # IgnoreNew
$task.Settings.DisallowStartIfOnBatteries = $false
$task.Settings.StopIfGoingOnBatteries = $false
# TASK_CREATE only. No password, replacement or automatic start.
$null = $folder.RegisterTaskDefinition($name, $task, 2, $sid, $null, 3)
