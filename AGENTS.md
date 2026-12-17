# Mint RSS 项目指令

## 阅读器术语

- **标签栏** 指阅读器左侧用于切换全部文章、未读、已读、收藏和订阅源的导航栏。
- **文章栏** 指标签栏右侧显示文章列表、批次和分页的栏。打开文章后，完整内容显示在右侧正文区。
- 首页 指的就是全部文章页

## 打包和部署

- 打包命名固定为 `mint-rss` 加版本号（形如 `v1.4`）：归档 `dist/mint-rss-v1.4.tar`、镜像 `mint-rss:v1.4`。版本号在 `cmd/package-image/main.go` 的 `version` 常量，`compose.yaml` 的 `image` 与 `container_name` 必须同步为同一版本（`cmd/package-image` 的测试会校验）。不要因每次修改而连续递增版本。
- 极空间部署成功后，`scripts/deploy-nas.ps1` 会把 `cmd/package-image/main.go` 的 `version` 和 `compose.yaml` 的镜像/容器名推进到部署版本加 1；当前常量已高于部署版本时沿用当前常量。
- 需要打包时，先比较该常量与 `dist` 中最新的 `mint-rss-vX.Y.tar`：当前版本已大于最新归档版本则保持不变，否则仅调整为最新归档版本加 1（例如最新归档为 v1.4，则使用 v1.5）。
- 同名镜像或同名镜像包内容不同时，部署脚本直接覆盖导入，同版本重新打包也可以直接部署，无需为覆盖而递增版本：镜像用 `docker load` 覆盖标签；镜像包经临时名上传后由极空间重命名替换；失败时自动恢复旧镜像标签和镜像包。
- 打包通过 `-ldflags -X` 把 `version` 和构建时间注入二进制（`main.buildVersion`、`main.buildTime`，时间用 `2006-01-02T15:04` 无空格格式），页面侧栏底部和 `/healthz` 会显示，用于核对部署是否生效；不要删除这些注入或改动时间格式。
- 镜像内置 Linux 版 QoderCN CLI：打包时下载 Debian 运行时和 qoderclicn 并组装两层镜像；容器内执行 `docker exec <容器名> qodercn login` 完成登录，登录态保存在数据卷的 `/data/.qoder-cn`。
- 极空间部署使用 `scripts/deploy-nas.ps1`，可先用 `-Plan` 校验镜像包与版本；首次部署或 `-Reset` 全量重装需通过 `-NasSsh` 或 `MINT_NAS_SSH` 提供有 Docker 权限的 SSH 登录目标。
- 每次任务完成不需要帮我部署极空间，我都是自己动手用任务部署
