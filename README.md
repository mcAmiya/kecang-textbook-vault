# 课藏 · 官方教材本地取回

> 目录看课迹，按需取回用课藏。教材 PDF 只从官方取到你的电脑。

课藏是一个本地命令行 + 浏览器界面应用：它**只消费「课迹」公开的目录 JSON**，不再抓取官方目录/详情/标签，也不维护第二份元数据。需要历史版本时，它使用你自己的官方账号扫码登录，从官方地址把 PDF 直接下载到本机。

当前内置快照对应课迹 2026-12-30 的数据：**2586 本在架电子教材、5770 个版本快照**，其中约 195 GiB 的 PDF 都不在本仓库。

## 快速开始

需要 Go **1.23 或更高版本**（以 `go.mod` 为准），不需要 Node/npm。

```bash
go test ./... -count=1

# 首次运行：先编译单文件程序，再启动仅本机可访问的界面并自动打开浏览器
mkdir -p dist
go build -trimpath -ldflags="-s -w" -o dist/kecang ./local-app
./dist/kecang
```

请用编译后的程序扫码登录和下载，不要用 `go run` 登录：`go run` 的临时二进制会被清理，凭据也会随临时目录一起消失。

首次本地运行默认读取内置的课迹快照（离线也能打开）。发布版会把课迹 Pages 的线上目录地址编进程序；本地想用最新目录可以显式指定：

```bash
KECANG_CATALOG_URL=https://<你的 GitHub 用户名>.github.io/keji-textbook-index/data/catalog.json ./dist/kecang
# 或者使用某个路径 / 任意课迹兼容的公开 catalog.json
./dist/kecang -catalog ./catalog.json
```

目录来源优先级：`-catalog` → 环境变量 `KECANG_CATALOG_URL` → 编译时注入的课迹 Pages 地址 → 内置快照。显式指定的地址加载失败会直接报错，不会偷偷使用旧快照；只加载内置地址失败时才回退并提示。

想让自己编译的程序默认使用线上课迹目录：

```bash
go build -trimpath -ldflags="-s -w \
  -X main.defaultCatalogURL=https://<你的 GitHub 用户名>.github.io/keji-textbook-index/data/catalog.json" \
  -o dist/kecang ./local-app
```

| 参数 | 默认值 | 说明 |
|---|---|---|
| `-catalog` | 空 | 课迹 `catalog.json` 的 URL 或本地路径；只读公开数据，不附带任何登录信息 |
| `-token` | 程序同目录 `.token.json` | 官方登录凭据文件。仅维护/测试时覆盖，网页接口永远不会返回路径或内容 |
| `-out` | `~/Downloads/kecang` | PDF 下载目录，只在真正开始下载时创建 |
| `-addr` | `127.0.0.1:8765` | 仅允许回环地址；拒绝监听公网网卡 |
| `-no-open` | `false` | 只启动服务，不自动打开浏览器 |

## 登录凭据怎么保存

历史版本通常需要官方账号。在界面右上角点击登录，使用官方「智慧中小学」App 扫码并确认即可。登录成功后，右上角只显示**官方头像**——官方接口返回的昵称/姓名字段实际为空或不可靠，所以页面不展示、接口不返回、程序也不读取任何姓名、昵称、手机号、邮箱或账号 ID。

凭据按你的要求集中保存在一个隐藏文件：

```text
<kecang 可执行文件所在目录>/.token.json
```

- 文件是 **AES-256-GCM 加密的信封**（随机 nonce、认证密文）；没有 `access_token`、`mac_key` 明文，也没有明文降级。
- 32 字节加密密钥保存在操作系统钥匙串，服务名 `kecang-textbook-vault`、账户名 `credentials-key-v1`：macOS Keychain、Windows Credential Manager、Linux Secret Service（GNOME Keyring / KWallet）。
- 在 macOS/Linux 上，临时文件和最终文件权限均为 `0600`，写入采用同目录临时文件 + 原子重命名；读取时会拒绝权限过宽的凭据文件。
- 不生成其他目录的 token 文件，不写入仓库、网页、日志或下载报告。
- 升级替换二进制时，请把 `.token.json` 一起放进新二进制所在目录；如果换机器或清空系统钥匙串，密钥丢失后无法解密，需要重新扫码登录。
- Linux 没有可用 Secret Service、或程序目录不可写时，扫码登录会明确失败，不会退回到明文存储。把程序放在你有写权限的目录里运行。
- 旧版本可能在 `~/Library/Application Support/textbook-sync/token.json` 或 `~/.config/textbook-sync/token.json` 留过明文凭据；新版本不再读取这些文件，升级后请手动删除它们。

