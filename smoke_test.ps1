Set-StrictMode -Version Latest
$ErrorActionPreference = "Stop"

$baseUrl = "http://localhost:8080"

function Get-PropValue {
    param(
        [AllowNull()][object]$Obj,
        [Parameter(Mandatory = $true)][string]$Name
    )
    if ($null -eq $Obj) { return $null }
    $prop = $Obj.PSObject.Properties[$Name]
    if ($null -eq $prop) { return $null }
    return $prop.Value
}

function Invoke-RelayRequest {
    param(
        [Parameter(Mandatory = $true)][string]$Method,
        [Parameter(Mandatory = $true)][string]$Path,
        [string]$Body = $null
    )

    $uri = "$baseUrl$Path"
    try {
        if ($Method -ne "GET" -and -not [string]::IsNullOrEmpty($Body)) {
            $data = Invoke-RestMethod -Method $Method -Uri $uri -Body $Body -ContentType "application/json"
        } else {
            $data = Invoke-RestMethod -Method $Method -Uri $uri
        }
        return [PSCustomObject]@{
            StatusCode = 200
            Body       = $data
            RawError   = $null
        }
    } catch {
        $statusCode = 0
        $rawBody = $_.Exception.Message
        $parsedBody = $null

        $respProp = $_.Exception.PSObject.Properties["Response"]
        if ($null -ne $respProp -and $null -ne $respProp.Value) {
            $errResp = $respProp.Value
            $statusCode = [int]$errResp.StatusCode
            $stream = $errResp.GetResponseStream()
            if ($null -ne $stream) {
                $reader = New-Object System.IO.StreamReader($stream)
                $rawBody = $reader.ReadToEnd()
                $reader.Close()
                if ($rawBody) {
                    try {
                        $parsedBody = $rawBody | ConvertFrom-Json
                    } catch {
                        $parsedBody = $null
                    }
                }
            }
        }

        return [PSCustomObject]@{
            StatusCode = $statusCode
            Body       = $parsedBody
            RawError   = $rawBody
        }
    }
}

Write-Host "1. Checking DNS & reputation for github.com..." -ForegroundColor Cyan
$dnsRes = Invoke-RelayRequest -Method "GET" -Path "/api/dns?domain=github.com"
if ($dnsRes.StatusCode -ne 200 -or $null -eq $dnsRes.Body) {
    throw "GET /api/dns failed (HTTP $($dnsRes.StatusCode)): $($dnsRes.RawError)"
}
$dnsRes.Body | ConvertTo-Json -Depth 4

Write-Host "`n2. Sending valid SMS (dry_run or sandbox)..." -ForegroundColor Cyan
$smsOk = Invoke-RelayRequest -Method "POST" -Path "/api/sms/send" -Body '{"to":"+254700112233","message":"Smoke test alert"}'
if ($smsOk.StatusCode -ne 200 -or $null -eq $smsOk.Body) {
    throw "POST /api/sms/send failed (HTTP $($smsOk.StatusCode)): $($smsOk.RawError)"
}
$smsOk.Body | ConvertTo-Json -Depth 4
if ((Get-PropValue -Obj $smsOk.Body -Name "status") -ne "sent") {
    throw "Expected status 'sent' for +254700112233"
}

Write-Host "`n3. Recording STOP webhook and verifying suppression..." -ForegroundColor Cyan
$stopRes = Invoke-RelayRequest -Method "POST" -Path "/webhooks/sms" -Body '{"from":"+254700112233","body":"STOP"}'
if ($stopRes.StatusCode -ne 200 -or $null -eq $stopRes.Body) {
    throw "POST /webhooks/sms failed (HTTP $($stopRes.StatusCode)): $($stopRes.RawError)"
}
$stopRes.Body | ConvertTo-Json -Depth 4

$smsBlockedStop = Invoke-RelayRequest -Method "POST" -Path "/api/sms/send" -Body '{"to":"+254700112233","message":"Should be blocked"}'
if ($smsBlockedStop.StatusCode -ne 200 -or $null -eq $smsBlockedStop.Body) {
    throw "POST /api/sms/send suppression check failed (HTTP $($smsBlockedStop.StatusCode)): $($smsBlockedStop.RawError)"
}
$smsBlockedStop.Body | ConvertTo-Json -Depth 4
if ((Get-PropValue -Obj $smsBlockedStop.Body -Name "status") -ne "blocked") {
    throw "Expected STOP suppression to block outbound SMS"
}

