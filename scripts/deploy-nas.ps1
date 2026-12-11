#Requires -Version 5.1
[CmdletBinding()]
param(
    [string]$ZspaceCli,
    [string]$NasProjectDir,
    [string]$Archive,
    [string]$NasSsh = $env:MINT_NAS_SSH,
    [switch]$Reset,
    [switch]$Plan
)

$ErrorActionPreference = 'Stop'
$root = Split-Path -Parent $PSScriptRoot
$projectId = 'mint-rss'
$dataVolume = 'mint-rss_mint-data'
$versionPattern = 'v(?:0|[1-9][0-9]{0,8})\.(?:0|[1-9][0-9]{0,8})'
$releaseArchive = '^mint-rss-(' + $versionPattern + ')\.tar$'
$legacyArchive = '^mint-rss-(?:amd64|arm64)(?:-(?:\d{8}-\d{6}|[0-9a-f]{12}))?\.tar$'
$utf8 = [Text.UTF8Encoding]::new($false)

$explicitArchive = [bool]$Archive
if (-not $Archive) {
    $localArchive = Get-ChildItem -LiteralPath (Join-Path $root 'dist') -Filter 'mint-rss-v*.tar' -File -ErrorAction SilentlyContinue |
        Where-Object { $_.Name -cmatch $releaseArchive } |
        Sort-Object { [version]($_.BaseName.Substring('mint-rss-v'.Length)) } -Descending | Select-Object -First 1
    if ($localArchive) { $Archive = $localArchive.FullName }
}
if ($Archive) {
    if (-not (Test-Path -LiteralPath $Archive -PathType Leaf)) { throw "找不到已打包的 Mint RSS 镜像 $Archive" }
    $archiveFile = Get-Item -LiteralPath $Archive
    if ($archiveFile.Name -cnotmatch $releaseArchive) { throw '请选择文件名形如 mint-rss-v1.0.tar 的已打包镜像' }
    $versionTag = $Matches[1]
    $release = [version]($versionTag.Substring(1))
    $image = "mint-rss:$versionTag"
    $containerName = "mint-rss-$versionTag"
} elseif (-not $Plan) {
    throw 'dist 中找不到已打包的 Mint RSS 版本镜像，请先打包'
}

if (-not $ZspaceCli) {
    $ZspaceCli = Join-Path $env:LOCALAPPDATA 'JiangguanDeploy/bin/zspace.exe'
    if (-not (Test-Path -LiteralPath $ZspaceCli -PathType Leaf)) { $ZspaceCli = 'zspace.exe' }
}
$ZspaceCli = (Get-Command $ZspaceCli -CommandType Application | Select-Object -First 1).Source
$zspaceMcp = Join-Path (Split-Path -Parent $ZspaceCli) 'zspace-mcp.exe'
if (-not (Test-Path -LiteralPath $zspaceMcp -PathType Leaf)) {
    throw '请将同版本的 zspace-mcp.exe 放在 zspace.exe 旁边'
}

function Invoke-Zspace {
    $output = & $ZspaceCli @args --json
    if ($LASTEXITCODE -ne 0) { throw "极空间命令失败 $($args[0..1] -join ' ')（退出码 $LASTEXITCODE）" }
    if ($output) {
        foreach ($item in (ConvertFrom-Json -InputObject ($output -join "`n"))) { $item }
    }
}

