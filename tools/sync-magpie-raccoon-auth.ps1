#requires -Version 5.1
<#
.SYNOPSIS
    把 xhx2api/auths 里的小浣熊凭证同步到 Magpie 的 plugin-auth.json。

.DESCRIPTION
    按 JWT 的 sub（Magpie 的 uid）匹配已有账号；找不到时再用手机号前 3 后 4 位匹配。
    已有账号保留原 key 和扩展字段；新账号使用 raccoon#xhx<xhx2api uid> 作为 key。
    只有 refresh_token 非空且与 access_token 不同时，才把它写入 Magpie 的 refresh；
    同串占位串会被清空，避免插件把“原样退回”显示成续期成功。

    写入前会取得 Magpie 的 plugin-auth.json.lock，保留时间戳备份和 .bak 备份，
    再通过临时文件覆盖，整个过程不会把 token 输出到控制台。

.PARAMETER AuthDir
    xhx2api 的 auths 目录。默认是脚本上一级目录下的 auths。

.PARAMETER MagpieAuth
    Magpie 的 plugin-auth.json。默认是 %USERPROFILE%\.config\magpie\plugin-auth.json。

.PARAMETER DryRun
    只显示将发生的更新，不写入文件。

.PARAMETER Prune
    删除 Magpie 中不存在于当前 xhx2api auths 的 Raccoon 账号。默认不删除。
#>
[CmdletBinding()]
param(
    [string]$AuthDir = '',
    [string]$MagpieAuth = '',
    [switch]$DryRun,
    [switch]$Prune,
    [int]$LockTimeoutSeconds = 20
)

Set-StrictMode -Version 2.0
$ErrorActionPreference = 'Stop'

if ([string]::IsNullOrWhiteSpace($AuthDir)) {
    $AuthDir = Join-Path (Split-Path -Parent $PSScriptRoot) 'auths'
}
if ([string]::IsNullOrWhiteSpace($MagpieAuth)) {
    $MagpieAuth = Join-Path $env:USERPROFILE '.config\magpie\plugin-auth.json'
}

function Read-SharedText {
    param(
        [Parameter(Mandatory = $true)][string]$Path,
        [int]$Retries = 8
    )
    $lastError = $null
    for ($i = 0; $i -lt $Retries; $i++) {
        try {
            $share = [System.IO.FileShare]::ReadWrite -bor [System.IO.FileShare]::Delete
            $fs = New-Object System.IO.FileStream($Path, [System.IO.FileMode]::Open, [System.IO.FileAccess]::Read, $share)
            try {
                $enc = New-Object System.Text.UTF8Encoding($false)
                $sr = New-Object System.IO.StreamReader($fs, $enc, $true)
                try { $text = $sr.ReadToEnd() } finally { if ($null -ne $sr) { $sr.Dispose() } }
            } finally {
                if ($null -ne $fs) { $fs.Dispose() }
            }
            return $text
        } catch {
            $lastError = $_
            Start-Sleep -Milliseconds 80
        }
    }
    throw "读取失败: $Path ($($lastError.Exception.Message))"
}

function Get-Prop {
    param($Object, [string]$Name, $Default = $null)
    if ($null -eq $Object) { return $Default }
    $p = $Object.PSObject.Properties[$Name]
    if ($null -eq $p) { return $Default }
    if ($null -eq $p.Value) { return $Default }
    return $p.Value
}

function Set-Prop {
    param($Object, [string]$Name, $Value)
    $p = $Object.PSObject.Properties[$Name]
    if ($null -eq $p) {
        Add-Member -InputObject $Object -MemberType NoteProperty -Name $Name -Value $Value
    } else {
        $p.Value = $Value
    }
}

function ConvertFrom-Base64Url {
    param([string]$Text)
    if ([string]::IsNullOrWhiteSpace($Text)) { return '' }
    $s = $Text.Replace('-', '+').Replace('_', '/')
    switch ($s.Length % 4) {
        2 { $s += '==' }
        3 { $s += '=' }
    }
    return [System.Text.Encoding]::UTF8.GetString([System.Convert]::FromBase64String($s))
}

