课藏 Kecang · 把历史电子课本取回电脑
====================================

1. 选对文件
   - Windows + 常见 Intel/AMD：kecang-windows-amd64.zip
   - Windows + ARM：kecang-windows-arm64.zip
   - macOS + Apple 芯片（M1/M2/M3/M4）：kecang-darwin-arm64.tar.gz
   - macOS + Intel：kecang-darwin-amd64.tar.gz
   - Linux + 常见 Intel/AMD：kecang-linux-amd64.tar.gz
   - Linux + ARM64：kecang-linux-arm64.tar.gz
   不确定时：macOS 点左上角苹果菜单 → 关于本机；Windows 查看 设置 → 系统 → 关于；
   Linux 运行 uname -m（x86_64=amd64，aarch64/arm64=arm64）。

2. 放在可写目录再运行
   请把整个课藏目录放在用户主目录下的常用位置（例如桌面、文档、
   ~/Applications/kecang）。不要直接在 .dmg、只读系统目录或压缩包里运行。
   登录凭据、目录缓存和自动更新都需要程序所在目录可写。

3. 首次启动的系统提醒
   本项目是免费工具，没有购买 Apple/Windows 商业代码签名。
   - macOS 提示“无法验证开发者”时：在 Finder 对 kecang 右键 → 打开；
     或到 系统设置 → 隐私与安全性 里允许打开。也可在终端执行：
       xattr -d com.apple.quarantine ./kecang
   - Windows SmartScreen 提示时：更多信息 → 仍要运行。
     如果 ZIP 被网络标记，可先右键 ZIP → 属性 → 解除锁定。
   - Linux 如不能执行：先运行 chmod +x ./kecang。
   请先核对同目录的 SHA256SUMS.txt（在 Releases 页面下载），再放行未知发布者。

4. 开始使用
   macOS/Linux 运行 ./kecang；Windows 双击 kecang.exe。
   它会打开仅本机可访问的页面。历史版本需要官方「智慧中小学」App 扫码登录；
   当前公开版本通常无需登录。取回结果页可点「打开下载文件夹」。
   Linux 无桌面环境时，可手动打开终端打印的本地地址；打不开文件夹时按页面
   显示的路径自行打开。Linux 扫码登录需要系统钥匙串 Secret Service
   （GNOME Keyring 或 KWallet）。

5. 更新与隐私
   可以联网时，课藏会提示新版本；确认后自动下载、校验、替换并重启。
   若当前版本早于 v0.1.4，或程序目录不可写，请按应用内说明手动下载替换一次。
   凭据与目录缓存隐藏在程序同目录，密钥在系统钥匙串；删除程序目录里的隐藏
   文件不会删除钥匙串中的密钥，但会使凭据/缓存失效。不要把 .token.json、
   .catalog.json 上传或发给别人；课藏不会把登录凭据上传到 GitHub 或课迹。

更多排障、签名校验与源码说明：
https://github.com/mcAmiya/kecang-textbook-vault
课迹在线目录：https://mcAmiya.github.io/keji-textbook-index/

本项目为非官方工具，不托管 PDF。历史对象能否取回由官方决定。

许可证
------
课藏以 GNU General Public License v3.0（GPL-3.0-only）发布。
完整条款见压缩包内的 LICENSE：https://www.gnu.org/licenses/gpl-3.0.txt
项目主页：https://github.com/mcAmiya/kecang-textbook-vault
教材内容、官方平台标识与第三方素材不因 GPLv3 而被重新授权。