function Get-NasDocker([ValidateSet('projects', 'ps', 'images')][string]$Query) {
    # 与江关对弈一致，从 MCP 读取极空间状态，避免依赖 Docker TCP 代理。
    $request = @{ jsonrpc = '2.0'; id = 1; method = 'tools/call'; params = @{ name = "zspace_docker_$Query"; arguments = @{} } } |
        ConvertTo-Json -Depth 4 -Compress
    $info = [Diagnostics.ProcessStartInfo]::new($zspaceMcp)
    $info.UseShellExecute = $false
    $info.CreateNoWindow = $true
    $info.RedirectStandardInput = $true
    $info.RedirectStandardOutput = $true
    $info.StandardOutputEncoding = $utf8
    for ($attempt = 1; $attempt -le 3; $attempt++) {
        $process = [Diagnostics.Process]::Start($info)
        try {
            $process.StandardInput.Write("Content-Length: $($request.Length)`r`n`r`n$request")
            $process.StandardInput.Close()
            $read = $process.StandardOutput.ReadToEndAsync()
            if (-not $process.WaitForExit(15000)) {
                $process.Kill()
                $reason = '读取极空间 Docker 状态超时'
            } else {
                $frame = $read.GetAwaiter().GetResult() -split '\r?\n\r?\n', 2
                if ($process.ExitCode -ne 0 -or $frame.Count -ne 2) { throw "无法读取极空间 Docker 状态 $Query" }
                $response = ConvertFrom-Json -InputObject $frame[1]
                if ($response.error) { throw "极空间查询失败 $Query $($response.error.message)" }
                if (-not $response.result.isError) {
                    foreach ($item in (ConvertFrom-Json -InputObject $response.result.content[0].text)) { $item }
                    return
                }
                $reason = $response.result.content[0].text
                if ($reason -notmatch '本地代理.+没有响应|context deadline exceeded|i/o timeout|connection refused|actively refused') {
                    throw "极空间查询失败 $Query $reason"
                }
            }
        } finally {
            $process.Dispose()
        }
        if ($attempt -eq 3) { throw "极空间查询连续失败 $Query $reason" }
        Write-Warning "极空间查询 $Query 暂时失败，${attempt} 秒后重试"
        Start-Sleep -Seconds $attempt
    }
}

function Set-NasCompose([string]$Content) {
    [IO.File]::WriteAllText($composePath, $Content, $utf8)
    # 等极空间文件接口读到新配置后再重建，避免使用挂载盘缓存中的旧版本。
    $checkFile = [IO.Path]::GetTempFileName()
    try {
        $deadline = [DateTime]::UtcNow.AddSeconds(40)
        do {
            try {
                Invoke-Zspace down "$remoteDir/$composeName" $checkFile | Out-Null
                if ([IO.File]::ReadAllText($checkFile) -ceq $Content) { return }
            } catch {
                if ([DateTime]::UtcNow -ge $deadline) { throw }
            }
            Start-Sleep -Seconds 2
        } while ([DateTime]::UtcNow -lt $deadline)
        throw '极空间上的 Compose 文件未同步到预期版本'
    } finally {
        Remove-Item -LiteralPath $checkFile
    }
}

function Wait-NasContainer([string]$ImageId, [string]$Name) {
    $deadline = [DateTime]::UtcNow.AddSeconds(120)
    $startRequested = $false
    do {
        $container = Get-NasDocker ps | Where-Object {
            $_.ComposeProject -ceq $projectId -and $_.Labels.'com.docker.compose.service' -ceq $projectId -and
                $_.ImageID -ceq $ImageId -and $_.Names -ccontains "/$Name"
        } | Select-Object -First 1
        if ($container.State -eq 'running' -and $container.Status -match '\(healthy\)') {
            if (-not ($container.Mounts | Where-Object { $_.Destination -ceq '/data' -and $_.Name -ceq $dataVolume })) {
                throw "容器 $Name 的数据卷与部署前不一致"
            }
            return $container
        }
        if ($container.State -in 'created', 'exited' -and -not $startRequested) {
            Invoke-Zspace docker compose start $projectId --yes | Out-Null
            $startRequested = $true
        }
        Start-Sleep -Seconds 3
    } while ([DateTime]::UtcNow -lt $deadline)
    throw "容器 $Name 未通过健康检查 $($container.Status)"
}

function Test-OlderMintVersion([string]$Candidate) {
    $Candidate -ceq 'local' -or ($Candidate -cmatch ('^' + $versionPattern + '$') -and [version]($Candidate.Substring(1)) -lt $release)
}