function Get-JwtPayload {
    param([string]$Token)
    if ([string]::IsNullOrWhiteSpace($Token)) { return $null }
    $parts = $Token.Trim().Split('.')
    if ($parts.Length -lt 2) { return $null }
    try {
        $json = ConvertFrom-Base64Url $parts[1]
        return ($json | ConvertFrom-Json)
    } catch {
        return $null
    }
}

function Get-JwtSubject {
    param($Claims)
    if ($null -eq $Claims) { return '' }
    foreach ($name in @('sub', 'user_id', 'userId', 'uid', 'userID')) {
        $v = Get-Prop $Claims $name ''
        if (-not [string]::IsNullOrWhiteSpace([string]$v)) { return [string]$v }
    }
    return ''
}

function Get-ExpiryMs {
    param($RawExpiresAt, $Claims)
    $n = [int64]0
    if ($null -ne $RawExpiresAt) {
        try { $n = [int64]$RawExpiresAt } catch { $n = 0 }
    }
    if ($n -gt 0) {
        if ($n -lt 100000000000) { $n = $n * 1000 }
        return $n
    }
    if ($null -ne $Claims) {
        $exp = Get-Prop $Claims 'exp' $null
        if ($null -ne $exp) {
            try { $n = [int64]$exp } catch { $n = 0 }
            if ($n -gt 0) {
                if ($n -lt 100000000000) { $n = $n * 1000 }
                return $n
            }
        }
    }
    return [int64]0
}

function Format-MaskedPhone {
    param([string]$Phone)
    if ([string]::IsNullOrWhiteSpace($Phone)) { return '' }
    $s = $Phone.Trim()
    if ($s -match '^\d{3}\*+\d{4}$') { return $s }
    $d = ($s -replace '\D', '')
    if ($d.Length -eq 13 -and $d.StartsWith('86')) { $d = $d.Substring(2) }
    if ($d.Length -ge 11) { return $d.Substring(0, 3) + '****' + $d.Substring($d.Length - 4, 4) }
    return $s
}

function Get-PhoneSignature {
    param([string]$Phone)
    if ([string]::IsNullOrWhiteSpace($Phone)) { return '' }
    $s = $Phone.Trim()
    if ($s -match '^\d{3}\*+\d{4}$') { return $s }
    $d = ($s -replace '\D', '')
    if ($d.Length -eq 13 -and $d.StartsWith('86')) { $d = $d.Substring(2) }
    if ($d.Length -ge 11) { return $d.Substring(0, 3) + '****' + $d.Substring($d.Length - 4, 4) }
    return ''
}

function Normalize-Token {
    param($Value)
    if ($null -eq $Value) { return '' }
    $s = [string]$Value
    $s = $s.Trim()
    if ($s -match '^(?i)bearer\s+') { $s = ($s -replace '^(?i)bearer\s+', '').Trim() }
    return $s
}

function Format-LocalTime {
    param([int64]$Ms)
    if ($Ms -le 0) { return '-' }
    return [DateTimeOffset]::FromUnixTimeMilliseconds($Ms).ToLocalTime().ToString('yyyy-MM-dd HH:mm:ss')
}

function Sanitize-KeyPart {
    param([string]$Text)
    if ([string]::IsNullOrWhiteSpace($Text)) { return '' }
    return ($Text -replace '[^A-Za-z0-9._-]', '_')
}

function Get-ShortHash {
    param([string]$Text)
    $sha = [System.Security.Cryptography.SHA256]::Create()
    try {
        $bytes = [System.Text.Encoding]::UTF8.GetBytes($Text)
        $hash = $sha.ComputeHash($bytes)
        return ([BitConverter]::ToString($hash).Replace('-', '').Substring(0, 10).ToLowerInvariant())
    } finally {
        $sha.Dispose()
    }
}

