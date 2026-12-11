#!/usr/bin/env bash
set -euo pipefail

mode=${1:-}
compose_file=${2:-docker-compose.yml}
archive=${3:-}
archive_hash=${4:-}
project=mint-rss
data_volume=mint-rss_mint-data
project_label=com.docker.compose.project=mint-rss
version_number='0|[1-9][0-9]{0,8}'
version_pattern="v($version_number)\.($version_number)"
release_archive="^mint-rss-($version_pattern)\.tar$"
legacy_archive='^mint-rss-(amd64|arm64)(-([0-9]{8}-[0-9]{6}|[a-f0-9]{12}))?\.tar$'

if [[ "$mode" != --start && "$mode" != --reset && "$mode" != --plan ]] || (( $# > 4 )); then
    printf '%s\n' '用法 bash deploy-nas.sh --start|--reset|--plan [Compose 文件名] [镜像包文件名] [SHA-256]' >&2
    exit 2
fi

if [[ -n "${BASH_SOURCE[0]:-}" ]]; then cd -- "$(dirname -- "${BASH_SOURCE[0]}")"; fi
if [[ "${PWD##*/}" != mint-rss || ! "$compose_file" =~ ^(docker-)?compose\.ya?ml$ ||
      ! -f "$compose_file" || -L "$compose_file" ]]; then
    printf '%s\n' '请在极空间 docker/mint-rss 目录中准备项目 Compose 文件和 Mint RSS 镜像包' >&2
    exit 1
fi

compose() { docker compose -p "$project" -f "$compose_file" "$@"; }

services=$(compose config --services)
image=$(compose config --images)
if [[ ! "$image" =~ ^mint-rss:($version_pattern)$ ]]; then
    printf '%s\n' 'Compose 中应配置一个带版本号的 Mint RSS 镜像' >&2
    exit 1
fi
version=${BASH_REMATCH[1]}
major=${BASH_REMATCH[2]}
minor=${BASH_REMATCH[3]}
container_name=mint-rss-$version
archive=${archive:-$container_name.tar}
if [[ "$archive" != "$container_name.tar" || ! -f "$archive" || -L "$archive" ]]; then
    printf '请选择与 Compose 版本一致的镜像包 %s.tar\n' "$container_name" >&2
    exit 1
fi

older_version() {
    [[ "$1" == local ]] && return 0
    [[ "$1" =~ ^$version_pattern$ ]] || return 1
    (( BASH_REMATCH[1] < major || (BASH_REMATCH[1] == major && BASH_REMATCH[2] < minor) ))
}

volumes=$(compose config --volumes)
# 检查 Compose 解析后的 /data 挂载，防止外部卷或绑定目录进入重装流程。
layout=$(compose config | awk '
    /^    volumes:$/ { mounted=1; next }
    mounted && /^(    [^ ]|  [^ ]|[^ ])/ { mounted=0 }
    mounted && /^      - type: / { count++; type=$NF }
    mounted && /^        source: / { source=$NF }
    mounted && /^        target: / { target=$NF }
    /^volumes:$/ { named=1; next }
    named && /^[^ ]/ { named=0 }
    named && /^    name: / { name=$NF }
    named && /^    (external: true|driver_opts:)/ { custom=1 }
    named && /^    driver: / && $NF != "local" { custom=1 }
    END { if (count == 1 && !custom) print type, source, target, name }
')
if [[ "$services" != "$project" || "$volumes" != mint-data ||
      "$layout" != "volume mint-data /data $data_volume" ]]; then
    printf '%s\n' '部署只支持标准 Mint RSS 单服务和 mint-data 具名卷' >&2
    exit 1
fi

manifest=$(tar -xOf "$archive" manifest.json)
manifest_pattern='^[[:space:]]*\[[[:space:]]*\{[[:space:]]*"Config"[[:space:]]*:[[:space:]]*"([0-9a-f]{64})\.json"[[:space:]]*,[[:space:]]*"Layers"[[:space:]]*:[[:space:]]*\[[^][]*\][[:space:]]*,[[:space:]]*"RepoTags"[[:space:]]*:[[:space:]]*\[[[:space:]]*"(mint-rss:v[0-9]+\.[0-9]+)"[[:space:]]*\][[:space:]]*\}[[:space:]]*\][[:space:]]*$'
if [[ ! "$manifest" =~ $manifest_pattern || "${BASH_REMATCH[2]}" != "$image" ]]; then
    printf '镜像包应仅包含与文件名一致的 %s\n' "$image" >&2
    exit 1
fi
digest=${BASH_REMATCH[1]}
image_id=sha256:$digest
config=$(tar -xOf "$archive" "$digest.json")
config_hash=$(tar -xOf "$archive" "$digest.json" | sha256sum)
if [[ "${config_hash%% *}" != "$digest" || "$config" != *'"architecture":"amd64"'* || "$config" != *'"os":"linux"'* ]]; then
    printf '%s\n' '镜像配置校验失败，极空间脚本使用 linux/amd64 镜像' >&2
    exit 1
fi
if [[ -n "$archive_hash" ]]; then
    sum=$(sha256sum -- "$archive")
    if [[ "${sum%% *}" != "$archive_hash" ]]; then
        printf '%s\n' 'NAS 镜像包 SHA-256 与本地文件不一致' >&2
        exit 1
    fi
fi

arch=$(docker info --format '{{.Architecture}}')
if [[ "$arch" != x86_64 && "$arch" != amd64 ]]; then
    printf '%s\n' '该镜像要求 amd64 极空间设备' >&2
    exit 1
fi

if [[ "$mode" != --plan ]]; then
    mkdir -- .mint-rss-deploy.lock
    trap 'rmdir -- .mint-rss-deploy.lock' EXIT
fi

old_containers=$(docker ps -aq --filter "label=$project_label")
old_volumes=$(docker volume ls -q --filter "label=$project_label")
old_networks=$(docker network ls -q --filter "label=$project_label")
old_images=$(docker image ls --no-trunc --format '{{.ID}}' --filter 'reference=mint-rss:*')

for container in $old_containers; do
    service=$(docker inspect --format '{{index .Config.Labels "com.docker.compose.service"}}' "$container")
    if [[ "$service" == "$project" ]]; then
        mount=$(docker inspect --format '{{range .Mounts}}{{if eq .Destination "/data"}}{{.Type}}:{{.Name}}{{end}}{{end}}' "$container")
        if [[ "$mount" != "volume:$data_volume" ]]; then
            printf '%s\n' '现有 /data 使用非预期存储，已停止全量重装' >&2
            exit 1
        fi
    fi
    previous=$(docker inspect --format '{{.Config.Image}} {{.Image}}' "$container")
    ref=${previous%% *}
    if [[ "$ref" == mint-rss:* ]] && older_version "${ref#mint-rss:}"; then
        old_images+=$'\n'${previous#* }
    fi
done

all_volumes=$(docker volume ls -q)
if grep -Fxq "$data_volume" <<< "$all_volumes" && ! grep -Fxq "$data_volume" <<< "$old_volumes"; then
    printf '%s\n' '同名数据卷不属于当前 Compose 项目' >&2
    exit 1
fi
for volume in $old_volumes; do
    users=$(docker ps -a --filter "volume=$volume" --format '{{.Label "com.docker.compose.project"}}:{{.ID}}')
    while IFS= read -r user; do
        if [[ -n "$user" && "$user" != "$project:"* ]]; then
            printf '数据卷 %s 被其他项目使用\n' "$volume" >&2
            exit 1
        fi
    done <<< "$users"
done
for network in $old_networks; do
    users=$(docker ps -a --filter "network=$network" --format '{{.Label "com.docker.compose.project"}}:{{.ID}}')
    while IFS= read -r user; do
        if [[ -n "$user" && "$user" != "$project:"* ]]; then
            printf '网络 %s 被其他项目使用\n' "$network" >&2
            exit 1
        fi
    done <<< "$users"
done

printf '==> 项目 %s，当前容器和数据卷\n%s\n%s\n' "$project" "$old_containers" "$old_volumes"
if [[ "$mode" == --plan ]]; then exit 0; fi

current_image=$(docker image inspect --format '{{.Id}}' "$image" 2>/dev/null || true)
if [[ "$current_image" != "$image_id" ]]; then
    if [[ -n "$current_image" ]]; then
        printf '==> 同名镜像 %s 内容不同，覆盖导入\n' "$image"
    fi
    docker image load -i "$archive"
fi
if [[ "$(docker image inspect --format '{{.Id}}' "$image")" != "$image_id" ]]; then
    printf '%s\n' '已导入的镜像与归档不一致' >&2
    exit 1
fi

if [[ "$mode" == --reset ]]; then
    printf '%s\n' '==> 清除 Mint RSS 项目及其独享数据卷'
    compose down --remove-orphans --volumes
    # 处理旧 Compose 配置留下的同项目资源，过滤条件固定为精确的项目标签。
    remaining=$(docker ps -aq --filter "label=$project_label")
    for container in $remaining; do
        docker stop "$container"
        docker rm --volumes "$container"
    done
    remaining=$(docker network ls -q --filter "label=$project_label")
    for network in $remaining; do docker network rm "$network"; done
    remaining=$(docker volume ls -q --filter "label=$project_label")
    for volume in $remaining; do docker volume rm "$volume"; done
fi

compose up -d --no-build --pull never --wait --wait-timeout 120
container=$(compose ps -q "$project")
actual=$(docker inspect --format '{{.Name}} {{.Image}} {{.State.Health.Status}} {{range .Mounts}}{{if eq .Destination "/data"}}{{.Name}}{{end}}{{end}}' "$container")
if [[ "$actual" != "/$container_name $image_id healthy $data_volume" ]]; then
    printf '%s\n' '新容器的名称、镜像、健康状态或数据卷校验失败' >&2
    exit 1
fi

for old in $(sort -u <<< "$old_images"); do
    if [[ "$old" == "$image_id" ]] || ! tags=$(docker image inspect --format '{{range .RepoTags}}{{println .}}{{end}}' "$old" 2>/dev/null); then continue; fi
    tags=$(grep -v '^<none>:<none>$' <<< "$tags" || true)
    if [[ -n "$(docker ps -aq --filter "ancestor=$old")" ]]; then continue; fi
    for tag in $tags; do
        if [[ "$tag" != mint-rss:* ]] || ! older_version "${tag#mint-rss:}"; then continue 2; fi
    done
    if [[ -n "$tags" ]]; then
        for tag in $tags; do docker image rm "$tag"; done
    else
        docker image rm "$old"
    fi
done

shopt -s nullglob
for old in mint-rss-*.tar; do
    if [[ -f "$old" && ! -L "$old" ]] &&
        { [[ "$old" =~ $legacy_archive ]] || { [[ "$old" =~ $release_archive ]] && older_version "${BASH_REMATCH[1]}"; }; }; then
        rm -- "$old"
    fi
done
printf '==> Mint RSS %s 已通过健康检查\n' "$version"
compose port "$project" 8080