function Update-PackageVersion {
    # 部署成功后把下次打包版本推进到 部署版本+1，避免同版本反复覆盖。
    $versionSource = Join-Path $root 'cmd/package-image/main.go'
    $source = [IO.File]::ReadAllText($versionSource)
    $versionLine = [regex]'(?m)^(?<prefix>[ \t]*version[ \t]*=[ \t]*")v(?<number>\d+\.\d+)(?="[ \t]*\r?$)'
    $sourceVersion = $versionLine.Match($source)
    if (-not $sourceVersion.Success) { throw "无法从 $versionSource 读取打包版本" }
    if ([version]$sourceVersion.Groups['number'].Value -gt $release) { return }
    $nextTag = "v$($release.Major).$($release.Minor + 1)"
    $updatedSource = $versionLine.Replace($source, ('${prefix}' + $nextTag), 1)
    $pendingSource = "$versionSource.$PID.tmp"
    try {
        [IO.File]::WriteAllText($pendingSource, $updatedSource, $utf8)
        [IO.File]::Replace($pendingSource, $versionSource, [NullString]::Value)
    } finally {
        Remove-Item -LiteralPath $pendingSource -Force -ErrorAction SilentlyContinue
    }
    $composeTemplate = Join-Path $root 'compose.yaml'
    $composeSource = [IO.File]::ReadAllText($composeTemplate)
    $composeSource = [regex]::Replace($composeSource,
        '(?m)^(?<prefix>[ \t]*(?:image:[ \t]*mint-rss:|container_name:[ \t]*mint-rss-))v\d+\.\d+(?=[ \t]*\r?$)',
        ('${prefix}' + $nextTag))
    $pendingCompose = "$composeTemplate.$PID.tmp"
    try {
        [IO.File]::WriteAllText($pendingCompose, $composeSource, $utf8)
        [IO.File]::Replace($pendingCompose, $composeTemplate, [NullString]::Value)
    } finally {
        Remove-Item -LiteralPath $pendingCompose -Force -ErrorAction SilentlyContinue
    }
    Write-Host "==> 下次打包版本 $nextTag"
}

