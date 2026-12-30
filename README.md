# 课藏 · 官方教材本地取回

> 需要哪一版，就从官方取回哪一版。课藏是只在本机运行的教材取回应用。

这是一个独立仓库：只做**本机按需取回电子教材 PDF**。应用只监听回环地址，目录来自仓库内保存的官方元数据快照；PDF 不进入 Git、Release、Pages，也不经过任何第三方服务器。

当前快照（2026-12-30）：**2586 本在架教材、5770 个版本选项**，其中 2586 个公开当前版本、3184 个需要官方登录态的历史版本。仓库中没有任何 PDF。

> 公开静态目录和 GitHub Pages 是另一个独立项目，不包含在本仓库中。

## 启动

需要 Go **1.23 或更高版本**（以 `go.mod` 为准），不需要 Node/npm/CGO。

```bash
# 在仓库根目录运行。默认自动打开 http://127.0.0.1:8765
go run ./local-app

# 或构建成本机二进制
go build -o textbook-app ./local-app
./textbook-app -state state/catalog.json -out "$HOME/Downloads/textbook-sync"

# 指定监听端口，不自动打开浏览器
go run ./local-app -addr 127.0.0.1:8769 -no-open
```

| 参数 | 默认 | 说明 |
| --- | --- | --- |
| `-state` | `state/catalog.json` | 本地元数据快照（schema 3），相对当前工作目录 |
| `-token` | 用户配置目录的 `textbook-sync/token.json` | 本机官方登录凭据；只存在本机 |
| `-out` | `~/Downloads/textbook-sync` | PDF 保存目录；下载时才创建 |
| `-addr` | `127.0.0.1:8765` | 仅接受回环地址，公开网卡地址会被拒绝 |
| `-no-open` | `false` | 只启动服务，不自动打开浏览器 |

应用启动时会在终端打印本机凭据路径，但网页接口和页面从不返回凭据内容或路径。若把二进制复制到别处运行，请用 `-state` 指向快照，或先更新仓库。

## 界面怎么用

### 1. 像官方目录一样找书

页面是紧凑的目录工具，不是宣传页：

- 左侧按官方标签树顺序列学段：**小学 → 初中 → 小学（五•四学制）→ 初中（五•四学制）→ 高中 → 特殊教育**。
- 右侧先列当前学段实际存在的官方学科，再列所选学科的官方版本；默认选中该学段的第一个官方学科和第一个可用版本，切换学段/学科/版本后回到官方顺序。
- 可按书名、出版社、ISBN、学科搜索，全局搜索时不再叠加目录筛选；点学段、学科或版本会清空搜索并回到目录筛选。
- “只看在架教材”默认开启；取消后可看到历史下架记录。官方缺失的字段显示“未标注”，学科/版本处显示为“学科未标注/版本未标注”，不猜测。
- 版本列表每项含大小、官方标注 MD5 短码、对象/上游时间与来源（官方当前版本、历史补录或同步发现）。

### 2. 选版本

每本书在右侧逐项列出当前版本与历史版本，**每个版本单独勾选**：

- 徽章“可直取”：官方当前公开 PDF，不需要登录。
- 徽章“需登录”：历史对象，需要官方账号登录态。部分对象可能已被官方替换/删除，最后能否取回以官方返回为准。

可以一次勾选多本书，也可以勾选同一本书的多个版本（例如同时要当前版与某个旧版）。底部条显示已选数量和其中需登录的数量。

### 3. 官方账号：扫码登录，只显示头像

右上角账户按钮默认是“登录”。打开账户面板后：

1. 点“获取登录二维码”。二维码由**官方登录接口**签发，页面会在本机显示并轮询登录状态。
2. 用官方 **「智慧中小学」App** 扫码并在手机上明确确认；页面显示等待、已扫码、成功或过期。不会使用第三方扫码服务，也不会绕过确认。
3. 登录后，右上角只显示**官方头像**（加载失败时显示通用图标），账户面板不展示任何账号姓名或昵称。官方接口返回的昵称字段实际为空，无法可靠展示，因此本应用不读取、不返回、也不显示昵称；账户接口的 `user` 只包含 `avatar_url` 一个字段。真实姓名、手机号、邮箱、账号 ID 等同样不会被读取或展示。
4. “退出登录”会删除本机凭据文件、停止轮询并恢复未登录界面。

页面明确提示：凭据只保存在这台电脑，用于向官方申请历史版本。登录态不会写入网页数据、仓库、Pages 或 Release。

### 4. 取回 PDF

勾好版本后点底部“下载所选”：

- 如果所选内容**全部是公开当前版本**，不需要官方账号，直接向公开官方地址下载。
- 如果包含**任何需登录的历史版本**，会先检查登录状态：未登录、凭据检查失败或二维码会话已失效时，**不会发起下载请求**，而是自动打开账户面板提示先扫码/重新登录。
- 登录后由 Go 后端逐项从官方地址下载；真正的请求验证仍以官方接口为准。下载项失败不会静默用其他版本冒充。
- 下载完成后结果窗口逐项列出保存位置、实际字节数、来源（官方公开地址/官方登录接口）以及**下载后重新计算的 SHA-256**。失败项保留勾选便于重试。

文件名不会覆盖已有文件，重名自动加 `_2`、`_3`；不完整文件在失败时清理；一次最多 100 个，串行下载，批量期间请保持页面开启。

## 安全边界