Write-Host "`n4. Testing primary outage toggle & failover..." -ForegroundColor Cyan
$outageOn = Invoke-RelayRequest -Method "POST" -Path "/api/sms/toggle-outage"
if ($outageOn.StatusCode -ne 200 -or $null -eq $outageOn.Body) {
    throw "POST /api/sms/toggle-outage (on) failed (HTTP $($outageOn.StatusCode)): $($outageOn.RawError)"
}
$outageOn.Body | ConvertTo-Json -Depth 4

$smsFailover = Invoke-RelayRequest -Method "POST" -Path "/api/sms/send" -Body '{"to":"+254798765432","message":"Failover check"}'
if ($smsFailover.StatusCode -ne 200 -or $null -eq $smsFailover.Body) {
    throw "POST /api/sms/send failover check failed (HTTP $($smsFailover.StatusCode)): $($smsFailover.RawError)"
}
$smsFailover.Body | ConvertTo-Json -Depth 4
if ((Get-PropValue -Obj $smsFailover.Body -Name "status") -ne "sent_failover") {
    throw "Expected primary outage to trigger sent_failover"
}

$outageOff = Invoke-RelayRequest -Method "POST" -Path "/api/sms/toggle-outage"
if ($outageOff.StatusCode -ne 200 -or $null -eq $outageOff.Body) {
    throw "POST /api/sms/toggle-outage (off) failed (HTTP $($outageOff.StatusCode)): $($outageOff.RawError)"
}
$outageOff.Body | ConvertTo-Json -Depth 4

Write-Host "`n5. Triggering >2.0% bounce quarantine on mail.example.org..." -ForegroundColor Cyan
$bounce1 = Invoke-RelayRequest -Method "POST" -Path "/webhooks/delivery" -Body '{"domain":"mail.example.org","recipient":"user1@mail.example.org","event_type":"bounced","reason":"550 5.1.1"}'
if ($bounce1.StatusCode -ne 200 -or $null -eq $bounce1.Body) {
    throw "POST /webhooks/delivery failed (HTTP $($bounce1.StatusCode)): $($bounce1.RawError)"
}
$bounce1.Body | ConvertTo-Json -Depth 4

$dnsQuarantined = Invoke-RelayRequest -Method "GET" -Path "/api/dns?domain=mail.example.org"
if ($dnsQuarantined.StatusCode -ne 200 -or $null -eq $dnsQuarantined.Body) {
    throw "GET /api/dns for mail.example.org failed (HTTP $($dnsQuarantined.StatusCode)): $($dnsQuarantined.RawError)"
}
$dnsQuarantined.Body | ConvertTo-Json -Depth 4

$isQuarantined = [bool](Get-PropValue -Obj $dnsQuarantined.Body -Name "quarantined")
if (-not $isQuarantined) {
    throw "Expected mail.example.org to be quarantined after bounce event"
}

Write-Host "`n6. Verifying outbound send is blocked for quarantined sending_domain..." -ForegroundColor Cyan
$quarantineSend = Invoke-RelayRequest -Method "POST" -Path "/api/sms/send" -Body '{"to":"+254798765432","message":"Quarantine block test","sending_domain":"mail.example.org"}'
$quarantineSend | ConvertTo-Json -Depth 4
if ($quarantineSend.StatusCode -ne 403) {
    throw "Expected HTTP 403 for quarantined sending_domain, got HTTP $($quarantineSend.StatusCode)"
}
$blockedStatus = Get-PropValue -Obj $quarantineSend.Body -Name "status"
if ($null -ne $blockedStatus -and $blockedStatus -ne "blocked") {
    throw "Expected status 'blocked', got '$blockedStatus'"
}

Write-Host "`n7. Fetching /api/status summary..." -ForegroundColor Cyan
$statusRes = Invoke-RelayRequest -Method "GET" -Path "/api/status"
if ($statusRes.StatusCode -ne 200 -or $null -eq $statusRes.Body) {
    throw "GET /api/status failed (HTTP $($statusRes.StatusCode)): $($statusRes.RawError)"
}
$routerObj = Get-PropValue -Obj $statusRes.Body -Name "router"
Write-Host ("Suppressed count : " + @(Get-PropValue -Obj $routerObj -Name "suppressed_numbers").Count)
Write-Host ("CRM sync count   : " + @(Get-PropValue -Obj $statusRes.Body -Name "crm_syncs").Count)
Write-Host ("Audit log count  : " + @(Get-PropValue -Obj $statusRes.Body -Name "audit_log").Count)

Write-Host "`nSmoke test passed successfully." -ForegroundColor Green
