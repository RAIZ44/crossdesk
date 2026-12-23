param([switch]$Uninstall)

# Keep installer functions and preferences out of the user's PowerShell session.
& {
    $ErrorActionPreference = 'Stop'
    if ($env:OS -ne 'Windows_NT') { throw 'Use install.sh on macOS.' }

    $folder = Join-Path $env:LOCALAPPDATA 'Crossdesk'
    $exe = Join-Path $folder 'crossdesk.exe'
    $watchdog = Join-Path $folder 'run-crossdesk.ps1'
    $log = Join-Path $folder 'crossdesk.log'
    $config = Join-Path $env:APPDATA 'Crossdesk'
    $key = Join-Path $config 'key'
    $shortcutPath = Join-Path ([Environment]::GetFolderPath('Startup')) 'Crossdesk.lnk'
    $identity = [Security.Principal.WindowsIdentity]::GetCurrent()
    $principal = [Security.Principal.WindowsPrincipal]::new($identity)
    $admin = $principal.IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)
    $ruleName = 'io.github.raiz44.crossdesk.' + $identity.User.Value

    function Stop-Crossdesk {
        # Stop the supervisor first so it cannot restart the executable during an update.
        $pattern = '-File\s+"?' + [regex]::Escape($watchdog) + '"?\s*$'
        Get-CimInstance Win32_Process -Filter "Name = 'powershell.exe'" |
            Where-Object { $_.CommandLine -match $pattern } |
            ForEach-Object { Stop-Process -Id $_.ProcessId -Force }
        Get-Process -Name crossdesk -ErrorAction SilentlyContinue |
            Where-Object { $_.Path -eq $exe } |
            ForEach-Object {
                Stop-Process -InputObject $_ -Force
                if (-not $_.WaitForExit(5000)) { throw 'Quit Crossdesk and try again.' }
            }
    }

    function Remove-CrossdeskRules {
        Get-NetFirewallRule -Name "$ruleName.TCP", "$ruleName.UDP" -ErrorAction SilentlyContinue |
            Remove-NetFirewallRule
    }

    if ($Uninstall) {
        Stop-Crossdesk
        if (Test-Path -LiteralPath $shortcutPath) { Remove-Item -LiteralPath $shortcutPath -Force }
        if (Test-Path -LiteralPath $folder) { Remove-Item -LiteralPath $folder -Recurse -Force }
        if ($admin) { Remove-CrossdeskRules }
        if (Test-Path -LiteralPath $config) {
            $answer = Read-Host 'Delete the pairing key and screen position too? [y/N]'
            if ($answer -match '^y(es)?$') { Remove-Item -LiteralPath $config -Recurse -Force }
        }
        Write-Host 'Crossdesk uninstalled.'
        return
    }

    $arch = if ($env:PROCESSOR_ARCHITECTURE -eq 'ARM64') { 'arm64' } else { 'amd64' }
    $asset = "crossdesk-windows-$arch.exe"
    $base = 'https://github.com/RAIZ44/crossdesk/releases'
    if ($env:CROSSDESK_VERSION) {
        $base += "/download/$env:CROSSDESK_VERSION"
    } else {
        $base += '/latest/download'
    }
    $temp = Join-Path ([IO.Path]::GetTempPath()) ([Guid]::NewGuid().ToString())
    New-Item -ItemType Directory -Path $temp | Out-Null
    $download = Join-Path $temp $asset
    $checksums = Join-Path $temp 'checksums.txt'
    $protocol = [Net.ServicePointManager]::SecurityProtocol
    try {
        [Net.ServicePointManager]::SecurityProtocol = $protocol -bor [Net.SecurityProtocolType]::Tls12
        Write-Host "Downloading Crossdesk for Windows ($arch)..."
        Invoke-WebRequest -UseBasicParsing -Uri "$base/$asset" -OutFile $download
        Invoke-WebRequest -UseBasicParsing -Uri "$base/checksums.txt" -OutFile $checksums
        $pattern = '^([0-9a-f]{64})\s+' + [regex]::Escape($asset) + '$'
        $expected = @(Get-Content -LiteralPath $checksums | ForEach-Object {
            if ($_ -match $pattern) { $Matches[1] }
        })
        $actual = (Get-FileHash -Algorithm SHA256 -LiteralPath $download).Hash
        if ($expected.Count -ne 1 -or $expected[0] -ne $actual) {
            throw 'SHA-256 check failed. Nothing was installed.'
        }

        Stop-Crossdesk
        New-Item -ItemType Directory -Force -Path $folder | Out-Null
        Move-Item -LiteralPath $download -Destination $exe -Force
        Unblock-File -LiteralPath $exe
    } finally {
        [Net.ServicePointManager]::SecurityProtocol = $protocol
        Remove-Item -LiteralPath $temp -Recurse -Force
    }

    $pair = $true
    if ((Test-Path -LiteralPath $key -PathType Leaf) -and (Get-Item -LiteralPath $key).Length -gt 0) {
        $pair = (Read-Host 'Keep the existing pairing key? [Y/n]') -match '^n(o)?$'
    }
    if ($pair) {
        $setup = Start-Process -FilePath $exe -ArgumentList '--pair' -NoNewWindow -Wait -PassThru
        if ($setup.ExitCode -ne 0) { throw 'Pairing failed. Run setup again in a PowerShell console.' }
    }
    Write-Host "Where is the OTHER computer's screen relative to this PC?"
    Write-Host '  1) Right   2) Left   3) Above   4) Below'
    Write-Host "  5) Don't know. Set it on the other computer."
    do { $choice = Read-Host 'Choose 1-5' } until ($choice -match '^[1-5]$')
    $sides = @('right', 'left', 'top', 'bottom', 'none')
    $side = $sides[([int]$choice - 1)]
    & $exe --save-side $side
    if ($LASTEXITCODE -ne 0) { throw 'Could not save the screen position.' }

    @'