function Enter-AuthLock {
    param([string]$AuthFile, [int]$TimeoutSeconds)
    $lock = $AuthFile + '.lock'
    $token = [guid]::NewGuid().ToString('N')
    $deadline = (Get-Date).AddSeconds($TimeoutSeconds)
    $dir = Split-Path -Parent $AuthFile
    if (-not (Test-Path -LiteralPath $dir -PathType Container)) {
        throw "Magpie 配置目录不存在: $dir"
    }
    while ($true) {
        try {
            $fs = New-Object System.IO.FileStream($lock, [System.IO.FileMode]::CreateNew, [System.IO.FileAccess]::Write, [System.IO.FileShare]::None)
            try {
                $bytes = [System.Text.Encoding]::UTF8.GetBytes("sync pid=$PID token=$token time=$((Get-Date).ToString('o'))`n")
                $fs.Write($bytes, 0, $bytes.Length)
                $fs.Flush($true)
            } finally {
                $fs.Dispose()
            }
            return [pscustomobject]@{ Path = $lock; Token = $token }
        } catch {
            $ex = $_.Exception
            if (-not (($ex -is [System.IO.IOException]) -or ($ex -is [System.UnauthorizedAccessException]))) { throw }
            $fi = Get-Item -LiteralPath $lock -ErrorAction SilentlyContinue
            if ($null -ne $fi -and ((Get-Date) - $fi.LastWriteTime).TotalSeconds -gt 10) {
                Remove-Item -LiteralPath $lock -Force -ErrorAction SilentlyContinue
                continue
            }
            if ((Get-Date) -ge $deadline) {
                throw "等待 Magpie 凭证锁超时（${TimeoutSeconds} 秒）: $lock"
            }
            Start-Sleep -Milliseconds 100
        }
    }
}

function Exit-AuthLock {
    param($LockInfo)
    if ($null -eq $LockInfo) { return }
    try {
        $text = Read-SharedText -Path $LockInfo.Path -Retries 2
        if ($text -like "*token=$($LockInfo.Token)*") {
            Remove-Item -LiteralPath $LockInfo.Path -Force -ErrorAction SilentlyContinue
        }
    } catch {
        # 锁已不在，或已被其他进程当作陈旧锁回收；不要误删别人的锁。
    }
}

function Write-AuthAtomic {
    param([string]$Path, $Root)
    $json = ($Root | ConvertTo-Json -Depth 20) + "`n"
    $tmp = $Path + '.tmp-sync-' + $PID + '-' + [guid]::NewGuid().ToString('N')
    $enc = New-Object System.Text.UTF8Encoding($false)
    $bytes = $enc.GetBytes($json)
    $fs = New-Object System.IO.FileStream($tmp, [System.IO.FileMode]::CreateNew, [System.IO.FileAccess]::Write, [System.IO.FileShare]::None)
    try {
        $fs.Write($bytes, 0, $bytes.Length)
        $fs.Flush($true)
    } finally {
        $fs.Dispose()
    }

    $moved = $false
    $moveError = $null
    for ($i = 0; $i -lt 40; $i++) {
        try {
            Move-Item -LiteralPath $tmp -Destination $Path -Force -ErrorAction Stop
            $moved = $true
            break
        } catch {
            $moveError = $_
            Start-Sleep -Milliseconds 50
        }
    }
    if (-not $moved) {
        Remove-Item -LiteralPath $tmp -Force -ErrorAction SilentlyContinue
        throw "写入 Magpie 凭证失败: $($moveError.Exception.Message)"
    }
}

