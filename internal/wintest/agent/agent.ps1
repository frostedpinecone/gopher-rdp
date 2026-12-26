# Test agent of the gopher-rdp Windows VM, for Windows PowerShell 5.1.
#
# Every sign-in starts it from the host's shared folder, where the wintest package puts it
# (the Run entry is in ../oem/install.bat). It runs each PowerShell script that a test
# puts in run\ in the signed-in session and writes that script's output to out\, so that
# a test can read the session's clipboard or start a program without going through the
# RDP connection it is testing. The first line of an output file is 0, or 1 when the
# script threw; the rest is what it wrote, one line for each item.
#
# The agent returns when its own file changes: the loop that started it then loads the
# new one.

if ((Get-Process -Id $PID).SessionId -eq 0) {
    Start-Sleep -Seconds 30 # not a desktop session
    return
}
$agentMutex = New-Object System.Threading.Mutex($false, 'Local\GopherRdpAgent')
try {
    $agentRuns = $agentMutex.WaitOne(0)
} catch [System.Threading.AbandonedMutexException] {
    $agentRuns = $true
}
if (-not $agentRuns) {
    Start-Sleep -Seconds 30 # this session has its agent
    return
}
try {
    $agentFile = $PSCommandPath
    $agentStamp = (Get-Item -LiteralPath $agentFile).LastWriteTimeUtc
    $agentRun = Join-Path $PSScriptRoot 'run'
    $agentOut = Join-Path $PSScriptRoot 'out'
    $agentUtf8 = New-Object System.Text.UTF8Encoding($false)
    while ($true) {
        $agentNow = Get-Item -LiteralPath $agentFile -ErrorAction SilentlyContinue
        if ($null -eq $agentNow -or $agentNow.LastWriteTimeUtc -ne $agentStamp) {
            return
        }
        $agentScripts = @(Get-ChildItem -LiteralPath $agentRun -Filter '*.ps1' -ErrorAction SilentlyContinue | Sort-Object Name)
        foreach ($agentScript in $agentScripts) {
            $agentFailed = 0
            try {
                $agentItems = & {
                    $ErrorActionPreference = 'Stop'
                    & $agentScript.FullName
                } *>&1
            } catch {
                $agentFailed = 1
                $agentItems = @("$_")
            }
            $agentText = (@($agentItems) | ForEach-Object { "$_" }) -join "`n"
            $agentName = [IO.Path]::GetFileNameWithoutExtension($agentScript.Name)
            $agentTmp = Join-Path $agentOut ($agentName + '.tmp')
            [IO.File]::WriteAllText($agentTmp, "$agentFailed`n$agentText", $agentUtf8)
            Move-Item -LiteralPath $agentTmp -Destination (Join-Path $agentOut ($agentName + '.txt')) -Force
            Remove-Item -LiteralPath $agentScript.FullName -Force
        }
        Start-Sleep -Milliseconds 100
    }
} finally {
    $agentMutex.ReleaseMutex()
}
