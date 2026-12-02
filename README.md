# Mint RSS

Mint RSS 是用 Go 和 SQLite 编写的中文 RSS 阅读器。Go 服务提供页面、定时刷新和订阅管理，前端资源随服务一起打包。

## 在极空间运行

确认你的极空间型号支持 Docker，再按处理器架构选择镜像。Intel 和 AMD 设备通常使用 `amd64`，64 位 ARM 设备使用 `arm64`。如果可以使用 SSH，可用 `uname -m` 确认。 [极空间 Docker 功能说明](https://www.zspace.cn/software/)

1. 在极空间的 Docker 界面导入对应架构的 `mint-rss-*.tar`，导入后的镜像标签是 `mint-rss:local`。
2. 从该镜像创建容器。把容器端口 `8080` 映射到 NAS 上的空闲端口，把 Docker 数据卷或 NAS 本地数据目录挂载到容器的 `/data`。使用本地目录时，确保容器用户 `65532:65532` 可以写入。
3. 启动后访问 `http://极空间地址:宿主机端口`。需要登录时，在容器环境变量中配置 `MINT_USER` 和 `MINT_PASSWORD`。

导入镜像也可以使用 Docker 命令。按 NAS 架构选择对应的 tar 文件。 [Docker 镜像导入文档](https://docs.docker.com/reference/cli/docker/image/load/)

```sh
docker load -i mint-rss-amd64.tar
docker compose up -d --no-build
```

在源码目录可以直接重新构建并启动。

```sh
docker compose build
docker compose up -d
```

若需在有 Docker 的电脑重新打包，再复制到极空间，可选择对应架构构建。

```sh
docker buildx build --platform linux/arm64 --load -t mint-rss:local .
docker save -o mint-rss-arm64.tar mint-rss:local
```

默认情况下 Compose 使用 Docker 命名卷 `mint-data`。如果需要在极空间文件管理查看备份，把它改成 NAS 本地目录和 `/data` 的映射。备份时先停止容器，再复制整个数据目录。OPML 仅携带订阅链接、名称和分组。完整的 SQLite 备份也包含文章、已读、收藏和单源上限。

## 使用

- **添加订阅**接受 RSS、Atom 或 JSON Feed 的直接订阅链接。新增后会自动抓取，也可以手动刷新全部订阅或当前来源。
- **导入与导出**支持 OPML，导入时保留多级分组、跳过重复网址，并反馈无效条目。导入的来源使用默认抓取上限。
- **订阅管理 → 设置**可单独修改「每次抓取上限」，范围为 1 到 1000，默认 100。每次下载订阅文档后，按时间排序并去重，再最多新增或更新最新 N 篇。没有日期的条目按源站顺序参与筛选。调整上限会重新请求订阅文档，已收录的文章和收藏保留。
- **阅读器**支持按来源、未读和收藏浏览，按标题与摘要搜索，查看订阅提供的正文或打开原文。文章可手动标为已读或未读。

## 配置

| 环境变量 | 默认值与用途 |
| --- | --- |
| `MINT_HTTP_PORT` | Compose 的宿主机端口，默认 `8080` |
| `MINT_LISTEN` | HTTP 监听地址，默认 `:8080` |
| `MINT_DB` | SQLite 路径，本地为 `data/mint-rss.db`，镜像内为 `/data/mint-rss.db` |
| `MINT_TIME_ZONE` | 页面时间使用的时区，默认 `Asia/Shanghai` |
| `MINT_REFRESH_INTERVAL` | 自动刷新间隔，默认 `30m`，最短 `1m` |
| `MINT_DEFAULT_FETCH_LIMIT` | 新订阅的抓取上限，默认 `100` |
| `MINT_ALLOW_PRIVATE_FEEDS` | 默认 `false`。订阅自己部署在局域网的 RSSHub 等服务时，可设为 `true` |
| `MINT_USER` | 登录用户名，默认 `mint` |
| `MINT_PASSWORD` | 设置后启用 HTTP Basic 登录。跨公网访问时，通过开启 HTTPS 的反向代理访问 |

## 本地开发

使用 Go 1.25.5 或更新版本。从项目目录运行以下命令，然后打开 [本地阅读器](http://localhost:8080)。

```sh
go run .
go test ./...
```

产品流程参考 Agr Reader 的订阅、阅读、未读和收藏。FreshRSS 的 OPML 互通和按源去重用于指导 Go 实现。抓取器使用 HTTP 条件请求，文章按订阅源及 GUID（或缺省标识）去重，SQLite 负责保存同步状态。 [Agr Reader](https://www.agrreader.com/zh/changelog/) [FreshRSS OPML](https://freshrss.github.io/FreshRSS/en/developers/OPML.html) [FreshRSS 去重实现](https://github.com/FreshRSS/FreshRSS/blob/edge/app/Controllers/feedController.php)