try {
    if (-not (Test-Path -LiteralPath $AuthDir -PathType Container)) { throw "xhx2api auths 目录不存在: $AuthDir" }
    if (-not (Test-Path -LiteralPath $MagpieAuth -PathType Leaf)) { throw "Magpie plugin-auth.json 不存在: $MagpieAuth" }
    $AuthDir = (Resolve-Path -LiteralPath $AuthDir).Path
    $MagpieAuth = (Resolve-Path -LiteralPath $MagpieAuth).Path

    $files = @(Get-ChildItem -LiteralPath $AuthDir -Filter '*.json' -File | Where-Object { $_.Name -notmatch '\.tmp\.' } | Sort-Object Name)
    if ($files.Count -eq 0) { throw "xhx2api auths 目录里没有 JSON: $AuthDir" }

    $sources = New-Object System.Collections.ArrayList
    $skipped = New-Object System.Collections.ArrayList
    foreach ($file in $files) {
        try {
            $raw = Read-SharedText -Path $file.FullName
            $j = $raw | ConvertFrom-Json
            if ($null -eq $j) { throw '空 JSON 或解析结果为空' }
            $access = Normalize-Token (Get-Prop $j 'access_token' '')
            if ([string]::IsNullOrWhiteSpace($access)) { throw '缺少 access_token' }
            $claims = Get-JwtPayload $access
            $sub = Get-JwtSubject $claims
            $sourceUid = [string](Get-Prop $j 'uid' '')
            $phoneRaw = [string](Get-Prop $j 'phone' '')
            $phoneMask = Format-MaskedPhone $phoneRaw
            $phoneSig = Get-PhoneSignature $phoneRaw
            $refreshRaw = Normalize-Token (Get-Prop $j 'refresh_token' '')
            if ($refreshRaw -ceq $access) { $refreshRaw = '' }
            $expires = Get-ExpiryMs (Get-Prop $j 'expires_at' $null) $claims
            if ($expires -le 0) { throw '没有 expires_at，JWT 里也没有可用 exp' }
            if ([string]::IsNullOrWhiteSpace($sub) -and [string]::IsNullOrWhiteSpace($phoneSig)) { throw '找不到账号身份（JWT sub 和手机号都为空）' }
            $identity = if (-not [string]::IsNullOrWhiteSpace($sub)) { 'sub:' + $sub } else { 'phone:' + $phoneSig }
            [void]$sources.Add([pscustomobject]@{
                File = $file.Name
                Access = $access
                Refresh = $refreshRaw
                Expires = [int64]$expires
                Sub = $sub
                SourceUid = $sourceUid
                PhoneMask = $phoneMask
                PhoneSig = $phoneSig
                Identity = $identity
                MtimeUtc = $file.LastWriteTimeUtc
            })
        } catch {
            [void]$skipped.Add([pscustomobject]@{ File = $file.Name; Reason = $_.Exception.Message })
        }
    }

    if ($sources.Count -eq 0) {
        throw "没有可用的 xhx2api 凭证（跳过 $($skipped.Count) 个文件）"
    }

    # 同一账号有多个文件时，保留最后修改的那个。
    $unique = @{}
    $duplicateNotes = New-Object System.Collections.ArrayList
    foreach ($src in ($sources | Sort-Object MtimeUtc)) {
        if ($unique.ContainsKey($src.Identity)) {
            [void]$duplicateNotes.Add("$($unique[$src.Identity].File) 被较新的 $($src.File) 覆盖")
            $unique[$src.Identity] = $src
        } else {
            $unique[$src.Identity] = $src
        }
    }

    $lockInfo = $null
    if (-not $DryRun) { $lockInfo = Enter-AuthLock -AuthFile $MagpieAuth -TimeoutSeconds $LockTimeoutSeconds }

    try {
        $authRaw = Read-SharedText -Path $MagpieAuth
        $root = $authRaw | ConvertFrom-Json
        if ($null -eq $root -or $root -isnot [System.Management.Automation.PSCustomObject]) {
            throw 'Magpie plugin-auth.json 顶层不是 JSON 对象'
        }

        $existing = @{}
        $existingByPhone = @{}
        foreach ($prop in @($root.PSObject.Properties)) {
            if ($prop.Name -notmatch '^raccoon(?:#|$)') { continue }
            $rec = $prop.Value
            if ($null -eq $rec) { continue }
            $uid = [string](Get-Prop $rec 'uid' '')
            $recClaims = Get-JwtPayload ([string](Get-Prop $rec 'access' ''))
            $recSub = Get-JwtSubject $recClaims
            foreach ($id in @($uid, $recSub)) {
                if (-not [string]::IsNullOrWhiteSpace($id) -and -not $existing.ContainsKey($id)) {
                    $existing[$id] = [pscustomobject]@{ Key = $prop.Name; Record = $rec }
                }
            }
            $recPhone = [string](Get-Prop $rec 'phone' '')
            if ([string]::IsNullOrWhiteSpace($recPhone)) { $recPhone = [string](Get-Prop $rec 'cardName' '') }
            $sig = Get-PhoneSignature $recPhone
            if (-not [string]::IsNullOrWhiteSpace($sig) -and -not $existingByPhone.ContainsKey($sig)) {
                $existingByPhone[$sig] = [pscustomobject]@{ Key = $prop.Name; Record = $rec }
            }
        }

        $updates = New-Object System.Collections.ArrayList
        $adds = New-Object System.Collections.ArrayList
        $unchanged = New-Object System.Collections.ArrayList
        $pruned = New-Object System.Collections.ArrayList
        $matchedKeys = @{}

        foreach ($src in ($unique.Values | Sort-Object File)) {
            $hit = $null
            if (-not [string]::IsNullOrWhiteSpace($src.Sub) -and $existing.ContainsKey($src.Sub)) {
                $hit = $existing[$src.Sub]
            } elseif (-not [string]::IsNullOrWhiteSpace($src.PhoneSig) -and $existingByPhone.ContainsKey($src.PhoneSig)) {
                $hit = $existingByPhone[$src.PhoneSig]
            }

            if ($null -ne $hit) {
                $key = $hit.Key
                $rec = $hit.Record
                $oldAccess = [string](Get-Prop $rec 'access' '')
                $oldRefresh = [string](Get-Prop $rec 'refresh' '')
                $oldExpires = [int64]0
                try { $oldExpires = [int64](Get-Prop $rec 'expires' 0) } catch { $oldExpires = 0 }
                $oldUid = [string](Get-Prop $rec 'uid' '')
                $oldPhone = [string](Get-Prop $rec 'phone' '')
                $oldCard = [string](Get-Prop $rec 'cardName' '')
                $oldType = [string](Get-Prop $rec 'type' '')

                $uidToUse = if (-not [string]::IsNullOrWhiteSpace($src.Sub)) { $src.Sub } else { $oldUid }
                $phoneToUse = if (-not [string]::IsNullOrWhiteSpace($src.PhoneMask)) { $src.PhoneMask } else { $oldPhone }
                if ([string]::IsNullOrWhiteSpace($phoneToUse)) { $phoneToUse = $oldCard }
                $cardToUse = if (-not [string]::IsNullOrWhiteSpace($phoneToUse)) { $phoneToUse } else { $oldCard }
                $accountId = [string](Get-Prop $rec 'accountId' '')
                if ([string]::IsNullOrWhiteSpace($accountId)) {
                    $accountId = if (-not [string]::IsNullOrWhiteSpace($uidToUse)) { 'Raccoon-' + $uidToUse } else { 'raccoon' }
                }

                $changed = ($oldAccess -cne $src.Access) -or
                           ($oldRefresh -cne $src.Refresh) -or
                           ($oldExpires -ne $src.Expires) -or
                           ($oldUid -cne $uidToUse) -or
                           ($oldPhone -cne $phoneToUse) -or
                           ($oldCard -cne $cardToUse) -or
                           ($oldType -cne 'oauth')

                if ($changed) {
                    Set-Prop $rec 'type' 'oauth'
                    Set-Prop $rec 'access' $src.Access
                    Set-Prop $rec 'refresh' $src.Refresh
                    Set-Prop $rec 'expires' ([int64]$src.Expires)
                    Set-Prop $rec 'uid' $uidToUse
                    Set-Prop $rec 'accountId' $accountId
                    if (-not [string]::IsNullOrWhiteSpace($phoneToUse)) { Set-Prop $rec 'phone' $phoneToUse }
                    if (-not [string]::IsNullOrWhiteSpace($cardToUse)) { Set-Prop $rec 'cardName' $cardToUse }
                    if ($null -eq $rec.PSObject.Properties['onboardingSettled']) { Set-Prop $rec 'onboardingSettled' $true }
                    [void]$updates.Add([pscustomobject]@{
                        Key = $key; Phone = $phoneToUse; File = $src.File
                        OldExpires = $oldExpires; NewExpires = [int64]$src.Expires
                        RefreshIndependent = (-not [string]::IsNullOrWhiteSpace($src.Refresh))
                        AccessChanged = ($oldAccess -cne $src.Access)
                    })
                } else {
                    [void]$unchanged.Add([pscustomobject]@{ Key = $key; Phone = $phoneToUse; Expires = [int64]$src.Expires; RefreshIndependent = (-not [string]::IsNullOrWhiteSpace($src.Refresh)) })
                }
                $matchedKeys[$key] = $true
            } else {
                $part = Sanitize-KeyPart $src.SourceUid
                if ([string]::IsNullOrWhiteSpace($part)) {
                    $part = Get-ShortHash $src.Identity
                }
                $baseKey = 'raccoon#xhx' + $part
                $newKey = $baseKey
                $n = 2
                while ($null -ne $root.PSObject.Properties[$newKey]) {
                    $newKey = $baseKey + '-' + $n
                    $n++
                }
                $uidToUse = if (-not [string]::IsNullOrWhiteSpace($src.Sub)) { $src.Sub } else { $src.SourceUid }
                $accountId = if (-not [string]::IsNullOrWhiteSpace($uidToUse)) { 'Raccoon-' + $uidToUse } else { 'raccoon' }
                $rec = [pscustomobject][ordered]@{
                    type = 'oauth'
                    access = $src.Access
                    refresh = $src.Refresh
                    expires = [int64]$src.Expires
                    accountId = $accountId
                    phone = $src.PhoneMask
                    cardName = $src.PhoneMask
                    uid = $uidToUse
                    onboardingSettled = $true
                }
                Add-Member -InputObject $root -MemberType NoteProperty -Name $newKey -Value $rec
                [void]$adds.Add([pscustomobject]@{
                    Key = $newKey; Phone = $src.PhoneMask; File = $src.File
                    NewExpires = [int64]$src.Expires
                    RefreshIndependent = (-not [string]::IsNullOrWhiteSpace($src.Refresh))
                })
                $matchedKeys[$newKey] = $true
            }
        }

        if ($Prune) {
            foreach ($prop in @($root.PSObject.Properties | Where-Object { $_.Name -match '^raccoon(?:#|$)' })) {
                if (-not $matchedKeys.ContainsKey($prop.Name)) {
                    [void]$pruned.Add([pscustomobject]@{ Key = $prop.Name; Phone = [string](Get-Prop $prop.Value 'phone' '') })
                    $root.PSObject.Properties.Remove($prop.Name)
                }
            }
        }

        $changeCount = $updates.Count + $adds.Count + $pruned.Count
        $backupPath = ''
        if (-not $DryRun -and $changeCount -gt 0) {
            $stamp = Get-Date -Format 'yyyyMMdd-HHmmss'
            $backupPath = "$MagpieAuth.bak-sync-$stamp"
            $suffix = 2
            while (Test-Path -LiteralPath $backupPath) {
                $backupPath = "$MagpieAuth.bak-sync-$stamp-$suffix"
                $suffix++
            }
            Copy-Item -LiteralPath $MagpieAuth -Destination $backupPath -Force -ErrorAction Stop
            $normalBak = "$MagpieAuth.bak"
            try { Copy-Item -LiteralPath $MagpieAuth -Destination $normalBak -Force -ErrorAction Stop } catch { }
            Write-AuthAtomic -Path $MagpieAuth -Root $root
            $verify = (Read-SharedText -Path $MagpieAuth) | ConvertFrom-Json
            if ($null -eq $verify) { throw '写入后校验失败：plugin-auth.json 解析为空' }
        }

        Write-Host ''
        Write-Host 'xhx2api → Magpie Raccoon 凭证同步'
        Write-Host ('xhx2api auths: {0}' -f $AuthDir)
        Write-Host ('Magpie auth:  {0}' -f $MagpieAuth)
        if ($DryRun) { Write-Host '模式:         预览（不会写入）' } else { Write-Host '模式:         写入' }
        Write-Host ''

        foreach ($u in ($updates | Sort-Object Phone)) {
            $oldText = Format-LocalTime $u.OldExpires
            $newText = Format-LocalTime $u.NewExpires
            $refreshText = if ($u.RefreshIndependent) { '有独立 refresh' } else { '无（到期需重登）' }
            Write-Host ('[更新] {0}  {1}  到期 {2} -> {3}  {4}' -f $u.Phone, $u.Key, $oldText, $newText, $refreshText)
        }
        foreach ($a in ($adds | Sort-Object Phone)) {
            $refreshText = if ($a.RefreshIndependent) { '有独立 refresh' } else { '无（到期需重登）' }
            Write-Host ('[新增] {0}  {1}  到期 {2}  {3}' -f $a.Phone, $a.Key, (Format-LocalTime $a.NewExpires), $refreshText)
        }
        foreach ($x in ($unchanged | Sort-Object Phone)) {
            Write-Host ('[不变] {0}  {1}  到期 {2}' -f $x.Phone, $x.Key, (Format-LocalTime $x.Expires))
        }
        foreach ($p in $pruned) {
            Write-Host ('[删除] {0}  {1}' -f $p.Phone, $p.Key)
        }
        foreach ($d in $duplicateNotes) {
            Write-Host ('[提示] {0}' -f $d)
        }
        foreach ($s in $skipped) {
            Write-Host ('[跳过] {0}: {1}' -f $s.File, $s.Reason) -ForegroundColor Yellow
        }

        Write-Host ''
        if ($DryRun) {
            Write-Host ('汇总: 更新 {0}，新增 {1}，不变 {2}，删除 {3}，跳过 {4}（预览，未写入）' -f $updates.Count, $adds.Count, $unchanged.Count, $pruned.Count, $skipped.Count)
        } else {
            if ($changeCount -gt 0) {
                Write-Host ('汇总: 更新 {0}，新增 {1}，不变 {2}，删除 {3}，跳过 {4}' -f $updates.Count, $adds.Count, $unchanged.Count, $pruned.Count, $skipped.Count)
                Write-Host ('备份: {0}' -f $backupPath)
                Write-Host '已写入。Magpie 会在下一次读取 plugin-auth.json 时自动识别变更，无需重启。'
            } else {
                Write-Host ('汇总: 没有变化（更新 0，新增 0，不变 {0}，跳过 {1}）' -f $unchanged.Count, $skipped.Count)
                Write-Host 'plugin-auth.json 未改动。'
            }
        }

        if ($skipped.Count -gt 0) { exit 2 }
        exit 0
    } finally {
        if ($null -ne $lockInfo) { Exit-AuthLock $lockInfo }
    }
} catch {
    Write-Host ''
    Write-Host ('[错误] {0}' -f $_.Exception.Message) -ForegroundColor Red
    exit 1
}