登录状态只用于两件事：向官方 UC 接口验证登录并取头像；向官方 PDF 地址发起带签名的取回请求。**课藏不会调用官方目录、详情、标签树或历史对象探测接口**——这些元数据全部来自课迹。

## 界面

- 直接按课迹整理好的**官方学段 → 学科 → 版本**筛选，不再先看宣传页；支持标题、出版社、ISBN、学科搜索。
- 每个版本单独勾选：公开的当前版本标注「可直取」，历史版本标注「需登录」。可以同时选择多本书、同一本书的多个版本。
- 底部常驻**已选内容**栏，可以展开查看书名、版本、大小、是否需要登录；确认后再下载。
- 下载前预检登录状态和保存目录；缺少登录态时会直接引导扫码，不会发出无谓的下载请求。
- 保存完成后显示真实文件路径、大小与 SHA-256；不覆盖已有文件。
- 支持**跟随系统 / 浅色 / 深色**三种主题，选择保存在本机浏览器；适配桌面和手机宽度。
- 不托管 PDF、不提供公共下载服务器。所有文件从官方地址直连你的电脑。

## 目录数据从哪来

课藏只读取课迹公开站点产生的 `data/catalog.json`，对应 Go 类型在 `local-app/internal/localapp/catalog.go`（独立 DTO，不 import 课迹的抓取代码）。必需字段：`generated_at`、`books[]`，以及书目下的 `metadata` 与 `versions[]`。缺字段会明确报错，不会自行推断或回退到官方接口。

课迹仓库负责抓取、规范化、版本比对，并保留历史版本快照；它的 `gh-pages` 分支保存可视化网页与已编译的目录数据。课藏是另一个独立 Git 仓库，只消费该公开结果。

### 发布与多平台

`.github/workflows/release.yml` 在推送 `v*` 标签时交叉编译并发布：

- macOS：Apple Silicon / Intel
- Linux：x64 / arm64
- Windows：x64 / arm64

同时也可手动运行工作流，只生成 Actions 构建产物。工作流会把默认目录指向 `https://<仓库所有者>.github.io/keji-textbook-index/data/catalog.json`；如果你给课迹仓库改名，请同步修改 `release.yml` 中的地址。单个二进制内嵌一份快照作离线兜底，token 永远不打包进二进制。

## 目录结构

```text
local-app/                       程序入口、嵌入式目录快照
local-app/internal/localapp/     界面、本地 HTTP API、课迹公开目录消费者
local-app/internal/localapp/web/ 独立前端资源（HTML/CSS/JS）
internal/smartedu/               官方扫码登录、UC 头像验证、按需下载与加密凭据
.github/workflows/release.yml    多平台构建与 Release
```

## 验证

`go test ./... -count=1` 覆盖：公开目录解析与快照完整性、凭据加密/随机 nonce/篡改/错误密钥/无明文降级、文件权限、扫码登录与字段解密、官方账号头像与敏感字段丢弃、公开/历史版本下载、预检与错误提示、下载不覆盖与页面 API。前端在桌面和手机宽度用真实浏览器验证过筛选、勾选、下载前预检、展开已选、扫码二维码与三种主题。

## 边界与版权

- 官方 UC、登录、对象存储接口不是稳定公开 API，可能调整、限流或要求更新版本；失败时不会伪造成功或写入残缺 PDF。
- 历史对象能否取得由官方决定。课迹记录的是元数据；课藏不保证每个历史版本现在仍可下载。
- 教材版权归原出版机构和平台所有。请用官方 App 正常登录、遵守平台条款与当地法律，不要高频或批量滥用。本项目与官方无关，也未获官方背书。
