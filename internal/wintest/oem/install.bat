@echo off
rem Runs once, as the last step of the unattended Windows install that
rem scripts/windows-vm.sh starts: the dockurr/windows image copies this folder to C:\OEM.
rem It adds the keyboard layouts the live tests type with, keeps the session from sleeping,
rem and makes every sign-in run the test agent from the host's shared folder
rem (\\host.lan\Data\gopher-rdp\agent.ps1), so that the agent can change without a new
rem install. Its last step writes the account and its languages to the shared folder,
rem which the script waits for as the sign that the install has finished.

powershell -NoProfile -ExecutionPolicy Bypass -Command "$l = Get-WinUserLanguageList; $l.Add('sl-SI'); $l.Add('ja-JP'); Set-WinUserLanguageList $l -Force"

powercfg /change standby-timeout-ac 0
powercfg /change hibernate-timeout-ac 0
powercfg /change monitor-timeout-ac 0
reg add "HKCU\Control Panel\Desktop" /v ScreenSaveActive /t REG_SZ /d 0 /f

rem Windows caches what it read from a network folder for up to 10 seconds, which would make
rem the agent see each test's script that much later.
reg add "HKLM\SYSTEM\CurrentControlSet\Services\LanmanWorkstation\Parameters" /v DirectoryCacheLifetime /t REG_DWORD /d 0 /f
reg add "HKLM\SYSTEM\CurrentControlSet\Services\LanmanWorkstation\Parameters" /v FileInfoCacheLifetime /t REG_DWORD /d 0 /f
reg add "HKLM\SYSTEM\CurrentControlSet\Services\LanmanWorkstation\Parameters" /v FileNotFoundCacheLifetime /t REG_DWORD /d 0 /f

reg add "HKLM\SOFTWARE\Microsoft\Windows\CurrentVersion\Run" /v GopherRdpAgent /t REG_SZ /d "powershell.exe -NoProfile -WindowStyle Hidden -ExecutionPolicy Bypass -Command while ($true) { $a = '\\host.lan\Data\gopher-rdp\agent.ps1'; if (Test-Path -LiteralPath $a) { try { . $a } catch { } }; Start-Sleep -Seconds 2 }" /f
start "" powershell.exe -NoProfile -WindowStyle Hidden -ExecutionPolicy Bypass -Command "while ($true) { $a = '\\host.lan\Data\gopher-rdp\agent.ps1'; if (Test-Path -LiteralPath $a) { try { . $a } catch { } }; Start-Sleep -Seconds 2 }"

powershell -NoProfile -ExecutionPolicy Bypass -Command "$t = (whoami) + ' ' + ((Get-WinUserLanguageList).LanguageTag -join ' '); for ($i = 0; $i -lt 90; $i++) { try { Set-Content -LiteralPath '\\host.lan\Data\gopher-rdp-installed.txt' -Value $t -ErrorAction Stop; exit 0 } catch { Start-Sleep -Seconds 2 } }; exit 1"
