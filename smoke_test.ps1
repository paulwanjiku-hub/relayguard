$ErrorActionPreference = "Stop"

$port = 18080
$baseUrl = "http://localhost:$port"
$tempState = Join-Path $env:TEMP ("relayguard_smoke_" + [guid]::NewGuid().ToString() + ".json")

$env:PORT = "$port"
$env:RELAYGUARD_STATE_FILE = $tempState

function Stop-PortListener([int]$TargetPort) {
    Get-NetTCPConnection -LocalPort $TargetPort -State Listen -ErrorAction SilentlyContinue |
        Select-Object -ExpandProperty OwningProcess -Unique |
        ForEach-Object {
            if ($_ -and $_ -ne $PID) {
                Stop-Process -Id $_ -Force -ErrorAction SilentlyContinue
            }
        }
}

Stop-PortListener -TargetPort $port

$proc = Start-Process -FilePath "go" -ArgumentList @("run", ".") -WorkingDirectory (Get-Location).Path -PassThru -WindowStyle Hidden

try {
    $ready = $false
    for ($i = 0; $i -lt 30; $i++) {
        try {
            $null = Invoke-RestMethod -Uri "$baseUrl/api/status" -Method Get -TimeoutSec 2
            $ready = $true
            break
        } catch {
            Start-Sleep -Milliseconds 300
        }
    }
    if (-not $ready) {
        throw "RelayGuard server did not start in time on $baseUrl"
    }

    # 1. Verify /api/status initial response
    $status = Invoke-RestMethod -Uri "$baseUrl/api/status" -Method Get
    if ($null -eq $status.router -or $null -eq $status.domain_health) {
        throw "Unexpected /api/status payload: $($status | ConvertTo-Json -Compress)"
    }
    Write-Host "[PASS] GET /api/status"

    # 2. Verify /api/dns/check (GET and POST)
    $dnsGet = Invoke-RestMethod -Uri "$baseUrl/api/dns/check?domain=example.com" -Method Get
    if ($dnsGet.domain -ne "example.com") {
        throw "Unexpected GET /api/dns/check domain: $($dnsGet.domain)"
    }
    $dnsPostBody = @{ domain = "example.co.ke" } | ConvertTo-Json
    $dnsPost = Invoke-RestMethod -Uri "$baseUrl/api/dns/check" -Method Post -ContentType "application/json" -Body $dnsPostBody
    if ($dnsPost.domain -ne "example.co.ke") {
        throw "Unexpected POST /api/dns/check domain: $($dnsPost.domain)"
    }
    Write-Host "[PASS] GET & POST /api/dns/check"

    # 3. Verify STOP suppresses outbound SMS, then START and UNSTOP reactivate
    $phoneStart = "+254700123001"
    $null = Invoke-RestMethod -Uri "$baseUrl/webhooks/sms" -Method Post -ContentType "application/json" -Body (@{ from = $phoneStart; body = "STOP" } | ConvertTo-Json)
    $blockedStart = Invoke-RestMethod -Uri "$baseUrl/api/sms/send" -Method Post -ContentType "application/json" -Body (@{ to = $phoneStart; message = "Should be blocked" } | ConvertTo-Json)
    if ($blockedStart.status -ne "blocked") {
        throw "Expected blocked status after STOP for $phoneStart, got $($blockedStart.status)"
    }

    $null = Invoke-RestMethod -Uri "$baseUrl/webhooks/sms" -Method Post -ContentType "application/json" -Body (@{ from = $phoneStart; body = "START" } | ConvertTo-Json)
    $sentStart = Invoke-RestMethod -Uri "$baseUrl/api/sms/send" -Method Post -ContentType "application/json" -Body (@{ to = $phoneStart; message = "Reactivated via START" } | ConvertTo-Json)
    if ($sentStart.status -ne "sent") {
        throw "Expected sent status after START for $phoneStart, got $($sentStart.status)"
    }

    $phoneUnstop = "+254700123002"
    $null = Invoke-RestMethod -Uri "$baseUrl/webhooks/sms" -Method Post -ContentType "application/json" -Body (@{ from = $phoneUnstop; body = "stop" } | ConvertTo-Json)
    $null = Invoke-RestMethod -Uri "$baseUrl/webhooks/sms" -Method Post -ContentType "application/json" -Body (@{ from = $phoneUnstop; body = "UNSTOP" } | ConvertTo-Json)
    $sentUnstop = Invoke-RestMethod -Uri "$baseUrl/api/sms/send" -Method Post -ContentType "application/json" -Body (@{ to = $phoneUnstop; message = "Reactivated via UNSTOP" } | ConvertTo-Json)
    if ($sentUnstop.status -ne "sent") {
        throw "Expected sent status after UNSTOP for $phoneUnstop, got $($sentUnstop.status)"
    }

    Write-Host "[PASS] /webhooks/sms STOP -> START/UNSTOP -> /api/sms/send"
} finally {
    Stop-PortListener -TargetPort $port
    if ($proc -and -not $proc.HasExited) {
        Stop-Process -Id $proc.Id -Force -ErrorAction SilentlyContinue
    }
    if (Test-Path -Path $tempState) {
        Remove-Item -Path $tempState -Force -ErrorAction SilentlyContinue
    }
}
