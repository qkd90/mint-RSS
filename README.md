# Mint RSS

Mint RSS 是用 Go 和 SQLite 编写的中文 RSS 阅读器。Go 服务提供页面、按需刷新和订阅管理，前端资源随服务一起打包。
## 界面效果

| 按订阅阅读                   | 全部文章                   |
| ----------------------- | ---------------------- |
| ![按订阅阅读](image/页面1.png) | ![全部文章](image/页面2.png) |
## 功能

- **订阅**：支持 RSS、Atom、JSON Feed 和虎扑手机版首页链接。导入导出 OPML，保留多级分组、跳过重复网址并反馈无效条目。
- **预置来源**：首次启动自动添加 Tidings Top 200、知乎热榜和虎扑首页，随后后台抓取。
- **按需刷新**：随时刷新全部订阅或当前来源，使用 HTTP 条件请求。文章按源及 GUID 去重，每个源可单独设置抓取上限（1 到 1000，默认 100）。
- **阅读器**：宽屏并排显示订阅、列表和正文，平板与手机自适应切换。支持筛选和搜索，每个订阅随机展示最多五篇，可「换一批」或下拉切换批次。
- **已读与收藏**：文章可手动标为已读或未读，收藏的文章单独列出。
- **最近浏览**：按最后打开时间倒序列出浏览记录，同一篇文章只保留一条。
- **侧栏**：分组展开收起并记忆状态，置顶源排在顶部。移动端右滑、桌面端右键可删除或置顶订阅。
- **置顶合集**：订阅管理可生成置顶合集，汇总所有置顶源的文章，置顶变化后自动更新。
- **订阅管理**：查看抓取状态，批量清理最近一次抓取失败或超时的订阅源。
- **虎扑首页**：读取公开首页当次列出的帖子，显示标题和分区，原文直达对应帖子。
- **文章翻译**：通过 Qoder CN 账号把英文正文翻译成简体中文。译文追加显示在正文下方，并保存在 SQLite 中。Docker 镜像自带 QoderCN CLI。
- **知乎热榜**：条目显示问题链接和回答数量。设置 `MINT_ZHIHU_ACCESS_SECRET` 后每次补充至多三条回答摘要，摘要可缓存复用；`/feeds/zhihu-hot.xml` 可供其他阅读器订阅。
- **网页登录**：设置 `MINT_PASSWORD` 后启用网页登录和 HTTP Basic 认证，支持 365 天自动登录与续期，会话随 SQLite 持久化。
- **配置**：环境变量可调端口、时区、默认抓取上限、局域网 RSSHub 订阅开关和预置来源开关等。
- **部署与备份**：提供 amd64 和 arm64 的 Docker 镜像。SQLite 单文件存储，停止容器后复制数据目录即可完整备份。

## 在极空间部署
确认你的极空间型号支持 Docker，再按处理器架构选择镜像。Intel 和 AMD 设备通常使用 `amd64`，64 位 ARM 设备使用 `arm64`。如果可以使用 SSH，可用 `uname -m` 确认。下文用 `vX.Y` 代指版本号。

1. 在极空间的 Docker 界面导入对应架构的 `mint-rss-vX.Y.tar`。镜像标签是 `mint-rss:vX.Y`，容器名建议使用 `mint-rss-vX.Y`。
2. 从该镜像创建容器。把 NAS 的 `xxxx` 端口映射到容器的 `8080` 端口，把 Docker 数据卷或 NAS 本地数据目录挂载到容器的 `/data`。使用本地目录时，确保容器用户 `65532:65532` 可以写入。
3. 启动后访问 `http://极空间地址:xxxx`。要启用网页登录，在容器环境变量中设置 `MINT_PASSWORD`。用户名默认是 `mint`，可以通过 `MINT_USER` 修改。

