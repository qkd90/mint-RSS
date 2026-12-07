# Mint RSS

Mint RSS 是用 Go 和 SQLite 编写的中文 RSS 阅读器。Go 服务提供页面、定时刷新和订阅管理，前端资源随服务一起打包。

## 在极空间运行

### Windows 一键部署

先打包 `linux/amd64` 镜像，当前版本的文件是 `dist/mint-rss-v1.1.tar`，再登录 Windows 极空间客户端并挂载 `R:`。部署入口可复用江关对弈使用的 `zspace.exe` 与同版本 `zspace-mcp.exe`，两者放在 `%LOCALAPPDATA%\JiangguanDeploy\bin` 或 `PATH` 上的同一目录。Codex 和 GoLand 都可以运行「部署到极空间」，也可以从项目根目录执行以下命令。 [zspace-cli v0.1.5](https://github.com/vangie/zspace-cli/releases/tag/v0.1.5)

```powershell
powershell.exe -NoProfile -ExecutionPolicy Bypass -File ./scripts/deploy-nas.ps1
```

部署脚本从 `dist` 选择版本号最高的已打包镜像，核对包内标签后更新极空间 Compose 的镜像和容器名。现有 `mint-rss:local` 项目也能升级到带版本号的镜像，使用同一个 `mint-rss_mint-data` 数据卷。新容器通过健康检查后，脚本清理项目旧容器、未使用的旧版镜像和 NAS 上的旧版镜像包。用 `-Archive` 可指定现成镜像包，用 `-Plan` 可仅核对部署目标。首次部署可用 `-NasProjectDir` 指定挂载目录并填写下文的 SSH 目标，新配置默认映射到 `3033`。

如果需要连 SQLite 数据一起清空，可给同一个部署脚本加上 `-Reset`。它会通过 NAS 的 Docker Compose 删除旧容器、项目网络和项目专属数据卷，再用当前配置启动。**卷里的订阅、文章、收藏和备份都会被删除。** 新数据库按 `MINT_SEED_FEEDS` 配置决定是否导入预置订阅。通过 `-NasSsh` 或 `MINT_NAS_SSH` 指定有 Docker 权限的 NAS SSH 目标。 [Docker Compose 清理选项](https://docs.docker.com/reference/cli/docker/compose/down/)

```powershell
powershell.exe -NoProfile -ExecutionPolicy Bypass -File ./scripts/deploy-nas.ps1 -Reset -NasSsh my-zspace
```

### 手动部署

确认你的极空间型号支持 Docker，再按处理器架构选择镜像。Intel 和 AMD 设备通常使用 `amd64`，64 位 ARM 设备使用 `arm64`。如果可以使用 SSH，可用 `uname -m` 确认。 [极空间 Docker 功能说明](https://www.zspace.cn/software/)

1. 在极空间的 Docker 界面导入对应架构的 `mint-rss-*.tar`。`v1.1` 的镜像标签是 `mint-rss:v1.1`，容器名是 `mint-rss-v1.1`。
2. 从该镜像创建容器。把容器端口 `8080` 映射到 NAS 上的空闲端口，把 Docker 数据卷或 NAS 本地数据目录挂载到容器的 `/data`。使用本地目录时，确保容器用户 `65532:65532` 可以写入。
3. 启动后访问 `http://极空间地址:宿主机端口`。要启用网页登录，在容器环境变量中设置 `MINT_PASSWORD`。用户名默认是 `mint`，可以通过 `MINT_USER` 修改。

导入镜像也可以使用 Docker 命令。按 NAS 架构选择对应的 tar 文件。 [Docker 镜像导入文档](https://docs.docker.com/reference/cli/docker/image/load/)

```sh
docker load -i dist/mint-rss-v1.1.tar
docker compose up -d --no-build
```

在源码目录可以直接重新构建并启动。

```sh
docker compose build
docker compose up -d
```

在 Windows 的 Codex 桌面版打开 Mint RSS 项目后，选择「构造镜像」并点击运行。版本号在 `cmd/package-image/main.go` 的 `version` 常量里。发布新版时递增版本号，并同步 `compose.yaml` 的 `image` 和 `container_name`。打包生成 `dist/mint-rss-v1.1.tar`，SHA-256 显示在运行日志里。镜像包成功生成后才会发布，同版包使用相同文件名，本机其他带版本号的包可用于回退。

打包需要 Go 和网络连接以获取公开 CA 证书，无需本机运行 Docker 引擎。Windows 脚本会先查找 `GOROOT` 指向的 Go SDK，找不到时从 `PATH` 选择 Go。也可以在项目目录手动运行脚本。

```powershell
powershell.exe -NoProfile -ExecutionPolicy Bypass -File ./cmd/package-image/run.ps1
```

在 Linux 和 macOS 上可以直接运行 Go 打包程序。

```sh
go run ./cmd/package-image
```

若需在有 Docker 的电脑重新打包，再复制到极空间，可选择对应架构构建。

```sh
docker buildx build --platform linux/arm64 --load -t mint-rss:v1.1 .
docker save -o mint-rss-v1.1-arm64.tar mint-rss:v1.1
```

默认情况下 Compose 使用 Docker 命名卷 `mint-data`。如果需要在极空间文件管理查看备份，把它改成 NAS 本地目录和 `/data` 的映射。备份时先停止容器，再复制整个数据目录。OPML 仅携带订阅链接、名称和分组。完整的 SQLite 备份也包含文章、已读、收藏和单源上限。

## 使用

- **添加订阅**接受 RSS、Atom 或 JSON Feed 的直接订阅链接。新增后会自动抓取，也可以手动刷新全部订阅或当前来源。
- **导入与导出**支持 OPML，导入时保留多级分组、跳过重复网址，并反馈无效条目。导入的来源使用默认抓取上限。
- **首次启动**会自动添加 Tidings Top 200、知乎热榜和虎扑热榜，随后后台抓取，首页有首批文章就会显示。已有来源按 URL 去重并保留设置。每个数据库初始化一次，删除的来源不会在重启后被重新添加。知乎热榜直接向知乎取数，旧版的知乎订阅在升级时沿用原有条目和阅读状态。 [Tidings Top 200 OPML](https://github.com/fuxiaoai/tidings-rss/releases/latest/download/tidings-top200.opml) [知乎热榜](https://www.zhihu.com/hot) [虎扑热榜](https://m.hupu.com/hot)
- **订阅管理 → 设置**可单独修改「每次抓取上限」，范围为 1 到 1000，默认 100。每次下载订阅文档后，按时间排序并去重，再最多新增或更新最新 N 篇。没有日期的条目按源站顺序参与筛选。调整上限会重新请求订阅文档，已收录的文章和收藏保留。
- **阅读器**在筛选或搜索后，每个订阅随机展示最多五篇，翻页和打开文章沿用同一批结果。点击侧栏入口或刷新订阅可重新抽样。文章可手动标为已读或未读。
- **侧栏**的分组可以展开或收起。移动端打开侧栏后，右滑订阅显示「删除」和「置顶」。置顶后的订阅排在顶部，可右滑取消置顶。桌面端右键也可操作。删除会移除该源的文章和收藏，随后回到「全部文章」。
- **订阅管理**可以「生成置顶合集」。合集汇总当前所有置顶源的文章，置顶或取消置顶后自动更新，之后可从侧栏直接打开。管理页也可查看抓取状态和批量清理最近一次抓取失败的订阅源。

### 知乎热榜回答

热榜条目显示问题链接和回答数量。在 Mint RSS 容器中设置 `MINT_ZHIHU_ACCESS_SECRET` 后，刷新会按知乎开放平台返回的顺序，为每个问题补充最多 7 条可用回答摘要。每条回答单独链接到知乎原文。回答请求受「问题发现」免费额度约束，已收录的回答会缓存复用。 [知乎回答 API](https://developer.zhihu.com/docs?key=question_answers) [额度说明](https://developer.zhihu.com/docs?key=quota)

其他阅读器可以订阅实例的 `/feeds/zhihu-hot.xml`。RSS 按最近一次成功取得的知乎热榜顺序发出问题，标题链接打开问题，正文包含已有的回答摘要和各自的链接。启用 Mint RSS 登录时，可使用同一 Mint RSS 账号的 HTTP Basic 认证。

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
| `MINT_SEED_FEEDS` | 默认 `true`，自动导入预置来源。可在首次启动前设为 `false` |
| `MINT_ZHIHU_ACCESS_SECRET` | 知乎开放平台 Access Secret，默认留空。在自己的部署环境配置后启用回答补充 |
| `MINT_USER` | 登录用户名，默认 `mint` |
| `MINT_PASSWORD` | 设置后启用网页登录及 HTTP Basic 认证，默认留空 |

启用登录后，首次访问会进入 `/login`，登录成功后返回原页面。勾选「自动登录」会在当前浏览器保留登录，会话随 SQLite 持久化，容器重启后仍可使用。自动登录有效期为 365 天，常用浏览器每使用满 30 天进入续期，主动退出或修改用户名、密码会使旧会话失效。取消勾选时使用浏览器会话 Cookie，服务器最长保留 7 天。命令行客户端可继续发送 HTTP Basic 凭据。

代理转发时即使内部 `Host` 与浏览器的 `Origin` 不同，以及代理省略 `Sec-Fetch-Site`，网页表单也会用绑定当前浏览器会话的签名完成校验。HTTPS 反向代理可以传递 `X-Forwarded-Proto: https`，以便应用为会话 Cookie 启用 Secure 属性。

## 本地开发

使用 Go 1.25.5 或更新版本。从项目目录运行以下命令，然后打开 [本地阅读器](http://localhost:8080)。

```sh
go run .
go test ./...
```

产品流程参考 Agr Reader 的订阅、阅读、未读和收藏。FreshRSS 的 OPML 互通和按源去重用于指导 Go 实现。抓取器使用 HTTP 条件请求，文章按订阅源及 GUID（或缺省标识）去重，SQLite 负责保存同步状态。 [Agr Reader](https://www.agrreader.com/zh/changelog/) [FreshRSS OPML](https://freshrss.github.io/FreshRSS/en/developers/OPML.html) [FreshRSS 去重实现](https://github.com/FreshRSS/FreshRSS/blob/edge/app/Controllers/feedController.php)