$exe = Join-Path $PSScriptRoot 'crossdesk.exe'
$log = Join-Path $PSScriptRoot 'crossdesk.log'
while (Test-Path -LiteralPath $exe) {
    Start-Process -FilePath $exe -WindowStyle Hidden -RedirectStandardError $log -Wait
    Start-Sleep -Seconds 5
}
'@ | Set-Content -LiteralPath $watchdog -Encoding UTF8

    $powershell = Join-Path $env:SystemRoot 'System32\WindowsPowerShell\v1.0\powershell.exe'
    $arguments = '-NoProfile -WindowStyle Hidden -ExecutionPolicy Bypass -File "' + $watchdog + '"'
    $shell = New-Object -ComObject WScript.Shell
    $shortcut = $shell.CreateShortcut($shortcutPath)
    $shortcut.TargetPath = $powershell
    $shortcut.Arguments = $arguments
    $shortcut.WorkingDirectory = $folder
    $shortcut.WindowStyle = 7
    $shortcut.Save()

    if ($admin) {
        Remove-CrossdeskRules
        foreach ($transport in 'TCP', 'UDP') {
            $port = if ($transport -eq 'TCP') { 24800 } else { 24801 }
            New-NetFirewallRule -Name "$ruleName.$transport" -DisplayName "Crossdesk ($transport)" `
                -Program $exe -Profile Private -Direction Inbound -Action Allow `
                -Protocol $transport -LocalPort $port | Out-Null
        }
    } else {
        Write-Host 'Windows Firewall will ask once. Select Private networks and click Allow.'
    }
    try {
        if (Get-NetConnectionProfile | Where-Object { $_.NetworkCategory -eq 'Public' }) {
            Write-Warning 'Your network is Public. On a trusted LAN, open Settings > Network & Internet > Wi-Fi or Ethernet > your connection > Network profile type and select Private.'
        }
    } catch {
        Write-Warning 'Could not check the network profile. Check that your trusted network is set to Private.'
    }
    Write-Host 'Without administrator rights, Crossdesk cannot control admin windows, UAC prompts or Ctrl+Alt+Del.'
    Write-Host 'Secure desktop prompts and Ctrl+Alt+Del stay local even when running as administrator.'

    Start-Process -FilePath $powershell -ArgumentList $arguments -WorkingDirectory $folder -WindowStyle Hidden
    Write-Host "Crossdesk will start at sign-in. Checking the log at $log ..."
    Start-Sleep -Seconds 8
    if (Test-Path -LiteralPath $log) {
        Get-Content -LiteralPath $log -Tail 12 -Encoding UTF8 -ErrorAction Continue
    }
    Write-Host 'Look for "session up" once both computers are set up.'
    Write-Host 'To drag the two screens into place, run:'
    Write-Host ('  & "' + $exe + '" --arrange')
}