$mutex = [Threading.Mutex]::new($false, 'Local\MintRssDeploy')
$locked = $false
try {
    try { $locked = $mutex.WaitOne(0) } catch [Threading.AbandonedMutexException] { $locked = $true }
    if (-not $locked) { throw '另一个 Mint RSS 部署正在运行' }

    $project = Get-NasDocker projects | Where-Object id -CEQ $projectId | Select-Object -First 1
    if ($project) {
        if (-not $project.pathValid -or $project.filePath -cnotmatch '^/tmp/zfsv3/(?<disk>(?:sata|nvme)\d+)/(?<account>[A-Za-z0-9_-]+)/data/docker/mint-rss/(?<file>(?:docker-)?compose\.ya?ml)$') {
            throw '极空间项目 mint-rss 的 Compose 文件不在预期的 docker/mint-rss 目录'
        }
        $disk, $account, $composeName = $Matches.disk, $Matches.account, $Matches.file
        if (-not $NasProjectDir) { $NasProjectDir = "R:\$disk-$account\docker\mint-rss" }
    } else {
        if (-not $NasProjectDir) {
            $folders = @(Get-ChildItem -LiteralPath 'R:\' -Directory -ErrorAction SilentlyContinue | ForEach-Object {
                $candidate = Join-Path $_.FullName 'docker/mint-rss'
                if (Test-Path -LiteralPath $candidate -PathType Container) { $candidate }
            })
            if ($folders.Count -ne 1) { throw '首次部署请通过 -NasProjectDir 指定 R: 上的 docker/mint-rss 目录' }
            $NasProjectDir = $folders[0]
        }
        $composeName = 'docker-compose.yml'
    }
    $NasProjectDir = (Get-Item -LiteralPath $NasProjectDir).FullName.TrimEnd('\')
    if ($NasProjectDir -cnotmatch '^[A-Za-z]:\\(?<disk>(?:sata|nvme)\d+)-(?<account>[A-Za-z0-9_-]+)\\docker\\mint-rss$') {
        throw '挂载路径应为 R:\存储池-账号编号\docker\mint-rss'
    }
    $remoteDir = "/$($Matches.disk)/my/data/docker/mint-rss"
    $hostDir = "/tmp/zfsv3/$($Matches.disk)/$($Matches.account)/data/docker/mint-rss"
    if ($project -and "$hostDir/$composeName" -cne $project.filePath) { throw '挂载目录与极空间上的 Mint RSS 项目不一致' }
    $composePath = Join-Path $NasProjectDir $composeName
    if ($project -and -not (Test-Path -LiteralPath $composePath -PathType Leaf)) { throw '挂载目录缺少当前项目的 Compose 文件' }
    if (Test-Path -LiteralPath (Join-Path $NasProjectDir '.mint-rss-deploy.lock')) { throw 'NAS 正在执行 Mint RSS 全量重装' }
    $useNasShell = $Reset -or -not $project
    $originalCompose = $null
    if (Test-Path -LiteralPath $composePath -PathType Leaf) {
        $originalCompose = [IO.File]::ReadAllText($composePath)
        $compose = $originalCompose
    } else {
        $compose = [IO.File]::ReadAllText((Join-Path $root 'compose.yaml'))
        $compose = $compose -creplace '(?m)^    build: \.\r?\n', ''
    }
    $services = [regex]::Matches($compose, '(?m)^(?<indent> +)mint-rss:[ \t]*(?:#[^\r\n]*)?\r?\n(?:^\k<indent> [^\r\n]*(?:\r?\n|\z)|^[ \t]*(?:#[^\r\n]*)?\r?\n)*')
    if ($services.Count -ne 1) { throw 'Compose 中应有一个 mint-rss 服务' }
    $service = $services[0]
    $imageLine = [regex]::new('(?m)^(?<indent> +)(?<key>image:[ \t]*)(?<quote>["'']?)(?<image>mint-rss:(?:local|' + $versionPattern + '))\k<quote>(?=[ \t]*(?:#[^\r\n]*)?\r?$)')
    $images = $imageLine.Matches($service.Value)
    if ($images.Count -ne 1) { throw 'mint-rss 服务的镜像应为 mint-rss:local 或带版本号的 Mint RSS 镜像' }
    $previousImage = $images[0].Groups['image'].Value
    if ($archiveFile -and -not $explicitArchive -and $previousImage -cmatch ('^mint-rss:(' + $versionPattern + ')$') -and
        [version]($Matches[1].Substring(1)) -gt $release) {
        throw "当前项目镜像 $previousImage 高于本机选中的 $image，回退时请用 -Archive 指定镜像包"
    }
    $indent = [regex]::Escape($images[0].Groups['indent'].Value)
    $nameLine = [regex]::new('(?m)^(?<prefix>' + $indent + 'container_name:[ \t]*)(?<name>[^#\r\n]*?)(?=[ \t]*(?:#[^\r\n]*)?\r?$)')
    $names = $nameLine.Matches($service.Value)
    if ($names.Count -gt 1) { throw 'mint-rss 服务的 container_name 重复' }
    $previousName = "$projectId-$projectId-1"
    if ($names.Count -eq 1) { $previousName = $names[0].Groups['name'].Value.Trim().Trim('"').Trim("'") }
    if ($useNasShell -and -not $Plan) {
        if ($NasSsh -cnotmatch '^(?:[A-Za-z0-9_.-]+@)?[A-Za-z0-9][A-Za-z0-9_.-]*$') {
            throw '首次启动或全量重装请用 -NasSsh 或 MINT_NAS_SSH 指定有 Docker 权限的 NAS SSH 登录目标'
        }
        $ssh = (Get-Command ssh.exe -CommandType Application | Select-Object -First 1).Source
        & $ssh -o BatchMode=yes -o ConnectTimeout=5 $NasSsh 'docker compose version && docker info --format "{{.Architecture}}"'
        if ($LASTEXITCODE -ne 0) { throw '无法通过 NAS SSH 使用 Docker，请先验证 SSH 登录和 Docker 权限' }
    }

    $containers = @(Get-NasDocker ps)
    $owned = @($containers | Where-Object ComposeProject -CEQ $projectId)
    if ($containerName -and ($containers | Where-Object { $_.Names -ccontains "/$containerName" -and $_.ComposeProject -cne $projectId })) {
        throw "容器名称 $containerName 已被其他项目占用"
    }
    foreach ($container in $owned | Where-Object { $_.Labels.'com.docker.compose.service' -ceq $projectId }) {
        if (-not ($container.Mounts | Where-Object { $_.Destination -ceq '/data' -and $_.Name -ceq $dataVolume })) {
            throw '现有 Mint RSS 容器的 /data 使用非预期存储，部署已停止'
        }
    }
    $mode = if ($Reset) { '清除项目容器、网络、数据卷与旧镜像后重装' } else { '更新项目并清理旧容器与旧镜像' }
    Write-Host "==> $mode，当前镜像 $previousImage，项目容器 $($owned.Count) 个"
    if ($image) { Write-Host "==> 目标镜像 $image" }
    $imagesOnNas = @(Get-NasDocker images)
    if ($Plan) {
        Write-Host "==> 已读取极空间镜像列表（$($imagesOnNas.Count) 个）"
        if (-not $archiveFile) { return }
    }

    $nameReplacement = '${prefix}' + $containerName
    $imageReplacement = '${indent}${key}${quote}' + $image + '${quote}'
    if ($names.Count -eq 1) {
        $newService = $nameLine.Replace($imageLine.Replace($service.Value, $imageReplacement), $nameReplacement)
    } else {
        $lineBreak = if ($service.Value.Contains("`r`n")) { "`r`n" } else { "`n" }
        $newService = $imageLine.Replace($service.Value, ('${indent}container_name: ' + $containerName + $lineBreak + $imageReplacement))
    }
    $newCompose = $compose.Substring(0, $service.Index) + $newService + $compose.Substring($service.Index + $service.Length)
    $tar = Join-Path $env:SystemRoot 'System32/tar.exe'
    $manifestJson = & $tar -xOf $archiveFile.FullName manifest.json
    if ($LASTEXITCODE -ne 0) { throw '无法读取 Mint RSS 镜像包清单' }
    $manifest = ConvertFrom-Json -InputObject ($manifestJson -join "`n")
    $entry = @($manifest)[0]
    if (@($manifest).Count -ne 1 -or @($entry.RepoTags).Count -ne 1 -or $entry.RepoTags[0] -cne $image -or
        $entry.Config -cnotmatch '^([0-9a-f]{64})\.json$') {
        throw "镜像包应仅包含与文件名一致的 $image"
    }
    $digest = $Matches[1]
    $configJson = & $tar -xOf $archiveFile.FullName $entry.Config
    if ($LASTEXITCODE -ne 0) { throw '无法读取 Mint RSS 镜像配置' }
    $config = ConvertFrom-Json -InputObject ($configJson -join "`n")
    if ($config.os -cne 'linux' -or $config.architecture -cne 'amd64') { throw '一键部署使用 linux/amd64 镜像包' }

    $imageId = "sha256:$digest"
    $existingImage = $imagesOnNas | Where-Object { $_.RepoTags -ccontains $image } | Select-Object -First 1
    $needsImageLoad = -not $existingImage -or $existingImage.Id -cne $imageId
    $replacedImage = if ($needsImageLoad -and $existingImage) { $existingImage } else { $null }
    if ($replacedImage) { Write-Host "==> 极空间上的同名镜像 $image 内容不同，部署时覆盖导入" }
    if ($Plan) {
        Write-Host "==> 镜像包 $($archiveFile.Name) 校验通过"
        return
    }

    $archiveHash = (Get-FileHash -LiteralPath $archiveFile.FullName -Algorithm SHA256).Hash
    $archiveName = $archiveFile.Name
    $nasArchive = Join-Path $NasProjectDir $archiveName
    $remoteArchive = "$remoteDir/$archiveName"
    $existingArchive = $null
    try { $existingArchive = Invoke-Zspace info $remoteArchive 2>$null } catch { $existingArchive = $null }
    $mountedHash = if ($existingArchive -and [int64]$existingArchive.size -eq $archiveFile.Length) {
        (Get-FileHash -LiteralPath $nasArchive -Algorithm SHA256 -ErrorAction SilentlyContinue).Hash
    } else { $null }
    if ($mountedHash -cne $archiveHash) {
        $suffix = [Guid]::NewGuid().ToString('N')
        $uploadName = "$archiveName.$suffix.uploading"
        $backupName = "$archiveName.$suffix.previous"
        $upload = Join-Path ([IO.Path]::GetTempPath()) $uploadName
        $remoteUpload = "$remoteDir/$uploadName"
        $remoteBackup = "$remoteDir/$backupName"
        $hasBackup = $false
        $published = $false
        try {
            Write-Host "==> 上传极空间镜像包 $archiveName"
            Copy-Item -LiteralPath $archiveFile.FullName -Destination $upload -Force
            # Windows 版 CLI 会把传入的本地路径用作上传名称，传文件名以保留临时包名。
            Push-Location (Split-Path -Parent $upload)
            try {
                Invoke-Zspace up $uploadName $remoteDir --yes | Out-Null
            } finally {
                Pop-Location
            }
            $uploaded = Invoke-Zspace info $remoteUpload
            if (-not $uploaded -or [int64]$uploaded.size -ne $archiveFile.Length) {
                throw "极空间上的临时镜像包校验失败 $remoteUpload"
            }
            # 由极空间切换归档名称，避免 Windows 挂载盘的目录缓存参与覆盖。
            if ($existingArchive) {
                Write-Host "==> 覆盖挂载盘上的同名镜像包 $nasArchive"
                Invoke-Zspace rename $remoteArchive $backupName --yes | Out-Null
                $hasBackup = $true
            }
            Invoke-Zspace rename $remoteUpload $archiveName --yes | Out-Null
            $published = $true
        } catch {
            $archiveError = $_
            if ($hasBackup) {
                try {
                    Invoke-Zspace rename $remoteBackup $archiveName --yes | Out-Null
                } catch {
                    Write-Warning "恢复原镜像包失败，备份路径 $remoteBackup $($_.Exception.Message)"
                }
            }
            throw $archiveError
        } finally {
            Remove-Item -LiteralPath $upload -Force -ErrorAction SilentlyContinue
            if (-not $published) {
                try { Invoke-Zspace rm $remoteUpload --yes 2>$null | Out-Null } catch { Write-Verbose $_.Exception.Message }
            }
        }
        if ($hasBackup) { Invoke-Zspace rm $remoteBackup --yes | Out-Null }
    }
    $verified = $false
    $deadline = [DateTime]::UtcNow.AddSeconds(90)
    do {
        try { $remoteFile = Invoke-Zspace info $remoteArchive 2>$null } catch { $remoteFile = $null }
        if ($remoteFile -and [int64]$remoteFile.size -eq [int64]$archiveFile.Length) { $verified = $true; break }
        Start-Sleep -Seconds 2
    } while ([DateTime]::UtcNow -lt $deadline)
    if (-not $verified) {
        # 极空间文件信息可能晚于挂载盘刷新，下载后按内容哈希复核，避免误报缺包。
        $checkFile = [IO.Path]::GetTempFileName()
        try {
            Invoke-Zspace down $remoteArchive $checkFile | Out-Null
            $verified = (Get-FileHash -LiteralPath $checkFile -Algorithm SHA256).Hash -ceq $archiveHash
        } catch {
            $verified = $false
        } finally {
            Remove-Item -LiteralPath $checkFile -ErrorAction SilentlyContinue
        }
    }
    if (-not $verified) { throw "极空间镜像包校验失败 $nasArchive（远端信息未及时同步，且哈希复核未通过）" }

    if (-not $useNasShell -and $needsImageLoad) {
        Invoke-Zspace docker load "$hostDir/$archiveName" --yes | Out-Null
        $loaded = Get-NasDocker images | Where-Object { $_.RepoTags -ccontains $image } | Select-Object -First 1
        if ($loaded.Id -cne $imageId) { throw 'NAS 上导入的镜像 ID 与本地镜像包不一致' }
    }
    $composeChanged = $newCompose -cne $originalCompose
    $rebuildRequested = $false
    try {
        if ($composeChanged) { Set-NasCompose $newCompose }
        if ($useNasShell) {
            $operation = if ($Reset) { '--reset' } else { '--start' }
            # 通过 SSH 传输 LF 脚本，挂载目录只存 Compose 和镜像包。
            $script = [IO.File]::ReadAllText((Join-Path $PSScriptRoot 'deploy-nas.sh')) -replace "`r`n", "`n"
            $command = "cd '$hostDir' && bash -s -- $operation '$composeName' '$archiveName' '$($archiveHash.ToLowerInvariant())'"
            $info = [Diagnostics.ProcessStartInfo]::new($ssh)
            $info.Arguments = "-T -o BatchMode=yes -o ConnectTimeout=5 $NasSsh `"$command`""
            $info.UseShellExecute = $false
            $info.RedirectStandardInput = $true
            $process = [Diagnostics.Process]::Start($info)
            try {
                $bytes = $utf8.GetBytes($script)
                $process.StandardInput.BaseStream.Write($bytes, 0, $bytes.Length)
                $process.StandardInput.Close()
                $process.WaitForExit()
                if ($process.ExitCode -ne 0) { throw "NAS 部署失败（退出码 $($process.ExitCode)）" }
            } finally { $process.Dispose() }
            Update-PackageVersion
            return
        }
        if ($composeChanged -or -not ($owned | Where-Object {
            $_.ImageID -ceq $imageId -and $_.Names -ccontains "/$containerName" -and $_.State -eq 'running' -and $_.Status -match '\(healthy\)'
        })) {
            $rebuildRequested = $true
            Invoke-Zspace docker compose rebuild $projectId --yes | Out-Null
        }
        $running = Wait-NasContainer $imageId $containerName
    } catch {
        $deploymentError = $_
        if ($null -ne $originalCompose -and ($composeChanged -or $replacedImage)) {
            try {
                if ($composeChanged) { Set-NasCompose $originalCompose }
                if ($rebuildRequested) {
                    $previous = $imagesOnNas | Where-Object { $_.RepoTags -ccontains $previousImage } | Select-Object -First 1
                    if (-not $previous) { throw "找不到原镜像 $previousImage" }
                    if ($replacedImage -and $previousImage -ceq $image) {
                        Invoke-Zspace docker tag $previous.Id $previousImage --yes | Out-Null
                    }
                    if (-not (Get-NasDocker ps | Where-Object {
                        $_.ComposeProject -ceq $projectId -and $_.Names -ccontains "/$previousName" -and $_.ImageID -ceq $previous.Id -and
                            $_.State -eq 'running' -and $_.Status -match '\(healthy\)'
                    })) { Invoke-Zspace docker compose rebuild $projectId --yes | Out-Null }
                    Wait-NasContainer $previous.Id $previousName | Out-Null
                }
                Write-Warning "已恢复原有部署 $previousImage"
            } catch {
                Write-Warning "恢复原部署失败 $($_.Exception.Message)"
            }
        }
        throw $deploymentError
    }

    $containers = @(Get-NasDocker ps)
    foreach ($old in $containers | Where-Object {
        $_.Id -cne $running.Id -and $_.ComposeProject -ceq $projectId -and $_.Labels.'com.docker.compose.service' -ceq $projectId -and
            $_.State -in 'created', 'exited', 'dead'
    }) { Invoke-Zspace docker op remove $old.Id --yes | Out-Null }
    $inUse = @(Get-NasDocker ps | ForEach-Object ImageID)
    $oldImageIds = @($owned | Where-Object {
        $_.Image -clike 'mint-rss:*' -and (Test-OlderMintVersion ($_.Image.Substring('mint-rss:'.Length)))
    } | ForEach-Object ImageID)
    foreach ($old in Get-NasDocker images | Where-Object { $_.Id -cne $imageId -and $_.Id -notin $inUse }) {
        $tags = @($old.RepoTags | Where-Object { $_ -and $_ -cne '<none>:<none>' })
        $olderTags = @($tags | Where-Object { $_ -clike 'mint-rss:*' -and (Test-OlderMintVersion ($_.Substring('mint-rss:'.Length))) })
        if ($tags.Count -gt 0 -and $olderTags.Count -eq $tags.Count) {
            foreach ($tag in $olderTags) { Invoke-Zspace docker rmi $tag --yes | Out-Null }
        } elseif ($tags.Count -eq 0 -and ($old.Id -cin $oldImageIds -or ($replacedImage -and $old.Id -ceq $replacedImage.Id))) {
            Invoke-Zspace docker rmi $old.Id --yes | Out-Null
        }
    }
    $oldFiles = @(Invoke-Zspace ls $remoteDir | Where-Object {
        $_.is_dir -eq 0 -and ($_.name -cmatch $legacyArchive -or
            ($_.name -cmatch $releaseArchive -and (Test-OlderMintVersion $Matches[1])))
    } | ForEach-Object { "$remoteDir/$($_.name)" })
    if ($oldFiles.Count) { Invoke-Zspace rm @oldFiles --yes | Out-Null }
    $ports = @($running.Ports | Where-Object { $_.PrivatePort -eq 8080 -and $_.PublicPort } | ForEach-Object PublicPort | Sort-Object -Unique)
    Write-Host "==> Mint RSS $versionTag 已启动，宿主机端口 $($ports -join ', ')，$($running.Status)"
    Update-PackageVersion
} finally {
    if ($locked) { $mutex.ReleaseMutex() }
    $mutex.Dispose()
}