导入镜像也可以使用 Docker 命令。按 NAS 架构选择对应的 tar 文件。 [Docker 镜像导入文档](https://docs.docker.com/reference/cli/docker/image/load/)

```sh
docker load -i dist/mint-rss-vX.Y.tar
docker compose up -d --no-build
```

在源码目录可以直接重新构建并启动。

```sh
docker compose build
docker compose up -d
```

在 Windows 的 Codex 桌面版打开 Mint RSS 项目后，选择「构造镜像」并点击运行。版本号在 `cmd/package-image/main.go` 的 `version` 常量里。发布新版时递增版本号，并同步 `compose.yaml` 的 `image` 和 `container_name`。打包生成 `dist/mint-rss-vX.Y.tar`，SHA-256 显示在运行日志里。镜像包成功生成后才会发布，同版包使用相同文件名，本机其他带版本号的包可用于回退。

打包需要 Go 和网络连接，用于获取公开 CA 证书、Debian 运行时和 QoderCN CLI。打包程序可以在无 Docker 引擎的机器上运行。Windows 脚本会先查找 `GOROOT` 指向的 Go SDK，找不到时从 `PATH` 选择 Go。也可以在项目目录手动运行脚本。

```powershell
powershell.exe -NoProfile -ExecutionPolicy Bypass -File ./cmd/package-image/run.ps1
```

在 Linux 和 macOS 上可以直接运行 Go 打包程序。

```sh
go run ./cmd/package-image
```

若需在有 Docker 的电脑重新打包，再复制到极空间，可选择对应架构构建。

```sh
docker buildx build --platform linux/arm64 --load -t mint-rss:vX.Y .
docker save -o mint-rss-vX.Y-arm64.tar mint-rss:vX.Y
```

默认情况下 Compose 使用 Docker 命名卷 `mint-data`。如果需要在极空间文件管理查看备份，把它改成 NAS 本地目录和 `/data` 的映射。备份时先停止容器，再复制整个数据目录。OPML 仅携带订阅链接、名称和分组。完整的 SQLite 备份也包含文章、已读、收藏、浏览记录和单源上限。

## 使用

- **添加订阅**接受 RSS、Atom、JSON Feed 和虎扑手机版首页链接。新增后会抓取首批文章，后续可用页面右上角的按钮刷新全部订阅或当前来源。 [虎扑手机版首页](https://m.hupu.com/)
- **导入与导出**支持 OPML，导入时保留多级分组、跳过重复网址，并反馈无效条目。导入的来源使用默认抓取上限。
- **首次启动**会自动添加 Tidings Top 200、知乎热榜和虎扑首页，随后后台抓取，首页有首批文章就会显示。已有来源按 URL 去重并保留设置。每个数据库初始化一次，删除的来源不会在重启后被重新添加。旧版的知乎和虎扑订阅在换源时沿用原有条目和阅读状态。 [Tidings Top 200 OPML](https://github.com/fuxiaoai/tidings-rss/releases/latest/download/tidings-top200.opml) [知乎热榜](https://www.zhihu.com/hot)
- **虎扑首页**读取公开首页当次列出的帖子，条目显示标题和分区，原文直接打开对应帖子。旧榜单条目仍可通过搜索、收藏和最近浏览访问。 [虎扑手机版首页](https://m.hupu.com/)
- **订阅管理 → 设置**可单独修改「每次抓取上限」，范围为 1 到 1000，默认 100。每次下载订阅文档后，按时间排序并去重，再最多新增或更新最新 N 篇。没有日期的条目按源站顺序参与筛选。调整上限会重新请求订阅文档，已收录的文章和收藏保留。
- **阅读器**在筛选或搜索后，每个订阅随机展示最多五篇，翻页和打开文章沿用同一批结果。在「全部文章」滚到列表顶部后下拉并松手，或点击「换一批」，即可从已收录的文章中切换到下一批。文章可手动标为已读或未读。
- **最近浏览**按最后一次打开的时间倒序列出浏览过的文章。同一篇文章只显示一条记录，重新打开会更新顺序。
- **页面布局**随窗口宽度变化。宽屏并排显示订阅、列表和正文，平板及较窄的窗口从顶部菜单打开订阅栏，手机在列表和正文之间切换。
- **侧栏**默认展开置顶分组，其他分组均收起。手动展开的分组会记录在当前浏览器。移动端打开侧栏后，右滑订阅显示「删除」和「置顶」。置顶后的订阅排在顶部，可右滑取消置顶。桌面端右键也可操作。删除会移除该源的文章、收藏和浏览记录，随后回到「全部文章」。
- **订阅管理**可以「生成置顶合集」。合集汇总当前所有置顶源的文章，置顶或取消置顶后自动更新，之后可从侧栏直接打开。管理页也可查看抓取状态和批量清理最近一次抓取失败的订阅源。

### 文章翻译

英文文章页的「原文」旁有「翻译」按钮。译文生成后，阅读页会跳到正文下方的译文，并将译文写入 SQLite。翻译可能需要几十秒，期间按钮显示「翻译中…」。文章正文通过标准输入传给 CLI，翻译时禁用内置工具和 MCP。

使用 Mint RSS 网页账号登录后，如果容器中的 Qoder CN 尚未登录，点击「翻译」会在工具栏显示「打开 Qoder CN 授权页」。用现有账号完成浏览器授权，再点击一次「翻译」。授权链接过期后可以点击「翻译」重新获取。

Docker 镜像已包含 Linux 版 QoderCN CLI。在 Docker 宿主机上执行下面的命令，将 `vX.Y` 换成正在运行的容器版本。

```sh
docker exec mint-rss-vX.Y qodercn login
```

在浏览器打开终端打印的链接，用已有 Qoder CN 账号授权。浏览器登录无需填写 API Key。登录状态保存在 `/data/.qoder-cn`，容器沿用原数据卷时，重启或升级后可继续使用。看到登录成功后即可回阅读页点击「翻译」。 [Qoder CN 登录文档](https://docs.qoder.cn/cli/authentication)

直接运行 Mint RSS 时，在同一系统用户下安装 QoderCN CLI 并执行 `qodercn login`。安装后重启 Mint RSS，让服务找到新安装的 CLI。

### 知乎热榜回答

热榜条目显示问题链接和回答数量。「原文」直达问题页。如果知乎限制当前访问，可以从「登录知乎」进入官方登录页，登录入口会带上当前问题作为返回地址。

设置 `MINT_ZHIHU_ACCESS_SECRET` 后，刷新会先查询「问题发现」剩余免费额度，按额度为每个问题请求一页回答。每次补充按接口返回顺序取至多三条可用摘要，附各自的原文链接。已收录的摘要可缓存复用。免费额度由同一账号的调用共用，可在知乎开放平台的个人中心查看剩余次数。 [知乎回答 API](https://developer.zhihu.com/docs?key=question_answers) [额度说明](https://developer.zhihu.com/docs?key=quota)

其他阅读器可以订阅实例的 `/feeds/zhihu-hot.xml`。RSS 按最近一次成功取得的知乎热榜顺序发出问题，标题链接打开问题，正文包含已有的回答摘要和各自的链接。启用 Mint RSS 登录时，可使用同一 Mint RSS 账号的 HTTP Basic 认证。

## 配置

| 环境变量 | 默认值与用途 |
| --- | --- |
| `MINT_HTTP_PORT` | Compose 的宿主机端口，示例 `xxxx` |
| `MINT_LISTEN` | HTTP 监听地址，本地运行默认 `:xxxx`，镜像内为 `:8080` |
| `MINT_DB` | SQLite 路径，本地为 `data/mint-rss.db`，镜像内为 `/data/mint-rss.db` |
| `MINT_TIME_ZONE` | 页面时间使用的时区，默认 `Asia/Shanghai` |
| `MINT_DEFAULT_FETCH_LIMIT` | 新订阅的抓取上限，默认 `100` |
| `MINT_ALLOW_PRIVATE_FEEDS` | 默认 `false`。订阅自己部署在局域网的 RSSHub 等服务时，可设为 `true` |
| `MINT_SEED_FEEDS` | 默认 `true`，自动导入预置来源。可在首次启动前设为 `false` |
| `MINT_ZHIHU_ACCESS_SECRET` | 知乎开放平台 Access Secret，默认留空。在自己的部署环境配置后启用回答补充 |
| `MINT_QODERCN_CLI` | QoderCN CLI 可执行文件路径。默认使用 Qoder CN 桌面版自带的 CLI，或查找 `PATH` 中的 `qoderclicn`/`qodercn`，找不到翻译按钮不显示 |
| `MINT_TRANSLATE_MODEL` | 翻译使用的模型，默认使用 QoderCN CLI 的默认模型 |
| `MINT_USER` | 登录用户名，默认 `mint` |
| `MINT_PASSWORD` | 设置后启用网页登录及 HTTP Basic 认证，默认留空 |

启用登录后，首次访问会进入 `/login`，登录成功后返回原页面。勾选「自动登录」会在当前浏览器保留登录，会话随 SQLite 持久化，容器重启后仍可使用。自动登录有效期为 365 天，常用浏览器每使用满 30 天进入续期，主动退出或修改用户名、密码会使旧会话失效。取消勾选时使用浏览器会话 Cookie，服务器最长保留 7 天。命令行客户端可继续发送 HTTP Basic 凭据。

代理转发时即使内部 `Host` 与浏览器的 `Origin` 不同，以及代理省略 `Sec-Fetch-Site`，网页表单也会用绑定当前浏览器会话的签名完成校验。HTTPS 反向代理可以传递 `X-Forwarded-Proto: https`，以便应用为会话 Cookie 启用 Secure 属性。


产品流程参考 Agr Reader 的订阅、阅读、未读和收藏。

## 感谢

感谢项目 [Agr Reader](https://www.agrreader.com/)。