- 服务只接受来自本机回环地址的请求与同源 `POST`（校验 `Host`、`Origin` 和 `application/json`）；带 CSP、`X-Frame-Options: DENY`、`nosniff` 等响应头，并设置 `no-referrer`。
- 凭据文件由官方扫码流程产生，默认权限 `0600`，只用于后端向官方网关签名；不会作为静态资源提供。
- `/api/auth/status` 只返回是否登录、登录流程状态、二维码和脱敏用户对象（仅 `avatar_url`），不会返回 token、mac_key、会话密钥、签名 URL 或任何账号身份资料。
- 二维码可被本机用户看到并需官方 App 确认；不要把本机服务暴露到公网，不要分享 `token.json`。
- 浏览器历史版本的下载由专用签名接口完成；旧对象是否仍存在由官方决定，本工具不绕开权限或风控。

## 更新目录快照（可选）

本地应用只读取 `state/catalog.json`；平时更新目录只需要 `git pull`。仓库同时包含维护用的 `cmd/textbook-sync` 命令行，供需要时在本机刷新或补录元数据：

```bash
# 刷新元数据、变更记录和站点数据（不需要登录，不下载 PDF）
# 生成的 ./site/ 只是该命令附带的数据输出，已被 Git 忽略，可随意删除
go run ./cmd/textbook-sync sync

# 终端扫码，凭据只写本机用户配置目录（权限 0600）
go run ./cmd/textbook-sync login

# 探测并补录历史版本；建议先小规模预检
go run ./cmd/textbook-sync backfill -limit 5 -workers 4
go run ./cmd/textbook-sync backfill

# 按资源 ID 下载；-version 0 是当前版本，1 起按时间从旧到新，对应页面的历史版本序号
go run ./cmd/textbook-sync download -id b8e9a3fe-dae7-49c0-86cb-d146f883fd8e
go run ./cmd/textbook-sync download -id b8e9a3fe-dae7-49c0-86cb-d146f883fd8e -version 1 -out old.pdf
```

`sync` 参数：`-config config.json`、`-state state/catalog.json`、`-changes state/changes.json`、`-site site`、`-report .sync/report.json`。
`backfill` 参数：`-state` / `-changes` / `-site` / `-report`，`-token`，`-workers`（默认 4，上限 16），`-limit`（默认 0 全量）。
`download` 参数：`-id` 或 `-url`，`-version`，`-state`，`-out`，`-token`。`login` 支持 `-timeout` 与 `-token`。
凭据默认在 macOS 的 `~/Library/Application Support/textbook-sync/token.json`，Linux 的 `~/.config/textbook-sync/token.json`；不要提交或分享。本地应用与 CLI 默认共用这份凭据。

`config.json` 当前的筛选与抓取规则：

```json
{
  "catalog_version_url": "https://s-file-1.ykt.cbern.com.cn/zxx/ndrs/resources/tch_material/version/data_version.json",
  "detail_url_template": "https://s-file-1.ykt.cbern.com.cn/zxx/ndrv2/resources/tch_material/details/{id}.json",
  "page_url_template": "https://basic.smartedu.cn/tchMaterial/detail?contentType=assets_document&contentId={id}&catalogType=tchMaterial&subCatalog=tchMaterial",
  "tag_tree_url": "https://s-file-2.ykt.cbern.com.cn/zxx/ndrs/tags/tch_material_tag.json",
  "selection": {
    "tag_ids": ["ac92c18a-58c8-41da-86a5-f44afe3a90f7"],
    "resource_types": ["assets_document"]
  },
  "workers": 12
}
```

日常同步和补录都不会自动运行；本仓库不包含 GitHub Actions、Pages 部署或任何定时任务。

## 代码与测试

```text
local-app/main.go                 应用入口：参数、回环监听、自动打开浏览器
local-app/internal/localapp/      API、登录状态机、批量下载、内嵌界面
local-app/internal/localapp/web/  index.html / app.js / style.css / favicon.svg
cmd/textbook-sync/                维护命令行：sync / backfill / login / download
internal/textbook/                元数据同步、历史补录、规范化、标签树、版本状态
internal/smartedu/                官方扫码登录、网关签名、对象头探测、按需 PDF 下载
state/catalog.json                权威元数据状态（schema_version 3）
state/changes.json                持久化变更事件（schema_version 2）
config.json                       官方目录地址与收录筛选
```

```bash
# 在仓库根目录
go test ./... -count=1
go vet ./...
go test ./local-app/internal/localapp -count=1 -v
```

回归测试与真实浏览器检查覆盖：

- 官方筛选顺序、目录/搜索、每版本独立勾选、详情、手机无横向溢出；
- 无凭据时的下载预检（打开登录面板、不请求 `/api/download`）、后端口令与跨源防护；
- 官方登录接口与二维码状态轮询、扫码超时/过期、扫描确认、退出登录删除凭据；
- 账户接口只返回 `avatar_url`、不包含昵称或凭据；
- 真实数据的公开版本匿名下载与历史版本登录下载，结果窗口展示路径与实际 SHA-256；
- 使用真实账号时，桌面与手机布局均无脚本错误。

## 限制

- 上游登录网关、签名和对象地址不是稳定公开 API，可能变化；届时需要重新扫码或更新程序。
- 历史版本是官方仍保留的对象，不保证永久可下载；部分旧对象可能要求扫码、权限或已被覆盖。
- 本应用只提供官方入口的便捷访问，不绕过官方 App 确认、频率限制或权限；请遵守平台条款及当地法律。
- 教材版权归原出版机构和平台所有；本项目不代表官方认可或合作。
